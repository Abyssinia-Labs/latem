package run

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/install"
	"github.com/Abyssinia-Labs/latem/internal/jobtools"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/result"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Gate 17a: before its first step, a job gets the tools that its commit surely
// needs and that this machine lacks, if the machine's owner allows installs,
// and never for a pull request (A124, question 5; A128).
//
// It is a gate in its place in the order and not in what it does: nothing here
// stops a job. One whose tool could not be installed runs as it ran before
// there was an install, and says why if it fails.

const (
	// installWait is how long a job waits for another install on the machine.
	installWait = 30 * time.Minute
	// installRetry is how long after a failure no job tries the tool again.
	installRetry = 24 * time.Hour
	// installLine begins the lines of an install in the log, which the control
	// plane reads: `install 1/2: Go`, as `step 1/2: Build` is a step's.
	installLine = "install %d/%d: %s"
)

// notInstalled is why a tool is not installed for a job: the reason by its
// code, and in words that follow "it was not installed for this job: ".
type notInstalled struct {
	reason protocol.InstallReason
	why    string
}

func (e *notInstalled) Error() string { return e.why }

// installsForJobs decides whether this run may have anything installed for it.
// It is A124's seven rules, all of them, in one place that nothing else
// overrides: every install a job starts goes through it, and it is asked again
// right before each. What it reads is this machine's own: the ref it
// normalized and matched, the setting as it is on disk now. The one thing it
// takes from the control plane is an event's name, and that only says no.
func (x *execution) installsForJobs(ctx context.Context) *notInstalled {
	no := func(reason protocol.InstallReason, format string, args ...any) *notInstalled {
		return &notInstalled{reason: reason, why: fmt.Sprintf(format, args...)}
	}
	// 2: a docker or tart job's tools are its image's.
	if executorName(x.runner) != needs.ExecutorNative {
		return no("", "its tools are its image's")
	}
	// 6: a commit nobody pushed.
	if x.run.IsLocal() {
		return no(protocol.InstallLocal, "it builds files that nobody has pushed")
	}
	// 7: only ever a no.
	if x.req.Event != nil && strings.HasPrefix(x.req.Event.Name, "pull_request") {
		return no(protocol.InstallPullRequest, "it runs for a pull request, and nothing is ever installed for one")
	}
	// 3: what is let in, and not what is kept out.
	if !strings.HasPrefix(x.refNormalized, "refs/heads/") && !strings.HasPrefix(x.refNormalized, "refs/tags/") {
		if x.isPullRequest() {
			return no(protocol.InstallPullRequest, "it is a pull request's, and nothing is ever installed for one, approved or not")
		}
		return no(protocol.InstallRef, "it builds no branch or tag")
	}
	// 4: the policy itself. An approval is for building one commit.
	policy, _, ok := x.o.repoPolicy(x.req.Repo)
	if !ok || !registry.MatchPolicy(x.refNormalized, registry.ExpandPolicy(policy.AllowedRefs)) {
		return no(protocol.InstallRef, "%s is not in this repository's allowed_refs, and an approval is for building the commit alone", x.refNormalized)
	}
	// 5: gate 9 resolved the ref to the commit, or pin found the commit on it.
	// There is no commit without one of the two.
	if x.sha == "" || x.mirror == nil {
		return no(protocol.InstallRef, "its commit is not known")
	}
	// 1: the setting, last, so that nobody is told to turn it on for a job
	// that would get nothing by it.
	if x.o.setups == nil || x.o.setups.Allowed(ctx) != nil {
		return no(protocol.InstallOff, "this machine installs nothing unless a person has allowed it here: latem setup apply install-tools")
	}
	return nil
}

// want is one tool that a job surely needs and that a step would not find.
type want struct {
	choice tools.Choice
	// have is the version the machine has instead of the one the commit asks
	// for, and other that it has one at all.
	have  string
	other bool
	// asked is the file that asks for a version, or "".
	asked string
	// targets are what a Rust toolchain has to compile for.
	targets []string
}

// lacks says what is wanting, for the log.
func (w want) lacks() string {
	switch {
	case w.other:
		s := fmt.Sprintf("this job needs %s, which %s asks for, and this machine has ", w.choice.Title(), w.asked)
		if w.have == "" {
			return s + "another version"
		}
		return s + w.have
	case w.asked != "":
		return fmt.Sprintf("this job needs %s, which %s asks for, and this machine has none", w.choice.Title(), w.asked)
	}
	return fmt.Sprintf("this job needs %s, and this machine has none", w.choice.Title())
}

