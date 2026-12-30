package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/appstore"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
)

// What a person is told about a secret is what a run would do with it (A131).

const vaultOn = "\n[secrets]\nvault = true\n"

// A run reads a value before a file of the vault, so the file stays.
func TestSecretsSet_AVaultFileIsNotInTheWay(t *testing.T) {
	dir := configDirWith(t, secretsConfig+vaultOn)
	kc := withOpenVaultStores(t, &fakeOpenVault{names: map[string][]string{"app": {"production/up.jks"}, "latem-cloud": nil}})
	out, err := latemIn(t, dir, "a-new-value\n", "secrets", "set", "--repo", "app", "--env", "production", "UP_JKS")
	if err != nil || strings.Contains(out, "warning") {
		t.Errorf("%v\n%s", err, out)
	}
	want := "app / production\tUP_JKS\tvault, " + map[bool]string{true: "keychain (keychain answers)", false: "file (file answers)"}[len(kc.items) == 1]
	if out, err = latemIn(t, dir, "", "secrets", "list", "--no-color"); err != nil || !strings.Contains(out, want) {
		t.Errorf("list: %v\n%s\nwant %s", err, out, want)
	}
}

func TestSecretsSet_ReplacingInTheFileSaysNothingOfTheKeychain(t *testing.T) {
	dir := configDirWith(t, secretsConfig)
	kc := fakeStores(t, true)
	kc.items["app__TOKEN"] = "x"
	out, err := latemIn(t, dir, "a-new-value\n", "secrets", "set", "--store", "file", "--repo", "app", "TOKEN")
	if err != nil || strings.Contains(out, "warning") {
		t.Errorf("%v\n%s", err, out)
	}
}

// setup's own look at repositories whose jobs a run would refuse.
func TestSetup_AJobThatARunRefusesIsNotReady(t *testing.T) {
	dir, rec := setupMachine(t, fstest.MapFS{".github/workflows/deploy.yml": {Data: []byte(
		strings.NewReplacer("secrets.TOKEN", "secrets.MY__KEY", "          BASE: ${{ vars.BASE_URL }}\n", "").Replace(deployRepo))}})
	delete(rec.machine.notInstalled, "openvault")
	rec.machine.vault, rec.machine.vaultHere = &fakeOpenVault{device: "Mini", names: map[string][]string{"app": nil}}, true
	noAgentRunning(t)
	writeConfig(t, dir, readConfigFile(t, dir)+vaultOn)
	writeSecretsEnv(t, dir, "app__staging__MY__KEY=x\n")
	k := kindIn(t, setupPlanIn(t, dir), "macos")
	it := itemIn(t, k, "secret-refused-app-MY__KEY (staging)")
	if k.State != readiness.Missing || !strings.Contains(it.Have, "this job is refused") ||
		!slices.Equal(it.Manual, []string{"latem secrets rename --stored app__staging__MY__KEY --repo app --env staging MY__KEY"}) {
		t.Errorf("%s: %+v", k.State, it)
	}

	writeSecretsEnv(t, dir, "latem___app__staging__MY_0_0KEY=x\n")
	if k := kindIn(t, setupPlanIn(t, dir), "macos"); k.State != readiness.Ready {
		t.Errorf("after the rename: %s %v", k.State, itemIDs(k))
	}
}

// .latem/jobs.yaml reads the machine's own, which a vault never holds.
func TestSetup_ARegistryJobsSecretIsSetOnTheMachine(t *testing.T) {
	for what, held := range map[string]map[string][]string{"no collection": {}, "a collection": {"app": nil}} {
		dir, rec := setupMachine(t, fstest.MapFS{".latem/jobs.yaml": {Data: []byte(
			"version: 1\njobs:\n  ship:\n    runs_on: [macos]\n    secrets: [TOKEN]\n    steps:\n      - run: xcodebuild build\n")}})
		delete(rec.machine.notInstalled, "openvault")
		rec.machine.vault, rec.machine.vaultHere = &fakeOpenVault{device: "Mini", names: held}, true
		noAgentRunning(t)
		writeConfig(t, dir, readConfigFile(t, dir)+vaultOn)
		var about []readiness.Item
		for _, k := range setupPlanIn(t, dir).Kinds {
			for _, it := range k.Items {
				if len(it.Secrets) > 0 || strings.HasPrefix(it.ID, "vault") {
					about = append(about, it)
				}
			}
		}
		if len(about) != 1 || about[0].ID != "machine-secrets" || len(about[0].Manual) > 0 ||
			!slices.Equal(commandLines(about[0].Yours), []string{"latem secrets set TOKEN"}) {
			t.Errorf("%s: %+v", what, about)
		}
	}
}

