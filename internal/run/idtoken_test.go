package run

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/idtoken"
	"github.com/Abyssinia-Labs/latem/internal/store"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// A121 on the run's side: which jobs get the two variables, what the job's
// log says, what the redactor masks, and what an upload refuses.

const deployWorkflow = `
name: Deploy
on: [push]
permissions:
  contents: read
jobs:
  deploy:
    runs-on: [linux]
    permissions:
      contents: read
      id-token: write
    steps:
      - name: auth
        run: ./auth.sh
      - uses: actions/upload-artifact@v4
        with:
          name: out
          path: out/
          if-no-files-found: ignore
  plain:
    runs-on: [linux]
    steps:
      - name: auth
        run: ./auth.sh
`

const gcpAudience = "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem"

// tokenIssuer is a control plane that grants every request, with a token
// shaped like the issuer's. It sent every run but those in notSent.
type tokenIssuer struct {
	mu      sync.Mutex
	asked   []protocol.IDTokenRequest
	issued  []string
	notSent map[string]bool
}

func (f *tokenIssuer) Delivered(runID string) bool { return !f.notSent[runID] }

func (f *tokenIssuer) IDToken(_ context.Context, runID, audience string) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, protocol.IDTokenRequest{RunID: runID, Audience: audience})
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]any{"jti": fmt.Sprintf("jti-%d", len(f.asked)), "aud": audience})
	tok := enc.EncodeToString([]byte(`{"alg":"RS256","kid":"k1"}`)) + "." + enc.EncodeToString(claims) + "." +
		enc.EncodeToString([]byte("signature-of-"+runID))
	f.issued = append(f.issued, tok)
	return tok, time.Date(2026, 12, 14, 14, 5, 12, 0, time.UTC), nil
}

func (f *tokenIssuer) requests() []protocol.IDTokenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.IDTokenRequest(nil), f.asked...)
}

// stepAsks is what google-github-actions/auth does: GET the URL with
// &audience= and the secret as a bearer token, and read .value.
func stepAsks(env map[string]string, audience string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, env[idtoken.URLVar]+"&audience="+url.QueryEscape(audience), nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+env[idtoken.TokenVar])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]string
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &body)
	return resp.StatusCode, body["value"], nil
}

type idTokenCase struct {
	executor string
	job      string
	origin   string
	// step is the auth step: the run's environment, the workspace, and
	// where to print.
	step func(t *testing.T, env map[string]string, ws string, stdout io.Writer)
}

// idTokenRun runs the deploy workflow's job on a harness whose agent has an
// identity token endpoint, asking iss.
func idTokenRun(t *testing.T, iss idtoken.Issuer, c idTokenCase) (*harness, Result, *idtoken.Server) {
	t.Helper()
	h := newHarness(t)
	h.source.registry = ""
	h.cfg.Repos["app"].GitHub = "acme/app"
	h.exec.name = c.executor
	srv := idtoken.New(idtoken.Options{Issuer: iss})
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	h.opts.IDTokens = srv
	h.env.exec = func(_ context.Context, step executor.Step, stdout, _ io.Writer) (int, error) {
		if step.Name == "auth" && c.step != nil {
			c.step(t, h.env.runSpec().Env, h.env.runSpec().Workspace, stdout)
		}
		return 0, nil
	}
	o := h.build()
	req := workflowRequest(h, c.job)
	req.Needs = nil
	req.Origin.Kind = c.origin
	r := h.admitAndClaim(o, req)
	h.writeWorkspaceFile(req.ID, ".github/workflows/checks.yml", deployWorkflow)
	res, err := o.Execute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	return h, res, srv
}

func TestIDToken_ANativeWorkflowJobFromTheControlPlaneIsGrantedATokenAtTheAgent(t *testing.T) {
	iss := &tokenIssuer{}
	var status int
	var token, secret string
	h, res, srv := idTokenRun(t, iss, idTokenCase{executor: "native", job: "deploy", origin: "webhook",
		step: func(t *testing.T, env map[string]string, _ string, stdout io.Writer) {
			var err error
			if status, token, err = stepAsks(env, gcpAudience); err != nil {
				t.Errorf("asking: %v", err)
			}
			secret = env[idtoken.TokenVar]
			// A step that prints what it was given, as `set -x` would.
			_, _ = fmt.Fprintf(stdout, "token=%s\nsecret=%s\nb64=%s\n",
				token, secret, base64.StdEncoding.EncodeToString([]byte(token)))
		}})
	if res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
	}
	if status != http.StatusOK || token == "" || token != iss.issued[0] {
		t.Fatalf("the step got %d %q, want 200 with the control plane's token", status, token)
	}
	if got := iss.requests(); len(got) != 1 || got[0].RunID != "run1" || got[0].Audience != gcpAudience {
		t.Errorf("the control plane was asked %+v", got)
	}
	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Errorf("the endpoint listens at %q (INV-1)", srv.Addr())
	}

	log := h.logContents("run1")
	for _, leaked := range []string{token, secret, base64.StdEncoding.EncodeToString([]byte(token))} {
		if strings.Contains(log, leaked) {
			t.Errorf("the log holds %.20s…, which the redactor should have masked:\n%s", leaked, log)
		}
	}
	for _, want := range []string{"token=***", "secret=***", "b64=***",
		`identity token for audience "` + gcpAudience + `": granted, jti jti-1, expires 2026-12-14T14:05:12Z`} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}

	// After the job: its secret is forgotten.
	if status, _, err := stepAsks(map[string]string{
		idtoken.URLVar: "http://" + srv.Addr() + idtoken.Path + "?api-version=1", idtoken.TokenVar: secret,
	}, gcpAudience); err != nil || status != http.StatusUnauthorized {
		t.Errorf("a request after the job ended got %d (%v), want 401", status, err)
	}
	if len(iss.requests()) != 1 {
		t.Error("the control plane was asked for a job that has ended")
	}
}

