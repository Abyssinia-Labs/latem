package invariants

// INV-2 for the one command that changes the machine itself (A124).
//
// A `setup` names tools, and the whole of what a control plane can say with
// one is which names. So every field of it is driven here with what is not a
// name, down a real connection into a real agent, whose installer is replaced
// by one that writes down what reaches it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// wire is a control plane that sends whatever bytes it is given.
type wire struct {
	srv *httptest.Server

	mu   sync.Mutex
	conn *websocket.Conn
	acks map[string]protocol.Ack
}

func newWire(t *testing.T) *wire {
	t.Helper()
	w := &wire{acks: map[string]protocol.Ack{}}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(rw, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(1 << 20)
		w.send(conn, `{"kind":"hello","hello":{"machine_id":"mch_invariants","protocol_version":"`+protocol.Version+`"}}`)
		w.mu.Lock()
		w.conn = conn
		w.mu.Unlock()
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var f struct {
				Kind string        `json:"kind"`
				ID   string        `json:"id"`
				Ack  *protocol.Ack `json:"ack"`
			}
			if json.Unmarshal(data, &f) != nil {
				continue
			}
			switch {
			case f.Kind == "ack" && f.Ack != nil:
				w.mu.Lock()
				w.acks[f.ID] = *f.Ack
				w.mu.Unlock()
			case f.ID != "":
				w.send(conn, `{"kind":"ack","id":"`+f.ID+`","ack":{"ok":true}}`)
			}
		}
	}))
	t.Cleanup(func() {
		w.mu.Lock()
		if w.conn != nil {
			_ = w.conn.CloseNow()
		}
		w.mu.Unlock()
		w.srv.Close()
	})
	return w
}

func (w *wire) send(conn *websocket.Conn, frame string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, []byte(frame))
}

// say sends a command under an envelope id and returns the agent's ack, or ok
// false when it answered nothing before a command after it was answered: a
// frame the decoder refuses has none (PROTOCOL §2.3).
func (w *wire) say(t *testing.T, id, command string) (protocol.Ack, bool) {
	t.Helper()
	var conn *websocket.Conn
	w.until(t, "the agent to connect", func() bool { conn = w.conn; return conn != nil })
	w.send(conn, `{"kind":"command","id":"`+id+`","protocol_version":"2.13","command":`+command+`}`)
	// The connection is read in order, so once this is answered so was that.
	w.send(conn, `{"kind":"command","id":"`+id+`-after","command":{"kind":"cancel","cancel":{"id":"r_nobody"}}}`)
	var (
		ack protocol.Ack
		ok  bool
	)
	w.until(t, "an answer after "+id, func() bool {
		ack, ok = w.acks[id]
		_, after := w.acks[id+"-after"]
		return after
	})
	return ack, ok
}

func (w *wire) until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		w.mu.Lock()
		done := cond()
		w.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("waited 30 s for %s", what)
		}
	}
}

// installs records each name that reaches the installer.
type installs struct {
	mu    sync.Mutex
	names []string
}

func (i *installs) install(ctx context.Context, r install.Request) ([]protocol.ToolResult, error) {
	var out []protocol.ToolResult
	for _, name := range r.Tools {
		if err := r.Start(ctx, name); err != nil {
			return out, err
		}
		i.mu.Lock()
		i.names = append(i.names, name)
		i.mu.Unlock()
		out = append(out, protocol.ToolResult{Name: name, Result: protocol.ToolInstalled, Version: "1.0"})
	}
	return out, nil
}

func (i *installs) seen() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.names)
}

func setupCommand(id, toolList, rest string) string {
	return fmt.Sprintf(`{"kind":"setup","setup":{"id":%q,"tools":%s,"origin":{"kind":"manual","actor":"INV2_PWN $(id)","requested_at":"2026-01-01T00:00:00Z"}%s}}`, id, toolList, rest)
}