func (w want) apply() string { return "latem setup apply " + w.choice.Name() }

// hostOf is the machine's, as a probe says it.
func hostOf(tc system.Toolchains) system.Host {
	if tc.Host.OS != "" {
		return tc.Host
	}
	if runtime.GOOS == "linux" {
		return system.Host{OS: "Linux"}
	}
	return system.Host{OS: "macOS"}
}

// probed are the requirements that a look at the machine answers, and not a
// step's PATH.
var probed = []string{needs.JDK, needs.AndroidSDK, needs.AndroidEmulator, needs.IOSSimulator, needs.DockerDaemon}

// wants works out what the job needs and lacks, now: read from the pinned
// commit and never from the workspace, and compared with what a step of the job
// would find at this moment. What it is not sure of is not in it.
func (x *execution) wants(ctx context.Context) ([]want, system.Toolchains) {
	report := x.commitNeeds(ctx)
	if _, asks := x.runner.Executor.(executor.ToolAsker); report == nil || !asks {
		return nil, system.Toolchains{}
	}
	sure := func(q needs.Requirement) bool { return q.Sure > needs.Perhaps && q.ProvidedBy == "" }
	if !slices.ContainsFunc(report.Requires, func(q needs.Requirement) bool {
		_, listed := tools.ForNeed(q.Key)
		return listed && sure(q)
	}) {
		return nil, system.Toolchains{}
	}
	x.lookAgain(ctx, *report)
	known := x.toolchains()
	tc := system.Toolchains{}
	if known != nil {
		tc = *known
	}

	var out []want
	// The tools that have versions, by A127's own rule.
	for _, j := range x.decide(ctx, nil, report) {
		q, _ := report.Get(j.Tool.Need)
		if !sure(q) || j.Action != "" || j.Tool.Name == tools.JDK && known == nil {
			continue
		}
		if j.Own.Unsure || j.Own.Path != "" && j.Own.Version == "" && !j.Tool.StandIn(hostOf(tc), j.Own.Path, func() bool { return known == nil || tc.LineTools }) {
			continue // it may be there, or may be what was asked for
		}
		w := want{other: j.Own.Path != "" || j.Own.Version != "" || j.Use.Copy != nil, have: j.Use.Version}
		if j.Tool.StandIn(hostOf(tc), j.Own.Path, func() bool { return known == nil || tc.LineTools }) && j.Tool.Name == tools.Python {
			w.other, w.have = false, ""
		}
		if a := j.Use.Asked; a != nil {
			w.asked, w.targets = a.Where(), a.Targets
		}
		if c, ok := j.Use.Install(); ok {
			w.choice = c
			out = append(out, w)
			continue
		}
		if w.other || q.Sure < needs.Called {
			continue
		}
		// It is not here at all, and no version is asked for that latem has a
		// name for.
		w.choice, w.asked, w.targets = tools.Choice{Tool: j.Tool}, "", nil
		if j.Tool.Version.Required {
			w.choice.Version = strconv.Itoa(jobtools.JDKFor(*report))
		}
		out = append(out, w)
	}
	// And those that are there or not.
	found := x.find(ctx, *report)
	for _, t := range tools.List() {
		q, ok := report.Get(t.Need)
		if !ok || len(t.Version.Pins) > 0 || q.Sure < needs.Called || !sure(q) {
			continue
		}
		if slices.Contains(probed, t.Need) {
			// A gap in part, an SDK without one platform, is not one that the
			// job is sure to stop at.
			alone := needs.Report{Platform: report.Platform, Requires: []needs.Requirement{{Key: q.Key, Strength: q.Strength}}}
			if known == nil || len(needs.Gaps(alone, tc, needs.ExecutorNative)) == 0 || t.Need == needs.AndroidSDK && tc.AndroidSDK != "" {
				continue
			}
		} else if there, asked := found[t.Name]; there || !asked {
			continue
		}
		out = append(out, want{choice: tools.Choice{Tool: t}})
	}
	// Only what this system's list has, by a name its own grammar takes.
	return slices.DeleteFunc(out, func(w want) bool {
		_, here := w.choice.Steps(hostOf(tc))
		_, err := tools.Parse(w.choice.Name())
		return !here || err != nil
	}), tc
}