func TestIDToken_AnArtifactHoldingTheRequestSecretOrATokenIsRefused(t *testing.T) {
	for name, write := range map[string]func(env map[string]string, token string) string{
		// google-github-actions/auth's credentials file holds the URL and
		// the secret.
		"the request secret": func(env map[string]string, _ string) string {
			return fmt.Sprintf(`{"type":"external_account","credential_source":{"url":%q,"headers":{"Authorization":"Bearer %s"}}}`,
				env[idtoken.URLVar], env[idtoken.TokenVar])
		},
		"a token": func(_ map[string]string, token string) string {
			return "cached: " + token + "\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, res, _ := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "native", job: "deploy", origin: "webhook",
				step: func(t *testing.T, env map[string]string, ws string, _ io.Writer) {
					_, token, err := stepAsks(env, gcpAudience)
					if err != nil {
						t.Error(err)
					}
					putFile(t, filepath.Join(ws, "out", "app.aab"), "a build")
					putFile(t, filepath.Join(ws, "out", "gha-creds-1.json"), write(env, token))
				}})
			if res.State != protocol.StateFailed || res.ErrorCode != protocol.ErrArtifact ||
				!strings.Contains(res.ErrorMsg, "gha-creds-1.json") {
				t.Fatalf("got %s/%s %q, want the upload refused naming the file", res.State, res.ErrorCode, res.ErrorMsg)
			}
			if len(res.Artifacts) != 0 {
				t.Errorf("a refused upload reported %d artifact(s)", len(res.Artifacts))
			}
		})
	}

	t.Run("an upload without either goes through", func(t *testing.T) {
		_, res, _ := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "native", job: "deploy", origin: "webhook",
			step: func(t *testing.T, _ map[string]string, ws string, _ io.Writer) {
				putFile(t, filepath.Join(ws, "out", "app.aab"), "a build")
			}})
		if res.State != protocol.StateSucceeded || len(res.Artifacts) != 1 {
			t.Fatalf("got %s/%s %q with %d artifact(s)", res.State, res.ErrorCode, res.ErrorMsg, len(res.Artifacts))
		}
	})
}

func TestIDToken_ADockerJobGetsNoVariablesAndItsLogSaysWhy(t *testing.T) {
	var env map[string]string
	h, res, srv := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "docker", job: "deploy", origin: "webhook",
		step: func(_ *testing.T, e map[string]string, _ string, _ io.Writer) { env = e }})
	if res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
	}
	assertNoIDTokenVars(t, env)
	if srv.Addr() != "" {
		t.Errorf("the endpoint listens at %s for a job that may not ask", srv.Addr())
	}
	if log := h.logContents("run1"); !strings.Contains(log, "runs on the docker executor") {
		t.Errorf("the log does not say why:\n%s", log)
	}
}

func TestIDToken_ATartJobGetsNoVariablesAndItsLogSaysWhy(t *testing.T) {
	var env map[string]string
	h, res, srv := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "tart", job: "deploy", origin: "webhook",
		step: func(_ *testing.T, e map[string]string, _ string, _ io.Writer) { env = e }})
	if res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
	}
	assertNoIDTokenVars(t, env)
	if srv.Addr() != "" {
		t.Errorf("the endpoint listens at %s for a job that may not ask", srv.Addr())
	}
	if log := h.logContents("run1"); !strings.Contains(log, "runs on the tart executor") {
		t.Errorf("the log does not say why:\n%s", log)
	}
}

func TestIDToken_AJobsYAMLJobGetsNoVariables(t *testing.T) {
	// jobs.yaml has no permissions to give: its jobs are not GitHub
	// workflows, and no control plane vouches for their identity.
	h := newHarness(t)
	h.exec.name = "native"
	srv := idtoken.New(idtoken.Options{Issuer: &tokenIssuer{}})
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	h.opts.IDTokens = srv
	var env map[string]string
	h.env.exec = func(context.Context, executor.Step, io.Writer, io.Writer) (int, error) {
		env = h.env.runSpec().Env
		return 0, nil
	}
	o := h.build()
	req := h.request("test")
	req.Origin.Kind = "webhook"
	if res := h.run(o, req); res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
	}
	assertNoIDTokenVars(t, env)
	if srv.Addr() != "" {
		t.Errorf("the endpoint listens at %s for a jobs.yaml job", srv.Addr())
	}
}

