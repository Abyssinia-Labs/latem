//go:build integration

package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// Between them the two jobs have everything that a job on a Docker runner finds
// again: a cache and a warm workspace, and a workflow's cache and tool cache.
const leftoverJobs = `version: 1
caches:
  - name: kept
    path: /kept
jobs:
  build:
    runs_on: [test]
    timeout: 5m
    workspace: warm
    caches: [kept]
    steps:
      - run: |
          sh leave.sh cache /kept
          sh leave.sh workspace out
`

const leftoverWorkflow = `on: [push, pull_request]
jobs:
  check:
    runs-on: [test]
    steps:
      - uses: actions/cache@v4
        with:
          path: ~/.npm
          key: kept
      - shell: sh
        run: |
          sh leave.sh actions/cache ~/.npm
          sh leave.sh tool-cache "$RUNNER_TOOL_CACHE"
`

// leaveScript says what the last job left in a place, and leaves its own there.
const leaveScript = `mkdir -p "$2"
echo "found in $1: <$(cat "$2/left-by" 2>/dev/null)>"
echo "$LATEM_REF" > "$2/left-by"
`

// TestIntegration_ABranchFindsNothingOfAPullRequests is A130 on a real daemon.
//
// A pull request's code runs before anybody has read it, and a branch's jobs
// make what is shipped and may have secrets. So what the first leaves on a
// runner is never what the second starts from: each finds its own sort's, and
// nothing else. internal/run says which jobs share; this is that the volumes
// and workspaces they are then given are really different ones.
func TestIntegration_ABranchFindsNothingOfAPullRequests(t *testing.T) {
	const branch, pull = "refs/heads/main", "refs/pull/7/merge"
	// The volumes outlive the test, so the runner's name is new each time.
	runner := fmt.Sprintf("it%d", time.Now().UnixNano()%1e9)
	m := newMachine(t, machineOptions{
		jobs:        leftoverJobs,
		runner:      runner,
		allowedRefs: []string{"main", "refs/pull/*/merge"},
		files: map[string]string{
			".github/workflows/check.yml": leftoverWorkflow,
			".gitignore":                  "out/\n",
			"leave.sh":                    leaveScript,
		},
	})
	t.Cleanup(func() {
		volumes, err := execDocker(t, "volume", "ls", "-q", "--filter", "name="+runner)
		if err != nil {
			t.Errorf("listing the runner's volumes: %v\n%s", err, volumes)
		}
		for _, v := range strings.Fields(volumes) {
			if out, err := execDocker(t, "volume", "rm", "-f", v); err != nil {
				t.Errorf("removing %s: %v\n%s", v, err, out)
			}
		}
	})
	git(t, m.repo, "checkout", "-q", "--detach")
	git(t, m.repo, "commit", "-q", "--allow-empty", "-m", "a pull request")
	git(t, m.repo, "update-ref", pull, "HEAD")
	git(t, m.repo, "checkout", "-q", "main")

	for job, places := range map[string][]string{
		"build": {"cache", "workspace"},
		"check": {"actions/cache", "tool-cache"},
	} {
		// The second round is the control: without it, places that keep nothing
		// for anybody would pass.
		for i, run := range []struct{ ref, finds string }{
			{pull, ""}, {branch, ""}, {pull, pull}, {branch, branch},
		} {
			id := fmt.Sprintf("r%s%s%d", runner, job, i)
			m.submit(t, id, job, run.ref, nil)
			if r := m.terminal(t, id, 5*time.Minute); r.State != protocol.StateSucceeded {
				t.Fatalf("%s of %s finished %s (%s): %s\n--- log ---\n%s", job, run.ref, r.State, r.ErrorCode, r.ErrorMsg, m.log(id))
			}
			for _, place := range places {
				if want := fmt.Sprintf("found in %s: <%s>", place, run.finds); !strings.Contains(m.log(id), want) {
					t.Errorf("run %d of %s, of %s, doesn't say %q\n--- log ---\n%s", i+1, job, run.ref, want, m.log(id))
				}
			}
		}
	}
}
