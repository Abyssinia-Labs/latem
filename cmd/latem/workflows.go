package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/jobtools"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/repovars"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/internal/workflow/actions"
	"github.com/Abyssinia-Labs/latem/internal/workflow/expr"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

func newWorkflowsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflows",
		Short: "Check a repository's GitHub workflows against this machine",
		Args:  noArgs,
		RunE:  func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(newWorkflowsCheckCommand())
	return cmd
}

type workflowsCheckFlags struct {
	repo, branch string
	fix          bool
	offline      bool // with --repo and no path: the agent's mirror only
	json         bool
	verbose      bool // where each job's needs were read from
}

func newWorkflowsCheckCommand() *cobra.Command {
	var f workflowsCheckFlags
	cmd := &cobra.Command{
		Use:   "check [path]",
		Short: "Say which of a checkout's workflow jobs this machine can run, and the fix for each it cannot",
		Long: `Say which of a checkout's workflow jobs this machine can run, and the fix
for each it cannot.

Reads .github/workflows in a local checkout (default: the current directory)
and plans it as a control plane would ask this machine to — a push to the
default branch, a pull request into it, and a workflow_dispatch of each file
that has one — through the same planner and compiler the agent uses, offline.
Nothing is fetched and nothing runs.

For every job it reports whether a runner here takes it, and if not why:

  - a runs-on label no runner carries, with the [label_aliases] line to add
  - a remote action not in [actions] allowed, or not pinned to a commit
  - secrets with no value in any scope a run would look in (names only)
  - vars with no value, which a job reads as empty
  - what latem refuses outright: a workflow of another repository, services:,
    container:, and anything else the compiler names

A matrix job is checked leg by leg, as the plan expands it, and each leg's
runs-on — which may read the matrix — is matched on its own (A55). A job that
calls a workflow of the repository is checked as the called workflow's jobs,
each by its job path, release/pack (A82).

Each job's needs are said too (A59): iOS, a macOS app, Android, Linux with a
Docker daemon, and what of Xcode, the JDK, the Android SDK and the rest its
steps and the scripts they run invoke, with the versions they name. --verbose
says where each was read from. What could not be read — a remote action's
contents, a script not in the repository — is counted, not guessed.

A job's if: is not evaluated: the question is whether this machine could run
the job, not whether this event would.

--fix adds the [actions] allowed entries it suggests to config.toml, and asks
the running agent to reload. The [label_aliases] entries it suggests it shows
first, exactly as it would write them, and writes only when you say yes at a
terminal: an alias sends this machine every job that asks for the label, in
any of its repositories (A100). With no terminal on stdin and stdout, it
writes the rest, leaves the aliases, and exits 4 naming the command to type
at one. Pinning an action and storing a secret stay yours to do.

The checkout is matched to a [repos.*] entry by its origin remote, or by
--repo, for its vars and secrets.

With --repo and no path there is no checkout to give: the repository's
default branch is read without one (A57) — from GitHub, through a temporary
clone that downloads only the files the check reads, or with --offline from
the agent's own mirror of it, which this command reads and never writes. To
check a checkout as a [repos.*] entry instead, give its path as well.

.latem/jobs.yaml is checked too, when the repository has one: its jobs win
over a workflow job of the same name.

--json prints the report as JSON, for a script; the exit code is the same.

Exit codes:
  0  every job these events plan can run here
  1  at least one cannot, or the checkout could not be read
  2  usage
  4  --fix had aliases to ask about, and no terminal to ask at`,
		Args: rangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && f.repo != "" {
				return runWorkflowsCheckRepo(cmd, f)
			}
			if f.offline {
				return usageErrorf("--offline reads a repository without a checkout: give --repo and no path")
			}
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			return runWorkflowsCheck(cmd, dir, f)
		},
	}
	cmd.Flags().StringVar(&f.repo, "repo", "", "the [repos.*] entry to check; with no path, read without a checkout (A57)")
	cmd.Flags().BoolVar(&f.offline, "offline", false, "with --repo and no path: read the agent's mirror, not GitHub")
	cmd.Flags().BoolVar(&f.json, "json", false, "print the report as JSON")
	cmd.Flags().BoolVarP(&f.verbose, "verbose", "v", false, "say where each job's needs were read from")
	cmd.Flags().StringVar(&f.branch, "branch", "", "the branch pushes and pull requests are checked against (default: the repo's)")
	cmd.Flags().BoolVar(&f.fix, "fix", false, "add the suggested [actions] entries to config.toml, and the [label_aliases] ones you agree to at a terminal")
	return cmd
}

// checkTarget is the checkout being checked and what the config says of it.
type checkTarget struct {
	dir     string
	slug    string       // owner/name, or "" when nothing says
	repoKey string       // the [repos.*] key, or ""
	repo    *config.Repo // nil when the checkout is not in the config
	branch  string

	// fsys is the repository read without a checkout (A57), and where and
	// commit say from what. Nil for a checkout, which is read from dir.
	fsys   fs.FS
	where  string
	commit string
	// workspace roots hashFiles: the checkout, or for a repository read
	// without one an empty directory, so a pattern matches nothing rather
	// than refusing the job.
	workspace string
	// local is a job that a person here starts with `latem try`, which has no
	// GitHub token of its own (A76).
	local bool
}

func runWorkflowsCheck(cmd *cobra.Command, dir string, f workflowsCheckFlags) error {
	ctx := cmd.Context()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if info, err := os.Stat(filepath.Join(abs, workflow.Dir)); err != nil || !info.IsDir() {
		if _, err := os.Stat(filepath.Join(abs, registry.Path)); err != nil {
			return fmt.Errorf("%s has no %s directory and no %s; give the path of a checkout", abs, workflow.Dir, registry.Path)
		}
	}
	target, err := resolveCheckTarget(ctx, cfg, abs, f)
	if err != nil {
		return err
	}
	target.workspace = abs
	return checkAndReport(cmd, cfg, target, f)
}

