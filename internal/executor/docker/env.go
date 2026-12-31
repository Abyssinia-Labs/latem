package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/workflow/ghcmd"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// runEnv is one run's container. It satisfies [executor.Env].
type runEnv struct {
	api         APIClient
	containerID string
	name        string
	spec        executor.Spec
	shell       string
	user        string

	mu      sync.Mutex
	carried map[string]string // accumulated $LATEM_ENV assignments
	// pathAdds is what steps appended to $GITHUB_PATH so far, first entry
	// first on PATH. imagePath is the image's own PATH, captured at Prepare,
	// which the additions go in front of.
	pathAdds  []string
	imagePath string
	closed    bool
	removed   bool

	// A44: what a container step is built from, and the one in flight.
	runVolume     string
	mounts        []mount.Mount
	resources     container.Resources
	init          *bool
	labels        map[string]string
	ensureImage   func(ctx context.Context, ref string) error
	requirePinned bool
	stepSeq       int
	sidecars      []string
	// grace is the SIGTERM-to-SIGKILL pause for a step stopped in place (A45).
	grace time.Duration
	// oomKills is the run container's oom_kill count as last read, so that
	// a step is blamed only for kills since (LAT-39).
	oomKills int64
	// cpuUsed is the CPU time each of the run's containers had used when last
	// read, the ones that are gone too (A134).
	cpuUsed map[string]time.Duration
}

var _ executor.Env = (*runEnv)(nil)

// ContainerID exposes the container this run is using, for diagnostics and for
// reconciliation bookkeeping. Not part of [executor.Env].
func (e *runEnv) ContainerID() string { return e.containerID }

// EnvFile is the container-visible path exported as $LATEM_ENV.
//
// The orchestrator needs this to describe §9's between-step channel, and only
// the executor knows it: a container path here, a guest path for tart, a host
// path for native. Draft 02 put it on [executor.Step] and had the caller fill
// it, which forced the orchestrator to import a concrete executor package to
// get it right — defeating the interface (amendment A9).
func (e *runEnv) EnvFile() string { return EnvFilePath }

// ActionsDir is the container path the host's action cache is mounted at, or
// "" when this run fetched no action and nothing was mounted.
func (e *runEnv) ActionsDir() string {
	if e.spec.ActionsDir == "" {
		return ""
	}
	return ActionsPath
}

// TempDir is the container path exported as $RUNNER_TEMP (A50).
func (e *runEnv) TempDir() string { return TempPath }

// WorkspaceDir is where the workspace is bind-mounted.
func (e *runEnv) WorkspaceDir() string { return WorkspacePath }

// PutTemp copies the file into $RUNNER_TEMP through the archive API (A53).
//
// It is readable by every user in the container, because this package cannot
// know which uid the image's step user is (the reason the files beside it are
// permissive too). The container is this run's alone, so that is the job's
// own steps and nothing else.
func (e *runEnv) PutTemp(ctx context.Context, name string, data []byte) (string, error) {
	if err := executor.ValidTempName(name); err != nil {
		return "", wrapErr(protocol.ErrExecutor, err, "write into $RUNNER_TEMP")
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return "", codeErr(protocol.ErrExecutor, "environment for run %s is closed", e.spec.RunID)
	}
	dest := path.Join(TempPath, name)
	if err := e.writeFile(ctx, dest, data); err != nil {
		return "", err
	}
	return dest, nil
}

// ToolCacheDir is where the tool cache volume is mounted, when there is one,
// and otherwise the run's own directory, when it has that ([executor.OwnToolCacheName]).
func (e *runEnv) ToolCacheDir() string {
	if e.spec.ToolCache == "" && e.spec.OwnToolCache {
		return TempPath + "/" + executor.OwnToolCacheName
	}
	if e.spec.ToolCache == "" {
		return ""
	}
	return ToolCachePath
}

