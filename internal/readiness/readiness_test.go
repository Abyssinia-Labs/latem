package readiness

import (
	"slices"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/system"
)

var arch = system.Host{OS: "Linux", Arch: "amd64", Name: "Arch Linux", Family: system.FamilyArch}

func req(key string) needs.Requirement {
	return needs.Requirement{Key: key, Strength: needs.Invoked}
}

// androidJob is Tsedal's preview build as the classifier reads it: named for
// a Mac, because that is where it has run.
func androidJob() Job {
	return Job{Ref: "tsedal preview.yml android", Repo: "tsedal", Labels: []string{"macos", "xcode"},
		Report: needs.Report{Platform: "macOS", Kind: needs.KindAndroid, Requires: []needs.Requirement{
			req(needs.AndroidSDK), req(needs.Bundler), req(needs.Gradle), req(needs.JDK), req(needs.Node),
			{Key: needs.Bun, ProvidedBy: "oven-sh/setup-bun"}, {Key: needs.Ruby, ProvidedBy: "bundler"},
		}},
		Unisolated: true,
		Secrets:    []string{"ANDROID_KEYSTORE_B64", "PLAY_SERVICE_ACCOUNT_JSON"}}
}

func iosJob() Job {
	return Job{Ref: "tsedal preview.yml ios", Repo: "tsedal", Labels: []string{"macos", "xcode"},
		Report: needs.Report{Platform: "macOS", Kind: needs.KindIOS, Requires: []needs.Requirement{req(needs.Xcode), req(needs.IOSSDK)}}}
}

func linuxJob() Job {
	return Job{Ref: "tsedal checks.yml web", Repo: "tsedal", Labels: []string{"linux"}, Runner: "linux",
		Report: needs.Report{Platform: "Linux", Kind: needs.KindLinux}}
}

// desktop is the Linux desktop on the day the Java question was asked: JDK 27
// and nothing else of Android's, a docker runner and a native one for
// integration, Tsedal on it.
func desktop() Input {
	tc := system.Toolchains{Host: arch, JDKs: []int{27}, StepJDK: 27,
		JDKHomes: []system.JDKInstall{{Major: 27, Home: "/usr/lib/jvm/java-27-openjdk"}},
		Tools:    map[string]bool{"docker": true, "java": true, "python3": true}}
	return Input{Machine: "desktop", Host: arch, Toolchains: tc,
		Runners: []Runner{
			{Name: "linux", Executor: needs.ExecutorDocker, Labels: []string{"linux", "amd64", "docker"}},
			{Name: "host", Executor: needs.ExecutorNative, Labels: []string{"docker-host"}, Toolchains: tc},
		},
		Jobs: []Job{androidJob(), iosJob(), linuxJob()}}
}

func kind(t *testing.T, p Plan, name string) Kind {
	t.Helper()
	i := slices.IndexFunc(p.Kinds, func(k Kind) bool { return k.Name == name })
	if i < 0 {
		t.Fatalf("no kind %s in %+v", name, p.Kinds)
	}
	return p.Kinds[i]
}

func item(t *testing.T, k Kind, id string) Item {
	t.Helper()
	i := slices.IndexFunc(k.Items, func(it Item) bool { return it.ID == id })
	if i < 0 {
		t.Fatalf("no item %s in %+v", id, k.Items)
	}
	return k.Items[i]
}

func titles(k Kind) []string {
	var out []string
	for _, it := range k.Items {
		out = append(out, it.Title)
	}
	return out
}

