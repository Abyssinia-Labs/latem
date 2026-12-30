package release_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

func open(t *testing.T, i releasetest.Intent) *release.Intent {
	t.Helper()
	p := releasetest.New(t)
	got, err := pinned(t, p).Open(*p.Release(i.Text()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return got
}

func TestFresh_IsAnHourAndAnHourMoreForABusyRunner(t *testing.T) {
	i := open(t, intent())
	for after, ok := range map[time.Duration]bool{
		0: true, time.Hour: true, 2 * time.Hour: true, 2*time.Hour + time.Minute: false, -5 * time.Minute: true,
	} {
		if err := i.Fresh(now.Add(after)); (err == nil) != ok {
			t.Errorf("%s after it was shown: %v", after, err)
		}
	}
}

// Whoever writes the intent writes its times, so they cannot buy a release
// more than its two hours. A clock that is wrong is refused by the same rule,
// and is told what it said.
func TestFresh_RefusesTimesThatWouldKeepAReleaseForLater(t *testing.T) {
	for name, i := range map[string]releasetest.Intent{
		"good for a year":      intent().With("expiresAt", now.AddDate(1, 0, 0).Unix()),
		"from next year":       intent().With("shownAt", now.AddDate(1, 0, 0).Unix()).With("expiresAt", now.AddDate(1, 0, 0).Unix()),
		"over before it began": intent().With("expiresAt", now.Unix()-1),
		"past all dates":       intent().With("shownAt", int64(1<<53-1)).With("expiresAt", int64(1<<53-1)),
	} {
		if err := open(t, i).Fresh(now); err == nil {
			t.Errorf("%s: it was taken", name)
		}
	}
	for _, off := range []time.Duration{-6 * time.Minute, 3 * time.Hour} {
		err := open(t, intent()).Fresh(now.Add(off))
		if err == nil || !strings.Contains(err.Error(), "this machine's clock says") ||
			!strings.Contains(err.Error(), now.Add(off).UTC().Format("15:04:05")) {
			t.Errorf("a clock off by %s: %v", off, err)
		}
	}
}

func TestCovers_OnlyTheJobThatWasSigned(t *testing.T) {
	i := open(t, intent().With("inputs", map[string]string{"dry": "false"}))
	signed := func() release.Job {
		return release.Job{
			MachineID: "m_1", Repository: "Acme/App", Ref: "refs/heads/fix", SHA: strings.Repeat("a", 40),
			Workflow: ".github/workflows/deploy.yml", Job: "deploy", Event: "push", Attempt: 1,
			Inputs: map[string]string{"dry": "false"},
		}
	}
	if err := i.Covers(signed()); err != nil {
		t.Fatalf("the job that was signed: %v", err)
	}
	for name, change := range map[string]func(*release.Job){
		"machine":        func(j *release.Job) { j.MachineID = "m_2" },
		"no machine":     func(j *release.Job) { j.MachineID = "" },
		"repository":     func(j *release.Job) { j.Repository = "acme/other" },
		"ref":            func(j *release.Job) { j.Ref = "refs/tags/fix" },
		"commit":         func(j *release.Job) { j.SHA = strings.Repeat("b", 40) },
		"workflow":       func(j *release.Job) { j.Workflow = ".github/workflows/ci.yml" },
		"job":            func(j *release.Job) { j.Job = "migrate" },
		"event":          func(j *release.Job) { j.Event = "workflow_dispatch" },
		"attempt":        func(j *release.Job) { j.Attempt = 2 },
		"input's value":  func(j *release.Job) { j.Inputs["dry"] = "true" },
		"input missing":  func(j *release.Job) { j.Inputs = nil },
		"input too many": func(j *release.Job) { j.Inputs["force"] = "" },
	} {
		j := signed()
		change(&j)
		if err := i.Covers(j); err == nil {
			t.Errorf("another %s: it was taken", name)
		}
	}
}

func TestCovers_AnEventThatIsNotAllSignedStartsNoRelease(t *testing.T) {
	i := open(t, intent().With("event", "schedule"))
	err := i.Covers(release.Job{
		MachineID: "m_1", Repository: "acme/app", Ref: "refs/heads/fix", SHA: strings.Repeat("a", 40),
		Workflow: ".github/workflows/deploy.yml", Job: "deploy", Event: "schedule", Attempt: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "from a push or by hand") {
		t.Errorf("got %v", err)
	}
}