// Exec runs one step.
//
// # This is finding F1
//
// Every call is a fresh `docker exec`, which is a fresh process. Nothing the
// previous step did to its own process survives: not `cd`, not `export`, not a
// shell function, not a trap. So this method sets WorkingDir explicitly and
// passes the complete merged environment explicitly, every time, rather than
// relying on anything already in the container. The filesystem is the only
// thing that carries, and it carries for the whole run.
//
// Draft 01 of RUNNER_SPEC said the opposite, and the first job author to write
// `export PATH=...` in one step and read it in the next would have filed the
// bug. The integration test TestExec_ShellStateDoesNotLeakButFilesDo exists to
// stop the claim quietly becoming true again.
//
// # INV-3
//
// [executor.Step.Run] is handed to the shell as a single argv element —
// []string{"bash", "-c", step.Run}. It is never concatenated into a command
// string, because a concatenation is where an injection lives.
//
// A step that exits non-zero is not an error: the exit code is the result, and
// the agent maps a non-zero one to E_STEP. An error means the step could not
// be run or could not be waited for.
func (e *runEnv) Exec(ctx context.Context, step executor.Step, stdout, stderr io.Writer) (executor.Result, error) {
	none := executor.Result{ExitCode: -1}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return none, codeErr(protocol.ErrExecutor, "environment for run %s is closed", e.spec.RunID)
	}
	envFile := EnvFilePath
	env := mergeEnv(e.spec.Env, e.carried, step.Env)
	// Both set after the merge, so that a job which wrote either name into
	// $LATEM_ENV cannot point the next step's bookkeeping somewhere else.
	env["LATEM_ENV"] = envFile
	env[executor.GitHubEnvVar] = envFile
	env[executor.OutputFileVar] = OutputFilePath
	env[executor.StateFileVar] = StateFilePath
	env[executor.PathFileVar] = PathFilePath
	env[executor.SummaryFileVar] = SummaryFilePath
	env[executor.WorkspaceVar] = WorkspacePath
	env[executor.RunnerTempVar] = TempPath
	if len(e.spec.Event) > 0 {
		env[executor.EventPathVar] = EventFilePath
	}
	if dir := e.ToolCacheDir(); dir != "" {
		env[executor.ToolCacheVar] = dir
		env[executor.AgentToolsDirVar] = dir
	}
	if len(e.pathAdds) > 0 {
		// In front of whatever PATH the step would otherwise have had: one
		// set explicitly, else the image's. Setting PATH in the exec's env
		// replaces the image's outright, which is why the image's is kept.
		current, set := env["PATH"]
		if !set {
			current = e.imagePath
		}
		env["PATH"] = ghcmd.PrependPath(e.pathAdds, current)
	}
	e.mu.Unlock()

	// A zero Timeout means "whatever remains of the job budget", which is
	// already the deadline on ctx. Only a positive one tightens it.
	execCtx := ctx
	if step.Timeout > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, step.Timeout)
		defer cancel()
	}

	var (
		code int
		oom  *executor.OOMKill
		err  error
	)
	if step.Container != nil {
		code, oom, err = e.runContainerStep(execCtx, step, env, stdout, stderr)
	} else {
		code, err = e.exec(execCtx, container.ExecOptions{
			User:         e.user,
			WorkingDir:   WorkspacePath,
			Env:          stepEnv(env),
			Cmd:          wrappedArgv(e.shell, step.Shell, step.Run),
			AttachStdout: true,
			AttachStderr: true,
		}, stdout, stderr)
		// LAT-39: asked straight away, before the reads below run anything
		// else in the container, and only for the one exit a kill produces.
		if err == nil && code == executor.ExitSIGKILL {
			oom = e.oomOf(ctx)
		}
	}

	// A step that outlived its own timeout is stopped before its files are
	// read back, so nothing is still appending to them, and stopped in place
	// so that the steps after it have a container to run in (A45).
	stepTimedOut := err != nil && errors.Is(execCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	if stepTimedOut && step.Container == nil {
		e.stopStep(ctx, step.Name, stdout)
	}

	// §9's between-step channel. Merged after the step rather than before the
	// next one so that the warnings land in the log of the step that caused
	// them, which is the only place an author will look.
	if mergeErr := e.mergeEnvFile(ctx, envFile, stdout); mergeErr != nil && err == nil {
		return executor.Result{ExitCode: code, OOM: oom}, mergeErr
	}
	// Outputs are read back even from a failed step: GitHub keeps them, and a
	// later `if: failure()` step reading `steps.build.outputs.log` is the
	// idiom that depends on it.
	outputs, outErr := e.readOutputs(ctx, stdout)
	if outErr != nil && err == nil {
		return executor.Result{ExitCode: code, OOM: oom}, outErr
	}
	state, stateErr := e.readState(ctx, stdout)
	if stateErr != nil && err == nil {
		return executor.Result{ExitCode: code, OOM: oom}, stateErr
	}
	if psErr := e.readPathAndSummary(ctx, stdout); psErr != nil && err == nil {
		return executor.Result{ExitCode: code, OOM: oom}, psErr
	}

	if err != nil {
		// A step-level deadline that fired while the job budget still had room
		// is E_STEP_TIMEOUT, not E_TIMEOUT (§21).
		if stepTimedOut {
			return none, wrapErr(protocol.ErrStepTimeout, err,
				"step %q exceeded its %s timeout", step.Name, step.Timeout)
		}
		return none, wrapErr(protocol.ErrExecutor, err, "step %q", step.Name)
	}
	return executor.Result{ExitCode: code, Outputs: outputs, State: state, OOM: oom}, nil
}

