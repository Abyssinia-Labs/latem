package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/internal/source"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// resolveSecrets is the second half of gate 15: the names came out of the
// registry, the values come out of the §15 chain.
//
// Failure is not uniform, and amendment A16 is why. A name nobody configured
// is E_MISSING_SECRET — rejected, non-retryable, someone has to go and set it.
// A backend that is unusable is E_SECRET_BACKEND — failed, retryable — because
// the common instance is a Mac whose keychain is locked after a reboot,
// which resolves without anyone editing a commit. internal/secrets already
// tells the two apart, so this only has to not flatten them.
func (x *execution) resolveSecrets(ctx context.Context) (outcome, bool) {
	// The token is registered before anything else, whether or not the job
	// reads it: a step that finds it some other way still cannot print it
	// (A52, INV-4).
	if x.req.Token != "" && x.red != nil {
		x.red.Register([]byte(x.req.Token))
	}
	if x.req.FetchToken != "" && x.red != nil {
		for _, form := range source.CredentialSecrets(x.req.FetchToken) {
			x.red.Register([]byte(form))
		}
	}
	names := x.resolved.Secrets
	if len(names) == 0 {
		return outcome{}, true
	}
	// holdPullRequest parked such a run already. The same rule stands here,
	// where the values are read, so that no path to this line — a gate moved,
	// a new kind of run — resolves a pull request's secrets unapproved (A85).
	// Every store is behind it, whichever would have answered.
	if x.isPullRequest() && !x.approvedHere() && len(x.machineSecrets()) > 0 {
		return fail(errors.New("a pull request's secrets are resolved only for a commit approved on this machine"),
			protocol.ErrSecretBackend), false
	}
	if x.workflow != nil {
		return x.resolveWorkflowSecrets(ctx, names)
	}
	if x.o.secrets == nil {
		return fail(errors.New("no secret provider is configured on this machine"),
			protocol.ErrSecretBackend), false
	}

	set, err := secrets.ResolveAll(ctx, x.o.secrets, x.red, names)
	if err != nil {
		return secretOutcome(err), false
	}
	x.sec = set

	// Every value is registered with the redactor before this returns — that
	// is a property of secrets.Set's type, not a rule anyone has to remember
	// — so warnings can be surfaced without them leaking. §16 requires a warn
	// on a short value naming the secret and never the value.
	for _, w := range set.Warnings() {
		x.note("secret %s", w)
	}
	x.note("resolved %d secret(s): %v", set.Len(), set.Names())
	return outcome{}, true
}

// resolveWorkflowSecrets is resolveSecrets for a job compiled from a
// workflow (A50).
//
// Two differences, both GitHub's. A name is looked up under the job's
// environment and repository before the machine-wide name, so two
// repositories on one machine can each have their own CLOUDFLARE_API_TOKEN.
// And a name that resolves nowhere is not E_MISSING_SECRET: it reads as the
// empty string, which a workflow testing whether `secrets.X` is empty relies
// on, and the log names it so that an unset secret is never a mystery. A
// backend that cannot answer still fails the run, as it does for jobs.yaml.
func (x *execution) resolveWorkflowSecrets(ctx context.Context, names []string) (outcome, bool) {
	// The job's token is GITHUB_TOKEN when it has one (A52), and is never
	// looked up on the machine. One a restart lost falls back to the
	// machine's GITHUB_TOKEN, if it has one, and the log says which.
	if slices.Contains(names, workflow.TokenSecret) {
		switch {
		case x.req.Token != "":
			names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == workflow.TokenSecret })
		case x.run.IsLocal():
			// latem try borrows no one's token, and no control plane minted
			// one (A76): it is the machine's secret, scoped as any other.
			x.note("a try has no GitHub token, since no control plane minted one, so GITHUB_TOKEN is this "+
				"machine's secret of that name, if it has one (`latem secrets set --repo %s GITHUB_TOKEN`)", x.req.Repo)
		case x.isWorkflowRun():
			x.note("this job's GitHub token is not held — the agent restarted after the job arrived, or none was " +
				"sent — so GITHUB_TOKEN is this machine's secret of that name, if it has one")
		}
	}
	lookup := x.secretLookup()
	set, missing, err := secrets.ResolveAs(ctx, x.o.secrets, x.red, names, lookup)
	if err != nil {
		return secretOutcome(err), false
	}
	// A file reaches a step as a copy in the job's temporary directory, which
	// only the native executor keeps to the job's user: docker's is readable by
	// every user in its container (A88). Refused before anything starts.
	if files := fileSecrets(set); len(files) > 0 && executorName(x.runner) != "native" {
		set.Zero()
		return fail(fmt.Errorf("%s %s a vault file, which reaches a step only on a native runner: "+
			"the %s executor's temporary files are readable by every user in its container",
			strings.Join(files, ", "), plural(len(files), "is", "are"), executorName(x.runner)),
			protocol.ErrMissingSecret), false
	}
	x.sec = set
	for _, w := range set.Warnings() {
		x.note("secret %s", w)
	}
	from := x.resolved.Job.SecretsFrom
	for _, name := range missing {
		tried := strings.Join(secrets.LookupNames(lookup(name)), ", ")
		switch {
		case from != nil && from[strings.ToUpper(name)] == "" && tried == "":
			x.note("secret %s is not passed to this job by the workflow calling it; it reads as empty, as on GitHub", name)
		case from != nil && from[strings.ToUpper(name)] == "":
			x.note("secret %s is not passed to this job by the workflow calling it, nor set for its environment "+
				"(looked for %s); it reads as empty, as on GitHub", name, tried)
		default:
			x.note("secret %s is not set on this machine (looked for %s); it reads as empty, as on GitHub", name, tried)
		}
	}
	if set.Len() > 0 {
		x.note("resolved %d secret(s): %v", set.Len(), set.Names())
	}
	return outcome{}, true
}

