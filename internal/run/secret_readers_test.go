package run

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// secretJob is one job of repository app as [secretJob.run] runs it.
type secretJob struct {
	env, name string
	// passes is the secrets: of the call to the workflow the job is in, "" for
	// a job of the workflow itself.
	passes string
	// yaml is a job of .latem/jobs.yaml.
	yaml bool
}

// run has the job run with p as the machine's stores, and gives what its step
// read.
func (j secretJob) run(t *testing.T, p secrets.Provider) (res Result, got string, ran bool) {
	t.Helper()
	h := newReleaseHarness(t, "native")
	h.cfg.Repos["app"].ReleaseRefs = nil
	h.provider = p
	if j.yaml {
		h.source.registry = "version: 1\njobs:\n  deploy:\n    runs_on: [linux]\n    secrets: [" + j.name + "]\n" +
			"    steps:\n      - run: ./x.sh\n"
		o := h.build()
		req := h.request("deploy")
		req.Ref = "main"
		res = h.run(o, req)
		if n := len(h.env.executed()); n > 0 {
			return res, h.env.runSpec().Env[j.name], true
		}
		return res, "", false
	}
	req := h.deploy("run1")
	req.Ref, req.Event.Ref = "refs/heads/main", "refs/heads/main"
	env := ""
	if j.env != "" {
		env = "    environment: " + j.env + "\n"
	}
	file := "on: [push]\njobs:\n  deploy:\n    runs-on: [linux]\n" + env +
		"    steps:\n      - run: ./x.sh\n        env: {GOT: \"${{ secrets." + j.name + " }}\"}\n"
	if j.passes != "" {
		h.writeWorkspaceFile(req.ID, ".github/workflows/called.yml",
			strings.Replace(file, "on: [push]", "on:\n  workflow_call:\n    secrets:\n      "+j.name+": {required: false}\n", 1))
		file = "on: [push]\njobs:\n  call:\n    uses: ./.github/workflows/called.yml\n    secrets: " + j.passes + "\n"
		req.Job = "call/deploy"
	}
	res = h.start(h.build(), req, file)
	if steps := h.env.executed(); len(steps) > 0 {
		return res, steps[0].Env["GOT"], true
	}
	return res, "", false
}

// reader is the job as `latem workflows check` asks about it.
func (j secretJob) reader() secrets.Reader {
	if j.yaml {
		return secrets.Reader{}
	}
	return secrets.Reader{Repo: "app", Env: j.env}
}

// A run is refused at a secret exactly when the machine's listing says that it
// will be, over stores and jobs picked at random. `latem workflows check` and
// `latem doctor` say what the listing says (cmd/latem has the test of that).
func TestTheCheckSaysWhatARunDoes(t *testing.T) {
	rnd := rand.New(rand.NewPCG(61, 131)) //nolint:gosec // a test's
	pick := func(from ...string) string { return from[rnd.IntN(len(from))] }
	stored := func() string {
		l := secrets.Lookup{Name: pick("KEY", "MY__KEY", "production__KEY")}
		switch rnd.IntN(3) {
		case 0:
			l.Scope = []string{"app"}
		case 1:
			l.Scope = []string{"app", pick("production", "prod-eu", "pro--duction", "MY")}
		}
		if rnd.IntN(2) == 0 {
			return secrets.ScopedName(l.Name, l.Scope...)
		}
		return l.String()
	}
	seen := map[string]int{}
	for i := range 120 {
		values := map[string]string{}
		for range rnd.IntN(9) {
			values[stored()] = "a value of a stored name"
		}
		var names []string
		for n := range values {
			names = append(names, n)
		}
		listed := secrets.NewIndex("file", names...)
		j := secretJob{env: pick("", "production", "prod_eu", "pro--duction"), name: pick("KEY", "MY__KEY", "production__KEY"), yaml: rnd.IntN(4) == 0}
		if j.yaml {
			j.env = ""
		}

		want, err := j.reader().Find(context.Background(), secrets.NewChain(listed), j.name)
		res, got, ran := j.run(t, secrets.NewChain(&fakeSecrets{values: values}))
		outcome := fmt.Sprintf("ended %s/%s, read %q", res.State, res.ErrorCode, got)
		switch {
		case err != nil:
			seen["refused"]++
			if ran || res.State != protocol.StateRejected || res.ErrorCode != protocol.ErrMissingSecret {
				t.Fatalf("round %d: %+v over %q %s; the check says %v", i, j, names, outcome, err)
			}
		case !want.Held:
			seen["no value"]++
			if got != "" || ran == j.yaml { // .latem/jobs.yaml asks for a value
				t.Fatalf("round %d: %+v over %q %s; the check says there is none", i, j, names, outcome)
			}
		default:
			seen["held"]++
			if !ran || got != "a value of a stored name" || res.State != protocol.StateSucceeded {
				t.Fatalf("round %d: %+v over %q %s; the check says it gets one", i, j, names, outcome)
			}
		}
	}
	for _, what := range []string{"refused", "no value", "held"} {
		if seen[what] < 10 {
			t.Errorf("only %v: this tests little", seen)
		}
	}
}

