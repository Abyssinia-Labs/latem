package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/playstore"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
)

// The keyless Play credential (LAT-48): what google-github-actions/auth leaves
// a job, read by `latem store check` in place of PLAY_SERVICE_ACCOUNT_JSON.

const (
	keylessSecret   = "SENTINEL-REQUEST-SECRET"
	keylessSubject  = "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJodHRwczovL3Rva2VuLmxhdGVtLmRldiJ9.SENTINEL-SIG"
	keylessFed      = "SENTINEL-FEDERATED"
	keylessSAToken  = "SENTINEL-SA-TOKEN"
	keylessProvider = "projects/123/locations/global/workloadIdentityPools/latem/providers/latem"
	keylessSA       = "play-uploader@proj.iam.gserviceaccount.com"
)

// keyless answers the agent's endpoint, STS and IAM Credentials, and reports
// whether the request was one of theirs.
func (f *fakeAppStores) keyless(w http.ResponseWriter, r *http.Request) bool {
	answer := func(status int, body, fallback string) {
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte(fallback))
	}
	switch {
	case r.URL.Path == "/id-token":
		if r.Header.Get("Authorization") != "Bearer "+keylessSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"unknown request secret"}`))
			return true
		}
		answer(f.sourceStatus, f.sourceBody, `{"value":"`+keylessSubject+`"}`)
	case r.URL.Path == "/sts":
		_ = r.ParseForm()
		if r.PostForm.Get("subject_token") != keylessSubject {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return true
		}
		answer(f.stsStatus, f.stsBody, `{"access_token":"`+keylessFed+`","token_type":"Bearer","expires_in":3600}`)
	case strings.HasSuffix(r.URL.Path, ":generateAccessToken"):
		if r.Header.Get("Authorization") != "Bearer "+keylessFed {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		answer(f.iamStatus, f.iamBody, `{"accessToken":"`+keylessSAToken+`","expireTime":"2099-01-01T00:00:00Z"}`)
	default:
		return false
	}
	return true
}

// keylessHarness is a healthy store harness whose repository holds no key and
// whose environment has the auth step's credentials file.
func keylessHarness(t *testing.T) (*storeHarness, string) {
	t.Helper()
	h := newStoreHarness(t)
	delete(h.fake.values, secrets.ScopedName(playstore.SecretServiceAccount, "app"))

	google := h.newPlay().BaseURL
	file := map[string]any{
		"type":               "external_account",
		"audience":           "//iam.googleapis.com/" + keylessProvider,
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
		"token_url":          "https://sts.googleapis.com/v1/token",
		"credential_source": map[string]any{
			"url":     google + "/id-token?api-version=1&audience=https%3A%2F%2Fiam.googleapis.com%2F" + keylessProvider,
			"headers": map[string]string{"Authorization": "Bearer " + keylessSecret},
			"format":  map[string]string{"type": "json", "subject_token_field_name": "value"},
		},
		"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" +
			keylessSA + ":generateAccessToken",
	}
	data, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "gha-creds-0123456789abcdef.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	h.environ[playstore.EnvCredentials] = path
	return h, path
}

// reportText is the report both ways a person or a script reads it.
func reportText(t *testing.T, h *storeHarness, rep report) string {
	t.Helper()
	var b bytes.Buffer
	printReport(&b, rep, false, false)
	if err := printStoreJSON(&b, h.storeChecker, rep); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestStoreCheck_TheAuthStepsFileReadsTheTrackWithNoKey(t *testing.T) {
	h, _ := keylessHarness(t)
	rep := h.run(t.Context())

	secretsCheck := h.mustCheck(t, rep, "store.android.secrets")
	wantLevel(t, secretsCheck, levelPass)
	if strings.Contains(remedies(secretsCheck)+secretsCheck.Detail, playstore.SecretServiceAccount) {
		t.Errorf("a keyless check should not ask for the key: %+v", secretsCheck)
	}
	account := h.mustCheck(t, rep, "store.android.account")
	wantLevel(t, account, levelPass)
	for _, want := range []string{keylessSA, keylessProvider, "no key"} {
		if !strings.Contains(account.Detail, want) {
			t.Errorf("account detail %q should say %q", account.Detail, want)
		}
	}
	wantLevel(t, h.mustCheck(t, rep, "store.android.track"), levelPass)
	if h.stores.playAuth != "Bearer "+keylessSAToken {
		t.Errorf("Play was asked with %q, want the service account's token", h.stores.playAuth)
	}

	text := reportText(t, h, rep)
	for _, s := range []string{keylessSecret, keylessSubject, keylessFed, keylessSAToken} {
		if strings.Contains(text, s) {
			t.Errorf("the report shows a credential (%s)", s)
		}
	}
}

// What it may send, keyless: the identity token request, the two trades at
// Google's token services, and GETs at Play. Never an edit.
func TestStoreCheck_KeylessOnlyEverReads(t *testing.T) {
	h, _ := keylessHarness(t)
	h.platform = "android"
	h.run(t.Context())

	allowed := map[string]bool{
		"GET /id-token": true, "POST /sts": true,
		"POST /v1/projects/-/serviceAccounts/" + keylessSA + ":generateAccessToken": true,
	}
	sawTrack := false
	for _, r := range h.stores.seen() {
		method, path, _ := strings.Cut(r, " ")
		if strings.Contains(path, "/androidpublisher/") {
			sawTrack = true
			if method != http.MethodGet || strings.Contains(path, "edits") {
				t.Errorf("%s: a store check may only read Play, and never an edit", r)
			}
			continue
		}
		if !allowed[r] {
			t.Errorf("%s: not a request a keyless check makes", r)
		}
	}
	if !sawTrack {
		t.Error("the track was never read")
	}
}

func TestStoreCheck_AKeyAndAKeylessCredentialTogetherFail(t *testing.T) {
	h, _ := keylessHarness(t)
	h.fake.values[secrets.ScopedName(playstore.SecretServiceAccount, "app")] = "{}"
	rep := h.run(t.Context())

	c := h.mustCheck(t, rep, "store.android.account")
	wantLevel(t, c, levelFail)
	for _, want := range []string{playstore.SecretServiceAccount, playstore.EnvCredentials} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q should name %s", c.Detail, want)
		}
	}
	for _, r := range h.stores.seen() {
		for _, google := range []string{"/id-token", "/sts", "generateAccessToken", "/androidpublisher/", "/token"} {
			if strings.Contains(r, google) {
				t.Errorf("%s: asked for a token while it was unclear whose identity to use", r)
			}
		}
	}
}

func TestStoreCheck_AnAccessTokenIsUsedAsItIs(t *testing.T) {
	h := newStoreHarness(t)
	delete(h.fake.values, secrets.ScopedName(playstore.SecretServiceAccount, "app"))
	h.environ[playstore.EnvAccessToken] = "ya29.SENTINEL-ACCESS\n"
	rep := h.run(t.Context())

	wantLevel(t, h.mustCheck(t, rep, "store.android.account"), levelPass)
	wantLevel(t, h.mustCheck(t, rep, "store.android.track"), levelPass)
	if h.stores.playAuth != "Bearer ya29.SENTINEL-ACCESS" {
		t.Errorf("Play was asked with %q", h.stores.playAuth)
	}
	for _, r := range h.stores.seen() {
		if strings.HasPrefix(r, "POST") && (strings.Contains(r, "/sts") || strings.Contains(r, ":generateAccessToken")) {
			t.Errorf("%s: a token needs no trade", r)
		}
	}
	if strings.Contains(reportText(t, h, rep), "SENTINEL-ACCESS") {
		t.Error("the report shows the access token")
	}
}

func TestStoreCheck_AnAccessTokenThatIsNotOneWordFailsWithoutShowingIt(t *testing.T) {
	h := newStoreHarness(t)
	h.environ[playstore.EnvAccessToken] = "Bearer ya29.SENTINEL-ACCESS"
	rep := h.run(t.Context())

	c := h.mustCheck(t, rep, "store.android.account")
	wantLevel(t, c, levelFail)
	if !strings.Contains(remedies(c), "steps.auth.outputs.access_token") {
		t.Errorf("the fix should show how to pass the output: %q", remedies(c))
	}
	if strings.Contains(reportText(t, h, rep), "SENTINEL-ACCESS") {
		t.Error("the report shows the access token")
	}
}

func TestStoreCheck_TheDefaultCloudPlatformScopeIsNamedAsTheCause(t *testing.T) {
	h := newStoreHarness(t)
	delete(h.fake.values, secrets.ScopedName(playstore.SecretServiceAccount, "app"))
	h.environ[playstore.EnvAccessToken] = "ya29.token"
	h.stores.playStatus = http.StatusForbidden
	h.stores.playRefusal = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request had insufficient ` +
		`authentication scopes.","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	rep := h.run(t.Context())

	c := h.mustCheck(t, rep, "store.android.track")
	wantLevel(t, c, levelFail)
	if !strings.Contains(remedies(c), "access_token_scopes: https://www.googleapis.com/auth/androidpublisher") {
		t.Errorf("the fix should ask for the Play scope: %q", remedies(c))
	}
}

func TestStoreCheck_AnAccessTokenPlayDoesNotKnowNamesNoAddress(t *testing.T) {
	h := newStoreHarness(t)
	delete(h.fake.values, secrets.ScopedName(playstore.SecretServiceAccount, "app"))
	h.environ[playstore.EnvAccessToken] = "ya29.token"
	h.stores.playStatus = http.StatusForbidden
	rep := h.run(t.Context())

	c := h.mustCheck(t, rep, "store.android.track")
	wantLevel(t, c, levelFail)
	if !strings.Contains(remedies(c), "the service account the token is for") {
		t.Errorf("the invite should be for the token's account: %q", remedies(c))
	}
}

func TestStoreCheck_EachLinkOfTheKeylessChainSaysWhatBroke(t *testing.T) {
	cases := map[string]struct {
		breakIt func(*fakeAppStores)
		level   level
		detail  string
		remedy  string
	}{
		"the agent refused the audience": {
			func(f *fakeAppStores) {
				f.sourceStatus = http.StatusForbidden
				f.sourceBody = `{"message":"E_ID_TOKEN_AUDIENCE: not on this repository's allowlist"}`
			},
			levelFail, "E_ID_TOKEN_AUDIENCE", "https://iam.googleapis.com/" + keylessProvider,
		},
		"the job is over": {
			func(f *fakeAppStores) { f.sourceStatus = http.StatusUnauthorized },
			levelFail, "HTTP 401", "the job has ended",
		},
		"STS refused the token": {
			func(f *fakeAppStores) {
				f.stsStatus = http.StatusBadRequest
				f.stsBody = `{"error":"unauthorized_client","error_description":"The given credential is rejected by the attribute condition."}`
			},
			levelFail, "attribute condition", "attribute condition admits",
		},
		"no impersonation binding": {
			func(f *fakeAppStores) {
				f.iamStatus = http.StatusForbidden
				f.iamBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Permission 'iam.serviceAccounts.getAccessToken' denied"}}`
			},
			levelFail, keylessSA, "roles/iam.workloadIdentityUser",
		},
		"STS is down": {
			func(f *fakeAppStores) { f.stsStatus = http.StatusServiceUnavailable; f.stsBody = `{}` },
			levelWarn, "did not answer", "",
		},
		// The agent's 503: it could not reach the control plane to ask.
		"the control plane did not answer the agent": {
			func(f *fakeAppStores) {
				f.sourceStatus = http.StatusServiceUnavailable
				f.sourceBody = `{"message":"the control plane did not answer"}`
			},
			levelWarn, "HTTP 503", "Retry the job",
		},
		// Not a refusal and not Google: a skip here would let the check pass
		// with nothing read.
		"the agent's answer has no token": {
			func(f *fakeAppStores) { f.sourceStatus = http.StatusOK; f.sourceBody = `{"token":"elsewhere"}` },
			levelFail, "no identity token from 127.0.0.1", "credential_source",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, _ := keylessHarness(t)
			tc.breakIt(h.stores)
			rep := h.run(t.Context())

			c := h.mustCheck(t, rep, "store.android.account")
			wantLevel(t, c, tc.level)
			if !strings.Contains(c.Detail, tc.detail) {
				t.Errorf("detail %q should say %q", c.Detail, tc.detail)
			}
			if got := remedies(c) + strings.Join(c.Notes, " "); !strings.Contains(got, tc.remedy) {
				t.Errorf("remedy %q should say %q", got, tc.remedy)
			}
			if _, ok := findCheck(rep, "store.android.track"); ok {
				t.Error("the track was asked about without a token")
			}
			if strings.Contains(reportText(t, h, rep), keylessSecret) {
				t.Error("the report shows the request secret")
			}
		})
	}
}

