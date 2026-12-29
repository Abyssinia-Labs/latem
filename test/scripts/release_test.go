package scripts

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The scripts release.yml and release-mac.yml share (scripts/release). A
// release is signed on what they say, and the two halves run on two machines
// that never meet, so what one posts and the other reads is tested as one.

const relCommit = "2e37d2d8fa9c96293dcf2a2dde163d04527b7e2d"

type releaseBench struct {
	t      *testing.T
	dir    string
	checks string // the check runs "GitHub" has, one JSON object a line
}

// newReleaseBench puts a curl and a gh on PATH that keep check runs in a file.
// gh applies the script's own --jq with jq, so the filter is under test too.
func newReleaseBench(t *testing.T) *releaseBench {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "shasum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	b := &releaseBench{t: t, dir: t.TempDir()}
	b.checks = filepath.Join(b.dir, "checks.jsonl")
	b.write("checks.jsonl", "")
	b.write("curl", `#!/usr/bin/env bash
set -euo pipefail
grep -q 'Bearer the-token' || exit 22   # the -K - config, on stdin
for a in "$@"; do case "$a" in *the-token*) echo "token in argv" >&2; exit 1;; esac; done
while [ $# -gt 0 ]; do [ "$1" = -d ] && body=$2; shift; done
# A curl that exits 0 whatever it was told, as macOS 27's does with --retry.
[ -z "${GITHUB_SAYS:-}" ] || { printf %s "$GITHUB_SAYS"; exit 0; }
n=$(wc -l < "$CHECKS" | tr -d ' ')
jq -c --argjson id "$n" '. + {id: $id, app: {id: 5520242}}' <<<"$body" >> "$CHECKS"
printf 201
`)
	b.write("gh", `#!/usr/bin/env bash
set -euo pipefail
[ -z "${GH_FAILS:-}" ] || { echo "HTTP 502" >&2; exit 1; }
while [ $# -gt 0 ]; do
  case "$1" in
    */check-runs) commit=${1%/check-runs}; commit=${commit##*/} ;;
    check_name=*) name=${1#check_name=} ;;
    --jq) q=$2 ;;
  esac
  shift
done
jq -s --arg n "$name" --arg c "$commit" \
  '{check_runs: map(select(.name == $n and .head_sha == $c))}' "$CHECKS" | jq -r "$q"
`)
	return b
}

func (b *releaseBench) write(name, content string) string {
	b.t.Helper()
	path := filepath.Join(b.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // a script has to be executable
		b.t.Fatal(err)
	}
	return path
}

