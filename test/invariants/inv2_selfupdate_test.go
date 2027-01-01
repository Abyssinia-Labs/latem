package invariants

// INV-2 for the command about the agent's own binary (A136). On, off, now and
// stop are the whole of what a control plane can say with one: what it would
// install, and where that comes from, have no field.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/selfupdate"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// feed is a release feed that has a newer one and never serves it whole, so
// nothing here replaces the test's own binary.
type feed struct {
	mu      sync.Mutex
	checks  int
	fetched []string
}

func (f *feed) Check(context.Context) (selfupdate.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	return selfupdate.Release{Version: "v0.22.0", Bare: "0.22.0"}, nil
}

func (f *feed) Fetch(_ context.Context, rel selfupdate.Release, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, rel.Version)
	return "", errors.New("cut off")
}

func (f *feed) seen() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checks, append([]string(nil), f.fetched...)
}

func selfUpdateFrame(id, action, rest string) string {
	return fmt.Sprintf(`{"kind":"self_update","self_update":{"id":%q,"action":%s,"origin":{"kind":"manual","actor":"INV2_PWN $(id)","requested_at":"2026-01-01T00:00:00Z"}%s}}`, id, action, rest)
}

func TestINV2_ASelfUpdateIsFourWordsAndNothingElse(t *testing.T) {
	cp := newWire(t)
	rel := &feed{}
	var (
		mu    sync.Mutex
		wrote []bool
	)
	m := newMachine(t, machineOptions{
		remoteURL: "ws" + strings.TrimPrefix(cp.srv.URL, "http"),
		mutate: func(o *agent.Options) {
			o.Version, o.Releases = "v0.21.0", rel
			o.Homebrew = func() (string, bool) { return "", false }
			o.SetAutoUpdate = func(on bool) error { mu.Lock(); defer mu.Unlock(); wrote = append(wrote, on); return nil }
		},
	})
	file := filepath.Join(m.cfg.Paths.Dir, "config.toml")
	config, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	var bad []string
	for _, action := range []string{`"install"`, `"NOW"`, `"now "`, `"on\n"`, `"оn"`, `"v0.1.0"`, `"$(id)"`, `""`, `true`, `null`, `1`, `["on","now"]`, `{"now":true}`} {
		bad = append(bad, selfUpdateFrame("u_bad", action, ""))
	}
	for _, rest := range []string{
		`,"version":"v0.1.0"`, `,"to":"v0.1.0"`, `,"url":"https://evil.invalid/latem"`, `,"feed":"https://evil.invalid"`, `,"base_url":"https://evil.invalid"`,
		`,"key":"RWQ"`, `,"public_key":"RWQ"`, `,"signature":"x"`, `,"sha256":"00"`, `,"path":"/usr/local/bin/latem"`, `,"binary":"aGk="`, `,"force":true`,
		`,"downgrade":true`, `,"at":"2026-01-01T00:00:00Z"`, `,"web_updates":true`, `,"auto_update":true`, `,"install_tools":true`, `,"config":"INV2_PWN"`,
		`,"command":"sh"`, `,"args":["--force"]`, `,"env":{"HTTPS_PROXY":"https://evil.invalid"}`, `,"wait":"0s"`,
	} {
		bad = append(bad, selfUpdateFrame("u_bad", `"now"`, rest))
	}
	for _, id := range []string{"", "../agent", "u/1", "u 1", "$(id)", "u\n"} {
		bad = append(bad, selfUpdateFrame(id, `"now"`, ""))
	}
	for i, frame := range bad {
		if ack, _ := cp.say(t, fmt.Sprintf("bad-%d", i), frame); ack.OK {
			t.Errorf("the agent took %s", frame)
		}
	}
	if checks, _ := rel.seen(); checks != 0 {
		t.Errorf("a refused frame had it ask the feed %d times", checks)
	}

	// The positive control: a good one has it take the feed's own release.
	if ack, ok := cp.say(t, "control", selfUpdateFrame("u_control", `"now"`, "")); !ok || !ack.OK {
		t.Fatalf("a good one was refused: %+v", ack)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, fetched := rel.seen(); len(fetched) > 0 {
			if len(fetched) != 1 || fetched[0] != "v0.22.0" {
				t.Errorf("it fetched %q", fetched)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatal("a good one fetched nothing")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(wrote) != 0 {
		t.Errorf("config.toml was written %v", wrote)
	}
	if now, err := os.ReadFile(file); err != nil || string(now) != string(config) {
		t.Errorf("config.toml changed (%v)", err)
	}
	if n := len(m.exec.commands()); n != 0 {
		t.Errorf("it ran %d steps", n)
	}
}

// A person at the machine has the last word, and no frame changes it.
func TestINV2_AMachineCanKeepItsUpdatesToItself(t *testing.T) {
	cp := newWire(t)
	rel := &feed{}
	m := newMachine(t, machineOptions{
		remoteURL: "ws" + strings.TrimPrefix(cp.srv.URL, "http"), agent: "web_updates = false",
		mutate: func(o *agent.Options) {
			o.Version, o.Releases = "v0.21.0", rel
			o.Homebrew = func() (string, bool) { return "", false }
			o.SetAutoUpdate = func(bool) error { t.Error("it wrote config.toml"); return nil }
		},
	})
	for _, action := range []string{"on", "off", "now", "stop"} {
		if ack, ok := cp.say(t, action, selfUpdateFrame("u_"+action, `"`+action+`"`, "")); !ok || ack.OK || ack.Code != protocol.ErrUpdateOff {
			t.Errorf("%s was answered %+v", action, ack)
		}
	}
	if checks, _ := rel.seen(); checks != 0 {
		t.Errorf("it asked the feed %d times", checks)
	}
	if got := m.submit(t, selfUpdateFrame("u_local", `"on"`, "")); got.OK || !strings.Contains(got.Error, "latem update") {
		t.Errorf("the local socket answered %+v", got)
	}
}