// runWorkflowsCheckRepo checks a configured repository's default branch,
// read without a checkout (A57).
func runWorkflowsCheckRepo(cmd *cobra.Command, f workflowsCheckFlags) error {
	ctx := cmd.Context()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	target, err := resolveCheckTarget(ctx, cfg, "", f)
	if err != nil {
		return err
	}
	if target.repo == nil {
		return fmt.Errorf("there is no [repos.%s] in %s; `latem repo add` allows a repository", f.repo, cfg.Paths.File)
	}
	from := fromRemote
	if f.offline {
		from = fromMirror
	}
	files, err := readRepo(ctx, cfg, target.repoKey, from)
	if err != nil {
		return err
	}
	defer files.close()
	empty, err := os.MkdirTemp("", "latem-check-workspace-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(empty) }()
	target.fsys, target.where, target.commit, target.workspace = files.fsys, files.where, files.sha, empty
	return checkAndReport(cmd, cfg, target, f)
}

// checkAndReport analyses a target, applies --fix, and prints the report.
func checkAndReport(cmd *cobra.Command, cfg *config.Config, target checkTarget, f workflowsCheckFlags) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	stores, err := newSecretStores(cfg.Paths)
	if err != nil {
		return err
	}

	rep, err := analyzeWorkflows(ctx, cfg, target, stores)
	if err != nil {
		return err
	}
	var fixed []string
	var asked aliasAnswer
	if f.fix && rep.hasFixes() {
		// An alias is the person's to agree to, at a terminal (A100). What
		// they do not agree to is left out, and the rest is still written.
		toWrite := rep
		if len(rep.aliases) > 0 {
			if asked, err = askAboutAliases(cmd, rep); err != nil {
				return err
			}
			if !asked.yes {
				toWrite.aliases = nil
			}
		}
		if toWrite.hasFixes() {
			paths := config.DerivePaths(configDir())
			fixed, err = applyWorkflowFixes(paths, toWrite)
			if err != nil {
				return err
			}
			if cfg, err = loadConfig(); err != nil {
				return err
			}
			if rep, err = analyzeWorkflows(ctx, cfg, target, stores); err != nil {
				return err
			}
			defer announceConfigChange(out, paths)
		}
	}

	switch {
	case f.json:
		if err := printCheckJSON(out, target, rep, fixed, asked.held()); err != nil {
			return err
		}
	case len(fixed) > 0:
		printCheckReport(out, target, rep, f.verbose)
		printf(out, "\nfixed in %s:\n", cfg.Paths.File)
		for _, l := range fixed {
			printf(out, "  %s\n", l)
		}
		printf(out, "\n")
	default:
		printCheckReport(out, target, rep, f.verbose)
		switch {
		case f.fix:
		case len(rep.aliases) > 0 && len(rep.allowed) > 0:
			printf(out, "\n`latem workflows check --fix` adds the [actions] entries above, and asks you about the "+
				"[label_aliases] ones first, at a terminal.\n")
		case len(rep.aliases) > 0:
			printf(out, "\n`latem workflows check --fix` asks you about the [label_aliases] entries above, at a terminal, "+
				"and adds them if you say yes.\n")
		case rep.hasFixes():
			printf(out, "\n`latem workflows check --fix` adds the [actions] entries above.\n")
		}
	}
	if asked.notOne != "" {
		return &ExitError{Code: ExitNoTerminal, Err: fmt.Errorf(
			"the [label_aliases] entries were not written: an alias is agreed to by a person at a terminal, and %s (A100). "+
				"It would write:\n%s\n\nThe person who runs this machine types, at a terminal on it:\n  %s",
			asked.notOne, strings.Join(indented(asked.lines), "\n"), checkFixLine(target, f))}
	}
	if rep.failed() > 0 || rep.broken() > 0 {
		return &ExitError{Code: ExitFailure, Err: fmt.Errorf("%d of %d jobs cannot run on this machine as it is, "+
			"and %d workflow file(s) could not be planned", rep.failed(), rep.jobs(), rep.broken())}
	}
	return nil
}

// aliasAnswer is what came of asking about the aliases --fix would write.
type aliasAnswer struct {
	lines []string // the [label_aliases] lines, as config.toml will read them
	yes   bool
	// notOne says which of stdin and stdout is not a terminal, when nobody
	// could be asked.
	notOne string
}

// held is the lines left for a person at a terminal, or nil.
func (a aliasAnswer) held() []string {
	if a.notOne == "" {
		return nil
	}
	return a.lines
}

// askAboutAliases asks the person at the terminal whether to add the
// [label_aliases] lines rep suggests (A100). An alias routes other
// workflows' jobs onto this machine, and the control plane reads it too
// (A68), so it is agreed to as allow_unisolated is under `setup apply`
// (A94): shown exactly as it will be written, asked with no as the default,
// and with nobody at a terminal to ask, not written.
func askAboutAliases(cmd *cobra.Command, rep checkReport) (aliasAnswer, error) {
	a := aliasAnswer{lines: aliasLines(rep)}
	in, out, notOne := terminalPair(cmd)
	if notOne != "" {
		a.notOne = notOne
		return a, nil
	}
	printf(out, "\n%s\n", readiness.AliasWarning)
	for _, l := range indented(a.lines) {
		printf(out, "%s\n", l)
	}
	// An answer is one typed after the question was on the screen.
	if err := discardTypeAhead(in); err != nil {
		return a, fmt.Errorf("clearing what was typed ahead: %w", err)
	}
	yes, err := (&prompter{in: bufio.NewReader(in), out: out}).confirm("Write this to config.toml?", false)
	if err != nil {
		return a, err
	}
	a.yes = yes
	if !yes {
		printf(out, "left as it is: the answer was no\n")
	}
	return a, nil
}

// aliasLines is the [label_aliases] lines of suggestedFixLines.
func aliasLines(rep checkReport) []string {
	return slices.DeleteFunc(suggestedFixLines(rep), func(l string) bool { return !strings.HasPrefix(l, "[label_aliases] ") })
}

// checkFixLine is the command that runs this check again with --fix, for a
// person to type at a terminal.
func checkFixLine(t checkTarget, f workflowsCheckFlags) string {
	line := "latem workflows check"
	if t.fsys == nil {
		line += " " + shellWord(t.dir)
	}
	if f.repo != "" {
		line += " --repo " + shellWord(f.repo)
	}
	if f.offline {
		line += " --offline"
	}
	if f.branch != "" {
		line += " --branch " + shellWord(f.branch)
	}
	line += " --fix"
	if global.configDir != "" {
		line += " --config-dir " + shellWord(global.configDir)
	}
	return line
}

// repoCheckTarget is a configured repository as a check target, read without
// a checkout: its slug and the branch pushes are checked against.
func repoCheckTarget(cfg *config.Config, key string) checkTarget {
	r := cfg.Repos[key]
	t := checkTarget{repoKey: key, repo: r, branch: "main"}
	if r == nil {
		return t
	}
	if slug, ok := r.GitHubRepository(); ok {
		t.slug = slug
	}
	for _, ref := range r.AllowedRefs {
		if !strings.ContainsAny(ref, "*?[") && !strings.HasPrefix(ref, "refs/") {
			t.branch = ref
			break
		}
	}
	return t
}

// resolveCheckTarget finds the [repos.*] entry a checkout is, by --repo or by
// its origin remote.
func resolveCheckTarget(ctx context.Context, cfg *config.Config, dir string, f workflowsCheckFlags) (checkTarget, error) {
	t := checkTarget{dir: dir, branch: f.branch}
	if f.repo != "" {
		key, err := resolveRepoKey(f.repo)
		if err != nil {
			return t, err
		}
		t.repoKey, t.repo = key, cfg.Repos[key]
	} else if origin := originURL(ctx, dir); origin != "" {
		if slug, ok := (config.Repo{URL: origin}).GitHubRepository(); ok {
			t.slug = slug
		}
		for _, k := range slices.Sorted(maps.Keys(cfg.Repos)) {
			r := cfg.Repos[k]
			slug, ok := r.GitHubRepository()
			if r.URL == origin || (ok && t.slug != "" && strings.EqualFold(slug, t.slug)) {
				t.repoKey, t.repo = k, r
				break
			}
		}
	}
	if t.repo != nil {
		if slug, ok := t.repo.GitHubRepository(); ok {
			t.slug = slug
		}
	}
	if t.branch == "" {
		t.branch = "main"
		if t.repo != nil {
			for _, r := range t.repo.AllowedRefs {
				if !strings.ContainsAny(r, "*?[") && !strings.HasPrefix(r, "refs/") {
					t.branch = r
					break
				}
			}
		}
	}
	return t, nil
}

