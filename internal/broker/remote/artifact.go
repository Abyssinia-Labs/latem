package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// The artifact stream (A120): how the agent answers a fetch.
//
// A fetch names an artifact the agent reported; the bytes go back over a
// second connection the agent dials itself, to its own control plane, at
// <broker url>/artifact/<fetch id>. Outbound, like every connection (INV-1),
// and built from the agent's configuration and the fetch's id alone: the
// command carries no address. A connection of its own, so a file of hundreds
// of megabytes never stands between a heartbeat and the network.
//
// On it, the agent sends the file as binary messages of at most
// [ArtifactChunkBytes], then one text message, [streamEnd]: done, with the
// size and the sha256 of what it sent, or an error. The control plane answers
// each chunk it has passed on with [streamAck], and the agent keeps at most
// [ArtifactWindowBytes] unanswered, so a slow downloader slows the agent
// rather than filling the control plane's memory. The control plane may end
// the stream at any time with an error, when whoever asked for the file has
// gone.
//
// The agent hashes what it sends and checks it against the digest it
// recorded; a file that no longer matches ends with an error instead of done.
// The control plane hashes what it receives too, and does not trust either.

const (
	// ArtifactChunkBytes is the most one binary message of the stream holds.
	ArtifactChunkBytes = 256 << 10
	// ArtifactWindowBytes is how far ahead of the control plane's acks the
	// agent may send.
	ArtifactWindowBytes = 4 << 20
	// MaxArtifactStreams is how many fetches one agent serves at once. A
	// fetch over the limit is refused, and asked again later.
	MaxArtifactStreams = 2
	// ArtifactStallTimeout ends a stream whose control plane has acked
	// nothing for this long.
	ArtifactStallTimeout = 60 * time.Second
	// ArtifactStreamTimeout bounds one stream end to end.
	ArtifactStreamTimeout = 30 * time.Minute
)

// ArtifactSource opens an artifact a run reported (internal/artifact.Source).
type ArtifactSource interface {
	Open(ctx context.Context, runID, path string) (*os.File, protocol.ArtifactRef, error)
}

// streamEnd is the agent's last message on an artifact stream.
type streamEnd struct {
	Done  *streamDone  `json:"done,omitempty"`
	Error *streamError `json:"error,omitempty"`
}

