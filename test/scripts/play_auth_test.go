package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Android example's choice of Play identity (ci/lib/play-auth.sh), run on
// its own: build.sh makes it before a long build, and it must agree with
// `latem store check` (A122) about what counts as keyless. A native job
// inherits the agent's environment, so GOOGLE_APPLICATION_CREDENTIALS can
// name a gcloud login or a key file that has nothing to do with the job; the
// keyed release must go on regardless.
func TestPlayAuth_OnlyTheAuthStepsFileIsKeyless(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	lib := filepath.Join(moduleRoot(t), "examples", "android-native", "ci", "lib", "play-auth.sh")
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	authFile := write("gha-creds-0123456789abcdef.json",
		`{"type": "external_account", "audience": "//iam.googleapis.com/projects/1/x"}`, 0o600)
	gcloud := write("adc.json", `{"type":"authorized_user","refresh_token":"x"}`, 0o600)
	keyFile := write("key.json", `{"type":"service_account","client_email":"a@b.iam.gserviceaccount.com"}`, 0o600)
	missing := filepath.Join(dir, "missing.json")
	const key = `{"type":"service_account"}`

	cases := map[string]struct {
		credentials, playKey string
		want                 string // PLAY_AUTH, or "" when it must refuse
		says                 string
	}{
		"the auth step's file":                {authFile, "", "keyless", ""},
		"a key":                               {"", key, "key", ""},
		"a key, and a gcloud login":           {gcloud, key, "key", ""},
		"a key, and another key file":         {keyFile, key, "key", ""},
		"a key, and a file that is not there": {missing, key, "key", ""},
		"a key and the auth step's file":      {authFile, key, "", "both PLAY_SERVICE_ACCOUNT_JSON"},
		"only a gcloud login":                 {gcloud, "", "", "not an external_account file"},
		"only a file that is not there":       {missing, "", "", "cannot read"},
		"nothing":                             {"", "", "", "no way to reach Play"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$1"; choose_play_auth; echo "PLAY_AUTH=$PLAY_AUTH"`,
				"play-auth", lib)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			if tc.credentials != "" {
				cmd.Env = append(cmd.Env, "GOOGLE_APPLICATION_CREDENTIALS="+tc.credentials)
			}
			if tc.playKey != "" {
				cmd.Env = append(cmd.Env, "PLAY_SERVICE_ACCOUNT_JSON="+tc.playKey)
			}
			out, err := cmd.CombinedOutput()
			if tc.want != "" {
				if err != nil || !strings.Contains(string(out), "PLAY_AUTH="+tc.want+"\n") {
					t.Errorf("want PLAY_AUTH=%s, got %v:\n%s", tc.want, err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("chose an identity, want a refusal:\n%s", out)
			}
			if !strings.Contains(string(out), tc.says) {
				t.Errorf("the refusal should say %q:\n%s", tc.says, out)
			}
		})
	}
}
