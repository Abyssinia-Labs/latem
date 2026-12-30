package remote

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// lockedHealth is a machine with an environment that needs a release (A132).
func lockedHealth() protocol.MachineHealth {
	return protocol.MachineHealth{
		MachineID: "mch_test",
		Repos: []protocol.RepoInfo{{Key: "app", GitHub: "me/app", ReleaseEnvironments: []protocol.ReleaseEnvironment{
			{Name: "Production", Since: "2026-12-30T10:00:00.5Z"},
		}}, {Key: "other"}},
	}
}

func fixedClock() (now, started time.Time) {
	at := time.Date(2026, 12, 30, 12, 0, 0, 250_000_000, time.FixedZone("CET", 3600))
	return at, at.Add(-time.Hour)
}

func TestNeedsRelease_FieldsOnlyToAControlPlaneThatSays217(t *testing.T) {
	health := lockedHealth()
	for version, want := range map[string]bool{"": false, "2.16": false, "2.17": true, "3.0": true} {
		db := newStore(t)
		seedRun(t, db, "r_ends", protocol.StateRunning)
		if err := db.Begin(t.Context(), "r_ends", "me/app"); err != nil {
			t.Fatal(err)
		}
		h := newHarnessOn(t, db, func(o *harnessOptions) {
			o.hello, o.clock, o.noBeat = &helloFrame{MachineID: "mch_test", Version: version}, fixedClock, true
		})
		h.AwaitConnected(t)
		awaitSessionHello(t, h, version)
		if err := h.Heartbeat(t.Context(), health); err != nil {
			t.Fatal(err)
		}
		h.CP.Await(t, "a heartbeat", func() bool { return len(h.CP.Heartbeats()) > 0 })
		beats := h.CP.Heartbeats()
		data, err := json.Marshal(beats[len(beats)-1])
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{
			`"release_environments":[{"name":"Production","since":"2026-12-30T10:00:00.5Z","ready":false}]`,
			`"now":"2026-12-30T11:00:00.25Z"`, `"started_at":"2026-12-30T10:00:00.25Z"`,
		} {
			if strings.Contains(string(data), field) != want {
				t.Errorf("hello %q: %s is not as it should be in %s", version, field, data)
			}
		}

		if err := h.Report(t.Context(), "r_ends", finishFailed(t, db, "r_ends")); err != nil {
			t.Fatal(err)
		}
		end, ok := acceptedEnd(h, "r_ends")
		if !ok || (end.Began != nil) != want || (end.ReleaseUsed != nil) != want {
			t.Errorf("hello %q: the end was %+v", version, end)
		}
		if want && (!*end.Began || *end.ReleaseUsed) {
			t.Errorf("a run that began with no release said began %v, release_used %v", *end.Began, *end.ReleaseUsed)
		}
	}
	if len(health.Repos[0].ReleaseEnvironments) != 1 {
		t.Error("stripping for an old control plane wrote the caller's health")
	}
}