// What the desktop should say: Android is possible and off, with everything
// that has to happen, in an order that works; iOS is out of the question.
func TestBuild_TheDesktop(t *testing.T) {
	p := Build(desktop())

	ios := kind(t, p, needs.KindIOS)
	if ios.State != Impossible || ios.Why != "needs a Mac" || ios.Label != "" {
		t.Errorf("ios = %+v", ios)
	}
	if linux := kind(t, p, needs.KindLinux); linux.State != Ready || !linux.On || linux.Runner != "linux" {
		t.Errorf("linux = %+v", linux)
	}

	a := kind(t, p, needs.KindAndroid)
	if a.State != Off || a.On || a.Runner != "host" || a.Label != LabelAndroid {
		t.Errorf("android = %+v", a)
	}
	want := []string{"JDK 17", "the Android command-line tools", "Bundler", "Node",
		"remote actions allowed on this machine", "tsedal's secrets set here"}
	if got := titles(a); !slices.Equal(got, want) {
		t.Errorf("android items = %q", got)
	}
	jdk := item(t, a, "JDK 17")
	if jdk.Have != "JDK 27" || needs.CommandLine(jdk.Yours[0]) != "sudo pacman -S --needed jdk17-openjdk" {
		t.Errorf("jdk = %+v", jdk)
	}
	if !strings.Contains(item(t, a, "unisolated").Warning, "as you") {
		t.Errorf("giving up isolation says nothing of what it gives up")
	}
	s := item(t, a, "secrets-tsedal")
	if s.Have != "2 not set" || needs.CommandLine(s.Yours[0]) != "latem secrets set --repo tsedal ANDROID_KEYSTORE_B64" {
		t.Errorf("secrets = %+v", s)
	}
	if !slices.Equal(s.Secrets, []string{"ANDROID_KEYSTORE_B64", "PLAY_SERVICE_ACCOUNT_JSON"}) {
		t.Errorf("secrets = %q", s.Secrets)
	}
	if len(a.Notes) != 1 || !strings.Contains(a.Notes[0], "runs-on: [android]") {
		t.Errorf("notes = %q", a.Notes)
	}
}

// A job in an environment reads the environment's value first, so that is
// the one the command sets.
func TestBuild_ASecretInAnEnvironment(t *testing.T) {
	in := desktop()
	in.Jobs[0].Env = "staging"
	s := item(t, kind(t, Build(in), needs.KindAndroid), "secrets-tsedal")
	if got := needs.CommandLine(s.Yours[0]); got != "latem secrets set --repo tsedal --env staging ANDROID_KEYSTORE_B64" {
		t.Errorf("command = %q", got)
	}
	if s.Secrets[0] != "ANDROID_KEYSTORE_B64 (staging)" {
		t.Errorf("secrets = %q", s.Secrets)
	}

	// One that its caller passes it is the repository's, and one that a job of
	// .latem/jobs.yaml declares is the machine's (A131).
	in.Jobs[0].SecretScopes = map[string][]string{"ANDROID_KEYSTORE_B64": {"tsedal"}, "PLAY_SERVICE_ACCOUNT_JSON": nil}
	k := kind(t, Build(in), needs.KindAndroid)
	for id, want := range map[string]string{
		"secrets-tsedal":  "latem secrets set --repo tsedal ANDROID_KEYSTORE_B64",
		"machine-secrets": "latem secrets set PLAY_SERVICE_ACCOUNT_JSON",
	} {
		if s = item(t, k, id); len(s.Yours) != 1 || needs.CommandLine(s.Yours[0]) != want {
			t.Errorf("%s: %+v, want %q", id, s, want)
		}
	}
}

// What the jobs of .latem/jobs.yaml read is the machine's, which no vault
// holds: it is set here, whatever state the vault is in.
func TestBuild_AMachinesOwnSecretIsNeverTheVaults(t *testing.T) {
	for what, v := range map[string]Vault{
		"none":            {},
		"installed":       {Installed: true},
		"on, and silent":  {On: true, Installed: true, Here: true},
		"on, not here":    {On: true, Installed: true},
		"on, not granted": {On: true, Installed: true, Here: true, Answers: true},
		"on":              {On: true, Installed: true, Here: true, Answers: true, Held: []string{"tsedal"}},
		"not turned on":   {Installed: true, Here: true, Answers: true, Held: []string{"tsedal"}},
	} {
		in := desktop()
		in.Vault = v
		in.Jobs = in.Jobs[:1]
		in.Jobs[0].Secrets, in.Jobs[0].Vars = []string{"TOKEN"}, nil
		in.Jobs[0].SecretScopes = map[string][]string{"TOKEN": nil}
		var got []Item
		for _, it := range kind(t, Build(in), needs.KindAndroid).Items {
			if strings.Contains(it.ID, "secret") || strings.Contains(it.ID, "vault") {
				got = append(got, it)
			}
		}
		if len(got) != 1 || got[0].ID != "machine-secrets" || got[0].Soft || len(got[0].Manual) > 0 ||
			len(got[0].Yours) != 1 || needs.CommandLine(got[0].Yours[0]) != "latem secrets set TOKEN" {
			t.Errorf("vault %s: %+v", what, got)
		}
	}
}