// find looks for the tools that are a command and have no version, as a step
// does. One the shell could not answer for is said to be there.
func (x *execution) find(ctx context.Context, report needs.Report) map[string]bool {
	asker, ok := x.runner.Executor.(executor.ToolAsker)
	if !ok {
		return nil // wants has asked
	}
	var (
		queries []executor.ToolQuery
		names   []string
	)
	for _, t := range tools.List() {
		if q, ok := report.Get(t.Need); ok && q.Sure == needs.Called && len(t.Version.Pins) == 0 && t.Command != "" && !slices.Contains(probed, t.Need) {
			names = append(names, t.Name)
			queries = append(queries, executor.ToolQuery{Program: t.Command, Skip: func(string) bool { return true }})
		}
	}
	if len(queries) == 0 {
		return nil
	}
	out := map[string]bool{}
	for i, a := range asker.AskTools(ctx, x.workflow == nil, queries) {
		out[names[i]] = a.Path != "" || a.Unsure
	}
	return out
}

// lookAgain probes the machine anew where the last probe, which may be a
// quarter of an hour old, says that something is missing which only a probe
// can find.
func (x *execution) lookAgain(ctx context.Context, report needs.Report) {
	if x.o.setups == nil || x.o.setups.Probe == nil {
		return
	}
	if tc := x.toolchains(); tc != nil {
		asked := needs.Report{Platform: report.Platform, Kind: report.Kind}
		for _, q := range report.Requires {
			// macOS's python3 is one or is none by what a probe says.
			if q.Sure > needs.Perhaps && (slices.Contains(probed, q.Key) || q.Key == needs.Python) {
				asked.Requires = append(asked.Requires, q)
			}
		}
		if len(needs.Gaps(asked, *tc, needs.ExecutorNative)) == 0 && (!asked.Has(needs.JDK) || tc.StepJDK > 0) {
			return
		}
	}
	tc := x.o.setups.Probe(ctx)
	if ctx.Err() == nil {
		x.probed = &tc
	}
}

// commitNeeds reads what the job needs from the files of its commit in the
// mirror. The workspace has the same files, and may have more: one that is kept
// between runs has what earlier jobs left there (A90).
func (x *execution) commitNeeds(ctx context.Context) *needs.Report {
	if x.committed != nil || x.mirror == nil || x.sha == "" || x.needs == nil {
		return x.committed
	}
	fsys, err := x.mirror.Files(ctx, x.sha)
	if err != nil {
		x.note("could not read what this commit needs, so nothing is installed for it: %v", err)
		return nil
	}
	job := x.resolved.Job
	if x.workflow == nil {
		data, err := fs.ReadFile(fsys, registry.Path)
		if err != nil {
			return nil
		}
		reg, err := registry.Parse(data)
		if err != nil {
			return nil
		}
		job = reg.Jobs[x.req.Job]
	}
	x.committed = x.readNeeds(fsys, job, true)
	return x.committed
}

// personal reports a tool that latem cannot bring here to the end by itself: a
// step of its is a person's, or what it needs first is such a tool.
func personal(c tools.Choice, tc system.Toolchains) ([]tools.Step, bool) {
	host := hostOf(tc)
	steps, _ := c.Steps(host)
	if slices.ContainsFunc(steps, func(s tools.Step) bool { return s.Person }) {
		return steps, true
	}
	for _, name := range c.Needs(host) {
		if first, err := tools.Parse(name); err == nil && first.Tool.Name == tools.AndroidSDK &&
			(tc.AndroidSDK == "" || !tc.AndroidLicensed) {
			return personal(first, tc)
		}
	}
	return nil, false
}