// originURL is the checkout's origin remote, or "". A seam, so a test needs no
// git repository.
var originURL = func(ctx context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// #nosec G204 -- argv, no shell; dir is the operator's own path, after -C.
	c := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	c.Env = serviceGitEnv(true)
	b, err := c.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// checkSHA stands in for the commit: the planner wants one, and nothing it
// checks depends on which.
const checkSHA = "0000000000000000000000000000000000000c4c"

// finding is one thing wrong with a job or a workflow, and how to fix it.
type finding struct {
	level level
	text  string
	fixes []string
}

type jobReport struct {
	// needs is what the job needs of a machine, read from it as written
	// (A59); nil when it could not be read at all.
	needs *needs.Report
	// tools are what it would get of the tools its repository pins, on the
	// runner that takes it when that is a native one (A127).
	tools     []jobtools.Tool
	key, name string
	runner    string // the runner that takes it, when one does
	// carrier is the runner whose labels it carries: runner, or the native
	// one that refuses its remote actions until [actions] allow_unisolated
	// says otherwise — still where it goes once that is settled, so what it
	// needs is that runner's to have.
	carrier  string
	findings []finding

	// What readiness reports of the job (A69), beside the findings a person
	// reads: the labels it asks for, whether it uses remote actions that a
	// native runner refuses, the actions it names by a tag, or that are not
	// allowed, and the secrets with no value here.
	labels             []string
	unisolated         bool
	moving, notAllowed []string
	secrets            []string
	// vars are the variables it reads that no store here holds, and
	// fromVault says a name it reads is held by OpenVault alone (A97).
	vars      []string
	fromVault bool
	// aliases are the labels it asks for that no runner carries, each with
	// the alias --fix suggests for it (A101).
	aliases map[string][]string
	// artifactsFrom is the jobs whose uploads its downloads read (A84).
	artifactsFrom []string
	environment   string
	// secretAt is where a value for each of secrets would be stored.
	secretAt map[string][]string
	// refused are the secrets that a run of it stops at, and asksVault says
	// that one of the secrets it reads is asked of the vault first (A131).
	refused   []readiness.Refusal
	asksVault bool
	// stopped: this machine's variables keep the job from running here, on
	// every event it was checked against, so nothing it needs is in the way.
	stopped bool
}

func (j jobReport) level() level {
	worst := levelPass
	for _, f := range j.findings {
		worst = max(worst, f.level)
	}
	return worst
}

type workflowReport struct {
	file, name string
	events     []string
	triggers   []string // declared, for a workflow none of the events planned
	err        string
	jobs       []jobReport
	findings   []finding
}

type checkReport struct {
	workflows []workflowReport
	// varsErr is why OpenVault's variables could not be read (A96), when
	// the config reads them.
	varsErr error
	// aliases and allowed are what --fix would add.
	aliases map[string][]string
	allowed []string
}

func (r checkReport) hasFixes() bool { return len(r.aliases) > 0 || len(r.allowed) > 0 }

func (r checkReport) jobs() int {
	n := 0
	for _, w := range r.workflows {
		n += len(w.jobs)
	}
	return n
}

// failed counts the jobs that cannot run here.
func (r checkReport) failed() int {
	n := 0
	for _, w := range r.workflows {
		for _, j := range w.jobs {
			if j.level() == levelFail {
				n++
			}
		}
	}
	return n
}

// broken counts the workflows that could not be planned at all: a file that
// does not parse, or whose triggers do not.
func (r checkReport) broken() int {
	n := 0
	for _, w := range r.workflows {
		if w.err != "" && len(w.jobs) == 0 {
			n++
		}
	}
	return n
}

// analyzeWorkflows plans and compiles every workflow in the checkout.
func analyzeWorkflows(ctx context.Context, cfg *config.Config, t checkTarget, stores secretStores) (checkReport, error) {
	rep := checkReport{aliases: map[string][]string{}}
	inv, err := secretInventory(ctx, cfg, stores)
	if err != nil {
		return rep, err
	}
	fsys := t.fsys
	if fsys == nil {
		root, err := os.OpenRoot(t.dir)
		if err != nil {
			return rep, err
		}
		defer func() { _ = root.Close() }()
		fsys = root.FS()
	}

	files, err := workflowFilesIn(fsys)
	if errors.Is(err, fs.ErrNotExist) {
		// A repository may have only .latem/jobs.yaml.
		err = nil
	}
	if err != nil {
		return rep, err
	}
	parsed := map[string]*parsedWorkflow{}
	for _, file := range files {
		parsed[file] = parseForCheck(fsys, file)
	}

	// The variables, as a run reads them (A96): read once, so every job is
	// checked against one answer. A vault that does not answer leaves
	// config.toml's, and each workflow that reads vars says so.
	vars, varsErr := repoVarsIn(ctx, cfg, stores, t)
	rep.varsErr = varsErr
	opts := workflow.PlanOptions{
		Repository:   t.slug,
		LabelAliases: cfg.LabelAliases,
		Changed:      func() ([]string, error) { return checkoutFiles(fsys), nil },
		Vars:         func() (map[string]string, error) { return vars.For(""), nil },
	}

	planned := map[string]*plannedFile{}
	record := func(ev protocol.Event, pws []protocol.PlannedWorkflow) {
		for _, pw := range pws {
			p := planned[pw.File]
			if p == nil {
				p = &plannedFile{pw: pw, ev: ev}
				planned[pw.File] = p
			}
			p.all = append(p.all, ev)
			p.events = append(p.events, eventLabel(ev, t.branch))
		}
	}
	for _, ev := range checkEvents(t) {
		pws, err := workflow.PlanEvent(fsys, ev, opts)
		if err != nil {
			return rep, fmt.Errorf("planning a %s: %w", ev.Name, err)
		}
		record(ev, pws)
	}
	for _, file := range files {
		pw := parsed[file]
		if pw.err != nil || !slices.Contains(pw.triggers, workflow.EventWorkflowDispatch) {
			continue
		}
		ev := dispatchEvent(t, file, pw.dispatchInputs)
		pws, err := workflow.PlanEvent(fsys, ev, opts)
		if err != nil {
			wr := planned[file]
			if wr == nil {
				wr = &plannedFile{pw: protocol.PlannedWorkflow{File: file, Name: file}, ev: ev}
				planned[file] = wr
			}
			wr.dispatchErr = err.Error()
			continue
		}
		record(ev, pws)
	}

	fetcher, cleanup, err := newStubFetcher()
	if err != nil {
		return rep, err
	}
	defer cleanup()

	for _, file := range files {
		wr := workflowReport{file: file, name: file}
		pf := planned[file]
		pw := parsed[file]
		if pw.wf != nil && pw.wf.Name != "" {
			wr.name = pw.wf.Name
		}
		if pf == nil {
			wr.triggers = pw.triggers
			if pw.err != nil {
				wr.err = pw.err.Error()
			}
			rep.workflows = append(rep.workflows, wr)
			continue
		}
		wr.events = pf.events
		wr.err = pf.pw.Error
		if pf.dispatchErr != "" {
			wr.findings = append(wr.findings, finding{level: levelWarn,
				text: "workflow_dispatch: " + pf.dispatchErr})
		}
		envs := map[string]bool{}
		for _, pj := range pf.pw.Jobs {
			jr := checkJob(ctx, cfg, t, inv, vars, fetcher, fsys, pw, pf, pj, &rep)
			wr.jobs = append(wr.jobs, jr)
			envs[pj.Environment] = true
		}
		wr.findings = append(wr.findings, checkVars(t, pw, envs, vars, varsErr)...)
		rep.workflows = append(rep.workflows, wr)
	}
	if data, err := fs.ReadFile(fsys, registry.Path); err == nil {
		rep.workflows = append(rep.workflows, checkRegistry(ctx, cfg, inv, fsys, data))
	}
	checkVersions(ctx, cfg, t, fsys, &rep)
	return rep, nil
}

// checkRegistry checks .latem/jobs.yaml's jobs: whether a runner here takes
// each, and the secrets it declares, which are the whole machine's. Its labels are matched as written —
// [label_aliases] maps a workflow's runs-on, not these.
func checkRegistry(ctx context.Context, cfg *config.Config, inv inventory, fsys fs.FS, data []byte) workflowReport {
	wr := workflowReport{file: registry.Path, name: registry.Path, events: []string{"any ref this machine allows"}}
	reg, err := registry.Parse(data)
	if err != nil {
		wr.err = err.Error()
		return wr
	}
	for _, key := range slices.Sorted(maps.Keys(reg.Jobs)) {
		job := reg.Jobs[key]
		r := needs.RegistryJob(fsys, job)
		jr := jobReport{key: key, name: key, needs: &r}
		fail := func(text string, fixes ...string) {
			jr.findings = append(jr.findings, finding{level: levelFail, text: text, fixes: fixes})
		}
		jr.runner = checkRegistryRunner(cfg, job, fail)
		jr.carrier = jr.runner
		checkSecrets(ctx, cfg, inv, secrets.Reader{}, job, &jr)
		wr.jobs = append(wr.jobs, jr)
	}
	return wr
}

// checkRegistryRunner is checkRunner without the alias suggestions, which a
// jobs.yaml runs_on does not go through.
func checkRegistryRunner(cfg *config.Config, job *registry.Job, fail func(string, ...string)) string {
	needDocker := job.RequiredExecutor() == registry.ExecutorDocker
	for _, r := range cfg.Runners {
		if hasAllLabels(r.Labels, job.RunsOn) && (!needDocker || r.Executor == config.ExecutorDocker) {
			return r.Name
		}
	}
	fail(fmt.Sprintf("no runner here carries all of %s", strings.Join(job.RunsOn, ", ")))
	return ""
}

// plannedFile is one workflow as the events planned it.
type plannedFile struct {
	pw          protocol.PlannedWorkflow
	ev          protocol.Event // the first event that planned it
	all         []protocol.Event
	events      []string
	dispatchErr string
}

func eventLabel(ev protocol.Event, branch string) string {
	switch ev.Name {
	case workflow.EventPush:
		return "push to " + branch
	case workflow.EventPullRequest:
		return "pull_request"
	}
	return ev.Name
}

// checkEvents are the events a control plane most often asks a plan for: a
// push to the default branch and a pull request into it.
func checkEvents(t checkTarget) []protocol.Event {
	payload, _ := json.Marshal(map[string]any{
		"ref": "refs/heads/" + t.branch, "after": checkSHA, "repository": map[string]any{"full_name": t.slug},
	})
	pr, _ := json.Marshal(map[string]any{
		"action": "opened", "number": 1,
		"pull_request": map[string]any{
			"number": 1, "base": map[string]any{"ref": t.branch}, "head": map[string]any{"ref": "latem-check"},
		},
		"repository": map[string]any{"full_name": t.slug},
	})
	return []protocol.Event{
		{Name: workflow.EventPush, Ref: "refs/heads/" + t.branch, SHA: checkSHA, Actor: "latem", Payload: payload},
		{Name: workflow.EventPullRequest, Action: "opened", Ref: "refs/pull/1/merge", SHA: checkSHA,
			BaseRef: t.branch, HeadRef: "latem-check", Actor: "latem", Payload: pr},
	}
}

// dispatchEvent dispatches file with a value for every required input that
// has no default: the first option of a choice, false, 0, or a placeholder.
func dispatchEvent(t checkTarget, file string, decl map[string]dispatchDecl) protocol.Event {
	inputs := map[string]string{}
	for name, in := range decl {
		if !in.Required || in.Default != nil {
			continue
		}
		switch in.Type {
		case "choice":
			if len(in.Options) > 0 {
				inputs[name] = in.Options[0]
			}
		case "boolean":
			inputs[name] = "false"
		case "number":
			inputs[name] = "0"
		default:
			inputs[name] = "latem-check"
		}
	}
	return protocol.Event{Name: workflow.EventWorkflowDispatch, Ref: "refs/heads/" + t.branch, SHA: checkSHA,
		Workflow: file, Inputs: inputs, Actor: "latem", Payload: json.RawMessage(`{}`)}
}

// parsedWorkflow is a workflow file as this command reads it for itself: the
// triggers it declares and its dispatch inputs, which the planner does not
// export.
type parsedWorkflow struct {
	file           string
	data           []byte
	wf             *workflow.Workflow
	err            error
	triggers       []string
	dispatchInputs map[string]dispatchDecl
}

type dispatchDecl struct {
	Required bool            `json:"required"`
	Default  json.RawMessage `json:"default"`
	Type     string          `json:"type"`
	Options  []string        `json:"options"`
}

func parseForCheck(fsys fs.FS, file string) *parsedWorkflow {
	p := &parsedWorkflow{file: file}
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		p.err = err
		return p
	}
	if len(data) > workflow.MaxWorkflowBytes {
		p.err = fmt.Errorf("%s is larger than %d bytes", file, workflow.MaxWorkflowBytes)
		return p
	}
	p.data = data
	w, err := workflow.Parse(data, file)
	if err != nil {
		p.err = err
		return p
	}
	p.wf = w
	on := w.On
	if len(on) == 0 {
		on = w.OnYAML11
	}
	p.triggers, p.dispatchInputs = readTriggers(on)
	return p
}