// With the vault read, a run asks it before the stores that hold the name.
func TestWorkflowsCheck_SaysThatASilentVaultStopsTheJob(t *testing.T) {
	inv := indexes(secrets.NewIndex("file", "app__KEY"))
	inv.openvaultErr = stoppedOpenVault
	cfg := testConfig(t.TempDir())
	if jr := checkedSecrets(cfg, inv, secrets.Reader{Repo: "app"}, "KEY"); !jr.asksVault || len(jr.findings) != 1 ||
		jr.findings[0].level != levelWarn || !slices.Equal(jr.findings[0].fixes, []string{"kist service install"}) {
		t.Errorf("%+v", jr)
	}
	// A job of .latem/jobs.yaml has no repository to ask it for.
	if jr := checkedSecrets(cfg, indexes(secrets.NewIndex("file", "KEY")), secrets.Reader{}, "KEY"); jr.asksVault || len(jr.findings) != 0 {
		t.Errorf("%+v", jr)
	}
}

// Turning the vault on is what mends a job that another store has refused.
func TestOnlyInVault_CountsWhatIsRefusedWithoutIt(t *testing.T) {
	inv := indexes(secrets.NewIndex("file", "app__MY__KEY"))
	inv.vault = secrets.NewVaultIndex(map[string][]secrets.VaultEntry{"app": {{Name: "MY__KEY"}}})
	if !inv.onlyInVault(t.Context(), secrets.Reader{Repo: "app"}, "MY__KEY") {
		t.Error("a name that is refused without the vault was not counted")
	}
}

func TestWorkflowsCheck_ANameTooLongToStoreHasNoCommand(t *testing.T) {
	name := "MY__" + strings.Repeat("A", 116)
	jr := checkedSecrets(testConfig(t.TempDir()), indexes(), secrets.Reader{Repo: "app"}, name)
	if len(jr.findings) != 1 || len(jr.findings[0].fixes) != 1 || !strings.HasPrefix(jr.findings[0].fixes[0], "# give it a shorter name") {
		t.Errorf("%+v", jr.findings)
	}
}

// `latem store check` finds what a run finds, a file of the vault too, and
// calls a refused name by what it is.
func TestStoreCheck_FindsAFileAndNamesARefusal(t *testing.T) {
	vault := secrets.NewVaultIndex(map[string][]secrets.VaultEntry{"app": {{Name: "play.json", File: true}}})
	r := scopedResolver{
		secretResolver: secrets.NewChain(vault, secrets.NewIndex("file", "app__MY__KEY")),
		job:            secrets.Reader{Repo: "app"},
	}
	if v, err := r.Resolve(t.Context(), "PLAY_JSON"); err != nil || len(v) == 0 {
		t.Errorf("a vault file: %q, %v", v, err)
	}
	if _, err := r.Resolve(t.Context(), "NONE"); !errors.Is(err, secrets.ErrNotFound) {
		t.Errorf("a name that nothing holds: %v", err)
	}
	s := newStoreHarness(t)
	c := s.checkNames(t.Context(), r, "x", []string{"PLAY_JSON", "MY__KEY"})
	if c.Level != levelFail || !strings.Contains(c.Detail, "MY__KEY (stored as app__MY__KEY)") ||
		strings.Contains(c.Detail, "could not read") || len(c.Fix) != 3 {
		t.Errorf("%+v", c)
	}
}

func TestDoctorSecrets_AnUnclearNameIsNotSaidToResolve(t *testing.T) {
	dir := privateDir(t)
	d := newTestDoctor("linux", dir, nil, testConfig(dir), nil)
	writeSecretsEnv(t, dir, "app__pro__duction__KEY=a-value-of-some-length\napp__KEY=another-value\n")
	d.cfg.Paths.SecretsEnv = dir + "/secrets.env"
	d.newSecrets = (&fakeSecrets{values: map[string]string{"app__pro__duction__KEY": "x", "app__KEY": "another-value"}}).factory()
	got := d.checkSecrets(t.Context())
	if c := checkByID(got, "secret.app__pro__duction__KEY"); c == nil || c.Level != levelSkip {
		t.Errorf("unclear: %+v", c)
	}
	if c := checkByID(got, "secret.app__KEY"); c == nil || c.Level != levelPass {
		t.Errorf("clear: %+v", c)
	}
}