// StepArgv builds the argv a step is executed with.
//
// INV-3 in one function: `run` is the third element of the slice, whole and
// untouched. There is no place in this package where a step's text is joined
// to anything, and the unit test asserts exactly that, because the failure
// this prevents — a job whose `run` contains a quote reaching a shell as
// syntax — is silent until it is a breach.
func StepArgv(shell, run string) []string {
	if shell == "" {
		shell = DefaultShell
	}
	return []string{shell, "-c", run}
}

// exec creates, attaches to, streams and reaps one exec.
func (e *runEnv) exec(ctx context.Context, opts container.ExecOptions, stdout, stderr io.Writer) (int, error) {
	created, err := e.api.ContainerExecCreate(ctx, e.containerID, opts)
	if err != nil {
		return -1, fmt.Errorf("create exec: %w", err)
	}
	attached, err := e.api.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("attach exec: %w", err)
	}
	defer attached.Close()

	// The hijacked connection is not bound to ctx once the upgrade completes,
	// so a cancelled context does not by itself unblock the read. Closing the
	// response does, which is why the copy runs in its own goroutine.
	copyDone := make(chan error, 1)
	go func() {
		_, copyErr := stdcopy.StdCopy(stdout, stderr, attached.Reader)
		copyDone <- copyErr
	}()

	select {
	case copyErr := <-copyDone:
		if copyErr != nil {
			return -1, fmt.Errorf("stream step output: %w", copyErr)
		}
	case <-ctx.Done():
		attached.Close()
		<-copyDone
		return -1, ctx.Err()
	}

	code, err := e.waitExec(ctx, created.ID)
	if err != nil {
		return -1, err
	}
	return code, nil
}

// waitExec reads the exec's exit code.
//
// The output stream closing does not strictly guarantee the daemon has reaped
// the process, so a short poll covers the window where Running is still true.
// Returning a wrong exit code here would report a failed build as green, which
// is the worst failure this package could have.
func (e *runEnv) waitExec(ctx context.Context, execID string) (int, error) {
	const (
		attempts = 100
		interval = 20 * time.Millisecond
	)
	for i := 0; i < attempts; i++ {
		inspect, err := e.api.ContainerExecInspect(ctx, execID)
		if err != nil {
			return -1, fmt.Errorf("inspect exec: %w", err)
		}
		if !inspect.Running {
			return inspect.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(interval):
		}
	}
	return -1, fmt.Errorf("exec %s still running after its output stream closed", execID)
}

// killContainer stops everything the timed-out step started.
//
// The Docker API has no "kill this exec" call, and the pid an exec inspect
// reports is in the daemon's namespace, not the container's, so there is
// nothing precise to signal. Killing the container is the only way to reach a
// step's whole process tree — and it is safe here, because E_STEP_TIMEOUT is
// terminal (§21) and artifacts live on the bind-mounted workspace, which
// outlives the container.
func (e *runEnv) killContainer(ctx context.Context) {
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = e.api.ContainerKill(killCtx, e.containerID, "KILL")
}

// mergeEnv layers the three environment sources in the order §9 gives them.
//
// Spec.Env is the run environment including resolved secrets; the accumulated
// $LATEM_ENV assignments sit on top of it, because that is what "merges them
// into the run environment for every subsequent step" means; Step.Env is last
// because it is declared in the job for this step specifically, so it must be
// able to override both.
//
// Keys that cannot survive being rendered as KEY=value are dropped rather than
// silently corrupting the whole environment block.
func mergeEnv(layers ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, layer := range layers {
		for k, v := range layer {
			if !usableEnvKey(k) {
				continue
			}
			out[k] = v
		}
	}
	return out
}