// Its hello may come after the resume. The first beat and the ends that are
// owed wait for it, since an answered end isn't sent again.
func TestNeedsRelease_TheFirstFramesWaitForTheHello(t *testing.T) {
	db := newStore(t)
	seedRun(t, db, "r_owed", protocol.StateRunning)
	if err := db.Begin(t.Context(), "r_owed", "me/app"); err != nil {
		t.Fatal(err)
	}
	finishFailed(t, db, "r_owed")
	release := make(chan struct{})
	h := newHarnessOn(t, db, func(o *harnessOptions) { o.helloWait, o.clock = time.Minute, fixedClock })
	h.CP.OnResume(func(cp *controlPlane, c *websocket.Conn, _ protocol.Resume) {
		go func() {
			<-release
			cp.push(c, frame{Kind: kindHello, Hello: &helloFrame{Version: "2.17"}})
		}()
	})
	h.CP.Partition() // so that the hook sees a resume, whatever came first
	h.CP.Heal()
	if err := h.Heartbeat(t.Context(), lockedHealth()); err != nil && !errors.Is(err, context.Canceled) {
		t.Logf("the beat sent while it reconnected: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if beats, updates := h.CP.Heartbeats(), h.CP.Updates(); len(beats) > 0 || len(updates) > 0 {
		t.Fatalf("before the hello it sent %d beats and %d updates", len(beats), len(updates))
	}
	close(release)
	h.CP.Await(t, "the end that is owed", func() bool { _, ok := acceptedEnd(h, "r_owed"); return ok })
	if beats := h.CP.Heartbeats(); len(beats) == 0 || len(beats[0].Repos[0].ReleaseEnvironments) != 1 {
		t.Errorf("the first beat was %+v", beats)
	}
	if end, _ := acceptedEnd(h, "r_owed"); end.Began == nil || end.ReleaseUsed == nil {
		t.Errorf("the end says began %v and release_used %v", end.Began, end.ReleaseUsed)
	}
}

// An agent that has just started is connected before it has a heartbeat to
// send. What it owes waits for that one, whoever asks for it to be sent, and
// a build that is logging goes on meanwhile.
func TestNeedsRelease_NothingGoesOutBeforeTheFirstHeartbeat(t *testing.T) {
	db := newStore(t)
	seedRun(t, db, "r_owed", protocol.StateRunning)
	finishFailed(t, db, "r_owed")
	seedRun(t, db, "r_going", protocol.StateRunning)
	h := newHarnessOn(t, db, func(o *harnessOptions) { o.hello, o.noBeat = &helloFrame{Version: "2.17"}, true })
	awaitSessionHello(t, h, "2.17")
	h.AwaitResumes(t, 1)

	sink, err := h.Logs(t.Context(), "r_going")
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(t.Context(), []protocol.LogFrame{{RunID: "r_going", Seq: 1, Line: "compiling"}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 3)
	go func() { done <- h.Claim(t.Context(), "r_going") }()
	go func() {
		done <- h.Report(t.Context(), "r_going", protocol.Update{State: protocol.StateRunning, Runner: "linux"})
	}()
	go func() { done <- h.ReportPlan(t.Context(), protocol.PlanResult{ID: "p-1"}) }()
	h.CP.Command(protocol.NewCancelCommand(protocol.CancelRequest{ID: "r_going"}))
	h.CP.Await(t, "the answer to a command, which doesn't wait", func() bool { return len(h.CP.CommandAcks()) > 0 })
	time.Sleep(50 * time.Millisecond)
	if got := h.CP.Kinds(); !slices.Equal(got, []frameKind{kindResume, kindAck}) {
		t.Fatalf("before a heartbeat it sent %v", got)
	}

	if err := h.Heartbeat(t.Context(), lockedHealth()); err != nil {
		t.Fatal(err)
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	h.CP.Await(t, "the end that is owed", func() bool { _, ok := acceptedEnd(h, "r_owed"); return ok })
	h.CP.Await(t, "the log", func() bool { return len(h.CP.Frames("r_going")) == 1 })
	if got := h.CP.Kinds(); got[2] != kindHeartbeat {
		t.Errorf("it sent %v; want the heartbeat third", got)
	}
}

// An older control plane gets what is owed as it did: it has no list to wait for.
func TestNeedsRelease_AnOlderControlPlaneIsSentWhatIsOwedAtOnce(t *testing.T) {
	db := newStore(t)
	seedRun(t, db, "r_owed", protocol.StateRunning)
	finishFailed(t, db, "r_owed")
	h := newHarnessOn(t, db, func(o *harnessOptions) { o.hello = &helloFrame{Version: "2.16"} })
	h.CP.Await(t, "the end that is owed", func() bool { _, ok := acceptedEnd(h, "r_owed"); return ok })
	if beats := h.CP.Heartbeats(); len(beats) != 0 {
		t.Errorf("%d heartbeats, and the agent has made none", len(beats))
	}
}

// A run that an agent from before 2.17 had says neither, which is not no.
func TestNeedsRelease_WhatIsNotKnownIsLeftOut(t *testing.T) {
	db := newStore(t)
	seedRun(t, db, "r_known", protocol.StateRunning)
	finishFailed(t, db, "r_known")
	h := newHarnessOn(t, db, func(o *harnessOptions) { o.hello = &helloFrame{Version: "2.17"} })
	h.CP.Await(t, "its end", func() bool { _, ok := acceptedEnd(h, "r_known"); return ok })
	if end, _ := acceptedEnd(h, "r_known"); end.Began != nil || end.ReleaseUsed != nil {
		t.Errorf("it said began %v and release_used %v", *end.Began, *end.ReleaseUsed)
	}
}

// brokenFacts is a store that can't be asked, until it is mended.
type brokenFacts struct {
	Store
	mended chan struct{}
}

func (b *brokenFacts) Facts(ctx context.Context, runID string) (store.RunFacts, error) {
	select {
	case <-b.mended:
		return b.Store.Facts(ctx, runID)
	default:
		return store.RunFacts{}, errors.New("the disk is gone")
	}
}

func TestNeedsRelease_AnEndWhoseFactsCannotBeReadStaysOwed(t *testing.T) {
	db := newStore(t)
	seedRun(t, db, "r_facts", protocol.StateRunning)
	if err := db.Begin(t.Context(), "r_facts", "me/app"); err != nil {
		t.Fatal(err)
	}
	st := &brokenFacts{Store: db, mended: make(chan struct{})}
	h := newHarnessOn(t, db, func(o *harnessOptions) {
		o.hello, o.wrap = &helloFrame{Version: "2.17"}, func(Store) Store { return st }
	})
	h.AwaitOnConnect(t, 1)
	awaitSessionHello(t, h, "2.17")
	if err := h.Report(t.Context(), "r_facts", finishFailed(t, db, "r_facts")); err == nil || !strings.Contains(err.Error(), "the disk is gone") {
		t.Fatalf("Report: %v", err)
	}
	close(st.mended)
	h.CP.Await(t, "its end once the store answers", func() bool { _, ok := acceptedEnd(h, "r_facts"); return ok })
	if end, _ := acceptedEnd(h, "r_facts"); end.Began == nil {
		t.Error("its end came without what it says of its first step")
	}
}