// readTriggers reads `on:` in its three spellings: a name, a list, a map.
func readTriggers(raw json.RawMessage) ([]string, map[string]dispatchDecl) {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, nil
	}
	var decl map[string]dispatchDecl
	if d, ok := m[workflow.EventWorkflowDispatch]; ok {
		var body struct {
			Inputs map[string]dispatchDecl `json:"inputs"`
		}
		if json.Unmarshal(d, &body) == nil {
			decl = body.Inputs
		}
	}
	return slices.Sorted(maps.Keys(m)), decl
}

// workflowFilesIn lists .github/workflows/*.y(a)ml, as the planner reads them.
func workflowFilesIn(fsys fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(fsys, workflow.Dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		p := path.Join(workflow.Dir, e.Name())
		if !e.IsDir() && workflow.IsWorkflowPath(p) {
			files = append(files, p)
		}
	}
	sort.Strings(files)
	return files, nil
}

// maxCheckoutFiles bounds the walk below. A paths filter is matched against
// the files it lists, and a repository larger than this is matched against
// the first of them.
const maxCheckoutFiles = 50000

// checkoutFiles stands in for an event's diff: every file in the checkout,
// so a paths filter matches when any file it names exists. .git and
// node_modules are skipped, as nothing a workflow filters on lives there.
func checkoutFiles(fsys fs.FS) []string {
	var files []string
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p == ".git" || d.Name() == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		files = append(files, p)
		if len(files) >= maxCheckoutFiles {
			return fs.SkipAll
		}
		return nil
	})
	return files
}