func TestIDToken_ARunThatClaimsAControlPlaneOriginButWasNotSentGetsNoVariables(t *testing.T) {
	// A local client chooses the origin kind it writes; the remote broker's
	// word that it delivered the run is what counts.
	var env map[string]string
	iss := &tokenIssuer{notSent: map[string]bool{"run1": true}}
	h, res, srv := idTokenRun(t, iss, idTokenCase{executor: "native", job: "deploy", origin: "webhook",
		step: func(_ *testing.T, e map[string]string, _ string, _ io.Writer) { env = e }})
	if res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s", res.State, res.ErrorCode, res.ErrorMsg)
	}
	assertNoIDTokenVars(t, env)
	if srv.Addr() != "" {
		t.Errorf("the endpoint listens at %s for a run nobody vouches for", srv.Addr())
	}
	if log := h.logContents("run1"); !strings.Contains(log, "the control plane did not send this run") {
		t.Errorf("the log does not say why:\n%s", log)
	}
}

func TestIDToken_ALatemTryRunGetsNoVariablesAndItsLogSaysWhy(t *testing.T) {
	h := newHarness(t)
	h.source.registry = ""
	h.exec.name = "native"
	srv := idtoken.New(idtoken.Options{Issuer: &tokenIssuer{}})
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	h.opts.IDTokens = srv
	var env map[string]string
	h.env.exec = func(context.Context, executor.Step, io.Writer, io.Writer) (int, error) {
		env = h.env.runSpec().Env
		return 0, nil
	}
	o := h.build()

	// The row as `latem try` writes it: a commit it made, on no ref,
	// approved for exactly that commit (A76).
	sha := h.source.sha
	now := time.Now()
	r := store.Run{ID: "run1", Repo: "app", Job: "deploy", Ref: "refs/heads/main", State: protocol.StateQueued,
		OriginKind: "cli", OriginActor: "tester",
		Workflow: &store.WorkflowRun{Workflow: ".github/workflows/checks.yml", SHA: sha, Local: true,
			WorkflowRunID: "try-1", Event: protocol.Event{Name: "push", Ref: "refs/heads/main", SHA: sha}},
		ApprovedAt: &now, ApprovedSHA: sha}
	ctx := t.Context()
	if err := h.db.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := h.db.Enqueue(ctx, r.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.db.Claim(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	h.writeWorkspaceFile(r.ID, ".github/workflows/checks.yml", deployWorkflow)
	res, err := o.Execute(ctx, mustGet(t, h.db, r.ID))
	if err != nil {
		t.Fatal(err)
	}
	if res.State != protocol.StateSucceeded {
		t.Fatalf("got %s/%s: %s\n%s", res.State, res.ErrorCode, res.ErrorMsg, h.logContents(r.ID))
	}
	if env == nil {
		t.Fatal("no step ran")
	}
	assertNoIDTokenVars(t, env)
	if log := h.logContents(r.ID); !strings.Contains(log, "a `latem try` run has no workflow run on the control plane") {
		t.Errorf("the log does not say why:\n%s", log)
	}
}

func TestIDToken_AJobRunByLatemRunGetsNoVariables(t *testing.T) {
	var env map[string]string
	h, _, _ := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "native", job: "deploy", origin: "cli",
		step: func(_ *testing.T, e map[string]string, _ string, _ io.Writer) { env = e }})
	assertNoIDTokenVars(t, env)
	if log := h.logContents("run1"); !strings.Contains(log, "only a workflow job the control plane sent") {
		t.Errorf("the log does not say why:\n%s", log)
	}
}

func TestIDToken_AJobWithoutIDTokenWriteGetsNoVariablesAndNoNote(t *testing.T) {
	var env map[string]string
	h, _, srv := idTokenRun(t, &tokenIssuer{}, idTokenCase{executor: "native", job: "plain", origin: "webhook",
		step: func(_ *testing.T, e map[string]string, _ string, _ io.Writer) { env = e }})
	assertNoIDTokenVars(t, env)
	if log := h.logContents("run1"); strings.Contains(log, "identity token") || strings.Contains(log, "id-token") {
		t.Errorf("a job that did not ask is told about identity tokens:\n%s", log)
	}
	if srv.Addr() != "" {
		t.Error("the endpoint started for a job that may not ask")
	}
}

func assertNoIDTokenVars(t *testing.T, env map[string]string) {
	t.Helper()
	if env == nil {
		t.Fatal("no step ran")
	}
	for _, k := range []string{idtoken.URLVar, idtoken.TokenVar} {
		if v, ok := env[k]; ok {
			t.Errorf("the job was given %s=%q", k, v)
		}
	}
}