// A called workflow's job gets what its caller passes it, by the caller's name
// for it and in the caller's repository, and nothing by a stored name.
func TestACalledWorkflowsJobReadsWhatItIsPassedAndNoOthers(t *testing.T) {
	stored := []string{
		"app__OWN=of-app", "app__production__KEY=of-production", "app__staging__KEY=of-staging",
		"other__KEY=of-other", "other__production__KEY=of-others-production", "MACHINE=of-the-machine",
	}
	for _, tc := range []struct {
		what    string
		j       secretJob
		got     string
		refused string
	}{
		{"inherited", secretJob{name: "OWN", passes: "inherit"}, "of-app", ""},
		{"inherited, of the machine", secretJob{name: "MACHINE", passes: "inherit"}, "of-the-machine", ""},
		{"inherited, of its environment", secretJob{env: "production", name: "KEY", passes: "inherit"}, "of-production", ""},
		{"inherited, of no environment", secretJob{name: "KEY", passes: "inherit"}, "", ""},
		{"inherited, by another repository's stored name", secretJob{name: "other__KEY", passes: "inherit"}, "", "other__KEY"},
		{"inherited, by an environment's stored name", secretJob{name: "production__KEY", passes: "inherit"}, "", "app__production__KEY"},
		{"passed as another name", secretJob{name: "KEY", passes: "{KEY: \"${{ secrets.OWN }}\"}"}, "of-app", ""},
		{"passed by another repository's stored name", secretJob{name: "KEY", passes: "{KEY: \"${{ secrets.other__production__KEY }}\"}"}, "", "other__production__KEY"},
		{"passed another environment's, from its own", secretJob{env: "production", name: "GIVEN", passes: "{GIVEN: \"${{ secrets.staging__KEY }}\"}"}, "", "app__staging__KEY"},
		{"passed nothing", secretJob{name: "OWN", passes: "{}"}, "", ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			res, got, ran := tc.j.run(t, secretsEnv(t, stored...))
			if got != tc.got || ran == (tc.refused != "") {
				t.Errorf("read %q, ran %v (%s/%s %s)", got, ran, res.State, res.ErrorCode, res.ErrorMsg)
			}
			if tc.refused != "" && (res.ErrorCode != protocol.ErrMissingSecret || !strings.Contains(res.ErrorMsg, "--stored "+tc.refused)) {
				t.Errorf("ended %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
			}
		})
	}
}