// Two of the three for the whole machine and the third with a repository is
// that repository's to check, and no failure of the machine.
func TestDoctorCredentials_ASetThatARepositoryCompletes(t *testing.T) {
	_, p8 := testKey(t)
	values := fullSet(p8)
	delete(values, appstore.SecretIssuerID)
	d := appStoreDoctor(t, values, nil)
	kc := fakeStores(t, true)
	d.stores = newSecretStores
	kc.items["app__"+appstore.SecretIssuerID] = "x"
	values["app__"+appstore.SecretIssuerID] = "x"
	got := d.checkCredentials(t.Context())
	if len(got) != 1 || got[0].Level != levelWarn || !strings.Contains(strings.Join(got[0].Fix, " "), "latem store check --repo app") {
		t.Errorf("%+v", got)
	}
}

// One job gets all three or there is no set: what lies with two environments
// is nobody's.
func TestDoctorCredentials_ASetIsOneJobs(t *testing.T) {
	const id, issuer, key = appstore.SecretKeyID, appstore.SecretIssuerID, appstore.SecretP8
	_, p8 := testKey(t)
	for name, tc := range map[string]struct {
		stored []string // beside the key id, which the whole machine has
		locked string
		level  level
		fix    string
	}{
		"split over two environments":  {stored: []string{"app__production__" + issuer, "app__test__" + key}, level: levelFail},
		"split over two repositories":  {stored: []string{"app__" + issuer, "site__" + key}, level: levelFail},
		"the repository and one of it": {stored: []string{"app__" + issuer, "app__production__" + key}, level: levelWarn, fix: "latem store check --repo app --env production"},
		// A released job reads its environment's secrets and no wider ones.
		"a release doesn't get the machine's": {stored: []string{"app__production__" + issuer, "app__production__" + key}, locked: "production", level: levelFail},
	} {
		t.Run(name, func(t *testing.T) {
			values := fullSet(p8)
			delete(values, issuer)
			delete(values, key)
			d := appStoreDoctor(t, values, nil)
			d.cfg.Repos = map[string]*config.Repo{
				"app": {URL: "https://github.com/me/app"}, "site": {URL: "https://github.com/me/site"},
			}
			if tc.locked != "" {
				d.cfg.Repos["app"].ReleaseEnvironments = []string{tc.locked}
			}
			kc := fakeStores(t, true)
			d.stores = newSecretStores
			kc.items[id] = "x"
			for _, stored := range tc.stored {
				kc.items[stored], values[stored] = "x", "x"
			}
			got := d.checkCredentials(t.Context())
			if len(got) != 1 || got[0].Level != tc.level || !strings.Contains(strings.Join(got[0].Fix, " "), tc.fix) {
				t.Errorf("%+v", got)
			}
		})
	}
}

// A command in [secrets.commands] is listed whatever it prints, so a job gets
// the set only if each value of it is there.
func TestDoctorCredentials_AnEmptyValueIsNoPartOfASet(t *testing.T) {
	_, p8 := testKey(t)
	const issuer = "app__" + appstore.SecretIssuerID
	for name, tc := range map[string]struct {
		value string
		err   error
		level level
		says  string
	}{
		"a value":  {value: "x", level: levelWarn, says: "gets all three"},
		"empty":    {level: levelFail, says: "for a job of repo app, " + appstore.SecretIssuerID + " came back empty"},
		"an error": {err: errors.New("the command failed"), level: levelFail, says: "for a job of repo app, " + appstore.SecretIssuerID + " could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			values := fullSet(p8)
			delete(values, appstore.SecretIssuerID)
			values[issuer] = tc.value
			fake := &fakeSecrets{values: values}
			if tc.err != nil {
				fake.errs = map[string]error{issuer: tc.err}
			}
			d := appStoreDoctor(t, nil, nil)
			d.newSecrets = fake.factory()
			d.cfg.Secrets.Commands = map[string]string{issuer: "op read op://ci/issuer"}
			fakeStores(t, true)
			d.stores = newSecretStores
			got := d.checkCredentials(t.Context())
			if len(got) != 1 || got[0].Level != tc.level || !strings.Contains(got[0].Detail, tc.says) ||
				tc.level == levelFail && strings.Contains(got[0].Detail, "all three") {
				t.Errorf("%+v", got)
			}
		})
	}
}
