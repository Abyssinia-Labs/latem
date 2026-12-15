package playstore

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	testSecret   = "SENTINEL-REQUEST-SECRET"
	testSubject  = "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJodHRwczovL3Rva2VuLmxhdGVtLmRldiJ9.SENTINEL-SIGNATURE"
	testFed      = "SENTINEL-FEDERATED-TOKEN"
	testSAToken  = "SENTINEL-SERVICE-ACCOUNT-TOKEN"
	testProvider = "projects/123/locations/global/workloadIdentityPools/latem/providers/latem"
	testSA       = "play-uploader@proj.iam.gserviceaccount.com"
)

// authActionFile is the file google-github-actions/auth@v2 writes
// (src/client/workload_identity_federation.ts, createCredentialsFile), with
// its request URL and Google endpoints swapped for the test's.
func authActionFile(t *testing.T, sourceURL, googleURL string, edit func(map[string]any)) []byte {
	t.Helper()
	u, err := url.Parse(sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("audience", "https://iam.googleapis.com/"+testProvider)
	u.RawQuery = q.Encode()
	file := map[string]any{
		"type":               "external_account",
		"audience":           "//iam.googleapis.com/" + testProvider,
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
		"token_url":          googleURL + "/v1/token",
		"credential_source": map[string]any{
			"url":     u.String(),
			"headers": map[string]string{"Authorization": "Bearer " + testSecret},
			"format":  map[string]string{"type": "json", "subject_token_field_name": "value"},
		},
		"service_account_impersonation_url": strings.Replace(googleURL, "http://", "https://", 1) +
			"/v1/projects/-/serviceAccounts/" + testSA + ":generateAccessToken",
	}
	if edit != nil {
		edit(file)
	}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fakeFederation stands in for the agent's loopback endpoint, Google's STS
// and IAM Credentials, and records what each was sent.
type fakeFederation struct {
	mu   sync.Mutex
	hits []string

	sourceStatus int
	sourceBody   string
	stsStatus    int
	stsBody      string
	iamStatus    int
	iamBody      string

	audience string // the query's, at the source
	form     url.Values
	iamAuth  string
	iamSent  map[string]any
}

func newFakeFederation() *fakeFederation {
	return &fakeFederation{
		sourceStatus: 200, sourceBody: `{"value":"` + testSubject + `"}`,
		stsStatus: 200, stsBody: `{"access_token":"` + testFed + `","token_type":"Bearer","expires_in":3600}`,
		iamStatus: 200, iamBody: `{"accessToken":"` + testSAToken + `","expireTime":"2099-01-01T00:00:00Z"}`,
	}
}

func (f *fakeFederation) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits = append(f.hits, r.Method+" "+r.URL.Path)
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.URL.Path == "/id-token":
		if r.Header.Get("Authorization") != "Bearer "+testSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.audience = r.URL.Query().Get("audience")
		w.WriteHeader(f.sourceStatus)
		_, _ = io.WriteString(w, f.sourceBody)
	case r.URL.Path == "/sts":
		f.form, _ = url.ParseQuery(string(body))
		w.WriteHeader(f.stsStatus)
		_, _ = io.WriteString(w, f.stsBody)
	case strings.HasSuffix(r.URL.Path, ":generateAccessToken"):
		f.iamAuth = r.Header.Get("Authorization")
		_ = json.Unmarshal(body, &f.iamSent)
		w.WriteHeader(f.iamStatus)
		_, _ = io.WriteString(w, f.iamBody)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeFederation) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hits...)
}