// installTools is gate 17a. It returns how long it took, which is not taken
// from the job's own time, and an error only when the installs left the runner
// below its disk floor, where gate 17 would not have let the job by.
func (x *execution) installTools(ctx context.Context) (time.Duration, error) {
	if executorName(x.runner) != needs.ExecutorNative {
		return 0, nil
	}
	start := x.o.now()
	list, tc := x.wants(ctx)
	if len(list) == 0 || ctx.Err() != nil {
		return 0, nil
	}
	refused := x.installsForJobs(ctx)
	var try []want
	for _, w := range list {
		x.note("%s", w.lacks())
		no := refused
		if no == nil || no.reason == protocol.InstallOff {
			if steps, yes := personal(w.choice, tc); yes {
				no = &notInstalled{protocol.InstallPerson, "it is a person's to install"}
				if line := firstCommand(steps); line != "" {
					no.why += ": " + line
				}
			}
		}
		if no == nil {
			no = x.failedBefore(ctx, w.choice.Name())
		}
		if no == nil {
			try = append(try, w)
			continue
		}
		result := protocol.ToolNotTried
		if no.reason == protocol.InstallPerson {
			result = protocol.ToolYours
		}
		x.left(w, protocol.JobInstall{Name: w.choice.Name(), Result: result}, no)
	}
	if len(try) == 0 {
		return x.o.now().Sub(start), nil
	}
	// An install is the job's own work: it has its place on the runner from
	// here on, as a setup does, and the environment it prepares later keeps it.
	if err := x.o.setups.Slot(ctx, x.runner.Name, x.run.ID); err != nil {
		no := &notInstalled{protocol.InstallBusy, err.Error()}
		if ctx.Err() != nil {
			no = &notInstalled{protocol.InstallCancelled, "the job was cancelled"}
		}
		for _, w := range try {
			x.left(w, protocol.JobInstall{Name: w.choice.Name(), Result: protocol.ToolNotTried}, no)
		}
		return x.o.now().Sub(start), nil
	}
	err := x.installNow(ctx, try)
	return x.o.now().Sub(start), err
}

// firstCommand is the first command of steps, as a person types it.
func firstCommand(steps []tools.Step) string {
	for _, s := range steps {
		if text := s.Text(); text != "" {
			return text
		}
	}
	return ""
}

// left records a tool that was not installed, says so in the log, and keeps
// it for the job's own error if it fails without it.
func (x *execution) left(w want, i protocol.JobInstall, no *notInstalled) {
	i.Reason, i.Other = no.reason, w.other
	x.installs = append(x.installs, i)
	x.note("%s is not installed for this job: %s. To put it here, type at this machine: %s", w.choice.Title(), no.why, w.apply())
	if !w.other {
		x.lacking = append(x.lacking, fmt.Sprintf("this machine has no %s, which the job needs, and it was not installed: %s. "+
			"To put it here, type at this machine: %s", w.choice.Title(), no.why, w.apply()))
	}
}