// checkJob compiles one planned job and asks every question about it.
func checkJob(
	ctx context.Context, cfg *config.Config, t checkTarget, inv inventory, set repovars.Set, fetcher *stubFetcher,
	fsys fs.FS, pw *parsedWorkflow, pf *plannedFile, pj protocol.PlannedJob, rep *checkReport,
) jobReport {
	jr := jobReport{key: pj.Key, name: pj.Name, labels: pj.Labels, artifactsFrom: pj.ArtifactsFrom}
	fail := func(text string, fixes ...string) {
		jr.findings = append(jr.findings, finding{level: levelFail, text: text, fixes: fixes})
	}

	// A fresh parse, so blanking this job's if: touches no other job's
	// compile. What the job needs is read from it before anything refuses
	// it: a job latem cannot run is exactly the one worth explaining.
	w, err := workflow.Parse(pw.data, pw.file)
	if err == nil {
		// A called workflow's job is read from its own file (A82).
		if declaredIn, key, cerr := workflow.CalledJob(fsys, w, pj.Key); cerr == nil {
			leg := needs.Leg{Labels: pj.Labels}
			_ = json.Unmarshal(pj.Matrix, &leg.Matrix)
			r := needs.Job(fsys, declaredIn, key, leg)
			jr.needs = &r
		}
	}
	if pj.Error != "" {
		fail("refused: " + pj.Error)
		return jr
	}
	if err != nil {
		fail("refused: " + err.Error())
		return jr
	}
	vars := workflow.StaticVars(set.For)
	jr.stopped = stoppedHere(t, pf, pj, w, vars)

	fetcher.reset()
	facts := release.JobFacts{
		Matrix:      len(pj.Matrix) > 0,
		PullRequest: !slices.Contains(pw.triggers, workflow.EventPush) && !slices.Contains(pw.triggers, workflow.EventWorkflowDispatch),
		OutputsOf:   handsOutputs(fsys, w, pj.Needs),
	}
	job, declaredIn, _, err := workflow.CompileJobPath(ctx, fsys, w, pj.Key, checkScope(t, pf, pj, w), workflow.Options{
		Actions: fsActions{fsys: fsys},
		// Every action is let through and recorded, and the machine's own
		// policy applied to the record below — so one refused action does not
		// hide the rest of the job, or the next refused action.
		Policy:       actions.Policy{Allowed: []string{"*/*"}, AllowUnisolated: cfg.Actions.AllowUnisolated},
		Fetcher:      fetcher,
		LabelAliases: cfg.LabelAliases,
		Vars:         vars,
		// A matrix job is compiled one leg at a time (A55): the leg the plan
		// made, exactly what a run of it would be given as run.matrix.
		Matrix: pj.Matrix,
		// What runs the job is the question, not whether this event would:
		// stoppedHere answers that, and the job's callers' if: too (A82).
		IgnoreJobIf: true,
		// What the plan made of its downloads, as a run works it out from
		// its commit (A84).
		ArtifactsFrom: func() []string {
			facts.ReadsArtifacts = true
			return pj.ArtifactsFrom
		},
	})
	checkActions(cfg, fetcher.seen(), rep, &jr, fail)
	if err != nil {
		fail("refused: " + err.Error())
		return jr
	}

	jr.labels, jr.unisolated = job.RunsOn, job.RequiresIsolation
	jr.runner, jr.carrier = checkRunner(cfg, job, rep, fail)
	if jr.carrier == "" {
		for _, l := range job.RunsOn {
			if to, ok := rep.aliases[l]; ok {
				if jr.aliases == nil {
					jr.aliases = map[string][]string{}
				}
				jr.aliases[l] = to
			}
		}
	}
	locked := cfg.NeedsRelease(t.slug, job.Environment)
	if locked {
		facts.Called = declaredIn != w
		checkReleased(cfg, job, facts, &jr, fail)
	}
	who := secrets.Reader{Repo: t.repoKey, Env: job.Environment, From: job.SecretsFrom, Released: locked}
	checkSecrets(ctx, cfg, inv, who, job, &jr)
	if t.local {
		checkOwnToken(ctx, inv, who, job, &jr)
	}
	checkJobVars(fsys, w, pj.Key, t, set, job.Environment, &jr)
	return jr
}

// checkReleased says what a job needs whose environment only its owner's
// release deploys to (A132), and gives it the runner that a release goes to.
func checkReleased(cfg *config.Config, job *registry.Job, facts release.JobFacts, jr *jobReport, fail func(string, ...string)) {
	needs := fmt.Sprintf("it deploys to %s, which this machine lets a job do only with its owner's release", job.Environment)
	if why := facts.NoRelease(); why != "" {
		fail(fmt.Sprintf("%s, and no release covers this job: %s", needs, why),
			"# deploy from a job in the triggered workflow's own file, started by a push or a dispatch,",
			"# with no matrix, and with no files or outputs of another job")
		return
	}
	jr.findings = append(jr.findings, finding{level: levelWarn, text: needs})
	if jr.runner == "" {
		return
	}
	i := slices.IndexFunc(cfg.Runners, func(r *config.Runner) bool {
		return r.Executor == config.ExecutorDocker && hasAllLabels(r.Labels, job.RunsOn)
	})
	if i < 0 {
		fail(fmt.Sprintf("a released job runs on a docker runner, and %s is none", jr.runner),
			"# give the job the labels of a docker runner in its runs-on")
		return
	}
	jr.runner, jr.carrier = cfg.Runners[i].Name, cfg.Runners[i].Name
}

// handsOutputs is the first of the jobs in needs, as they are planned, that
// declares outputs, or "".
func handsOutputs(fsys fs.FS, w *workflow.Workflow, needs []string) string {
	for _, name := range needs {
		in, key, err := workflow.CalledJob(fsys, w, name)
		if err != nil {
			continue
		}
		var outputs map[string]json.RawMessage
		if json.Unmarshal(in.Jobs[key].Outputs, &outputs) == nil && len(outputs) > 0 {
			return name
		}
	}
	return ""
}

// checkJobVars names the variables the job reads that no store here holds,
// for the job's environment, and whether one it reads only OpenVault holds
// (A97). The workflow's own warning, checkVars, reads the file's text; this
// reads the job.
func checkJobVars(fsys fs.FS, w *workflow.Workflow, key string, t checkTarget, set repovars.Set, env string, jr *jobReport) {
	if t.repo == nil {
		return
	}
	names, _ := workflow.JobVarReads(fsys, w, key)
	mine := repovars.Of(t.repo, nil)
	for _, name := range names {
		switch {
		case !set.Holds(name, env):
			jr.vars = append(jr.vars, name)
		case !mine.Holds(name, env):
			jr.fromVault = true
		}
	}
}

// stoppedHere reports whether the repository's variables keep this job from
// running, on every event the file was planned for. An if: can be false for
// an event no check tries, so one that reads no variable is never taken as
// this, and that one job still counts: the job a person would miss is worse
// than a line too many.
func stoppedHere(t checkTarget, pf *plannedFile, pj protocol.PlannedJob, w *workflow.Workflow, vars func(string) (map[string]string, error)) bool {
	if len(pf.all) == 0 {
		return false
	}
	for _, ev := range pf.all {
		one := *pf
		one.ev = ev
		if !workflow.VarsStopJob(w, pj.Key, checkScope(t, &one, pj, w), vars) {
			return false
		}
	}
	return true
}