// A job that its run would refuse is not ready, though every name has a value.
func TestBuild_ARefusedSecretIsInTheWay(t *testing.T) {
	in := desktop()
	in.Vault = Vault{On: true, Installed: true, Here: true}
	in.Jobs[0].Secrets, in.Jobs[0].Env = nil, "staging"
	in.Jobs[0].Refused = []Refusal{{Name: "MY__KEY", Why: "this job is refused: why", Fixes: []string{"do this"}}, {Name: "TWICE", Why: "it is there twice"}}
	k := kind(t, Build(in), needs.KindAndroid)
	one, two := item(t, k, "secret-refused-tsedal-MY__KEY (staging)"), item(t, k, "secret-refused-tsedal-TWICE (staging)")
	if k.Blocking() < 2 || one.Soft || one.Have != "this job is refused: why" || !slices.Equal(one.Manual, []string{"do this"}) ||
		!slices.Equal(two.Manual, []string{"it is there twice"}) || two.Soft || !slices.Equal(one.Jobs, []string{in.Jobs[0].Ref}) {
		t.Errorf("%s: %+v\n%+v", k.State, one, two)
	}

	// Nor is one that asks a vault which does not answer.
	in.Jobs[0].Refused, in.Jobs[0].AsksVault = nil, true
	if it := item(t, kind(t, Build(in), needs.KindAndroid), "vault-service"); it.Soft {
		t.Errorf("%+v", it)
	}
}

func TestBuild_ANameTooLongToStoreHasNoCommand(t *testing.T) {
	in := desktop()
	in.Jobs[0].Secrets = []string{"MY__" + strings.Repeat("A", 116)}
	it := item(t, kind(t, Build(in), needs.KindAndroid), "secrets-tsedal")
	if len(it.Yours) != 0 || it.Have != "1 not set" || !strings.Contains(strings.Join(it.Manual, "\n"), "give it a shorter name in the workflow") {
		t.Errorf("%+v", it)
	}
}

// JDK 17 is there and a step's java is 27: a build would get the wrong one,
// so the runner has to say which. Found, not reinstalled.
func TestBuild_AJDKAStepWouldNotFind(t *testing.T) {
	in := desktop()
	tc := &in.Runners[1].Toolchains
	tc.JDKs = []int{17, 27}
	tc.JDKHomes = append(tc.JDKHomes, system.JDKInstall{Major: 17, Home: "/usr/lib/jvm/java-17-openjdk"})
	a := kind(t, Build(in), needs.KindAndroid)
	if slices.Contains(titles(a), "JDK 17") {
		t.Errorf("offered a JDK it has: %q", titles(a))
	}
	it := item(t, a, "java-home")
	if it.Have != "a step finds JDK 27" || len(it.Config) != 1 || it.Config[0].Value != "/usr/lib/jvm/java-17-openjdk" || it.Soft {
		t.Errorf("java-home = %+v", it)
	}

	in.Runners[1].Env = map[string]string{"JAVA_HOME": "/usr/lib/jvm/java-17-openjdk"}
	if a := kind(t, Build(in), needs.KindAndroid); slices.Contains(titles(a), "JAVA_HOME set to JDK 17") {
		t.Errorf("JAVA_HOME is set and still asked for: %q", titles(a))
	}
}

// A kind already running here is not called broken for doing what it has
// always done: its scripts found the JDK themselves. The mini.
func TestBuild_WiringIsSoftWhereJobsAlreadyRun(t *testing.T) {
	mac := system.Host{OS: "macOS", Arch: "arm64"}
	tc := system.Toolchains{Host: mac, JDKs: []int{17}, Tools: map[string]bool{"bundle": true, "node": true},
		JDKHomes:   []system.JDKInstall{{Major: 17, Home: "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home"}},
		AndroidSDK: "/sdk", AndroidPlatforms: []int{34}, SDKManager: "/sdk/sdkmanager", AndroidLicensed: true, AndroidPlatformTools: true}
	j := androidJob()
	j.Runner, j.Unisolated, j.Secrets = "macos", false, nil
	in := Input{Machine: "mini", Host: mac, Toolchains: tc, Jobs: []Job{j},
		Runners: []Runner{{Name: "macos", Executor: needs.ExecutorNative, Labels: []string{"macos", "arm64", "xcode"}, Toolchains: tc}}}
	a := kind(t, Build(in), needs.KindAndroid)
	if a.State != Ready || !a.On || a.Blocking() != 0 {
		t.Errorf("android = %+v", a)
	}
	if len(a.Items) != 2 || !a.Items[0].Soft || !a.Items[1].Soft {
		t.Errorf("items = %+v", a.Items)
	}
}