// failedBefore is a no for a tool that failed for a job in the last
// [installRetry]. Not knowing is a no as well: nothing is tried over and over
// because the memory of it cannot be read.
func (x *execution) failedBefore(ctx context.Context, tool string) *notInstalled {
	f, failed, err := x.o.store.InstallFailed(ctx, tool)
	switch {
	case err != nil:
		return &notInstalled{protocol.InstallFailedBefore, fmt.Sprintf("whether it failed before could not be read (%v)", err)}
	case !failed || x.o.now().Sub(f.At) >= installRetry:
		return nil
	}
	return &notInstalled{protocol.InstallFailedBefore, fmt.Sprintf("it failed at %s, for run %s, and no job tries again before %s",
		stamp(f.At), f.RunID, stamp(f.At.Add(installRetry)))}
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 MST") }

// installNow installs what the job lacks through the installer a `setup` goes
// through, with its lock, its environment, its protected packages and its
// limit. Each tool is a step of its own in the log and the result. The error is
// the disk's.
func (x *execution) installNow(ctx context.Context, list []want) error {
	s := x.o.setups
	byName := map[string]want{}
	req := install.Request{LockWait: installWait, Targets: map[string][]string{}, Note: x.note}
	for _, w := range list {
		byName[w.choice.Name()] = w
		req.Tools = append(req.Tools, w.choice.Name())
		if len(w.targets) > 0 {
			req.Targets[w.choice.Tool.Name] = w.targets
		}
	}
	// why has the reason for each tool that a callback said no to, and stop
	// the one that ended the request.
	why := map[string]*notInstalled{}
	var (
		stop *notInstalled
		full error
	)
	no := func(n *notInstalled) error {
		stop = n
		return n
	}
	allowed := func(ctx context.Context) error {
		if n := x.installsForJobs(ctx); n != nil {
			return no(n)
		}
		return nil
	}
	var (
		at    int
		begun time.Time
		title string
	)
	req.Allowed = allowed
	req.Begins = func(tool string) {
		at++
		title, begun = byName[tool].choice.Title(), x.o.now()
		x.note(installLine, at, len(list), title)
		x.res.StepStart("Install " + title)
	}
	req.Held = func(ctx context.Context, tool string) error {
		// Another job may have installed it, or failed to, since the look.
		now, _ := x.wants(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !slices.ContainsFunc(now, func(w want) bool { return w.choice.Name() == tool }) {
			return install.ErrHere
		}
		if n := x.failedBefore(ctx, tool); n != nil {
			why[tool] = n
			return n
		}
		return nil
	}
	req.Start = func(ctx context.Context, tool string) error {
		if err := allowed(ctx); err != nil {
			return err
		}
		if err := x.checkDisk(ctx); err != nil {
			full = err
			return no(&notInstalled{protocol.InstallDisk, err.Error()})
		}
		if err := s.Start(ctx, x.run.ID, tool); err != nil {
			return no(&notInstalled{protocol.InstallLimit, err.Error()})
		}
		return nil
	}
	req.Ended = func(o install.Outcome) {
		w, i := byName[o.Name], protocol.JobInstall{Name: o.Name, Result: o.Result, Version: o.Version}
		end := x.o.now()
		started := begun
		i.StartedAt, i.FinishedAt = &started, &end
		took := end.Sub(begun).Round(time.Millisecond)
		line := fmt.Sprintf(installLine, at, len(list), title)
		if o.Result == protocol.ToolInstalled || o.Result == protocol.ToolPresent {
			i.Other = w.other
			x.installs = append(x.installs, i)
			x.note("%s finished in %s", line, took)
			x.res.StepEnd(result.OutcomeSuccess, false, nil, "")
			x.remember(ctx, o.Name, false)
			return
		}
		n := whyNot(ctx, o, cmp.Or(why[o.Name], stop))
		if o.Result == protocol.ToolFailed && n.reason == protocol.InstallFailed {
			x.remember(ctx, o.Name, true)
		}
		x.note("%s failed after %s", line, took)
		x.left(w, i, n)
		x.res.StepEnd(result.OutcomeFailure, true, nil, x.redact(n.why))
	}

	out := x.stream(protocol.StreamStdout)
	req.Out = out.pw
	_, err := s.Install(ctx, req)
	out.close()
	if err != nil && stop == nil && ctx.Err() == nil {
		x.note("the installs before this job's steps ended: %v", err)
	}
	if s.Probe != nil && ctx.Err() == nil {
		tc := s.Probe(ctx)
		x.probed = &tc
	}
	s.Done()
	return full
}

// whyNot is why a tool that was tried is not here. said is what a callback
// answered about it, or nil.
func whyNot(ctx context.Context, o install.Outcome, said *notInstalled) *notInstalled {
	switch {
	case o.Result == protocol.ToolYours:
		n := &notInstalled{protocol.InstallPerson, cmp.Or(o.Why, "the rest is a person's to do")}
		if len(o.Todo) > 0 {
			n.why += ": " + o.Todo[0]
		}
		return n
	case ctx.Err() != nil:
		return &notInstalled{protocol.InstallCancelled, "the job was cancelled"}
	case o.Result == protocol.ToolNotTried && said != nil:
		return said
	case o.Busy:
		return &notInstalled{protocol.InstallBusy, o.Why}
	}
	return &notInstalled{protocol.InstallFailed, "installing it failed: " + cmp.Or(o.Why, "the log says why")}
}

// remember keeps that tool failed, or forgets it. The install lock is still
// held, so the job that waits for it reads this.
func (x *execution) remember(ctx context.Context, tool string, failed bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	err := x.o.store.ClearInstallFailure(ctx, tool)
	if failed {
		err = x.o.store.RecordInstallFailure(ctx, x.run.ID, tool, x.o.now())
	}
	if err != nil {
		x.note("could not write down how the install of %s ended: %v", tool, err)
	}
}

// explain adds the tools the job lacks to the error of one that failed at a
// step: "command not found" is what its log ends with, and not why.
func (x *execution) explain(out outcome) outcome {
	if out.state == protocol.StateFailed && len(x.lacking) > 0 {
		out.msg = strings.TrimPrefix(strings.TrimSuffix(out.msg, ".")+". "+strings.Join(x.lacking, ". "), ". ")
	}
	return out
}
