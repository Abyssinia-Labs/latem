package release

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// version, audience and action are what a release says it is (LC-115).
	// version is also the first bytes under the signature.
	version  = "latem.release.v1"
	audience = "https://app.latem.dev"
	action   = "ship"

	// shownFor is how long a release may be good for: from being shown to the
	// owner until it is too old.
	shownFor = time.Hour
	// grace is how long after that a machine still takes one, for a job that
	// waited for its runner.
	grace = time.Hour
	// skew is how far this clock may be behind the one that wrote the release.
	skew = 5 * time.Minute
)

// The events a release can start from: all that they say is signed.
const (
	EventPush     = "push"
	EventDispatch = "workflow_dispatch"
)

// Intent is what the owner signed, as far as this machine compares it. The
// text has more, for the page that shows it and for the control plane; what
// is unknown here is ignored, so a field that narrows what may run needs a
// new version.
type Intent struct {
	// ApprovalID is this one release, which is good for one run.
	ApprovalID string

	MachineID  string
	Repository string
	Ref        string
	SHA        string
	// Workflow is the workflow file's path, and WorkflowSHA256 the digest of
	// its bytes, in hexadecimal.
	Workflow       string
	WorkflowSHA256 string
	Job            string
	Event          string
	Attempt        int64
	Inputs         map[string]string
	Environment    string

	ShownAt, ExpiresAt time.Time
}

// readIntent reads the signed text. It is called on nothing else: the
// signature is checked first.
func readIntent(text string) (*Intent, error) {
	o, err := parseObject(text)
	if err != nil {
		return nil, err
	}
	for _, f := range [][2]string{{"v", version}, {"aud", audience}, {"action", action}} {
		if got, err := o.text(f[0]); err != nil {
			return nil, err
		} else if got != f[1] {
			return nil, fmt.Errorf("its %s is %q, and a release's is %q", f[0], got, f[1])
		}
	}

	var i Intent
	for name, into := range map[string]*string{
		"approvalId": &i.ApprovalID, "machineId": &i.MachineID, "repository": &i.Repository,
		"ref": &i.Ref, "sha": &i.SHA, "workflowPath": &i.Workflow, "workflowSha256": &i.WorkflowSHA256,
		"jobKey": &i.Job, "event": &i.Event, "environment": &i.Environment,
	} {
		if *into, err = o.text(name); err != nil {
			return nil, err
		}
	}
	if len(i.ApprovalID) > 256 {
		return nil, fmt.Errorf("its approvalId is %d bytes long", len(i.ApprovalID))
	}
	if i.Attempt, err = o.whole("attempt"); err != nil {
		return nil, err
	}
	for name, into := range map[string]*time.Time{"shownAt": &i.ShownAt, "expiresAt": &i.ExpiresAt} {
		s, err := o.whole(name)
		if err != nil {
			return nil, err
		}
		*into = time.Unix(s, 0)
	}
	inputs, ok := o["inputs"].(object)
	if !ok {
		return nil, fmt.Errorf("it has no inputs, or not as an object")
	}
	i.Inputs = make(map[string]string, len(inputs))
	for name, v := range inputs {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("its input %q is not text", name)
		}
		i.Inputs[name] = s
	}
	return &i, nil
}

// Fresh is whether the release may still be used at now, by this machine's
// clock.
//
// The control plane writes both times and the owner is not shown them, so
// neither is believed alone: a release for longer than an hour, or from later
// than now, is refused. Otherwise one signed today with a date next year would
// be kept until then. That also makes a wrong clock say so.
func (i *Intent) Fresh(now time.Time) error {
	const at = "2006-01-02 15:04:05 MST"
	clock := now.UTC().Format(at)
	switch {
	case i.ExpiresAt.Before(i.ShownAt) || i.ExpiresAt.Sub(i.ShownAt) > shownFor:
		return fmt.Errorf("it is good from %s until %s, and a release is good for an hour",
			i.ShownAt.UTC().Format(at), i.ExpiresAt.UTC().Format(at))
	case i.ShownAt.After(now.Add(skew)):
		return fmt.Errorf("it was shown to its owner at %s, and this machine's clock says it is only %s: "+
			"set the clock, if that is wrong", i.ShownAt.UTC().Format(at), clock)
	case now.After(i.ExpiresAt.Add(grace)):
		return fmt.Errorf("it was good until %s and an hour for a busy runner, and this machine's clock says it is %s: "+
			"set the clock, if that is wrong", i.ExpiresAt.UTC().Format(at), clock)
	}
	return nil
}

// Job is the run in hand, in what a release names of it: what this machine
// worked out itself, or was sent and is about to use.
type Job struct {
	MachineID  string
	Repository string
	Ref        string
	SHA        string
	Workflow   string
	Job        string
	Event      string
	Attempt    int64
	Inputs     map[string]string
}

// Covers is whether the owner signed this job and no other. The error names
// the first thing that differs.
func (i *Intent) Covers(j Job) error {
	differs := func(what, signed, here string) error {
		return fmt.Errorf("it was signed for %s %q, and this is %q", what, signed, here)
	}
	switch {
	case i.MachineID != j.MachineID:
		return differs("machine", i.MachineID, j.MachineID)
	// GitHub's names are the same in any capitals, and this machine has the
	// one its config was written with.
	case !strings.EqualFold(i.Repository, j.Repository):
		return differs("repository", i.Repository, j.Repository)
	case i.Ref != j.Ref:
		return differs("ref", i.Ref, j.Ref)
	case i.SHA != j.SHA:
		return differs("commit", i.SHA, j.SHA)
	case i.Workflow != j.Workflow:
		return differs("workflow", i.Workflow, j.Workflow)
	case i.Job != j.Job:
		return differs("job", i.Job, j.Job)
	case i.Event != j.Event:
		return differs("event", i.Event, j.Event)
	case i.Event != EventPush && i.Event != EventDispatch:
		return fmt.Errorf("a release starts from a push or by hand, and this is %q", i.Event)
	case i.Attempt != j.Attempt:
		return fmt.Errorf("it was signed for attempt %d of its run, and this is attempt %d", i.Attempt, j.Attempt)
	}
	if !maps.Equal(i.Inputs, j.Inputs) {
		// By name: a value may be long, and is in the run's own record.
		for _, name := range slices.Sorted(maps.Keys(i.Inputs)) {
			if v, ok := j.Inputs[name]; !ok || v != i.Inputs[name] {
				return fmt.Errorf("its input %q is not the one that was signed", name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(j.Inputs)) {
			if _, ok := i.Inputs[name]; !ok {
				return fmt.Errorf("this has an input %q, which was not signed", name)
			}
		}
	}
	return nil
}
