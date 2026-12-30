package remote

import (
	"testing"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// What 2.16 added goes to no control plane from before it: that one refuses a
// field it does not know, and the whole heartbeat with it, so the machine
// would look gone (A129).
func TestRelease_FieldsOnlyToAControlPlaneThatSays216(t *testing.T) {
	health := protocol.MachineHealth{
		MachineID: "mch_test", ReleaseKey: "2DA4-5F2C-D1F9-C8E6", ReleaseOrigin: "https://gatherd.dev",
		Repos: []protocol.RepoInfo{{Key: "app", GitHub: "me/app", ReleaseRefs: []string{"*-incident-fix-*"}}, {Key: "other"}},
	}
	for version, want := range map[string]bool{"": false, "2.12": false, "2.14": false, "2.15": false, "2.16": true, "2.17": true, "3.0": true} {
		h := newHarness(t, func(o *harnessOptions) {
			o.hello, o.noBeat = &helloFrame{MachineID: "mch_test", Version: version}, true
		})
		h.AwaitConnected(t)
		h.AwaitResumes(t, 1)
		awaitSessionHello(t, h, version)
		if err := h.Heartbeat(t.Context(), health); err != nil {
			t.Fatal(err)
		}
		h.CP.Await(t, "a heartbeat", func() bool { return len(h.CP.Heartbeats()) > 0 })
		beats := h.CP.Heartbeats()
		got := beats[len(beats)-1]
		if (got.ReleaseKey != "") != want || (got.ReleaseOrigin != "") != want || len(got.Repos) != 2 || (len(got.Repos[0].ReleaseRefs) > 0) != want {
			t.Errorf("hello %q: sent %+v", version, got)
		}
	}
	if len(health.Repos[0].ReleaseRefs) != 1 || health.ReleaseKey == "" {
		t.Error("stripping for an old control plane wrote the caller's health")
	}
}