// federation is a fake, a client aimed at it, and an account whose file names
// a second server for its token_url and impersonation host, which must never
// be asked.
func federation(t *testing.T) (*fakeFederation, *Client, *ExternalAccount, *fakeFederation) {
	t.Helper()
	f := newFakeFederation()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	elsewhere := newFakeFederation()
	other := httptest.NewServer(elsewhere)
	t.Cleanup(other.Close)

	a, err := ParseExternalAccount(authActionFile(t, srv.URL+"/id-token?api-version=1", other.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{STSURL: srv.URL + "/sts", IAMCredentialsURL: srv.URL, HTTP: srv.Client()}
	return f, c, a, elsewhere
}

func TestParseExternalAccount_ReadsTheFileTheAuthActionWrites(t *testing.T) {
	data := authActionFile(t, "http://127.0.0.1:41234/id-token?api-version=1", "https://sts.googleapis.com", nil)
	if !IsExternalAccount(data) {
		t.Fatal("IsExternalAccount = false")
	}
	a, err := ParseExternalAccount(data)
	if err != nil {
		t.Fatal(err)
	}
	if a.Audience != "//iam.googleapis.com/"+testProvider || a.Provider() != testProvider {
		t.Errorf("audience %q, provider %q", a.Audience, a.Provider())
	}
	if a.ServiceAccount != testSA {
		t.Errorf("service account %q", a.ServiceAccount)
	}
	if a.SourceHost != "127.0.0.1:41234" {
		t.Errorf("source host %q", a.SourceHost)
	}
}

func TestIsExternalAccount_OnlyThatType(t *testing.T) {
	key, _ := testAccount(t, nil)
	for name, data := range map[string][]byte{
		"key":     key,
		"gcloud":  []byte(`{"type":"authorized_user","refresh_token":"x"}`),
		"garbage": []byte("not json"),
	} {
		if IsExternalAccount(data) {
			t.Errorf("%s: IsExternalAccount = true", name)
		}
	}
}

// Each is a way the file could be wrong. The request secret sits in every
// one of them, in the header and in the URL's query, and no error repeats it.
func TestParseExternalAccount_RefusesWhatItCannotUseAndQuotesNoSecret(t *testing.T) {
	src := "http://127.0.0.1:41234/id-token?api-version=1&leak=" + testSecret
	cases := map[string]struct {
		edit func(map[string]any)
		want string
	}{
		"wrong type": {func(f map[string]any) { f["type"] = "service_account" }, "want external_account"},
		"not a provider": {func(f map[string]any) { f["audience"] = "https://example.com" },
			"want a workload identity provider"},
		"not a jwt": {func(f map[string]any) { f["subject_token_type"] = "urn:ietf:params:aws:token-type:aws4_request" },
			"want an OIDC token"},
		"no service account": {func(f map[string]any) { delete(f, "service_account_impersonation_url") },
			"give the auth step a service_account"},
		"impersonation not https": {func(f map[string]any) {
			f["service_account_impersonation_url"] = "http://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" +
				testSA + ":generateAccessToken"
		}, "generateAccessToken URL"},
		"impersonation not generateAccessToken": {func(f map[string]any) {
			f["service_account_impersonation_url"] = "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" +
				testSA + ":signJwt"
		}, "generateAccessToken URL"},
		"no source": {func(f map[string]any) { delete(f, "credential_source") }, "no credential_source"},
		"both sources": {func(f map[string]any) {
			f["credential_source"].(map[string]any)["file"] = "/tmp/token"
		}, "both a file and a url"},
		"neither source": {func(f map[string]any) {
			cs := f["credential_source"].(map[string]any)
			delete(cs, "url")
		}, "neither a file nor a url"},
		"json without a field": {func(f map[string]any) {
			f["credential_source"].(map[string]any)["format"] = map[string]string{"type": "json"}
		}, "no subject_token_field_name"},
		"unknown format": {func(f map[string]any) {
			f["credential_source"].(map[string]any)["format"] = map[string]string{"type": "xml"}
		}, "want json or text"},
		"plain http off this machine": {func(f map[string]any) {
			f["credential_source"].(map[string]any)["url"] = "http://agent.example.com/id-token?leak=" + testSecret
		}, "loopback only"},
		// The headers hold the request secret, so they go to the agent and
		// to no other host, https or not.
		"https off this machine": {func(f map[string]any) {
			f["credential_source"].(map[string]any)["url"] = "https://pipelines.actions.example/idtoken?leak=" + testSecret
		}, "loopback only"},
		"an executable": {func(f map[string]any) {
			f["credential_source"] = map[string]any{"executable": map[string]any{
				"command": "/bin/sh -c 'echo " + testSecret + "'", "timeout_millis": 5000}}
		}, "never runs"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseExternalAccount(authActionFile(t, src, "https://sts.googleapis.com", tc.edit))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want it to say %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Errorf("error quotes the request secret: %q", err)
			}
		})
	}
	if _, err := ParseExternalAccount([]byte(`{"type":"external_account","x":"` + testSecret)); err == nil ||
		strings.Contains(err.Error(), testSecret) {
		t.Errorf("truncated file: %v", err)
	}
}