// A gcloud login or a key in GOOGLE_APPLICATION_CREDENTIALS is not the auth
// step's file, and the check goes on with PLAY_SERVICE_ACCOUNT_JSON.
func TestStoreCheck_AnotherKindOfCredentialsFileIsNotKeyless(t *testing.T) {
	for name, content := range map[string]string{
		"gcloud login": `{"type":"authorized_user","refresh_token":"x"}`,
		"a service account key": `{"type":"service_account","project_id":"proj",` +
			`"client_email":"other@proj.iam.gserviceaccount.com","private_key_id":"0",` +
			`"private_key":"-----BEGIN PRIVATE KEY-----\nSENTINEL-KEY\n-----END PRIVATE KEY-----\n",` +
			`"token_uri":"https://oauth2.googleapis.com/token"}`,
		"missing": "",
	} {
		t.Run(name, func(t *testing.T) {
			h := newStoreHarness(t)
			path := filepath.Join(t.TempDir(), "adc.json")
			if content != "" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h.environ[playstore.EnvCredentials] = path
			rep := h.run(t.Context())

			account := h.mustCheck(t, rep, "store.android.account")
			wantLevel(t, account, levelPass)
			if !strings.Contains(account.Detail, "@") || strings.Contains(account.Detail, "no key") {
				t.Errorf("the key's account should be checked: %q", account.Detail)
			}
			// The file's own key is not the Play key, and is neither used nor shown.
			if text := reportText(t, h, rep); strings.Contains(text, "other@proj") || strings.Contains(text, "SENTINEL-KEY") {
				t.Error("the report used or showed the key in GOOGLE_APPLICATION_CREDENTIALS")
			}
		})
	}
}

func TestStoreCheck_AnAuthFileItCannotUseFailsAndSaysWhy(t *testing.T) {
	h, path := keylessHarness(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	delete(file, "service_account_impersonation_url")
	data, _ = json.Marshal(file)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := h.run(t.Context())

	c := h.mustCheck(t, rep, "store.android.account")
	wantLevel(t, c, levelFail)
	if !strings.Contains(c.Detail, "service_account") || !strings.Contains(c.Detail, path) {
		t.Errorf("detail %q should name the file and what it lacks", c.Detail)
	}
	if strings.Contains(reportText(t, h, rep), keylessSecret) {
		t.Error("the report shows the request secret")
	}
}
