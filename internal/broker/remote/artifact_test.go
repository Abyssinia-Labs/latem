package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/artifact"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A120: a fetch is answered by the broker itself — an ack, then the file on a
// stream the agent dials — and only for a file the run reported.

// received is what a control plane's artifact stream got.
type received struct {
	mu     sync.Mutex
	path   string
	auth   string
	data   bytes.Buffer
	end    streamEnd
	closed bool
}

func (r *received) snapshot() (string, []byte, streamEnd, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.path, append([]byte(nil), r.data.Bytes()...), r.end, r.closed
}

// serveStream acks each chunk as a real control plane does, and records the
// end.
func serveStream(got *received) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got.mu.Lock()
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		got.mu.Unlock()
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(MaxFrameBytes)
		ctx := r.Context()
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				got.mu.Lock()
				got.data.Write(data)
				n := int64(got.data.Len())
				got.mu.Unlock()
				ack, _ := json.Marshal(streamAck{Received: n})
				if conn.Write(ctx, websocket.MessageText, ack) != nil {
					return
				}
				continue
			}
			got.mu.Lock()
			_ = json.Unmarshal(data, &got.end)
			got.closed = true
			got.mu.Unlock()
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

// reported writes a run's artifact under root and records it, as the
// collector would.
func reported(t *testing.T, h *harness, root, runID, path string, content []byte) protocol.ArtifactRef {
	t.Helper()
	abs := filepath.Join(root, runID, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	ref := protocol.ArtifactRef{Path: path, SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
	seedRun(t, h.DB, runID, protocol.StateSucceeded)
	if err := h.DB.RecordArtifacts(t.Context(), runID, []protocol.ArtifactRef{ref}); err != nil {
		t.Fatal(err)
	}
	return ref
}

func fetchHarness(t *testing.T) (*harness, string, *received) {
	t.Helper()
	root := t.TempDir()
	var h *harness
	h = newHarness(t, func(o *harnessOptions) {
		o.artifacts = lazySource{get: func() ArtifactSource { return artifact.Source{DB: h.DB, Root: root} }}
	})
	got := &received{}
	h.CP.mu.Lock()
	h.CP.artifact = serveStream(got)
	h.CP.mu.Unlock()
	h.AwaitConnected(t)
	return h, root, got
}

// lazySource reaches the harness's database once it exists.
type lazySource struct{ get func() ArtifactSource }

func (l lazySource) Open(ctx context.Context, runID, path string) (*os.File, protocol.ArtifactRef, error) {
	return l.get().Open(ctx, runID, path)
}

func lastAck(cp *controlPlane) (protocol.Ack, bool) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if len(cp.commandAcks) == 0 {
		return protocol.Ack{}, false
	}
	return cp.commandAcks[len(cp.commandAcks)-1], true
}

func TestFetch_SendsTheReportedFileOnAStreamOfItsOwn(t *testing.T) {
	h, root, got := fetchHarness(t)
	// Bigger than the window, so the acks are what moves it along.
	content := bytes.Repeat([]byte("latem-artifact-"), (ArtifactWindowBytes+3*ArtifactChunkBytes)/15)
	ref := reported(t, h, root, "r_fetch_ok", "t4.zip/t4.zip", content)

	h.CP.Command(protocol.NewFetchCommand(protocol.FetchRequest{ID: "f_ok", RunID: "r_fetch_ok", Path: ref.Path}))
	h.CP.Await(t, "the stream to end", func() bool { _, _, _, closed := got.snapshot(); return closed })

	path, data, end, _ := got.snapshot()
	if path != "/artifact/f_ok" {
		t.Errorf("the agent dialled %q, want /artifact/f_ok: the broker's own URL with the fetch's id", path)
	}
	if !bytes.Equal(data, content) {
		t.Fatalf("the stream carried %d bytes that are not the file's %d", len(data), len(content))
	}
	if end.Done == nil || end.Done.SHA256 != ref.SHA256 || end.Done.SizeBytes != ref.SizeBytes {
		t.Fatalf("the stream ended %+v, want done with the recorded size and digest", end)
	}
	if ack, ok := lastAck(h.CP); !ok || !ack.OK {
		t.Errorf("the fetch was answered %+v, want ok", ack)
	}
	if got.auth != "Bearer "+h.Token {
		t.Errorf("the stream was dialled with %q, want the machine token", got.auth)
	}
}

func TestFetch_RefusesAPathTheRunDidNotReport(t *testing.T) {
	h, root, got := fetchHarness(t)
	reported(t, h, root, "r_fetch_no", "app.ipa", []byte("ipa"))
	// A file that is there, beside the run's own, but was never reported.
	if err := os.WriteFile(filepath.Join(root, "r_fetch_no", "secret.txt"), []byte("no"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.CP.Command(protocol.NewFetchCommand(protocol.FetchRequest{ID: "f_no", RunID: "r_fetch_no", Path: "secret.txt"}))
	h.CP.Await(t, "the fetch to be answered", func() bool { _, ok := lastAck(h.CP); return ok })

	ack, _ := lastAck(h.CP)
	if ack.OK || ack.Code != protocol.ErrArtifact || !strings.Contains(ack.Error, "reported no artifact") {
		t.Errorf("the fetch was answered %+v, want E_ARTIFACT naming what was not reported", ack)
	}
	if path, _, _, _ := got.snapshot(); path != "" {
		t.Errorf("the agent dialled %q for a file it never reported", path)
	}
}

func TestFetch_EndsWithAnErrorWhenTheFileNoLongerMatches(t *testing.T) {
	h, root, got := fetchHarness(t)
	reported(t, h, root, "r_fetch_changed", "app.ipa", []byte("the file as built"))
	// Same size, other bytes.
	if err := os.WriteFile(filepath.Join(root, "r_fetch_changed", "app.ipa"), []byte("THE FILE AS BUILT"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.CP.Command(protocol.NewFetchCommand(protocol.FetchRequest{ID: "f_changed", RunID: "r_fetch_changed", Path: "app.ipa"}))
	h.CP.Await(t, "the stream to end", func() bool { _, _, _, closed := got.snapshot(); return closed })

	_, _, end, _ := got.snapshot()
	if end.Done != nil || end.Error == nil || end.Error.Code != protocol.ErrArtifact {
		t.Errorf("the stream ended %+v, want an error and never done", end)
	}
}

func TestArtifactURL_IsTheBrokersOwnWithTheFetchsID(t *testing.T) {
	for in, want := range map[string]string{
		"wss://gw.latem.dev/agent":  "wss://gw.latem.dev/agent/artifact/f1",
		"wss://gw.latem.dev/agent/": "wss://gw.latem.dev/agent/artifact/f1",
		"ws://127.0.0.1:8787?x=1#y": "ws://127.0.0.1:8787/artifact/f1",
		"wss://cp.example/ws/agent": "wss://cp.example/ws/agent/artifact/f1",
	} {
		got, err := artifactURL(in, "f1")
		if err != nil || got != want {
			t.Errorf("artifactURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := artifactURL("wss://gw.latem.dev/agent", "../x"); err == nil {
		t.Error("an id that is a path was turned into a URL")
	}
}