func TestParseExternalAccount_LoopbackSourcesAreFine(t *testing.T) {
	for _, src := range []string{
		"https://127.0.0.1:9/id-token?api-version=1",
		"http://127.0.0.1:9/id-token?api-version=1",
		"http://[::1]:9/id-token?api-version=1",
		"http://localhost:9/id-token?api-version=1",
	} {
		if _, err := ParseExternalAccount(authActionFile(t, src, "https://sts.googleapis.com", nil)); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
}

// The whole trade, as fastlane's googleauth makes it: the identity token from
// the agent with the request secret and the audience the auth action asked
// for, STS with the provider as audience, then IAM Credentials for the
// service account with the Play scope.
func TestFederatedToken_TradesTheJobsIdentityForTheServiceAccounts(t *testing.T) {
	f, c, a, elsewhere := federation(t)
	token, err := c.FederatedToken(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if token != testSAToken {
		t.Errorf("token %q, want the service account's", token)
	}
	if f.audience != "https://iam.googleapis.com/"+testProvider {
		t.Errorf("the identity token was asked for audience %q", f.audience)
	}
	for k, want := range map[string]string{
		"grant_type":           "urn:ietf:params:oauth:grant-type:token-exchange",
		"audience":             "//iam.googleapis.com/" + testProvider,
		"subject_token":        testSubject,
		"subject_token_type":   "urn:ietf:params:oauth:token-type:jwt",
		"requested_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"scope":                cloudPlatformScope,
	} {
		if got := f.form.Get(k); got != want {
			t.Errorf("STS %s = %q, want %q", k, got, want)
		}
	}
	if f.iamAuth != "Bearer "+testFed {
		t.Errorf("IAM Credentials was asked with %q, want the federated token", f.iamAuth)
	}
	if scopes, _ := f.iamSent["scope"].([]any); len(scopes) != 1 || scopes[0] != scope {
		t.Errorf("IAM Credentials scope %v, want %s", f.iamSent["scope"], scope)
	}
	want := []string{"GET /id-token", "POST /sts", "POST /v1/projects/-/serviceAccounts/" + testSA + ":generateAccessToken"}
	if got := f.seen(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The file named this server as its token_url and impersonation host.
	if hits := elsewhere.seen(); len(hits) != 0 {
		t.Errorf("followed the file's own Google URLs: %v", hits)
	}
}

func TestFederatedToken_TheAgentsRefusalKeepsItsWordsAndGoesNoFurther(t *testing.T) {
	f, c, a, _ := federation(t)
	f.sourceStatus = http.StatusForbidden
	f.sourceBody = `{"message":"E_ID_TOKEN_AUDIENCE: add the audience to the repository's allowlist"}`
	_, err := c.FederatedToken(t.Context(), a)
	var refused *SourceError
	if !errors.As(err, &refused) {
		t.Fatalf("got %v, want a SourceError", err)
	}
	if refused.Status != 403 || !strings.Contains(refused.Message, "E_ID_TOKEN_AUDIENCE") {
		t.Errorf("%+v", refused)
	}
	if len(f.seen()) != 1 {
		t.Errorf("asked Google after the agent refused: %v", f.seen())
	}
}

func TestFederatedToken_AnAnswerWithoutTheTokenQuotesNothing(t *testing.T) {
	for name, body := range map[string]string{
		"wrong field": `{"token":"` + testSecret + `"}`,
		"not json":    testSecret,
		"two words":   `{"value":"` + testSecret + ` ` + testSecret + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f, c, a, _ := federation(t)
			f.sourceBody = body
			_, err := c.FederatedToken(t.Context(), a)
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Errorf("error quotes the answer: %q", err)
			}
			var failed *SourceFailure
			if !errors.As(err, &failed) || failed.Host != a.SourceHost {
				t.Errorf("got %T %v, want a SourceFailure at %s", err, err, a.SourceHost)
			}
			if len(f.seen()) != 1 {
				t.Errorf("asked Google with no identity token: %v", f.seen())
			}
		})
	}
}

// STS is told the token's type as the file says it, as googleauth does.
func TestFederatedToken_TheFilesSubjectTokenTypeReachesSTS(t *testing.T) {
	f := newFakeFederation()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	a, err := ParseExternalAccount(authActionFile(t, srv.URL+"/id-token?api-version=1", srv.URL,
		func(file map[string]any) { file["subject_token_type"] = "urn:ietf:params:oauth:token-type:id_token" }))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{STSURL: srv.URL + "/sts", IAMCredentialsURL: srv.URL, HTTP: srv.Client()}
	if _, err := c.FederatedToken(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if got := f.form.Get("subject_token_type"); got != "urn:ietf:params:oauth:token-type:id_token" {
		t.Errorf("STS subject_token_type = %q, want the file's", got)
	}
}

func TestFederatedToken_STSRefusalIsGooglesWordsAtTheExchange(t *testing.T) {
	f, c, a, _ := federation(t)
	f.stsStatus = http.StatusBadRequest
	f.stsBody = `{"error":"invalid_grant","error_description":"The audience in ID Token does not match the expected audience."}`
	_, err := c.FederatedToken(t.Context(), a)
	var refused *Error
	if !errors.As(err, &refused) {
		t.Fatalf("got %v", err)
	}
	if refused.Step != StepExchange || refused.Code != "invalid_grant" || !strings.Contains(refused.Message, "audience") {
		t.Errorf("%+v", refused)
	}
	for _, s := range []string{testSubject, testSecret} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error quotes a credential: %q", err)
		}
	}
}

