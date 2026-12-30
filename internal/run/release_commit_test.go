package run

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// checkedOut commits a workflow with these attributes, and returns the file as
// the commit has it and as git writes it into a folder.
func checkedOut(t *testing.T, workflow, attributes string) (committed, written string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	path := filepath.Join(dir, deployPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{path: workflow, filepath.Join(dir, ".gitattributes"): ""} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "the workflow")
	// The attributes come after the file, so the commit keeps it as written.
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.yml "+attributes+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitattributes")
	git("commit", "-qm", "its attributes")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	git("checkout", "-q", "--", deployPath)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return git("show", "HEAD:"+deployPath), string(b)
}

// LAT-62: a commit's own .gitattributes can have git write another file than
// the commit holds. The owner was shown the commit's, and the digest is of the
// bytes this machine is about to compile, so the two are caught here.
func TestRelease_AFileThatGitWroteOtherThanItIsCommittedIsRefused(t *testing.T) {
	for _, attributes := range []string{"working-tree-encoding=UTF-16LE", "ident"} {
		t.Run(attributes, func(t *testing.T) {
			committed, written := checkedOut(t, shipWorkflow+"# $Id$\n", attributes)
			if committed == written {
				t.Fatalf("git wrote the file as it is committed, so this tests nothing")
			}
			h := newReleaseHarness(t, "docker")
			req := h.deploy("run1")
			req.Release = h.passkey.Release(h.intentFor(committed).Text())
			refused(t, h, h.start(h.build(), req, written), "is not the file that was signed")
		})
	}
}

// The digest that was signed is of one file, so a release covers neither a job
// that calls another file nor one that such a file has.
func TestRelease_AJobOfACalledWorkflowIsRefused(t *testing.T) {
	const calls = "on: [push]\njobs:\n  deploy:\n    uses: ./.github/workflows/ship.yml\n"
	called := strings.Replace(jobWith("environment: production"), "[push]", "[workflow_call]", 1)
	for job, want := range map[string]protocol.ErrorCode{
		"deploy":        protocol.ErrBadRegistry, // a call is no job to run, released or not
		"deploy/deploy": protocol.ErrRelease,
	} {
		h := newReleaseHarness(t, "docker")
		o := h.build()
		req := h.deploy("run1")
		req.Job = job
		req.Release = h.passkey.Release(h.intentFor(calls).With("jobKey", job).Text())
		r := h.admitAndClaim(o, req)
		h.writeWorkspaceFile("run1", deployPath, calls)
		h.writeWorkspaceFile("run1", ".github/workflows/ship.yml", called)
		res, err := o.Execute(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		if res.State == protocol.StateSucceeded || res.ErrorCode != want || h.exec.prepared != 0 || len(h.secret.lookedUp()) > 0 {
			t.Errorf("%s: %s/%s (%s)", job, res.State, res.ErrorCode, res.ErrorMsg)
		}
	}
}

// Nothing is installed for a job on such a ref, whatever allowed_refs lets in
// (A124): the files that would name the tool are an agent's.
func TestReleaseRef_NothingIsInstalledForItsJobs(t *testing.T) {
	m := newInstallMachine(t)
	app := m.cfg.Repos["app"]
	app.AllowedRefs, app.ReleaseRefs = []string{"*"}, []string{"feature"}
	o := m.build()
	res := m.execute(o, m.at("run1", "refs/heads/feature", "push"), needsGo, nil)
	m.is(res, protocol.StateAwaitingApproval)
	m.nothingInstalled("run1")
	if _, err := o.Approve(t.Context(), "run1"); err != nil {
		t.Fatal(err)
	}
	m.write("run1", needsGo, nil)
	m.is(m.rerun(o, "run1"), protocol.StateFailed)
	m.nothingInstalled("run1")
}