// The other places on the machine that a job's value can come from: a file and
// a secret in the vault, a command, and a variable of the agent's environment.
// Each gives a job its own, and never another repository's or environment's.
func TestEveryStoreGivesAJobItsOwn(t *testing.T) {
	vault := &fileStore{
		partsStore: &partsStore{values: map[string]string{
			"app/prod-eu/KEY": "of-prod-eu", "other/KEY": "of-other", "other/production/KEY": "of-others-production",
		}},
		files: map[string]secrets.File{
			"app/prod-eu/UP_JKS": {Name: "up.jks", Data: secrets.Value("bytes")},
			"other/OTHER_JKS":    {Name: "other.jks", Data: secrets.Value("bytes")},
		},
	}
	echo := func(text string) string { return "/bin/echo -n " + text }
	commands, err := secrets.NewCommandProvider(map[string]string{
		"app__production__KEY": echo("of-production"), "other__KEY": echo("of-other"), "MY__CMD": echo("whose"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	env := secrets.NewEnvProvider([]string{
		"LATEM_SECRET_app__production__KEY=of-production", "LATEM_SECRET_other__KEY=of-other", "LATEM_SECRET_MY__CMD=whose",
	})
	for _, tc := range []struct {
		what    string
		p       secrets.Provider
		j       secretJob
		got     string
		refused bool
	}{
		{"vault", vault, secretJob{env: "prod-eu", name: "KEY"}, "of-prod-eu", false},
		{"vault, another spelling", vault, secretJob{env: "prod_eu", name: "KEY"}, "", false},
		{"vault, another's stored name", vault, secretJob{name: "other__KEY"}, "", false},
		{"vault, another's parts", vault, secretJob{env: "other", name: "KEY"}, "", false},
		{"vault, .latem/jobs.yaml", vault, secretJob{name: "KEY", yaml: true}, "", true},
		{"file, another environment", vault, secretJob{env: "production", name: "UP_JKS"}, "", false},
		{"file, another repository", vault, secretJob{name: "OTHER_JKS"}, "", false},
		{"command", commands, secretJob{env: "production", name: "KEY"}, "of-production", false},
		{"command, another environment", commands, secretJob{env: "staging", name: "KEY"}, "", false},
		{"command, another's stored name", commands, secretJob{name: "other__KEY"}, "", true},
		{"command, unclear", commands, secretJob{name: "MY__CMD"}, "", true},
		{"environment", env, secretJob{env: "production", name: "KEY"}, "of-production", false},
		{"environment, another's stored name", env, secretJob{name: "other__KEY"}, "", true},
		{"environment, .latem/jobs.yaml", env, secretJob{name: "app__production__KEY", yaml: true}, "", true},
		{"environment, unclear", env, secretJob{name: "MY__CMD"}, "", true},
	} {
		t.Run(tc.what, func(t *testing.T) {
			res, got, ran := tc.j.run(t, secrets.NewChain(tc.p))
			if got != tc.got || ran == tc.refused {
				t.Errorf("read %q, ran %v (%s/%s %s)", got, ran, res.State, res.ErrorCode, res.ErrorMsg)
			}
		})
	}
	// Its own file, as the path of a copy.
	res, got, _ := secretJob{env: "prod-eu", name: "UP_JKS"}.run(t, secrets.NewChain(vault))
	if res.State != protocol.StateSucceeded || filepath.Base(got) != "latem-secret-up.jks" {
		t.Errorf("its own file: %s (%s), %q", res.State, res.ErrorMsg, got)
	}
}

// A run that has no token of its own reads GITHUB_TOKEN as any other secret:
// its repository's, and never another one's.
func TestATokenOfTheMachineIsTheRepositorysOwn(t *testing.T) {
	const own, others = "ghp_ownOWNownOWNown0123456789", "ghp_otherOTHERother0123456789"
	for _, tc := range []struct {
		stored map[string]string
		got    string
	}{
		{map[string]string{"app__GITHUB_TOKEN": own, "other__GITHUB_TOKEN": others}, own},
		{map[string]string{"other__GITHUB_TOKEN": others}, ""},
	} {
		h := newHarness(t)
		h.source.registry = ""
		h.source.commits = map[string]bool{localSHA: false}
		h.secret.values = tc.stored
		o := h.build()
		req := localRequest(h, "web")
		r := h.queueLocal(req, localSHA)
		h.writeWorkspaceFile(req.ID, ".github/workflows/checks.yml", runWorkflowFile)
		res, err := o.Execute(t.Context(), r)
		if err != nil || res.State != protocol.StateSucceeded {
			t.Fatalf("%v, %s/%s: %s", err, res.State, res.ErrorCode, res.ErrorMsg)
		}
		if got := h.env.executed()[0].Env["TOKEN"]; got != tc.got {
			t.Errorf("over %d names it read %q, want %q", len(tc.stored), got, tc.got)
		}
	}
}

// Variables have a repository and an environment to be under, in config.toml
// and in the vault, and are read by those.
func TestAVariableIsTheRepositorysAndTheEnvironmentsOwn(t *testing.T) {
	vault := &fakeVault{vars: map[string]secrets.Variables{
		"app":   {"prod-eu": {"REGION": "of-prod-eu"}},
		"other": {"": {"ACCOUNT": "of-other"}, "production": {"REGION": "of-others-production"}},
	}}
	for _, on := range []bool{true, false} {
		h := vaultHarness(t, vault, on)
		h.cfg.Repos["app"].Vars = nil
		h.cfg.Repos["app"].Environments = map[string]config.RepoEnvironment{"prod_eu": {Vars: map[string]string{"REGION": "of-prod_eu"}}}
		h.cfg.Repos["other"] = &config.Repo{URL: "https://example.invalid/other.git", AllowedRefs: []string{"main"},
			Vars: map[string]string{"ACCOUNT": "of-other"}}
		res := h.executeWorkflow(t, h.build(), "deploy.yml", varsDeploy)
		if res.State != protocol.StateSucceeded {
			t.Fatalf("got %s/%s (%s)", res.State, res.ErrorCode, res.ErrorMsg)
		}
		if env := h.env.executed()[0].Env; env["GHA_EXPR_1"] != "" || env["GHA_EXPR_2"] != "" {
			t.Errorf("vault %v: vars.ACCOUNT = %q, vars.REGION = %q; app has neither for production", on, env["GHA_EXPR_1"], env["GHA_EXPR_2"])
		}
	}
}