// checkScope is what the job is compiled against: what a run of it would be
// given (internal/run's workflowScope), with every need succeeded.
func checkScope(t checkTarget, pf *plannedFile, pj protocol.PlannedJob, w *workflow.Workflow) expr.Scope {
	ev := pf.ev
	refName, refType := strings.TrimPrefix(ev.Ref, "refs/heads/"), "branch"
	if ev.Name == workflow.EventPullRequest {
		refName = strings.TrimPrefix(ev.Ref, "refs/pull/")
	}
	owner, _, _ := strings.Cut(t.slug, "/")
	payload := map[string]any{}
	_ = json.Unmarshal(ev.Payload, &payload)
	inputs := map[string]any{}
	for k, v := range pf.pw.Inputs {
		inputs[k] = v
	}
	needs := map[string]protocol.NeedResult{}
	for _, n := range pj.Needs {
		needs[n] = protocol.NeedResult{Result: "success"}
	}
	name := w.Name
	if name == "" {
		name = w.Path
	}
	baseRef, headRef := "", ""
	if ev.Name == workflow.EventPullRequest {
		baseRef, headRef = ev.BaseRef, ev.HeadRef
	}
	return expr.Scope{
		Contexts: map[string]expr.Value{
			"github": map[string]any{
				"repository": t.slug, "repository_owner": owner,
				"server_url": workflow.GitHubServerURL, "api_url": workflow.GitHubAPIURL,
				"graphql_url": workflow.GitHubGraphQLURL,
				"ref":         ev.Ref, "ref_name": refName, "ref_type": refType, "sha": ev.SHA,
				"job": pj.Key, "workflow": name, "event_name": ev.Name, "event": payload,
				"actor": ev.Actor, "triggering_actor": ev.Actor, "base_ref": baseRef, "head_ref": headRef,
				"run_id": "1", "run_number": float64(1), "run_attempt": float64(1), "workspace": t.workspace,
			},
			"inputs": inputs,
			"env":    map[string]any{},
			"vars":   map[string]any{},
			"needs":  workflow.NeedsContext(needs),
		},
		Status:       expr.StatusSuccess,
		WorkspaceDir: t.workspace,
	}
}

// fsActions reads a local action's metadata out of the repository — a
// checkout's os.Root, or a commit read without one — as the agent's own
// loader does inside a workspace.
type fsActions struct{ fsys fs.FS }