func TestINV2_ASetupIsNamesAndNothingElse(t *testing.T) {
	cp := newWire(t)
	rec := &installs{}
	m := newMachine(t, machineOptions{
		remoteURL: "ws" + strings.TrimPrefix(cp.srv.URL, "http"), installTools: true,
		mutate: func(o *agent.Options) { o.InstallTools = rec.install },
	})
	config, err := os.ReadFile(filepath.Join(m.cfg.Paths.Dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}

	// The positive control: a good one is seen. Without it nothing below
	// would tell a refusal from an agent that installs nothing at all.
	if ack, ok := cp.say(t, "control", setupCommand("s_control", `["go","jdk-17"]`, `,"repo":"me/app"`)); !ok || !ack.OK {
		t.Fatalf("a good setup was refused: %+v", ack)
	}
	r := m.waitForState(t, "s_control", 60*time.Second, protocol.StateSucceeded, protocol.StateFailed, protocol.StateRejected)
	if want := []string{"go", "jdk-17"}; r.State != protocol.StateSucceeded || !slices.Equal(rec.seen(), want) {
		t.Fatalf("the control finished %s (%s) having installed %q", r.State, r.ErrorMsg, rec.seen())
	}

	bad := []string{}
	name := func(n string) {
		b, _ := json.Marshal([]string{"bun", n})
		bad = append(bad, setupCommand("s_hostile", string(b), ""))
	}
	for _, n := range append([]string{
		"--force", "-f", "--cask", "-", "../../bin/sh", "/bin/sh", "./go", "go/../bun", "https://evil.invalid/go.rb", "file:///tmp/go.rb",
		"evil/tap/go", "homebrew/cask/go", "go@1.27", "go=1.27", "go==1.27", "go:latest", "go+cask", "go; id", "go\n", "go\r\n", "\ngo", "go\x00", "go bun",
		"gо", "ɡo", "ｇｏ", "go\u200b", "Go", "", " ", "go-", "go--1.2", "go-1.2.3.4", "go-1.27.5-rc1", "go-$(id)", strings.Repeat("g", 41),
		"install-tools", "xcode", "homebrew", "brew", "sudo", "sh",
	}, hostilePayloads...) {
		name(n)
	}
	var seventeen []string
	for i := range 17 {
		seventeen = append(seventeen, fmt.Sprintf(`"go-1.27.%d"`, i))
	}
	for _, list := range []string{
		"[" + strings.Join(seventeen, ",") + "]", `["go","go"]`, `[]`, `null`, `"go"`, `{"go":true}`, `[["go"]]`, `[{"name":"go"}]`, `[1]`, `[null]`,
	} {
		bad = append(bad, setupCommand("s_hostile", list, ""))
	}
	for _, rest := range []string{
		`,"repo":"$(id)"`, `,"repo":"https://evil.invalid/a/b"`, `,"repo":"../a"`, `,"repo":"a/b\n"`, `,"repo":"a/b; id"`, `,"repo":"а/b"`, `,"repo":"` + strings.Repeat("a", 141) + `/b"`,
		`,"command":"brew install INV2_PWN"`, `,"argv":["sh"]`, `,"args":["--force"]`, `,"env":{"PATH":"/INV2_PWN"}`, `,"tap":"evil/tap"`, `,"url":"https://evil.invalid"`,
		`,"path":"/tmp"`, `,"runner":"inv"`, `,"version":"1.27"`, `,"versions":{"go":"1.27"}`, `,"force":true`, `,"install_tools":true`, `,"sha256":"00"`, `,"source":"INV2_PWN"`,
	} {
		bad = append(bad, setupCommand("s_hostile", `["go"]`, rest))
	}
	for _, id := range []string{"", "../agent", "s/1", "s 1", "$(id)", "s\n", strings.Repeat("s", 300)} {
		bad = append(bad, setupCommand(id, `["go"]`, ""))
	}

	for i, frame := range bad {
		if ack, _ := cp.say(t, fmt.Sprintf("bad-%d", i), frame); ack.OK {
			t.Errorf("the agent took %s", frame)
		}
	}
	// One name that is no tool refuses the whole, with the others' too.
	ack, _ := cp.say(t, "unknown", setupCommand("s_unknown", `["bun","nosuchtool","node"]`, ""))
	if ack.OK || ack.Code != protocol.ErrSetupUnknownTool {
		t.Errorf("one unknown name among good ones: %+v", ack)
	}
	if got := rec.seen(); len(got) != 2 {
		t.Errorf("a refused setup reached the installer: %q", got[2:])
	}

	// The decoder is not the only thing in the way: every name of the list
	// is accepted, and is given as it was asked, and no other.
	names := tools.Names()
	for _, n := range rec.seen() {
		c, err := tools.Parse(n)
		if err != nil || c.Name() != n {
			t.Errorf("the installer was given %q, which is no tool of the list (%d names)", n, len(names))
		}
	}
	if n := len(m.exec.commands()); n != 0 {
		t.Errorf("a setup ran %d steps", n)
	}
	if now, err := os.ReadFile(filepath.Join(m.cfg.Paths.Dir, "config.toml")); err != nil || string(now) != string(config) {
		t.Errorf("config.toml changed (%v)", err)
	}
}

// At this machine there is `latem setup apply`; the socket has no setup.
func TestINV2_TheLocalSocketTakesNoSetup(t *testing.T) {
	rec := &installs{}
	m := newMachine(t, machineOptions{installTools: true, mutate: func(o *agent.Options) { o.InstallTools = rec.install }})
	got := m.submit(t, setupCommand("s_local", `["go"]`, ""))
	if got.OK || !strings.Contains(got.Error, "latem setup apply") {
		t.Errorf("answered %+v", got)
	}
	if _, err := m.db.Get(t.Context(), "s_local"); err == nil || len(rec.seen()) != 0 {
		t.Errorf("the socket's setup left a run or installed %q", rec.seen())
	}
}