func usableEnvKey(k string) bool {
	return k != "" && !strings.ContainsAny(k, "=\x00")
}

// envSlice renders an environment as the KEY=value slice the API wants,
// sorted so that two identical runs produce identical exec configurations and
// a test can assert on them.
func envSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// shellName is a variable name a POSIX shell keeps when it starts. dash, the
// /bin/sh of Ubuntu and Debian, and busybox's ash drop every other entry of
// their environment, and a shell that drops one does not pass it on. So a name
// such as INPUT_NO-CACHE — how a JavaScript action reads a hyphenated input —
// never reached a step started under stepWrapper's /bin/sh: setup-bun read
// `no-cache` as empty and threw. GitHub's runner execs node with no shell in
// between, which is why actions are written to rely on it.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// carryPrefix names the variables that carry the others past the wrapper's
// shell, numbered from 0, each `NAME=value`. Reserved: an entry already using
// it is dropped, so the wrapper never reads a step's own variable as one.
const carryPrefix = "LATEM_ENVX_"

// stepEnv is env as a wrapped step's exec receives it: every name a shell
// keeps as itself, and every other carried under carryPrefix for stepWrapper
// to restore. A carried value is never in the exec's command, so it is not in
// what the daemon records of it.
func stepEnv(env map[string]string) []string {
	kept := make(map[string]string, len(env))
	var carried []string
	for k, v := range env {
		switch {
		case strings.HasPrefix(k, carryPrefix):
		case shellName.MatchString(k):
			kept[k] = v
		default:
			carried = append(carried, k+"="+v)
		}
	}
	sort.Strings(carried)
	out := envSlice(kept)
	for i, kv := range carried {
		out = append(out, carryPrefix+strconv.Itoa(i)+"="+kv)
	}
	return out
}

// Close removes the run's container.
//
// Idempotent, and it retries after a failure: the second call is not a no-op
// unless the first one actually removed something. §13.1 deliberately does not
// use `--rm`, so this is the only thing standing between a busy machine and an
// accumulation of stopped containers, and "we already tried" is not a reason
// to stop trying.
func (e *runEnv) Close(ctx context.Context) error {
	e.mu.Lock()
	e.closed = true
	alreadyRemoved := e.removed
	e.mu.Unlock()

	if alreadyRemoved {
		return nil
	}

	e.mu.Lock()
	sidecars := slices.Clone(e.sidecars)
	e.mu.Unlock()
	// The run's own container goes whatever becomes of these, and a step's
	// container that stayed is an error like any other: it can still be running.
	var stayed error
	for _, id := range sidecars {
		if err := e.removeSidecar(ctx, id); err != nil && stayed == nil {
			stayed = err
		}
	}

	err := e.api.ContainerRemove(ctx, e.containerID, container.RemoveOptions{Force: true})
	if err != nil && !isNotFound(err) {
		return wrapErr(protocol.ErrExecutor, err, "remove container %s", e.name)
	}
	if stayed != nil {
		return stayed
	}
	// After the containers, because a volume in use cannot be removed. One
	// that is already gone is success, as it is for the container.
	if e.runVolume != "" {
		if err := e.api.VolumeRemove(ctx, e.runVolume, true); err != nil && !isNotFound(err) {
			return wrapErr(protocol.ErrExecutor, err, "remove run volume %s", e.runVolume)
		}
	}

	e.mu.Lock()
	e.removed = true
	e.mu.Unlock()
	return nil
}

// removeSidecar removes one step's own container, which stays on the run's
// list until it is gone, so that Close tries again and says so.
func (e *runEnv) removeSidecar(ctx context.Context, id string) error {
	err := e.api.ContainerRemove(ctx, id, container.RemoveOptions{Force: true})
	if err != nil && !isNotFound(err) {
		return wrapErr(protocol.ErrExecutor, err, "remove a step's container %s", id)
	}
	e.mu.Lock()
	e.sidecars = slices.DeleteFunc(e.sidecars, func(s string) bool { return s == id })
	e.mu.Unlock()
	return nil
}

// demux converts a multiplexed Docker stream into a plain string.
func demux(r io.Reader) (string, error) {
	var buf strings.Builder
	if _, err := stdcopy.StdCopy(&buf, &buf, r); err != nil {
		return buf.String(), err
	}
	return buf.String(), nil
}