func (l fsActions) Load(dir string) (*workflow.Action, error) {
	clean := path.Clean(strings.TrimPrefix(dir, "./"))
	if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return nil, fmt.Errorf("uses: %s reaches outside the repository", dir)
	}
	for _, name := range []string{"action.yml", "action.yaml"} {
		data, err := fs.ReadFile(l.fsys, path.Join(clean, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return workflow.ParseAction(data, clean)
	}
	return nil, fmt.Errorf("uses: %s — no action.yml or action.yaml there", dir)
}

// stubFetcher answers every remote action with a placeholder JavaScript action
// and records the reference. The check is offline: what an action's own
// action.yml says is the next run's to discover, and whether this machine
// would fetch it at all is the policy's, applied to the record.
type stubFetcher struct {
	dir  string
	refs []actions.Ref
}

func newStubFetcher() (*stubFetcher, func(), error) {
	dir, err := os.MkdirTemp("", "latem-check-")
	if err != nil {
		return nil, nil, err
	}
	stub := "name: placeholder\nruns:\n  using: node20\n  main: index.js\n"
	if err := os.WriteFile(filepath.Join(dir, "action.yml"), []byte(stub), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return &stubFetcher{dir: dir}, func() { _ = os.RemoveAll(dir) }, nil
}

func (s *stubFetcher) Fetch(_ context.Context, r actions.Ref) (actions.Resolved, error) {
	s.refs = append(s.refs, r)
	sha := r.Ref
	if !r.Pinned() {
		sha = strings.Repeat("0", 40)
	}
	return actions.Resolved{Ref: r, SHA: sha, Dir: s.dir, Rel: "placeholder"}, nil
}

func (s *stubFetcher) reset() { s.refs = nil }

func (s *stubFetcher) seen() []actions.Ref { return slices.Clone(s.refs) }

// checkActions applies the machine's [actions] policy to what a job used.
func checkActions(cfg *config.Config, refs []actions.Ref, rep *checkReport, jr *jobReport, fail func(string, ...string)) {
	allow := actions.Policy{Allowed: cfg.Actions.Allowed}
	pinned := cfg.Actions.PinningRequired()
	done := map[string]bool{}
	for _, r := range refs {
		if done[r.String()] {
			continue
		}
		done[r.String()] = true
		if allow.Permits(r) != nil {
			fail(fmt.Sprintf("uses %s: %s is not in [actions] allowed", r, r.Slug()),
				fmt.Sprintf(`[actions] allowed += %q`, r.Slug()))
			if !slices.Contains(rep.allowed, r.Slug()) {
				rep.allowed = append(rep.allowed, r.Slug())
			}
			jr.notAllowed = append(jr.notAllowed, r.Slug())
		}
		if pinned && !r.Pinned() {
			jr.moving = append(jr.moving, r.String())
			fail(fmt.Sprintf("uses %s: %q is a tag or branch, and this machine runs actions pinned to a commit", r, r.Ref),
				fmt.Sprintf("pin it in the workflow: uses: %s@<the 40-character commit %s names>", strings.TrimSuffix(r.String(), "@"+r.Ref), r.Ref),
				"or accept moving refs on this machine: [actions] require_pinned = false")
		}
	}
}

// checkRunner is gate 13 for a compiled job: the first runner carrying its
// labels, and able to run its kind of steps (internal/run's selectRunner).
// It also returns where the job goes once [actions] allow_unisolated lets
// it: the runner that takes it, or the native one refusing it only for its
// remote actions.
func checkRunner(cfg *config.Config, job *registry.Job, rep *checkReport, fail func(string, ...string)) (takes, carries string) {
	needDocker := job.RequiredExecutor() == registry.ExecutorDocker
	var labelsOnly *config.Runner
	for _, r := range cfg.Runners {
		if !hasAllLabels(r.Labels, job.RunsOn) {
			continue
		}
		isolates := r.Executor == config.ExecutorDocker || r.Executor == config.ExecutorTart
		if (!needDocker || r.Executor == config.ExecutorDocker) && (!job.RequiresIsolation || isolates) {
			return r.Name, r.Name
		}
		if labelsOnly == nil {
			labelsOnly = r
		}
	}
	switch {
	case labelsOnly == nil:
		if !suggestAliases(cfg, job.RunsOn, rep, fail) {
			fail(fmt.Sprintf("no runner here carries all of %s", strings.Join(job.RunsOn, ", ")))
		}
		return "", ""
	case needDocker && labelsOnly.Executor != config.ExecutorDocker:
		// No setting makes a native runner run a container.
		fail(fmt.Sprintf("a docker:// step or a Docker action needs a docker runner, and %q is %s", labelsOnly.Name, labelsOnly.Executor))
		return "", ""
	default:
		fail(fmt.Sprintf("it uses remote actions, which run only on an isolating runner, and %q is %s",
			labelsOnly.Name, labelsOnly.Executor),
			"[actions] allow_unisolated = true   # runs them as you, with everything you can reach (A47)")
	}
	return "", labelsOnly.Name
}

// suggestAliases names the labels a compiled job asks for that no runner
// carries, with the alias that maps each onto this machine when the label says
// which platform it means. It reports whether it said anything.
//
// It reads the compiled labels, not the file's runs-on: since A55 runs-on may
// be an expression over the matrix, so a leg's labels exist only once it is
// compiled. A label the compiler produced itself — linux, macos or arm64 from a
// GitHub-hosted label, or a label some alias already maps onto — is a platform
// this machine lacks, which no alias supplies. Any other is a vendor's label
// as written, and an alias is the fix.
func suggestAliases(cfg *config.Config, compiled []string, rep *checkReport, fail func(string, ...string)) bool {
	have := map[string]bool{}
	for _, r := range cfg.Runners {
		for _, l := range r.Labels {
			have[l] = true
		}
	}
	produced := map[string]bool{"linux": true, "macos": true, "arm64": true}
	for _, targets := range cfg.LabelAliases {
		for _, l := range targets {
			produced[l] = true
		}
	}
	said := false
	for _, l := range compiled {
		switch {
		case have[l]:
			continue
		case produced[l]:
			fail(fmt.Sprintf("needs a runner labelled %q, and this machine has none — it is a job for another machine", l))
		default:
			target := aliasTarget(l, have)
			if target == nil {
				fail(fmt.Sprintf("runs-on %q: no runner here carries it, and nothing says which one should", l),
					fmt.Sprintf(`[label_aliases] %q = [<the labels of the runner that should take it>]`, l))
			} else {
				fail(fmt.Sprintf("runs-on %q: no runner here carries it", l),
					fmt.Sprintf(`[label_aliases] %q = %s`, l, tomlStringList(target)))
				rep.aliases[l] = target
			}
		}
		said = true
	}
	return said
}

// aliasTarget is the label a vendor's runs-on label means on this machine,
// when its name says: an ubuntu or linux label is this machine's linux
// runner, a macos one its macos runner. Anything else is the operator's call.
func aliasTarget(label string, have map[string]bool) []string {
	switch {
	case (strings.Contains(label, "ubuntu") || strings.Contains(label, "linux")) && have["linux"]:
		return []string{"linux"}
	case strings.Contains(label, "macos") && have["macos"]:
		return []string{"macos"}
	}
	return nil
}

// checkSecrets says what the job's run would find of its secrets here: it asks
// what the stores list as the run asks the stores (A131), and names each secret
// that has no value, or that the run would stop at.
func checkSecrets(
	ctx context.Context, cfg *config.Config, inv inventory, who secrets.Reader, job *registry.Job, jr *jobReport,
) {
	var notPassed []string
	// missing are the names as they are looked up last, and at where a value
	// for each would be stored.
	var missing []string
	at := map[string][]string{}
	refuse := func(name string, f finding) {
		jr.findings = append(jr.findings, f)
		jr.refused = append(jr.refused, readiness.Refusal{Name: name, Why: f.text, Fixes: f.fixes})
	}
	for _, name := range job.Secrets {
		// GITHUB_TOKEN is minted for a workflow's job by the control plane (A52).
		if name == workflow.TokenSecret && who.Repo != "" {
			continue
		}
		jr.asksVault = jr.asksVault || who.Repo != ""
		got, err := inv.find(ctx, who, name)
		switch {
		case err != nil:
			refuse(name, refusedSecret(name, err))
		case got.File && jr.runner != "" && !isNative(cfg, jr.runner):
			refuse(name, finding{level: levelFail, text: fmt.Sprintf(
				"this job is refused: %s is a vault file, which reaches a step only on a native runner, and %s is none",
				name, jr.runner), fixes: []string{"# give the job the labels of a native runner in its runs-on"}})
		case got.Held:
			jr.fromVault = jr.fromVault || inv.onlyInVault(ctx, who, name)
		case !who.Released && who.Passed(name) == "":
			notPassed = append(notPassed, name)
		default:
			// Most specific first, but what a caller passes is never its
			// environment's.
			for _, l := range who.Lookups(name) {
				if who.Released || l.Name == who.Passed(name) && (who.From == nil || len(l.Scope) < 2) {
					missing, at[l.Name] = append(missing, l.Name), l.Scope
					break
				}
			}
		}
	}
	if jr.asksVault && inv.openvaultErr != nil {
		jr.findings = append(jr.findings, finding{level: levelWarn,
			text:  fmt.Sprintf("%v; until it answers, this job fails at its secrets, and only the other stores' are counted", inv.openvaultErr),
			fixes: []string{vaultServiceFix(inv.openvaultErr)}})
	}
	if len(notPassed) > 0 {
		jr.findings = append(jr.findings, finding{level: levelWarn, text: "secrets the workflow calling this job " +
			"does not pass, which read as empty: " + strings.Join(notPassed, ", ")})
	}
	jr.secrets, jr.secretAt, jr.environment = missing, at, job.Environment
	if len(missing) == 0 {
		return
	}
	where := "on this machine"
	if job.Environment != "" {
		where = "for environment " + job.Environment
	}
	f := finding{level: levelFail, text: fmt.Sprintf("secrets with no value %s: %s", where, strings.Join(missing, ", "))}
	for _, n := range missing {
		f.fixes = append(f.fixes, secrets.SetFix(secrets.Lookup{Scope: at[n], Name: n}))
	}
	jr.findings = append(jr.findings, f)
}

// checkOwnToken says when a try stops at GITHUB_TOKEN. No control plane minted
// one for it, so it is a secret of this machine like any other (A76), and only
// one that is not there reads as empty.
func checkOwnToken(ctx context.Context, inv inventory, who secrets.Reader, job *registry.Job, jr *jobReport) {
	if !slices.Contains(job.Secrets, workflow.TokenSecret) {
		return
	}
	if _, err := inv.find(ctx, who, workflow.TokenSecret); err != nil {
		jr.findings = append(jr.findings, refusedSecret(workflow.TokenSecret, err))
	}
}

// refusedSecret is a job that stops at name with err.
func refusedSecret(name string, err error) finding {
	f := finding{level: levelFail, text: fmt.Sprintf("this job is refused at the secret %s: %v", name, err)}
	var unclear *secrets.UnclearNameError
	if errors.As(err, &unclear) {
		f.text = fmt.Sprintf("this job is refused: a value is stored as %s, which can be read as %s and as another secret",
			unclear.Stored, unclear.Asked.Name)
		if long := unclear.Asked.TooLong(); long != "" {
			f.text += ". Give it a shorter name in the workflow, because " + long
		}
		f.fixes = unclear.Fixes()
	}
	return f
}

// isNative reports whether the runner called name runs a job on the machine
// itself.
func isNative(cfg *config.Config, name string) bool {
	return slices.ContainsFunc(cfg.Runners, func(r *config.Runner) bool {
		return r.Name == name && r.Executor == config.ExecutorNative
	})
}

// varRef finds ${{ vars.NAME }} and vars['NAME'] in a workflow's text. A
// regular expression over the file rather than the compiled job: a var a
// condition reads matters as much as one a step does, and either reads as
// empty when unset.
var varRef = regexp.MustCompile(`\bvars\s*(?:\.\s*([A-Za-z_][A-Za-z0-9_]*)|\[\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]\s*\])`)

// checkVars names the vars a workflow reads that nothing here sets: neither
// OpenVault nor config.toml (A96).
func checkVars(t checkTarget, pw *parsedWorkflow, envs map[string]bool, vars repovars.Set, varsErr error) []finding {
	seen := map[string]bool{}
	var missing []string
	for _, m := range varRef.FindAllSubmatch(pw.data, -1) {
		name := string(m[1]) + string(m[2])
		if seen[name] {
			continue
		}
		seen[name] = true
		set := false
		for env := range envs {
			set = set || vars.Holds(name, env)
		}
		if !set {
			missing = append(missing, name)
		}
	}
	var out []finding
	if varsErr != nil && len(seen) > 0 {
		out = append(out, finding{level: levelWarn,
			text:  fmt.Sprintf("%v; until it answers, a job here that reads vars fails, and only config.toml's are counted", varsErr),
			fixes: []string{vaultServiceFix(varsErr)}})
	}
	if len(missing) == 0 {
		return out
	}
	sort.Strings(missing)
	f := finding{level: levelWarn, text: "vars with no value here, which read as empty: " + strings.Join(missing, ", ")}
	if t.repoKey != "" {
		for _, n := range missing {
			f.fixes = append(f.fixes, "latem vars set --repo "+t.repoKey+" "+n+" <value>")
		}
	}
	return append(out, f)
}

// applyWorkflowFixes writes the suggested aliases and allowlist entries.
// suggestedFixLines says what applyWorkflowFixes would add, without adding it.
func suggestedFixLines(rep checkReport) []string {
	var lines []string
	for _, l := range slices.Sorted(maps.Keys(rep.aliases)) {
		lines = append(lines, fmt.Sprintf("[label_aliases] %s = %s", tomlKey(l), tomlStringList(rep.aliases[l])))
	}
	for _, a := range rep.allowed {
		lines = append(lines, fmt.Sprintf("[actions] allowed += %q", a))
	}
	return lines
}

func applyWorkflowFixes(paths config.Paths, rep checkReport) ([]string, error) {
	var lines []string
	_, err := editConfigNow(paths, func(body string, now *config.Config) (string, error) {
		var err error
		for _, l := range slices.Sorted(maps.Keys(rep.aliases)) {
			if _, exists := now.LabelAliases[l]; exists {
				continue
			}
			literal := tomlStringList(rep.aliases[l])
			if body, err = setTableKey(body, []string{"label_aliases"}, []string{"label_aliases"}, l, literal); err != nil {
				return "", err
			}
			lines = append(lines, fmt.Sprintf("[label_aliases] %s = %s", tomlKey(l), literal))
		}
		if len(rep.allowed) > 0 {
			allowed := slices.Clone(now.Actions.Allowed)
			for _, a := range rep.allowed {
				if !slices.Contains(allowed, a) {
					allowed = append(allowed, a)
				}
			}
			literal := tomlStringList(allowed)
			if body, err = setTableKey(body, []string{"actions"}, []string{"actions"}, "allowed", literal); err != nil {
				return "", err
			}
			lines = append(lines, "[actions] allowed = "+literal)
		}
		return body, nil
	})
	return lines, err
}

func printCheckReport(w io.Writer, t checkTarget, rep checkReport, verbose bool) {
	st := newStyler(w)
	what := t.dir
	if t.fsys != nil {
		what = fmt.Sprintf("%s at %.12s", t.where, t.commit)
	}
	switch {
	case t.repoKey != "":
		what += fmt.Sprintf(" (repos.%s, %s)", t.repoKey, orDash(t.slug))
	case t.slug != "":
		what += fmt.Sprintf(" (%s — not in this machine's [repos.*]; `latem repo add %s` allows it)", t.slug, t.slug)
	default:
		what += " (not matched to a [repos.*] entry; --repo names one, for its vars and secrets)"
	}
	printf(w, "%s\n", st.heading("checking "+what))

	for _, wr := range rep.workflows {
		title := wr.file
		if wr.name != wr.file {
			title += "  " + strconv.Quote(wr.name)
		}
		printf(w, "\n%s\n", st.bold(title))
		switch {
		case len(wr.events) == 0 && wr.err != "":
			printf(w, "  %s %s\n", st.wrap(levelFail.color(), levelFail.marker()), wr.err)
			continue
		case len(wr.events) == 0:
			printf(w, "  %s\n", st.dim(fmt.Sprintf("not planned for a push to %s, a pull request, or a dispatch (on: %s)",
				t.branch, strings.Join(wr.triggers, ", "))))
			continue
		}
		if wr.err != "" {
			// Planned as broken: the planner puts a file it cannot read in
			// the plan, so that it becomes a failed check, not an absence.
			printf(w, "  %s %s\n", st.wrap(levelFail.color(), levelFail.marker()), wr.err)
			continue
		}
		printf(w, "  %s\n", st.dim("planned for: "+strings.Join(wr.events, ", ")))
		for _, f := range wr.findings {
			printFinding(w, st, "", f)
		}
		for _, j := range wr.jobs {
			lv := j.level()
			label := j.key
			switch {
			case strings.HasPrefix(j.name, j.key+" ("):
				label = j.name // a matrix leg, already named after its key (A55)
			case j.name != j.key:
				label += " (" + j.name + ")"
			}
			detail := ""
			if lv != levelFail && j.runner != "" {
				detail = st.dim("  runs on " + j.runner)
			}
			printf(w, "  %s %s%s\n", st.wrap(lv.color(), lv.marker()), label, detail)
			if j.needs != nil {
				printf(w, "         %s\n", st.dim("needs: "+needsLine(j.needs)))
				if verbose {
					printNeedsEvidence(w, st, "           ", j.needs)
				}
			}
			if len(j.artifactsFrom) > 0 {
				printf(w, "         %s\n", st.dim("artifacts from "+strings.Join(j.artifactsFrom, ", ")+
					": runs on the machine that ran them (A84)"))
			}
			for _, f := range j.findings {
				printFinding(w, st, "       ", f)
			}
		}
	}
	if k := kindsSummary(rep); k != "" {
		printf(w, "\nkinds of build: %s", k)
	}
	printf(w, "\n%d of %d jobs can run on this machine", rep.jobs()-rep.failed(), rep.jobs())
	if n := rep.broken(); n > 0 {
		printf(w, "; %d workflow file(s) could not be planned", n)
	}
	printf(w, "\n")
}

func printFinding(w io.Writer, st styler, indent string, f finding) {
	marker := "-"
	if f.level == levelWarn {
		marker = st.wrap(levelWarn.color(), "!")
	}
	text := strings.ReplaceAll(strings.TrimRight(f.text, "\n"), "\n", "\n"+indent+"    ")
	printf(w, "%s  %s %s\n", indent, marker, text)
	for _, fix := range f.fixes {
		printf(w, "%s      %s %s\n", indent, st.dim("fix:"), fix)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func hasAllLabels(have, want []string) bool {
	for _, l := range want {
		if !slices.Contains(have, l) {
			return false
		}
	}
	return true
}