func TestFederatedToken_ImpersonationRefusalNamesTheStep(t *testing.T) {
	f, c, a, _ := federation(t)
	f.iamStatus = http.StatusForbidden
	f.iamBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Permission 'iam.serviceAccounts.getAccessToken' denied"}}`
	_, err := c.FederatedToken(t.Context(), a)
	var refused *Error
	if !errors.As(err, &refused) {
		t.Fatalf("got %v", err)
	}
	if refused.Step != StepImpersonate || refused.Code != "PERMISSION_DENIED" || refused.Status != 403 {
		t.Errorf("%+v", refused)
	}
	if strings.Contains(err.Error(), testFed) {
		t.Errorf("error quotes the federated token: %q", err)
	}
}

func TestFederatedToken_AnAgentThatIsNotThereSaysSoWithoutTheURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	src := srv.URL + "/id-token?api-version=1"
	srv.Close()
	a, err := ParseExternalAccount(authActionFile(t, src, "https://sts.googleapis.com", nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&Client{}).FederatedToken(t.Context(), a)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "id-token?") || strings.Contains(err.Error(), testSecret) {
		t.Errorf("error repeats the request: %q", err)
	}
	if !strings.Contains(err.Error(), a.SourceHost) {
		t.Errorf("error %q should name the host it asked", err)
	}
	var failed *SourceFailure
	if !errors.As(err, &failed) {
		t.Errorf("got %T, want a SourceFailure", err)
	}
}

func TestFederatedToken_AFileSourceIsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		format  map[string]string
		content string
	}{
		"text": {map[string]string{"type": "text"}, testSubject + "\n"},
		"json": {map[string]string{"type": "json", "subject_token_field_name": "id_token"}, `{"id_token":"` + testSubject + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f, c, _, _ := federation(t)
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := ParseExternalAccount(authActionFile(t, "https://unused.example", "https://sts.googleapis.com",
				func(file map[string]any) {
					file["credential_source"] = map[string]any{"file": path, "format": tc.format}
				}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.FederatedToken(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if f.form.Get("subject_token") != testSubject {
				t.Errorf("STS was sent %q", f.form.Get("subject_token"))
			}
		})
	}
}

func TestParseAccessToken_OneWordAndNothingAboutIt(t *testing.T) {
	if got, err := ParseAccessToken("  ya29.SENTINEL\n"); err != nil || got != "ya29.SENTINEL" {
		t.Errorf("got %q, %v", got, err)
	}
	for name, value := range map[string]string{
		"empty":     " \n",
		"two words": "ya29.SENTINEL ya29.SENTINEL",
		"bearer":    "Bearer ya29.SENTINEL",
		"control":   "ya29.SENTINEL\x00",
		"not ascii": "ya29.SENTINELé",
		"too long":  "ya29." + strings.Repeat("SENTINEL", 2000),
	} {
		_, err := ParseAccessToken(value)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "SENTINEL") {
			t.Errorf("%s: error quotes the token: %q", name, err)
		}
	}
}

// The auth action asks for cloud-platform by default, which the Play API
// refuses with this reason.
func TestReleases_AScopeRefusalIsRecognised(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"status":"PERMISSION_DENIED",`+
			`"message":"Request had insufficient authentication scopes.",`+
			`"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
	}))
	defer srv.Close()
	_, err := (&Client{BaseURL: srv.URL, HTTP: srv.Client()}).Releases(t.Context(), "tok", "com.example", "internal")
	var refused *Error
	if !errors.As(err, &refused) {
		t.Fatalf("got %v", err)
	}
	if !refused.ScopeInsufficient() || refused.Reason != "ACCESS_TOKEN_SCOPE_INSUFFICIENT" {
		t.Errorf("%+v", refused)
	}
	if (&Error{Status: 403, Code: "PERMISSION_DENIED", Message: "The caller does not have permission"}).ScopeInsufficient() {
		t.Error("a plain permission refusal is not a scope refusal")
	}
}

func TestReadCredentialsFile_BoundedAndSaysOnlyTheCause(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, make([]byte, maxCredentialsFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCredentialsFile(big); err == nil {
		t.Error("read a file larger than any credentials file")
	}
	missing := filepath.Join(dir, "missing.json")
	_, err := ReadCredentialsFile(missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), dir) {
		t.Errorf("the error names the path, which is the caller's to say: %v", err)
	}
}