func (b *releaseBench) run(script string, env []string, args ...string) (string, error) {
	b.t.Helper()
	cmd := exec.Command(filepath.Join(moduleRoot(b.t), "scripts", "release", script), args...) //nolint:gosec // this repository's own script
	cmd.Env = append([]string{
		"PATH=" + b.dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"CHECKS=" + b.checks,
		"GITHUB_REPOSITORY=Abyssinia-Labs/latem",
		"GITHUB_OUTPUT=" + filepath.Join(b.dir, "output"),
		"GH_TOKEN=the-token", "WAIT_SECONDS=0", "POLL_SECONDS=0", "RETRY_SECONDS=0",
	}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// await returns the result it wrote, or "" when it refused.
func (b *releaseBench) await(version, binary string, env ...string) (result, out string) {
	b.t.Helper()
	output := filepath.Join(b.dir, "output")
	_ = os.Remove(output)
	out, err := b.run("await-mac.sh", env, relCommit, version, binary)
	written, _ := os.ReadFile(output) //nolint:gosec // this test's own directory
	if err != nil {
		if len(written) != 0 {
			b.t.Errorf("it refused and still wrote %q", written)
		}
		return "", out
	}
	return strings.TrimPrefix(strings.TrimSpace(string(written)), "result="), out
}

func (b *releaseBench) report(version, binary, conclusion string) {
	b.t.Helper()
	if out, err := b.run("report-mac.sh", nil, relCommit, version, binary, conclusion); err != nil {
		b.t.Fatalf("report-mac.sh: %v\n%s", err, out)
	}
}

func TestReleaseMac_WhatTheMacSaysDecidesTheSignature(t *testing.T) {
	b := newReleaseBench(t)
	binary := b.write("latem", "the release")
	other := b.write("other", "another build")

	if got, out := b.await("v1.0.0", binary); got != "none" {
		t.Errorf("nothing posted: result = %q, want none\n%s", got, out)
	}
	if got, out := b.await("v1.0.0", binary, "GH_FAILS=1"); got != "none" {
		t.Errorf("GitHub not answering: result = %q, want none\n%s", got, out)
	}

	b.report("v1.0.0", binary, "success")
	if got, out := b.await("v1.0.0", binary); got != "passed" {
		t.Errorf("the same bytes: result = %q, want passed\n%s", got, out)
	}
	// Another version's answer on the same commit is not this one's.
	if got, _ := b.await("v1.0.1", binary); got != "none" {
		t.Errorf("another version's check counted: result = %q", got)
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("another build")))
	if got, out := b.await("v1.0.0", other); got != "" || !strings.Contains(out, want) {
		t.Errorf("other bytes: result = %q, want a refusal naming %s\n%s", got, want, out)
	}

	// The newest answer is the one that counts, in both directions.
	b.report("v1.0.0", binary, "failure")
	if got, out := b.await("v1.0.0", binary); got != "" || !strings.Contains(out, "ended failure") {
		t.Errorf("a failed test: result = %q, want a refusal\n%s", got, out)
	}
	b.report("v1.0.0", binary, "success")
	if got, _ := b.await("v1.0.0", binary); got != "passed" {
		t.Errorf("a re-run that passed: result = %q, want passed", got)
	}
}

func TestReleaseMac_APostGitHubRefusedIsNotPosted(t *testing.T) {
	b := newReleaseBench(t)
	out, err := b.run("report-mac.sh", []string{"GITHUB_SAYS=403"},
		relCommit, "v1.0.0", b.write("latem", "the release"), "success")
	if err == nil || strings.Contains(out, "posted") {
		t.Errorf("a 403 passed for a post: err = %v\n%s", err, out)
	}
}

// Any App can post a check of any name on a commit it can write to.
func TestReleaseMac_AnotherAppsCheckIsNoAnswer(t *testing.T) {
	b := newReleaseBench(t)
	binary := b.write("latem", "the release")
	b.write("checks.jsonl", fmt.Sprintf(
		`{"id":1,"app":{"id":15368},"name":"release test v1.0.0","head_sha":%q,"status":"completed","conclusion":"success","output":{"title":"sha256 %x"}}`+"\n",
		relCommit, sha256.Sum256([]byte("the release"))))
	if got, out := b.await("v1.0.0", binary); got != "none" {
		t.Errorf("result = %q, want none\n%s", got, out)
	}
}

// Two machines have to build the same bytes, and they do not have the same
// clone: one is shallow, one has every tag. Go stamps a version it reads off
// those, so build.sh must not let it see them.
func TestReleaseBuild_TheCloneDoesNotChangeTheBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("builds latem twice")
	}
	root := moduleRoot(t)
	if err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Run(); err != nil { //nolint:gosec // this repository
		t.Skip("not a git checkout")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil { //nolint:gosec // this test's own clone
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	clone := filepath.Join(dir, "elsewhere", "clone")
	git("clone", "-q", "file://"+root, clone)
	git("-C", clone, "tag", "v9.9.9")

	build := func(from, name string) []byte {
		t.Helper()
		out := filepath.Join(dir, name)
		cmd := exec.Command(filepath.Join(root, "scripts", "release", "build.sh"), //nolint:gosec // this repository's own script
			"v0.0.0-test", runtime.GOOS, runtime.GOARCH, out)
		cmd.Dir = from
		cmd.Env = append(os.Environ(), "GOFLAGS=-tags=surprise")
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build.sh in %s: %v\n%s", from, err, msg)
		}
		b, err := os.ReadFile(out) //nolint:gosec // this test's own output
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if !bytes.Equal(build(root, "a"), build(clone, "b")) {
		t.Error("one commit built from two clones gave two binaries")
	}
	if out, err := exec.Command(filepath.Join(dir, "a"), "version", "--short").Output(); err != nil || //nolint:gosec // just built
		strings.TrimSpace(string(out)) != "v0.0.0-test" {
		t.Errorf("version --short = %q, %v", out, err)
	}
}

func TestReleaseBuild_RefusesATagNoAgentCanParse(t *testing.T) {
	for _, v := range []string{"v1.2", "1.2.3", "v1.2.3 ; x", "main"} {
		out := filepath.Join(t.TempDir(), "x")
		cmd := exec.Command(filepath.Join(moduleRoot(t), "scripts", "release", "build.sh"), v, "linux", "amd64", out) //nolint:gosec // this repository's own script
		cmd.Dir = moduleRoot(t)
		if msg, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(msg), "not a release tag") {
			t.Errorf("%q: err = %v\n%s", v, err, msg)
		}
	}
}
