package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/agent"
	"github.com/Abyssinia-Labs/latem/internal/capacity"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/dockerhost"
	"github.com/Abyssinia-Labs/latem/internal/jobtools"
	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/workflow/ghcmd"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// machineView is this machine, read for readiness (A69): each repository's
// files, held open so that looking again after an install or an edit does not
// read them again, and the probes, which are done afresh every time.
type machineView struct {
	deps      toolchainDeps
	sys       *system.System
	files     map[string]*repoFiles
	unread    []string
	workspace string
}

// openMachineView reads every configured repository from where from says. One
// that cannot be read is said, and the rest still count.
func openMachineView(ctx context.Context, cfg *config.Config, deps toolchainDeps, from treeSource) (*machineView, error) {
	workspace, err := os.MkdirTemp("", "latem-setup-workspace-")
	if err != nil {
		return nil, err
	}
	m := &machineView{deps: deps, sys: system.New(system.Options{}), files: map[string]*repoFiles{}, workspace: workspace}
	for _, key := range sortedStrings(cfg.Repos) {
		files, err := readRepo(ctx, cfg, key, from)
		if err != nil {
			m.unread = append(m.unread, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		m.files[key] = files
	}
	return m, nil
}

func (m *machineView) close() {
	for _, f := range m.files {
		f.close()
	}
	_ = os.RemoveAll(m.workspace)
}

// plan is what is true of the machine now, as config.toml says now: setup
// edits it between looks.
func (m *machineView) plan(ctx context.Context) (readiness.Plan, error) {
	cfg, err := loadConfig()
	if err != nil {
		return readiness.Plan{}, err
	}
	return m.planFor(ctx, cfg)
}

func (m *machineView) planFor(ctx context.Context, cfg *config.Config) (readiness.Plan, error) {
	stores, err := m.deps.stores(cfg.Paths)
	if err != nil {
		return readiness.Plan{}, err
	}
	in := readiness.Input{Machine: cfg.Machine.Name, Host: m.deps.host(), Unread: slices.Clone(m.unread)}
	in.Toolchains = m.deps.probe(ctx, servicePath(m.sys))
	in.Toolchains.Host = in.Host
	probed := map[string]system.Toolchains{}
	for _, r := range cfg.Runners {
		rr := readiness.Runner{Name: r.Name, Executor: string(r.Executor), Labels: r.Labels, Env: r.NativeEnv()}
		if r.Executor == config.ExecutorNative {
			p := ghcmd.PrependPath(r.NativePathPrepend(), servicePath(m.sys))
			tc, ok := probed[p]
			if !ok {
				tc = m.deps.probe(ctx, p)
				tc.Host = in.Host
				probed[p] = tc
			}
			if dir := rr.Env["DEVELOPER_DIR"]; dir != "" {
				// The runner's own, which a step gets before xcode-select's.
				tc.DeveloperDir = dir
			}
			rr.Toolchains = tc
		}
		in.Runners = append(in.Runners, rr)
	}
	if m.deps.docker != nil {
		// Asked whether or not a docker runner is configured: a machine with
		// none is told whether one would work, and where (A111).
		in.Docker = m.deps.docker(ctx, cfg.Docker.Host)
		in.Docker.Asked = slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool { return r.Executor == config.ExecutorDocker })
	}
	for _, w := range imageWants(ctx, cfg, m.deps) {
		in.Images = append(in.Images, readiness.Image{Runner: w.runner.Name, Ref: strings.TrimPrefix(w.gap.Missing, "its image, ")})
	}
	// The vault before the names (A97): a vault here that the config does not
	// read yet is counted as though it were, and turning it on is an item.
	in.Vault = vaultView(ctx, cfg, stores, m.deps)
	read := cfg
	if in.Vault.Ready() {
		asOn := *cfg
		asOn.Secrets.Vault = true
		read = &asOn
	}
	for _, key := range sortedStrings(cfg.Repos) {
		files, ok := m.files[key]
		if !ok {
			continue
		}
		target := repoCheckTarget(cfg, key)
		target.fsys, target.where, target.commit, target.workspace = files.fsys, files.where, files.sha, m.workspace
		rep, err := analyzeWorkflows(ctx, read, target, stores)
		if err != nil {
			in.Unread = append(in.Unread, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		for _, wr := range rep.workflows {
			for _, j := range wr.jobs {
				if j.needs == nil || j.stopped {
					continue
				}
				in.Jobs = append(in.Jobs, readiness.Job{
					Ref: fmt.Sprintf("%s %s %s", key, path.Base(wr.file), j.name), Repo: key,
					Labels: j.labels, Report: *j.needs, Runner: j.carrier, Unisolated: j.unisolated,
					Moving: j.moving, NotAllowed: j.notAllowed, Secrets: j.secrets, SecretScopes: j.secretAt, Env: j.environment,
					Vars: j.vars, FromVault: j.fromVault, AsksVault: j.asksVault, Refused: j.refused, Aliases: j.aliases,
					Copied: j.copied(), Versions: jobtools.Gaps(nil, j.tools),
				})
			}
		}
	}
	return readiness.Build(in), nil
}

// vaultView is what setup knows of the vault here (A97), from what doctor and
// the inventory already read: whether the service answers, and which of the
// configured repositories it holds a collection for. A machine with neither
// the command nor a vault is not asked anything. The command is kist, else
// pinkvault, else latem-vault, else openvault, wherever lookPath finds it
// (A104, A113, A115).
func vaultView(ctx context.Context, cfg *config.Config, stores secretStores, deps toolchainDeps) readiness.Vault {
	v := readiness.Vault{On: cfg.Secrets.Vault}
	if deps.vaultHere != nil {
		v.Here = deps.vaultHere()
	}
	for _, name := range secrets.VaultCommands {
		if _, err := deps.lookPath(name); err == nil {
			v.Command = name
			break
		}
	}
	v.Installed = v.Command != "" || v.Here
	if v.On && !v.Installed {
		// What installs it, which only a vault that is wanted asks (A110).
		brew, err := deps.lookPath("brew")
		v.Homebrew = err == nil
		if v.Homebrew {
			v.Formula = vaultFormulaFor(brew)
		}
	}
	if stores.openvault == nil || (!v.Installed && !v.On) {
		return v
	}
	if passphrase, known := stores.openvault.KeyPassphrase(); known && !passphrase {
		v.KeyOpensAlone = true
	}
	repos := sortedStrings(cfg.Repos)
	// The inventory's own listing: onceOpenVault answers it once.
	index, err := stores.openvault.Index(ctx, repos)
	if err != nil {
		return v
	}
	v.Answers, v.Installed = true, true
	for _, r := range repos {
		if !slices.Contains(index.Absent, r) {
			v.Held = append(v.Held, r)
		}
	}
	v.Device, _ = stores.openvault.ThisDevice(ctx)
	return v
}

// runSetupPlan is `latem setup --json`: the plan, and nothing touched.
func runSetupPlan(cmd *cobra.Command, deps setupDeps) error {
	if _, err := os.Stat(config.DerivePaths(configDir()).File); err != nil {
		return usageErrorf("this machine has no config yet; run `latem setup` first")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	m, err := openMachineView(ctx, cfg, deps.toolchains, fromMirrorThenRemote)
	if err != nil {
		return err
	}
	defer m.close()
	plan, err := m.plan(ctx)
	if err != nil {
		return err
	}
	return writePlan(cmd.OutOrStdout(), plan)
}

// writePlan is the document `latem setup --json` prints, and `latem setup
// apply --json` after it (A94): the plan, indented, and nothing else.
func writePlan(w io.Writer, plan readiness.Plan) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(plan)
}

// machineReadiness is the plan as the agent's heartbeat says it (A70). It reads
// only the agent's own mirrors, which the agent fetches when it has something
// to fetch for: a machine's first look finds none, and says so as unread. An
// explanation that panics on a repository's files must not take the machine's
// builds down with it, so a panic here is an answer it could not give.
func machineReadiness(ctx context.Context, cfg *config.Config, deps toolchainDeps) (out *protocol.Readiness, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	m, err := openMachineView(ctx, cfg, deps, fromMirror)
	if err != nil {
		return nil, err
	}
	defer m.close()
	plan, err := m.planFor(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return readiness.Advert(plan), nil
}

// printPlan is the plan for a log, a script, and the scrollback a closed
// screen leaves: one line per kind, and what stands in the way of the rest.
func printPlan(out io.Writer, plan readiness.Plan) {
	printf(out, "\n  what this machine builds\n")
	for _, k := range plan.Kinds {
		line := fmt.Sprintf("    %-18s %s", k.Title, stateText(k))
		if n := k.Blocking(); n > 0 {
			var titles []string
			for _, it := range k.Items {
				if !it.Soft {
					titles = append(titles, it.Title)
				}
			}
			line += ": " + joinSome(titles, 3)
		}
		printf(out, "%s\n", line)
		for _, n := range k.Notes {
			printf(out, "      %s\n", n)
		}
	}
	for _, u := range plan.Unread {
		printf(out, "    not read: %s\n", u)
	}
	if len(plan.Unclassified) > 0 {
		printf(out, "    %d job%s not classified: %s\n", len(plan.Unclassified), plural(len(plan.Unclassified)), joinSome(plan.Unclassified, 3))
	}
}

// canDrawScreen reports whether setup can take over the terminal. A seam: no
// test has one, and TERM=dumb is how a terminal says it cannot be drawn on.
var canDrawScreen = func(cmd *cobra.Command) bool {
	in, ok := cmd.InOrStdin().(*os.File)
	out, ok2 := cmd.OutOrStdout().(*os.File)
	term := os.Getenv("TERM")
	return ok && ok2 && isTerminal(in) && isTerminal(out) && term != "" && term != "dumb"
}

// runSetupScreen is the toolchains step on a terminal. It reports whether
// config.toml changed, for the service step.
func runSetupScreen(cmd *cobra.Command, deps toolchainDeps) (bool, error) {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	cfg, err := loadConfig()
	if err != nil {
		return false, err
	}
	printf(out, "  reading this machine's repositories…\n")
	m, err := openMachineView(ctx, cfg, deps, fromMirrorThenRemote)
	if err != nil {
		return false, err
	}
	defer m.close()
	plan, err := m.plan(ctx)
	if err != nil {
		return false, err
	}
	in, isIn := cmd.InOrStdin().(*os.File)
	stdout, isOut := cmd.OutOrStdout().(*os.File)
	if !isIn || !isOut {
		printPlan(out, plan)
		return false, nil
	}
	t := newTerminal(in, stdout)
	changed := false
	screen := newSetupScreen(plan, screenHooks{
		refresh: func() (readiness.Plan, error) { return m.plan(ctx) },
		run: func(k readiness.Kind, it readiness.Item) error {
			return t.suspend(func() error {
				wrote, err := runItem(ctx, stdout, it, k.Runner, deps)
				changed = changed || wrote
				if err != nil {
					printf(stdout, "\n%v\n", err)
				}
				waitForEnter(in, stdout)
				return err
			})
		},
		apply: func(changes []readiness.Change) (string, error) {
			if err := applyChanges(changes); err != nil {
				return "", err
			}
			changed = true
			return takeConfig(config.DerivePaths(configDir())), nil
		},
		shell: func(title string, lines []string) error {
			return t.suspend(func() error { return openShell(ctx, in, stdout, title, lines) })
		},
		prove: func(k readiness.Kind) error { return proveKind(ctx, m.stepPath(k.Runner), k) },
	}, newStyler(stdout))

	if err := t.enter(); err != nil {
		printPlan(out, plan)
		return false, nil //nolint:nilerr // a terminal stty cannot drive gets the plan, as a log does
	}
	defer t.leave()
	for !screen.done {
		if err := t.draw(screen.view(t.width, t.height)); err != nil {
			return changed, err
		}
		k, ok, err := t.next(ctx)
		if err != nil {
			return changed, err
		}
		if ok {
			screen.key(k)
		}
	}
	t.leave()
	printPlan(out, screen.plan)
	return changed, nil
}

// stepPath is the PATH a step on the named runner gets.
func (m *machineView) stepPath(runner string) string {
	cfg, err := loadConfig()
	if err != nil {
		return servicePath(m.sys)
	}
	if r, ok := cfg.Runner(runner); ok {
		return ghcmd.PrependPath(r.NativePathPrepend(), servicePath(m.sys))
	}
	return servicePath(m.sys)
}

// runItem runs an item's commands in order, stopping at one that fails, and
// writes what a keg-only install needs. It reports whether config.toml
// changed.
func runItem(ctx context.Context, w io.Writer, it readiness.Item, runner string, deps toolchainDeps) (bool, error) {
	changed := false
	for _, argv := range it.Run {
		printf(w, "\n$ %s\n", commandLines([][]string{argv})[0])
		bin, err := deps.lookPath(argv[0])
		if err != nil {
			return changed, fmt.Errorf("it needs %s, which is not installed", argv[0])
		}
		if argv[0] == "brew" {
			if owner, mine := deps.brewOwner(bin); !mine {
				return changed, fmt.Errorf("this Homebrew belongs to %s, and this account cannot install into it", owner)
			}
		}
		if err := deps.install(ctx, append([]string{bin}, argv[1:]...), nil, w); err != nil {
			return changed, err
		}
		cfg, err := loadConfig()
		if err != nil {
			return changed, err
		}
		if r, ok := cfg.Runner(runner); ok {
			wrote, err := configureInstall(w, cfg, r, argv, deps)
			if err != nil {
				return changed, err
			}
			changed = changed || wrote
		}
	}
	return changed, nil
}

// proveKind runs a kind's proof with what a step would have: the service's
// PATH, the runner's env, and nothing from the shell setup was started in. A
// tool that works only from a person's profile fails here, as in a job. A
// probe that fails is a [*proofFailed].
func proveKind(ctx context.Context, stepPath string, k readiness.Kind) error {
	for _, p := range k.Proof {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		c := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...) //nolint:gosec // readiness's fixed proofs, argv and no shell
		c.Env = []string{"PATH=" + stepPath, "HOME=" + os.Getenv("HOME"), "LANG=en_US.UTF-8"}
		for k, v := range p.Env {
			c.Env = append(c.Env, k+"="+v)
		}
		out, err := c.CombinedOutput()
		cancel()
		if err != nil {
			return &proofFailed{title: p.Title, err: err, output: strings.TrimSpace(string(out))}
		}
	}
	return nil
}

// proofFailed is a probe of a kind's proof that did not pass, with all it
// printed. Its message is the probe, why, and the first line of that, which
// is what the screen's status line has room for; `setup apply` shows the rest.
type proofFailed struct {
	title  string
	err    error
	output string
}

func (e *proofFailed) Error() string {
	first, _, _ := strings.Cut(e.output, "\n")
	return errors.Join(fmt.Errorf("%s: %w", e.title, e.err), textError(first)).Error()
}

func (e *proofFailed) Unwrap() error { return e.err }

func textError(s string) error {
	if s == "" {
		return nil
	}
	return errors.New(s)
}

// applyChanges writes changes to config.toml, one edit at a time so each
// reads the file as the one before left it. An edit that would make the
// config unloadable is refused by editConfig. takeConfig tells the agent.
func applyChanges(changes []readiness.Change) error {
	paths := config.DerivePaths(configDir())
	for _, c := range changes {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		slots := 0
		if c.What == readiness.ChangeDockerRunner {
			slots = dockerRunnerSlots(cfg, c.Value) // it asks the daemon, so not while the file is locked
		}
		if _, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
			return applyChange(body, now, c, slots)
		}); err != nil {
			return err
		}
	}
	return nil
}

// switchWait bounds how long setup's screen waits for the agent to restart
// for a change: an idle one has done it in a few seconds, and a busy one says
// so as soon as it has stopped taking work.
var switchWait = 15 * time.Second

// takeConfig tells a running agent what setup just wrote to config.toml, and
// says in a line what came of it, for a screen that cannot print. Most of
// what setup writes is a runner's labels or env, which a reload reads and
// leaves for a restart, so the agent is asked to restart in place once
// nothing is running (A74). Setup used to leave that to its service step,
// and a setup left before it was a machine whose screen said Android was on
// and whose agent never sent it an Android job.
func takeConfig(paths config.Paths) string {
	return tellAgent(paths).line
}

// agentHeard is what came of telling the agent: the line takeConfig says,
// what its reload left for a restart, and whether there was no agent at all.
type agentHeard struct {
	line     string
	deferred []string
	none     bool
}

// tellAgent is takeConfig's work, for a caller with room to say more than a
// line: `latem setup apply` names what was deferred (A94).
func tellAgent(paths config.Paths) agentHeard {
	st, err := signalReload(paths, agent.DefaultReloadWait)
	switch {
	case errors.Is(err, agent.ErrNoAgent):
		return agentHeard{line: "No agent is running; the next to start reads it.", none: true}
	case errors.Is(err, agent.ErrCannotReload):
		return agentHeard{line: "The running agent cannot reload; `latem service restart` applies it."}
	case err != nil:
		return agentHeard{line: fmt.Sprintf("The agent was not told (%v); `latem service restart` applies it.", err)}
	case st.Error != "":
		return agentHeard{line: "The agent refused it and kept the config it had: " + st.Error}
	case len(st.Deferred) == 0:
		return agentHeard{line: "The agent has it."}
	}
	heard := agentHeard{deferred: st.Deferred}
	sw, err := signalSwitch(paths, st.Version, switchWait)
	switch {
	case errors.Is(err, agent.ErrCannotSwitch):
		heard.line = "The running agent cannot restart itself; `latem service restart` applies it."
	case err != nil:
		heard.line = "The agent was asked to restart for it once nothing is running."
	case sw.Switch != nil && sw.Switch.State == agent.SwitchWaiting:
		heard.line = fmt.Sprintf("The agent restarts for it once %d run%s finish.", sw.Switch.Runs, plural(sw.Switch.Runs))
	case sw.Switch != nil && sw.Switch.State == agent.SwitchFailed:
		heard.line = "The agent did not restart for it: " + sw.Switch.Error
	default:
		heard.line = "The agent restarted with it."
	}
	return heard
}

// dockerRunnerSlots is the concurrency a docker runner setup adds is given:
// capacity's recommendation for the daemon at config.toml's [docker] host, or
// else where the agent's service would find one (A63, A111), or 0, the
// template's two, when no daemon answers there. Without the daemon's own
// figures the recommendation would be the whole Mac's, and Docker's VM is
// usually half of it or less. A variable so a test measures nothing.
var dockerRunnerSlots = func(cfg *config.Config, name string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sys := system.New(system.Options{})
	host, _ := dockerhost.Resolve(cfg.Docker.Host, serviceEnv(sys))
	if dockerhost.SocketPath(host) == "" {
		host = cfg.Docker.Host
	}
	m := measureMachine(ctx, sys, host)
	if m.CPUs == 0 || m.MemoryGB == 0 || m.Docker == nil {
		return 0
	}
	return capacity.Recommend(m, []*config.Runner{{Name: name, Executor: config.ExecutorDocker}})[0].Recommended
}

// applyChange is c made in body, whose config is cfg. slots is the concurrency
// of a docker runner that it adds.
func applyChange(body string, cfg *config.Config, c readiness.Change, slots int) (string, error) {
	actions := []string{"actions"}
	switch c.What {
	case readiness.ChangeEnv:
		return setRunnerKey(body, cfg, c.Runner, []string{"native", "env"}, c.Key, tomlString(c.Value))
	case readiness.ChangeLabelAdd, readiness.ChangeLabelDrop, readiness.ChangeRunsOnLabel:
		r, ok := cfg.Runner(c.Runner)
		if !ok {
			return "", fmt.Errorf("config.toml has no runner %q", c.Runner)
		}
		labels := slices.DeleteFunc(slices.Clone(r.Labels), func(l string) bool { return strings.EqualFold(l, c.Value) })
		if c.What != readiness.ChangeLabelDrop {
			labels = append(labels, c.Value)
		}
		if len(labels) == 0 {
			// A runner must have one, and a native runner with none of a
			// kind's labels is a runner nothing is sent to yet.
			labels = []string{readiness.LabelNative}
		}
		return setRunnerLabels(body, cfg, c.Runner, labels)
	case readiness.ChangeUnisolated:
		return setTableKey(body, actions, actions, "allow_unisolated", "true")
	case readiness.ChangeMovingRefs:
		return setTableKey(body, actions, actions, "require_pinned", "false")
	case readiness.ChangeAllowed:
		allowed := slices.Clone(cfg.Actions.Allowed)
		if !slices.Contains(allowed, c.Value) {
			allowed = append(allowed, c.Value)
		}
		return setTableKey(body, actions, actions, "allowed", tomlStringList(allowed))
	case readiness.ChangeLabelAlias:
		if has, ok := cfg.LabelAliases[c.Key]; ok && !slices.Equal(has, c.Labels) {
			return "", fmt.Errorf("config.toml has a label alias for %s already: %s", c.Key, tomlStringList(has))
		}
		aliases := []string{"label_aliases"}
		return setTableKey(body, aliases, aliases, c.Key, tomlStringList(c.Labels))
	case readiness.ChangeVault:
		secretsTable := []string{"secrets"}
		return setTableKey(body, secretsTable, secretsTable, "vault", "true")
	case readiness.ChangeDockerHost:
		docker := []string{"docker"}
		return setTableKey(body, docker, docker, "host", tomlString(c.Value))
	case readiness.ChangeDockerRunner:
		var b strings.Builder
		writeDockerRunner(&b, initParams{GOARCH: runtime.GOARCH, DockerName: c.Value,
			DockerConcurrency: slots}, dockerEngineVM(cfg.Docker.Host))
		return insertAfter(body, []string{"runner"}, b.String()), nil
	case readiness.ChangeNewRunner:
		return insertAfter(body, []string{"runner"}, fmt.Sprintf(`[[runner]]
name        = %s
executor    = "native"
labels      = [%s]
concurrency = 1

  [runner.native]
  min_free_gb = 60
`, tomlString(c.Value), tomlString(readiness.LabelNative))), nil
	}
	return "", fmt.Errorf("setup does not know how to change %q", c.What)
}
