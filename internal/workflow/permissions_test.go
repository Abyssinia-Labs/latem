package workflow

import (
	"maps"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A121: the machine decides whether a job may ask for an identity token from
// the job's permissions, so the compiler's answer must be the plan's — the
// one the control plane holds and checks again — for every job, called
// workflows' included.
func TestCompiledPermissionsAreThePlans(t *testing.T) {
	deploy, err := Parse([]byte(calls["deploy.yml"]), Dir+"/deploy.yml")
	if err != nil {
		t.Fatal(err)
	}
	ok := protocol.NeedResult{Result: protocol.NeedSuccess, Outputs: map[string]string{
		"sha": "abc123", "version": "1.2.3", "publish": "true",
	}}
	needs := map[string]protocol.NeedResult{
		"convex": ok, "cli/plan": ok, "cli/package/pack": ok, "cli/publish": ok,
	}
	compiled := 0
	for _, pj := range dispatchDeploy(t, calls, PlanOptions{}) {
		job, _, _, err := CompileJobPath(t.Context(), fleetFS(calls), deploy, pj.Key,
			runScope(needs, map[string]any{"ref": ""}), Options{})
		if err != nil {
			t.Fatalf("%s: %v", pj.Key, err)
		}
		if job.Skip {
			continue
		}
		compiled++
		if !maps.Equal(job.Permissions, pj.Permissions) {
			t.Errorf("%s: compiled with %v, planned with %v", pj.Key, job.Permissions, pj.Permissions)
		}
	}
	if compiled < 3 {
		t.Fatalf("only %d job(s) compiled; the comparison saw too little", compiled)
	}
}

func TestAJobsPermissionsAreItsOwnElseItsWorkflowsElseTheRestrictedDefault(t *testing.T) {
	for name, c := range map[string]struct {
		workflow, job string
		want          map[string]string
	}{
		"its own":            {"permissions: read-all\n", "    permissions:\n      id-token: write\n", map[string]string{"id-token": "write"}},
		"its workflow's":     {"permissions:\n  id-token: write\n", "", map[string]string{"id-token": "write"}},
		"write-all":          {"permissions: write-all\n", "", nil},
		"the default":        {"", "", map[string]string{"contents": "read", "packages": "read"}},
		"none, by {}":        {"permissions: {}\n", "", map[string]string{}},
		"none, by a mistake": {"permissions:\n  id-token: sometimes\n", "", map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			w := parse(t, c.workflow+"jobs:\n  b:\n    runs-on: [linux]\n"+c.job+"    steps:\n      - run: make\n")
			job, err := Compile(t.Context(), w, "b", testScope())
			if err != nil {
				t.Fatal(err)
			}
			if c.want == nil {
				if job.Permissions["id-token"] != "write" || job.Permissions["contents"] != "write" {
					t.Errorf("write-all gave %v", job.Permissions)
				}
				return
			}
			if !maps.Equal(job.Permissions, c.want) {
				t.Errorf("permissions = %v, want %v", job.Permissions, c.want)
			}
		})
	}
}

// id-token is honoured now (A121), so it is not called unenforced; every
// other scope still is.
func TestIDTokenIsNotNotedAsUnenforced(t *testing.T) {
	notes := func(block string) string {
		w := parse(t, block+"jobs:\n  b:\n    runs-on: [linux]\n    steps:\n      - run: make\n")
		job, err := Compile(t.Context(), w, "b", testScope())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(job.Notes, "\n")
	}
	if got := notes("permissions:\n  id-token: write\n"); strings.Contains(got, "permissions:") {
		t.Errorf("id-token alone is noted: %q", got)
	}
	for _, block := range []string{
		"permissions:\n  id-token: write\n  contents: read\n",
		"permissions: write-all\n",
		"permissions:\n  contents: write\n",
	} {
		if got := notes(block); !strings.Contains(got, "permissions: is not enforced") {
			t.Errorf("%q is not noted: %q", block, got)
		}
	}
}