// fileSecrets is the names in set that resolved to files (A88).
func fileSecrets(set *secrets.Set) []string {
	var out []string
	for _, name := range set.Names() {
		if _, ok := set.FileName(name); ok {
			out = append(out, name)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// putSecretFiles writes each secret that is a file into the job's temporary
// directory, once its environment is up and before its first step, and keeps
// where (A88). Each copy is the job user's alone, under the file's own name
// after a prefix that keeps it apart from the checkout's files, and goes when
// the environment does.
func (x *execution) putSecretFiles(ctx context.Context) error {
	if x.sec == nil {
		return nil
	}
	written := map[string]bool{}
	for _, name := range fileSecrets(x.sec) {
		file, _ := x.sec.FileName(name)
		temp := "latem-secret-" + file
		if written[temp] {
			// Two names read files of the same name, which a called
			// workflow's mapping can do.
			temp = "latem-secret-" + name + "-" + file
		}
		written[temp] = true
		data, _ := x.sec.Value(name)
		path, err := x.env.PutTemp(ctx, temp, data)
		if err != nil {
			return fmt.Errorf("writing secret %s, a vault file: %w", name, err)
		}
		if x.secretPaths == nil {
			x.secretPaths = map[string]string{}
		}
		x.secretPaths[name] = path
	}
	if len(x.secretPaths) > 0 {
		x.note("wrote %d file secret(s) into the job's temporary directory: %v",
			len(x.secretPaths), slices.Sorted(maps.Keys(x.secretPaths)))
	}
	return nil
}

// secretLookup is the names a workflow job's secret is looked up as, most
// specific first (A50): under its environment and repository, its repository,
// then the machine's. A called workflow's job (A82) reads its own
// environment's secrets as its own, as on GitHub, and every other one as the
// name its callers passed it as, without the environment, which a caller never
// has; one no caller passed is looked up as nothing.
//
// The scope is kept as its parts, not flattened, so that OpenVault can read
// the repository's own collection (A86).
func (x *execution) secretLookup() func(name string) []secrets.Lookup {
	repo, env, from := x.req.Repo, x.resolved.Job.Environment, x.resolved.Job.SecretsFrom
	return func(name string) []secrets.Lookup {
		var out []secrets.Lookup
		if env != "" {
			out = append(out, secrets.Lookup{Scope: []string{repo, env}, Name: name})
		}
		if from != nil {
			if name = from[strings.ToUpper(name)]; name == "" {
				return out
			}
		}
		return append(out, secrets.Lookup{Scope: []string{repo}, Name: name}, secrets.Lookup{Name: name})
	}
}

// checkDisk is gate 17: the selected runner's own floor.
//
// Gate 5 could only enforce the weakest floor on the machine, because the
// runner is not chosen until gate 13. Checking twice costs one statfs and
// prevents both a false rejection — a docker job refused against the Tart
// runner's 150 GB — and a build that dies at 80% with a full disk.
func (x *execution) checkDisk(ctx context.Context) error {
	if x.o.caches == nil || x.runner == nil || x.runner.MinFreeGB <= 0 {
		return nil
	}
	free, err := x.o.caches.FreeGB(ctx)
	if err != nil {
		// Not being able to measure is not the same as being full. Gate 5 has
		// already passed against the weakest floor; refusing here on an
		// unanswerable question would fail builds on a healthy machine.
		x.note("could not measure free disk for runner %q: %v", x.runner.Name, err)
		return nil
	}
	if free < x.runner.MinFreeGB {
		return &cache.Error{
			Code: protocol.ErrDisk,
			Msg: fmt.Sprintf("runner %q needs %.1f GB free, %.1f GB available",
				x.runner.Name, x.runner.MinFreeGB, free),
		}
	}
	return nil
}

// acquireCaches is gate 18.
//
// The mount target comes from the registry's caches[].path and travels with
// the request (amendment A11). A cache manager cannot read jobs.yaml, and
// draft 02's name-only Acquire returned mounts with an empty target — silent
// at every layer, and the only symptom is a build that stays cold forever.
func (x *execution) acquireCaches(ctx context.Context) ([]executor.CacheMount, error) {
	if len(x.resolved.Caches) == 0 {
		return nil, nil
	}
	if x.o.caches == nil {
		return nil, &cache.Error{
			Code: protocol.ErrCache,
			Msg:  "no cache manager is configured on this machine",
		}
	}

	reqs := make([]cache.Request, 0, len(x.resolved.Caches))
	names := make([]string, 0, len(x.resolved.Caches))
	for _, c := range x.resolved.Caches {
		reqs = append(reqs, cache.Request{Name: c.Name, Target: c.Path, Lock: cache.LockMode(c.Lock)})
		names = append(names, c.Name)
	}

	// The run's id is the holder: since A117 several runs can hold one
	// cache, and the release below must drop this run's hold and no other's.
	holder := x.run.ID
	mounts, err := x.o.caches.Acquire(ctx, x.runner.Name, holder, reqs)
	// The release is registered even when Acquire failed: §14 documents
	// Release as idempotent and safe after a failed Acquire precisely because
	// a partial acquisition leaves locks held, and the caller cannot tell how
	// far it got.
	runner := x.runner.Name
	x.onTeardown("caches "+fmt.Sprint(names), func(tctx context.Context) error {
		return x.o.caches.Release(tctx, runner, holder, names)
	})
	if err != nil {
		return nil, err
	}
	x.note("mounted %d cache(s): %s", len(mounts), describeCaches(x.resolved.Caches))
	return mounts, nil
}

// prepareEnv assembles the run environment and provisions the executor.
func (x *execution) prepareEnv(ctx context.Context, mounts []executor.CacheMount) error {
	if x.runner.Executor == nil {
		return fmt.Errorf("runner %q has no executor", x.runner.Name)
	}

	image := x.resolved.Image
	if image == "" {
		image = x.runner.DefaultImage
	}

	// The action cache, if this machine has one. Created rather than assumed:
	// docker binds it into the container, and a bind of a path that is not
	// there fails the run rather than the fetch (A42 phase 5). An empty
	// directory costs nothing on a machine that never fetched an action.
	actionsDir, err := x.actionsDir()
	if err != nil {
		return err
	}

	spec := executor.Spec{
		RunID:       x.run.ID,
		PathPrepend: x.projectTools(),
		Workspace:   x.ws.Path,
		Image:       image,
		Env:         x.buildEnv(),
		Secrets:     x.secretNames(),
		Caches:      mounts,
		ActionsDir:  actionsDir,
		ToolCache:   x.toolCache(),
		Event:       x.eventJSON(),
		Labels: map[string]string{
			"latem.run-id": x.run.ID,
			"latem.repo":   x.run.Repo,
			"latem.job":    x.resolved.JobName,
		},
		Resources: x.runner.Resources,
	}

	env, err := x.runner.Executor.Prepare(ctx, spec)
	if err != nil {
		return err
	}
	x.env = env
	x.onTeardown("environment", env.Close)
	return nil
}

// projectTools are the folders of the exact versions this run's repository
// pins (A125), for a runner whose steps run on the host. One that is not
// there is said in the run's log rather than failing it: the job may well do
// with the machine's own, and its error says more than this could.
func (x *execution) projectTools() []string {
	cfg := x.o.config()
	if x.o.cfg == nil || cfg == nil || x.runner.Executor.Name() != "native" {
		return nil
	}
	repo := cfg.Repos[x.run.Repo]
	if repo == nil {
		return nil
	}
	store := toolstore.Store{Dir: x.o.cfg.Paths.Tools}
	var dirs, names []string
	for _, name := range repo.Tools {
		c, err := tools.Parse(name)
		if err != nil {
			continue // config refused it when it loaded
		}
		bin, there := store.Bin(c)
		if !there {
			x.note("%s, which config.toml gives this repository, is not on this machine; `latem setup apply %s` puts it there", c.Title(), name)
			continue
		}
		store.Used(c) // or the daily pass takes it for unused (A124)
		dirs, names = append(dirs, bin), append(names, c.Title())
	}
	if len(names) > 0 {
		x.note("this repository's own versions: %s", strings.Join(names, ", "))
	}
	return dirs
}

// actionsDir is the host directory holding fetched actions, created if needed.
func (x *execution) actionsDir() (string, error) {
	if x.o.cfg == nil || x.o.cfg.Paths.Actions == "" {
		return "", nil
	}
	dir := x.o.cfg.Paths.Actions
	if err := os.MkdirAll(dir, actionsDirMode); err != nil {
		return "", &registry.Error{
			Code: protocol.ErrExecutor,
			Msg:  "preparing the action cache",
			Err:  err,
		}
	}
	return dir, nil
}

// actionsDirMode is tight because the directory holds code that is about to
// run, and matches internal/workflow/actions' own.
const actionsDirMode = 0o700

// describeCaches names each cache for the log, with its lock when it is shared
// (A117): a run that waited for a cache, or did not, is explained by it.
func describeCaches(caches []registry.CacheDecl) string {
	parts := make([]string, 0, len(caches))
	for _, c := range caches {
		if c.Lock == registry.CacheLockShared {
			parts = append(parts, c.Name+" (shared)")
			continue
		}
		parts = append(parts, c.Name)
	}
	return "[" + strings.Join(parts, " ") + "]"
}
