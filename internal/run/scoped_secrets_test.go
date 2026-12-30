package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/secrets"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// secretsEnv is the chain a run reads, over a real secrets.env.
func secretsEnv(t *testing.T, lines ...string) secrets.Provider {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secrets.env")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return secrets.NewChain(secrets.NewFileProvider(path))
}

// readSecret runs a trusted branch's workflow job of repository app, in env,
// with one step that reads secrets.<name>, and returns how it ended and what
// the step got. ran is whether there was a step.
func readSecret(t *testing.T, env, name string, lines ...string) (res Result, got string, ran bool) {
	t.Helper()
	h := newReleaseHarness(t, "docker")
	h.provider = secretsEnv(t, lines...)
	req := h.deploy("run1")
	req.Ref, req.Event.Ref = "refs/heads/main", "refs/heads/main"
	job := ""
	if env != "" {
		job = "    environment: " + env + "\n"
	}
	res = h.start(h.build(), req, "on: [push]\njobs:\n  deploy:\n    runs-on: [linux]\n"+job+
		"    steps:\n      - run: ./x.sh\n        env: {GOT: \"${{ secrets."+name+" }}\"}\n")
	if steps := h.env.executed(); len(steps) > 0 {
		return res, steps[0].Env["GOT"], true
	}
	return res, "", false
}

// A job's secret is looked up by repository, environment and name, and a name
// that a flat store holds for one of them is never read as another's (LAT-61).
func TestSecretsAreReadByTheirPartsAndNeverAsAnothers(t *testing.T) {
	for _, tc := range []struct{ what, env, name, stored string }{
		{"the stored name of this repository's environment", "", "app__production__KEY", "app__production__KEY"},
		{"the same, from another environment", "staging", "app__production__KEY", "app__production__KEY"},
		{"the stored name of another repository's environment", "", "other__production__KEY", "other__production__KEY"},
		{"the stored name of another repository", "", "other__KEY", "other__KEY"},
		{"an environment and a name, in the repository's scope", "", "production__KEY", "app__production__KEY"},
		{"a name with two underscores, for the whole machine", "", "MY__KEY", "MY__KEY"},
		{"a name with two underscores, in its environment", "production", "MY__KEY", "app__production__MY__KEY"},
		{"a name that starts with one, in its environment", "production", "_KEY", "app__production___KEY"},
		{"an environment with two underscores", "pro__duction", "KEY", "app__pro__duction__KEY"},
		{"an environment with two hyphens", "pro--duction", "KEY", "app__pro__duction__KEY"},
		{"an environment that ends in one", "production_", "KEY", "app__production___KEY"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			res, got, ran := readSecret(t, tc.env, tc.name, tc.stored+"=the-value-of-another")
			if ran || got != "" {
				t.Fatalf("a step ran, and read %q", got)
			}
			if res.State != protocol.StateRejected || res.ErrorCode != protocol.ErrMissingSecret {
				t.Errorf("ended %s/%s (%s), want rejected/E_MISSING_SECRET", res.State, res.ErrorCode, res.ErrorMsg)
			}
			if !strings.Contains(res.ErrorMsg, "latem secrets rename --stored "+tc.stored) {
				t.Errorf("the error does not say how to rename it: %s", res.ErrorMsg)
			}
			if strings.Contains(res.ErrorMsg, "the-value-of-another") {
				t.Errorf("the error has the value in it: %s", res.ErrorMsg)
			}
		})
	}
}

// What is stored for a job goes on being read by it.
func TestSecretsStoredBeforeAreStillReadByTheirJobs(t *testing.T) {
	for _, tc := range []struct{ what, env, name, stored string }{
		{"environment", "production", "KEY", "app__production__KEY"},
		{"environment with a hyphen", "prod-eu", "KEY", "app__prod_eu__KEY"},
		{"environment with an underscore, which is the same one", "prod_eu", "KEY", "app__prod_eu__KEY"},
		{"repository", "production", "KEY", "app__KEY"},
		{"machine", "production", "KEY", "KEY"},
		{"machine, starting with an underscore", "", "_KEY", "_KEY"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			res, got, _ := readSecret(t, tc.env, tc.name, tc.stored+"=its-own-value")
			if res.State != protocol.StateSucceeded || got != "its-own-value" {
				t.Errorf("ended %s (%s) and read %q", res.State, res.ErrorMsg, got)
			}
		})
	}
}

// A name nothing is stored under still reads as empty, as on GitHub (A50).
func TestASecretWithTwoUnderscoresThatIsNotStoredReadsAsEmpty(t *testing.T) {
	res, got, ran := readSecret(t, "production", "MY__KEY", "OTHER=value-of-other")
	if res.State != protocol.StateSucceeded || !ran || got != "" {
		t.Errorf("ended %s (%s), ran=%v, read %q", res.State, res.ErrorMsg, ran, got)
	}
}

// A .latem/jobs.yaml job has no environment, and reads what is stored for the
// whole machine.
func TestAJobsYAMLJobReadsNoRepositorysOrEnvironmentsSecret(t *testing.T) {
	for _, name := range []string{"app__production__KEY", "app__KEY", "other__production__KEY"} {
		t.Run(name, func(t *testing.T) {
			h := newReleaseHarness(t, "docker")
			h.provider = secretsEnv(t, name+"=the-value-of-another")
			h.source.registry = "version: 1\njobs:\n  peek:\n    runs_on: [linux]\n    secrets: [" + name + "]\n" +
				"    steps:\n      - run: ./x.sh\n"
			o := h.build()
			req := h.request("peek")
			req.Ref = "main"
			res := h.run(o, req)
			if n := len(h.env.executed()); n > 0 {
				t.Fatalf("%d steps ran, with %v", n, h.env.runSpec().Secrets)
			}
			if res.State != protocol.StateRejected || res.ErrorCode != protocol.ErrMissingSecret ||
				!strings.Contains(res.ErrorMsg, "latem secrets rename --stored "+name) {
				t.Errorf("ended %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
			}
		})
	}
}