// Fresh Linux: a docker runner alone, so a kind that builds on the host needs
// a runner first, and setup can add one.
func TestBuild_NoNativeRunnerYet(t *testing.T) {
	in := desktop()
	in.Runners = in.Runners[:1]
	a := kind(t, Build(in), needs.KindAndroid)
	if a.Runner != NativeRunner || a.Items[0].ID != "new-runner" || a.Items[0].Config[0].Value != NativeRunner {
		t.Errorf("android = %+v", a)
	}
	if !slices.Contains(titles(a), "JDK 17") {
		t.Errorf("the host's toolchain was not read: %q", titles(a))
	}
}

// With no repository, the common kinds still show, so a machine can be got
// ready before anything needs it.
func TestBuild_NoRepositories(t *testing.T) {
	in := desktop()
	in.Jobs = nil
	p := Build(in)
	if len(p.Kinds) != 3 {
		t.Fatalf("kinds = %+v", p.Kinds)
	}
	a := kind(t, p, needs.KindAndroid)
	if a.State != Off || !strings.Contains(a.Why, "no job") || !slices.Contains(titles(a), "JDK 17") {
		t.Errorf("android = %+v", a)
	}
}

// The label is what says a machine takes a kind, job or no job.
func TestBuild_ALabelWithNoJobAskingYet(t *testing.T) {
	in := desktop()
	in.Jobs = nil
	in.Runners[1].Labels = append(in.Runners[1].Labels, LabelAndroid)
	if a := kind(t, Build(in), needs.KindAndroid); !a.On || a.State != Missing {
		t.Errorf("android = %+v", a)
	}
}

// Once a workflow asks for the label, nothing is left to say about routing.
func TestBuild_AWorkflowThatAsksForTheLabel(t *testing.T) {
	in := desktop()
	in.Jobs[0].Labels = []string{LabelAndroid}
	if a := kind(t, Build(in), needs.KindAndroid); len(a.Notes) != 0 {
		t.Errorf("notes = %q", a.Notes)
	}
}

// A job whose kind nothing here defines is not dropped.
func TestBuild_WhatCouldNotBeClassified(t *testing.T) {
	in := desktop()
	in.Jobs = append(in.Jobs, Job{Ref: "x y.yml z", Report: needs.Report{Kind: needs.KindUnknown}})
	in.Unread = []string{"app: no mirror"}
	p := Build(in)
	if !slices.Equal(p.Unclassified, []string{"x y.yml z"}) || len(p.Unread) != 1 {
		t.Errorf("plan = %+v", p)
	}
}

func TestBuild_ImagesAndProof(t *testing.T) {
	in := desktop()
	in.Images = []Image{{Runner: "linux", Ref: "ghcr.io/x@sha256:1"}}
	k := kind(t, Build(in), needs.KindLinux)
	if len(k.Items) != 1 || !k.Items[0].Soft || k.State != Ready {
		t.Errorf("a missing image waits a first job, and stops nothing: %+v", k)
	}

	tc := &in.Runners[1].Toolchains
	tc.JDKHomes = []system.JDKInstall{{Major: 17, Home: "/jvm/17"}}
	tc.AndroidSDK = "/sdk"
	a := kind(t, Build(in), needs.KindAndroid)
	if len(a.Proof) != 2 || a.Proof[0].Argv[0] != "/jvm/17/bin/javac" || a.Proof[1].Argv[0] != "/sdk/platform-tools/adb" {
		t.Errorf("proof = %+v", a.Proof)
	}
}

func TestSettings_NamesWhatIsNotAllowed(t *testing.T) {
	items := settings([]Job{{Ref: "a", NotAllowed: []string{"oven-sh/setup-bun"}, Moving: []string{"oven-sh/setup-bun@v2"}}}, needs.ExecutorDocker)
	if len(items) != 2 || items[0].Config[0].What != ChangeAllowed || items[1].Config[0].What != ChangeMovingRefs ||
		items[1].Warning == "" {
		t.Errorf("items = %+v", items)
	}
}