// runContainerStep runs a `uses: docker://…` step (A44): one container from
// the step's image, a sibling of the run container rather than a stranger to
// it. It gets the same workspace, the same caches and the per-run volume, so
// $GITHUB_OUTPUT and the rest are the same files; the same resource limits;
// and the same labels, so §6's crash reaping finds it like any other.
//
// It runs as the image's own user, not the step user. The image is third-party
// and was built expecting that; and what it can reach is the workspace and one
// volume, which is a good deal narrower than what a step on the native
// executor can.
func (e *runEnv) runContainerStep(
	ctx context.Context, step executor.Step, env map[string]string, stdout, stderr io.Writer,
) (int, *executor.OOMKill, error) {
	c := step.Container
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	if e.requirePinned && !strings.Contains(c.Image, "@sha256:") {
		return -1, nil, codeErr(protocol.ErrExecutor,
			"step %q: image %q is named by tag, and this runner sets require_pinned_images; "+
				"name it by digest (image@sha256:…)", step.Name, c.Image)
	}
	if e.ensureImage != nil {
		if err := e.ensureImage(ctx, c.Image); err != nil {
			return -1, nil, err
		}
	}
	// A tag is a mutable reference, so the run says what it resolved to. This
	// is the record INV-5 cannot give for anything but a digest.
	if insp, err := e.api.ImageInspect(ctx, c.Image); err == nil {
		resolved := insp.ID
		if len(insp.RepoDigests) > 0 {
			resolved = insp.RepoDigests[0]
		}
		if resolved != "" {
			writeNote(stdout, fmt.Sprintf("image %s is %s", c.Image, resolved))
		}
	}

	labels := make(map[string]string, len(e.labels)+1)
	for k, v := range e.labels {
		labels[k] = v
	}
	labels["latem.step"] = step.Name

	cfg := &container.Config{
		Image:      c.Image,
		Env:        envSlice(env),
		WorkingDir: WorkspacePath,
		Labels:     labels,
		// An argv, element for element (INV-3). Nothing here is joined.
		Cmd: c.Args,
	}
	if c.Entrypoint != "" {
		cfg.Entrypoint = []string{c.Entrypoint}
	}
	host := &container.HostConfig{Mounts: e.mounts, Resources: e.resources, Init: e.init}

	e.mu.Lock()
	e.stepSeq++
	name := fmt.Sprintf("%s-step-%d", e.name, e.stepSeq)
	e.mu.Unlock()

	created, err := e.api.ContainerCreate(ctx, cfg, host, name)
	if err != nil {
		return -1, nil, fmt.Errorf("create container %s: %w", name, err)
	}
	e.mu.Lock()
	e.sidecars = append(e.sidecars, created.ID)
	e.mu.Unlock()
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = e.removeSidecar(rmCtx, created.ID)
	}()

	if err := e.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return -1, nil, fmt.Errorf("start container %s: %w", name, err)
	}

	logs, err := e.api.ContainerLogs(ctx, created.ID, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: true,
	})
	if err != nil {
		return -1, nil, fmt.Errorf("attach logs of %s: %w", name, err)
	}
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = stdcopy.StdCopy(stdout, stderr, logs)
	}()
	defer func() { _ = logs.Close() }()

	statusCh, errCh := e.api.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	select {
	case st := <-statusCh:
		// The container has exited, so the log stream ends on its own; wait
		// for it, bounded, so the last lines are in the log before the step's
		// closing note.
		select {
		case <-copyDone:
		case <-time.After(5 * time.Second):
		}
		if st.Error != nil && st.Error.Message != "" {
			return -1, nil, fmt.Errorf("container %s: %s", name, st.Error.Message)
		}
		code := int(st.StatusCode)
		// LAT-39: inspected before the deferred remove takes the answer away.
		var oom *executor.OOMKill
		if code == executor.ExitSIGKILL {
			oom = e.containerStepOOM(ctx, created.ID)
		}
		return code, oom, nil
	case err := <-errCh:
		return -1, nil, fmt.Errorf("wait for %s: %w", name, err)
	case <-ctx.Done():
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = e.api.ContainerKill(killCtx, created.ID, "KILL")
		return -1, nil, ctx.Err()
	}
}