type streamDone struct {
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type streamError struct {
	Code    protocol.ErrorCode `json:"code"`
	Message string             `json:"message"`
}

// streamAck is the control plane's message on an artifact stream: how many
// bytes it has passed on, or why it is ending the stream.
type streamAck struct {
	Received int64  `json:"received"`
	Error    string `json:"error,omitempty"`
}

// artifactURL is where the agent sends a fetch's file: its broker URL with
// /artifact/<id> after the path.
func artifactURL(brokerURL, id string) (string, error) {
	if err := protocol.ValidateID(id); err != nil {
		return "", err
	}
	u, err := url.Parse(brokerURL)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/artifact/" + id
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// handleFetch answers a fetch: refused at once when the agent has no such
// file or is already sending as many as it will, and otherwise accepted, with
// the file following on a stream of its own.
func (b *Broker) handleFetch(ctx context.Context, id string, f protocol.FetchRequest) {
	refuse := func(msg string) {
		b.reply(ctx, id, protocol.Ack{RunID: f.RunID, Code: protocol.ErrArtifact, Error: msg})
	}
	if b.artifacts == nil {
		refuse("this agent sends no artifacts")
		return
	}
	select {
	case b.streams <- struct{}{}:
	default:
		refuse(fmt.Sprintf("already sending %d artifacts; ask again when one has finished", MaxArtifactStreams))
		return
	}
	file, ref, err := b.artifacts.Open(ctx, f.RunID, f.Path)
	if err != nil {
		<-b.streams
		refuse(err.Error())
		return
	}
	b.reply(ctx, id, protocol.Ack{OK: true, RunID: f.RunID})

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() { <-b.streams }()
		defer func() { _ = file.Close() }()
		sctx, cancel := context.WithTimeout(b.lifetime(), ArtifactStreamTimeout)
		defer cancel()
		sent, err := b.sendArtifact(sctx, f, ref, file)
		if err != nil {
			b.log.Warn("could not send an artifact", "run_id", f.RunID, "path", f.Path, "fetch", f.ID,
				"sent_bytes", sent, "err", err)
			return
		}
		b.log.Info("sent an artifact", "run_id", f.RunID, "path", f.Path, "fetch", f.ID, "bytes", sent)
	}()
}

// sendArtifact dials the stream and sends the file, returning how many bytes
// went.
func (b *Broker) sendArtifact(
	ctx context.Context, f protocol.FetchRequest, ref protocol.ArtifactRef, file io.Reader,
) (int64, error) {
	target, err := artifactURL(b.url, f.ID)
	if err != nil {
		return 0, err
	}
	header, err := b.authHeader()
	if err != nil {
		return 0, err
	}
	dctx, dcancel := context.WithTimeout(ctx, b.handshake)
	conn, _, err := websocket.Dial(dctx, target, &websocket.DialOptions{ //nolint:bodyclose // see Broker.dial
		HTTPHeader: header,
		// A build artifact is compressed already, as often as not; deflating
		// it again costs the machine CPU for nothing.
		CompressionMode: websocket.CompressionDisabled,
	})
	dcancel()
	if err != nil {
		return 0, fmt.Errorf("dialling %s: %w", target, err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(MaxFrameBytes)

	// The control plane's acks, read beside the writes.
	acked := make(chan int64, 16)
	stopped := make(chan error, 1)
	go func() {
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				stopped <- err
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var a streamAck
			if json.Unmarshal(data, &a) != nil {
				continue
			}
			if a.Error != "" {
				stopped <- fmt.Errorf("the control plane ended the stream: %s", a.Error)
				return
			}
			select {
			case acked <- a.Received:
			default:
				// A full channel holds older counts; the newest wins below.
				<-acked
				acked <- a.Received
			}
		}
	}()

	hash := sha256.New()
	buf := make([]byte, ArtifactChunkBytes)
	var sent, received int64
	waitFor := func(limit int64) error {
		stall := time.NewTimer(ArtifactStallTimeout)
		defer stall.Stop()
		for sent-received > limit {
			select {
			case n := <-acked:
				if n > received {
					received = n
				}
			case err := <-stopped:
				return err
			case <-stall.C:
				return fmt.Errorf("the control plane acknowledged nothing for %s", ArtifactStallTimeout)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	end := func(e streamEnd) error {
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		return conn.Write(ctx, websocket.MessageText, data)
	}

	for {
		n, rerr := io.ReadFull(file, buf)
		if n > 0 {
			if err := waitFor(ArtifactWindowBytes - int64(n)); err != nil {
				return sent, err
			}
			hash.Write(buf[:n])
			if err := conn.Write(ctx, websocket.MessageBinary, buf[:n]); err != nil {
				return sent, err
			}
			sent += int64(n)
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			_ = end(streamEnd{Error: &streamError{Code: protocol.ErrArtifact, Message: "reading the file: " + rerr.Error()}})
			return sent, rerr
		}
	}

	digest := hex.EncodeToString(hash.Sum(nil))
	if sent != ref.SizeBytes || digest != ref.SHA256 {
		msg := fmt.Sprintf("the file is %d bytes with sha256 %s, not the %d bytes and %s recorded; it has changed on this machine",
			sent, digest, ref.SizeBytes, ref.SHA256)
		_ = end(streamEnd{Error: &streamError{Code: protocol.ErrArtifact, Message: msg}})
		return sent, errors.New(msg)
	}
	if err := end(streamEnd{Done: &streamDone{SizeBytes: sent, SHA256: digest}}); err != nil {
		return sent, err
	}
	// Everything sent is passed on before the control plane closes.
	if err := waitFor(0); err != nil && !isNormalClose(err) {
		return sent, err
	}
	_ = conn.Close(websocket.StatusNormalClosure, "sent")
	return sent, nil
}

func isNormalClose(err error) bool {
	return websocket.CloseStatus(err) == websocket.StatusNormalClosure
}