// The desktop's integration job went to its native runner and passed, while
// images.yml's went to its docker runner, which gives a step no daemon. Reading
// the kind on the first job's runner said the machine had no Docker at all.
func TestBuild_AKindOnTwoRunnersIsReadJobByJob(t *testing.T) {
	docker := func(ref, runner string) Job {
		return Job{Ref: "latem " + ref, Repo: "latem", Labels: []string{"linux"}, Runner: runner,
			Report: needs.Report{Platform: "Linux", Kind: needs.KindLinuxDocker, Requires: []needs.Requirement{req(needs.DockerDaemon)}}}
	}
	in := desktop()
	in.Runners[1].Toolchains.Tools = map[string]bool{"docker": true}
	in.Jobs = []Job{docker("images.yml build", "linux"), docker("ci.yml integration-host", "host"), docker("images.yml publish", "linux")}

	k := kind(t, Build(in), needs.KindLinuxDocker)
	if k.Runner != "host" || !k.On {
		t.Errorf("runner %q, on %v: the kind is on the runner that suits it", k.Runner, k.On)
	}
	it := item(t, k, "a Docker daemon")
	if it.Have != "on the linux runner" || len(it.Jobs) != 2 {
		t.Errorf("item = %+v: it is true of the two jobs on the container runner", it)
	}

	in.Jobs = in.Jobs[1:2]
	if k := kind(t, Build(in), needs.KindLinuxDocker); k.State != Ready || len(k.Items) != 0 {
		t.Errorf("with its one job on host: %+v", k)
	}
}

// A kind whose jobs reach only a runner that does not suit it is still read
// on that one: it is where they go.
func TestBuild_AKindOnlyOnARunnerThatDoesNotSuitIt(t *testing.T) {
	in := desktop()
	in.Jobs = []Job{{Ref: "latem ci.yml integration", Repo: "latem", Labels: []string{"linux"}, Runner: "linux",
		Report: needs.Report{Platform: "Linux", Kind: needs.KindLinuxDocker, Requires: []needs.Requirement{req(needs.DockerDaemon)}}}}
	k := kind(t, Build(in), needs.KindLinuxDocker)
	if k.Runner != "linux" || k.State != Missing {
		t.Errorf("kind = %+v", k)
	}
	if it := item(t, k, "a Docker daemon"); it.Have != "" {
		t.Errorf("have = %q: it is the kind's own runner", it.Have)
	}
}