// stepWrapper is what a step's argv is run under, and it is a constant: no
// part of a step is ever written into it. It records the shell's pid and then
// becomes the step with exec, so the pid in the file *is* the step's — and,
// because the daemon starts every exec as the leader of a session and a
// process group of its own, it is the group's id as well. That last fact was
// measured against a daemon rather than remembered, and the integration test
// holds it: if it ever stops being true, stopping a step would signal the
// wrong processes.
//
// Before it does, it restores what [stepEnv] carried past it: each
// LATEM_ENVX_<n> is unset and its `NAME=value` handed to env(1), which sets a
// name no shell would and then execs the step, so the pid is still the step's.
// Only `$i`, a counter, is ever spliced into what eval reads; the values are
// expanded by it, never parsed. With nothing carried, it is the plain exec it
// always was.
//
// #nosec G101 -- a shell script, not a credential: gosec reads "$$" as one.
const stepWrapper = `echo "$$" > "$0"
i=0
while eval "[ -n \"\${LATEM_ENVX_$i+x}\" ]"; do
	eval "set -- \"\$LATEM_ENVX_$i\" \"\$@\"; unset LATEM_ENVX_$i"
	i=$((i+1))
done
[ "$i" -eq 0 ] && exec "$@"
exec env -- "$@"`

// wrappedArgv is [StepArgv], or GitHub's argv for a step compiled from a
// workflow (A50), under [stepWrapper]. INV-3 is unchanged by it: `run` is
// still one element of the slice, whole and untouched, and the wrapper
// receives it as "$@" without ever reading it.
func wrappedArgv(shell string, mode executor.Shell, run string) []string {
	argv := StepArgv(shell, run)
	if gh := executor.GitHubArgv(mode, run); gh != nil {
		argv = gh
	}
	return append([]string{"/bin/sh", "-c", stepWrapper, StepPidFile}, argv...)
}

// stopScript stops the process group whose id is in the pid file: SIGTERM, up
// to $1 seconds for it to go, SIGKILL.
//
// Two details that are here because the obvious spelling is wrong. There is no
// `--` before the negative pid: busybox's kill rejects it, and an explicit
// signal is what keeps a negative number from being read as one. And the pid is
// checked before it is used — digits only, and never 0 or 1 — because the file
// is on a volume the step can write to, and `kill -TERM -1` as root signals
// every process in the container. A step that forges the file can only ever
// get its own processes signalled, which it could do itself; what it must not
// be able to do is turn this into the container-wide kill A45 exists to avoid.
const stopScript = `p=$(cat "$0" 2>/dev/null) || exit 4
case "$p" in ""|*[!0-9]*|0|1) exit 3;; esac
kill -TERM -"$p" 2>/dev/null || exit 0
i=0
while [ "$i" -lt "$1" ] && kill -0 -"$p" 2>/dev/null; do sleep 1; i=$((i+1)); done
kill -KILL -"$p" 2>/dev/null
exit 0`

// stopStep is §9's "kills the step's process group" for a step whose process
// is an exec (A45).
//
// The Docker API has no way to signal an exec, so until A45 a timed-out step
// took the whole run container with it. That was survivable while a failure
// ended the run; since A42 phase 3 a step timeout is a failure like any other
// and later steps consult their conditions, so an `if: always()` cleanup
// would run against a container that was already dead. Signalling the group
// from a second exec leaves the container standing.
//
// It runs as root, because a step may have started something it can no longer
// signal itself, and it gets a context of its own, because the one it was
// called under belongs to a step that has already run out of time.
//
// If the step cannot be stopped in place — no pid file, a forged one, an image
// with no sh — the container is killed after all, and the log says so. A step
// that cannot be stopped must not be left running against the job's clock,
// and losing the later steps is the smaller of the two failures.
func (e *runEnv) stopStep(ctx context.Context, name string, out io.Writer) {
	grace := e.grace
	if grace <= 0 {
		grace = TerminateGrace
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace+15*time.Second)
	defer cancel()

	code, err := e.exec(stopCtx, container.ExecOptions{
		User:         "0",
		Cmd:          []string{"/bin/sh", "-c", stopScript, StepPidFile, strconv.Itoa(int(grace / time.Second))},
		AttachStdout: true,
		AttachStderr: true,
	}, io.Discard, io.Discard)
	if err == nil && code == 0 {
		return
	}
	reason := fmt.Sprintf("exit %d", code)
	if err != nil {
		reason = err.Error()
	}
	writeNote(out, fmt.Sprintf(
		"step %q could not be stopped in place (%s); the run container was killed, so later steps cannot run",
		name, reason))
	e.killContainer(ctx)
}