// The Mac Studio on 2026-11-17 (A101): take-one's iOS job reaches the macos
// runner, and thinking-map's asks for a Blacksmith label no runner carries.
// iOS is not ready while that job can never come here, and the item names
// the alias that brings it, which only a person agrees to (A100).
func TestBuild_AnUnmatchedRunsOnIsAnItemOfItsKind(t *testing.T) {
	mac := system.Host{OS: "macOS", Arch: "arm64"}
	tc := system.Toolchains{Host: mac}
	report := needs.Report{Platform: "macOS", Kind: needs.KindIOS}
	in := Input{Machine: "studio", Host: mac, Toolchains: tc,
		Runners: []Runner{{Name: "macos", Executor: needs.ExecutorNative, Labels: []string{"macos"}, Toolchains: tc}},
		Jobs: []Job{
			{Ref: "take-one ios.yml ios", Repo: "take-one", Labels: []string{"macos"}, Runner: "macos", Report: report},
			{Ref: "thinking-map apple.yml apple", Repo: "thinking-map", Labels: []string{"blacksmith-6vcpu-macos-26"},
				Report: report, Aliases: map[string][]string{"blacksmith-6vcpu-macos-26": {"macos"}}},
			{Ref: "thinking-map apple.yml ui", Repo: "thinking-map", Labels: []string{"blacksmith-6vcpu-macos-26"},
				Report: report, Aliases: map[string][]string{"blacksmith-6vcpu-macos-26": {"macos"}}},
		}}
	k := kind(t, Build(in), needs.KindIOS)
	if !k.On || k.State != Missing {
		t.Errorf("iOS is %s (on %v), want missing while a job cannot reach it: %+v", k.State, k.On, k.Items)
	}
	it := item(t, k, "label-alias-blacksmith-6vcpu-macos-26")
	if it.Soft || it.Warning != AliasWarning || len(it.Config) != 1 ||
		!slices.Equal(it.Jobs, []string{"thinking-map apple.yml apple", "thinking-map apple.yml ui"}) {
		t.Errorf("item = %+v", it)
	}
	if c := it.Config[0]; c.What != ChangeLabelAlias || c.Key != "blacksmith-6vcpu-macos-26" ||
		!slices.Equal(c.Labels, []string{"macos"}) || c.Line != `[label_aliases] "blacksmith-6vcpu-macos-26" = ["macos"]` {
		t.Errorf("change = %+v", c)
	}
	if strings.Count(strings.Join(titles(k), "\n"), "a label alias for") != 1 {
		t.Errorf("one label is one item: %q", titles(k))
	}

	// Once the alias is there the job reaches the runner, and nothing is left.
	for i := range in.Jobs {
		in.Jobs[i].Aliases, in.Jobs[i].Runner = nil, "macos"
	}
	if k := kind(t, Build(in), needs.KindIOS); k.State != Ready {
		t.Errorf("with the alias, iOS is %s: %+v", k.State, k.Items)
	}

	// A kind whose only job is such a job is off: no runner takes it.
	in.Jobs = []Job{{Ref: "thinking-map apple.yml apple", Repo: "thinking-map", Labels: []string{"blacksmith-6vcpu-macos-26"},
		Report: report, Aliases: map[string][]string{"blacksmith-6vcpu-macos-26": {"macos"}}}}
	k = kind(t, Build(in), needs.KindIOS)
	if k.State == Ready || k.Blocking() == 0 {
		t.Errorf("only the unmatched job: iOS is %s with %d blocking", k.State, k.Blocking())
	}
	// The alias is the one fix for a vendor's label: the runner is not also
	// offered it as a label of its own (A107).
	if slices.ContainsFunc(k.Items, func(it Item) bool { return it.ID == ItemRunsOn }) {
		t.Errorf("a label the alias covers is offered to the runner too: %+v", k.Items)
	}
	item(t, k, "label-alias-blacksmith-6vcpu-macos-26")
}

// A127: another version than a repository asks for is said and stops nothing,
// and a tool that latem has a copy of for the job is not missing.
func TestBuild_AnotherVersion(t *testing.T) {
	mac := system.Host{OS: "macOS", Arch: "arm64"}
	tc := system.Toolchains{Host: mac, Tools: map[string]bool{"bun": true}}
	job := Job{Ref: "app web.yml test", Repo: "app", Labels: []string{"macos"}, Runner: "mac",
		Report: needs.Report{Platform: "macOS", Kind: needs.KindMacOS, Requires: []needs.Requirement{req(needs.Bun), req(needs.Node)}},
		Copied: []string{needs.Node},
		Versions: []needs.Gap{{Requirement: needs.Requirement{Key: needs.Bun, Version: "1.3.3"}, Missing: "Bun 1.3.3", Have: "1.4.5",
			File: ".bun-version", Fix: [][]string{{"latem", "setup", "apply", "bun-1.3.3"}}}}}
	in := Input{Machine: "mini", Host: mac, Toolchains: tc, Jobs: []Job{job},
		Runners: []Runner{{Name: "mac", Executor: needs.ExecutorNative, Labels: []string{"macos"}, Toolchains: tc}}}
	k := kind(t, Build(in), needs.KindMacOS)
	it := item(t, k, "version-bun-1.3.3")
	if !it.Soft || it.Title != "Bun 1.3.3" || it.Have != "another version, 1.4.5; .bun-version asks" || len(it.Run) != 1 {
		t.Errorf("%+v", it)
	}
	if len(k.Items) != 1 || k.Blocking() != 0 {
		t.Errorf("items %q", titles(k))
	}
	in.Jobs[0].Copied = nil
	if k = kind(t, Build(in), needs.KindMacOS); k.Blocking() != 1 {
		t.Errorf("without a copy: %q", titles(k))
	}
	out := advertItem(it, 1)
	if out.Title != "Bun 1.3.3" || out.Have == "" || !out.Soft {
		t.Errorf("told %+v", out)
	}
}
