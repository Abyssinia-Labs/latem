package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/readiness"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
)

// bareMac is a Mac with Homebrew, a native runner and none of the tools, and
// what each install would add.
func bareMac(t *testing.T, files fstest.MapFS) (string, *fakeMachine) {
	t.Helper()
	dir, rec := setupMachine(t, files)
	noAgentRunning(t)
	m := rec.machine
	m.versions = map[string]string{"go": "1.27.5", "node": "24.9.0", "ruby": "3.4.1", "bun": "1.4.2", "cargo": "1.99.0", "javac": "17.0.15", "xcodegen": "2.44.1", "adb": "1.0.41"}
	for tool, at := range map[string]string{"go": "/opt/homebrew/bin", "node": "/opt/homebrew/bin", "bun": "/opt/homebrew/bin",
		"xcodegen": "/opt/homebrew/bin", "ruby": "/opt/homebrew/opt/ruby/bin"} {
		m.gives["brew install "+tool] = [2]string{tool, at}
	}
	const jdk = "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home"
	m.gives["brew install openjdk@17"] = [2]string{"openjdk@17", "/opt/homebrew/opt/openjdk@17/bin"}
	m.then = map[string]func(){"brew install openjdk@17": func() {
		m.tc.JDKs, m.tc.JDKHomes = []int{17}, []system.JDKInstall{{Major: 17, Home: jdk}}
	}}
	return dir, m
}

func lacks(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("lacks %q:\n%s", w, text)
		}
	}
}

// What LAT-53 asks for: a Mac without Go and JDK 17 has both in a job's step
// after one command, and the command run again says so and does nothing.
func TestApplyTools_GoAndJDK(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{})
	_, stderr, err := applyIn(t, dir, "jdk-17", "go", "go")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	// In the list's order, each once.
	if want := []string{"brew install go", "brew install openjdk@17"}; !slices.Equal(m.installs, want) {
		t.Errorf("installs %q", m.installs)
	}
	lacks(t, stderr, "go: ran brew install go; a job's step finds it, 1.27.5 at /opt/homebrew/bin/go",
		"jdk-17: ran brew install openjdk@17; wrote ", `JAVA_HOME = "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home"`, "a job's step finds it, 17.0.15")
	body := readConfigFile(t, dir)
	lacks(t, body, `JAVA_HOME = "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home"`, `openjdk.jdk/Contents/Home/bin"`)

	_, stderr, err = applyIn(t, dir, "go", "jdk-17")
	if err != nil || len(m.installs) != 2 || readConfigFile(t, dir) != body {
		t.Fatalf("again: %v, installs %q\n%s", err, m.installs, stderr)
	}
	lacks(t, stderr, "go: already here, and a job's step finds it, 1.27.5", "jdk-17: already here, and a job's step finds it, 17.0.15")
}

// Anything that is no tool is refused with the list before a thing is done,
// whatever stands beside it.
func TestApplyTools_RefusesWhatIsNotOnTheList(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{})
	before := readConfigFile(t, dir)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"go", "cobol"}, "The tools are node, bun, python, go, rust, ruby, jdk-17, android-sdk"},
		{[]string{"go", "jdk"}, "say which JDK: jdk-17"},
		{[]string{"go", "node-lts"}, "node-24.9.0"},
		{[]string{"xcode"}, "latem never installs Xcode"},
		{[]string{"go", "--repo", "app"}, "--repo says which repository an exact version is for"},
		{[]string{"go-1.27.5", "--repo", "nope"}, `no repo "nope"`},
	} {
		_, stderr, err := applyIn(t, dir, c.args...)
		if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: exit %d, %v\n%s", c.args, exitCode(err), err, stderr)
		}
	}
	m.os = system.Host{OS: "Linux", Family: system.FamilyArch}
	if _, _, err := applyIn(t, dir, "go", "xcodegen"); exitCode(err) != ExitUsage || !strings.Contains(err.Error(), "XcodeGen is for a Mac") {
		t.Errorf("xcodegen on Linux: %v", err)
	}
	if len(m.installs) != 0 || readConfigFile(t, dir) != before {
		t.Errorf("something was done: %q", m.installs)
	}
}

// On Linux a package wants sudo, so the command is a person's.
func TestApplyTools_LinuxSaysWhatToType(t *testing.T) {
	for family, want := range map[string]string{
		system.FamilyArch: "sudo pacman -S --needed go", system.FamilyDebian: "sudo apt-get install -y golang-go",
		system.FamilyFedora: "sudo dnf install -y golang", "": "install Go with your distribution's package manager",
	} {
		dir, m := bareMac(t, fstest.MapFS{})
		m.os = system.Host{OS: "Linux", Family: family}
		m.dirs["node"] = "/usr/bin"
		_, stderr, err := applyIn(t, dir, "go", "node")
		if exitCode(err) != ExitNoTerminal || len(m.installs) != 0 {
			t.Errorf("%s: exit %d, installs %q", family, exitCode(err), m.installs)
		}
		lacks(t, stderr, "go: the rest is a person's to do", "  "+want, "then: latem setup apply go", "node: already here")
	}
}

// One that fails is said, and those that do not need it go on.
func TestApplyTools_OneFailure(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{})
	delete(m.gives, "brew install go")
	delete(m.gives, "brew install openjdk@17")
	_, stderr, err := applyIn(t, dir, "go", "jdk-17", "android-sdk", "xcodegen")
	if exitCode(err) != ExitFailure {
		t.Fatalf("exit %d\n%s", exitCode(err), stderr)
	}
	lacks(t, stderr, "go: `brew install go` failed: exit status 1", "android-sdk: needs JDK 17, which failed", "xcodegen: ran brew install xcodegen")

	// Installed, and a step cannot run it: not a success.
	m.gives["brew install go"], m.broken = [2]string{"go", "/opt/homebrew/bin"}, map[string]bool{"go": true}
	_, stderr, err = applyIn(t, dir, "go")
	if exitCode(err) != ExitFailure {
		t.Errorf("exit %d", exitCode(err))
	}
	lacks(t, stderr, "go: ran brew install go", "a job's step cannot run it (exit status 1): it does not run")

	// Installed where no step looks.
	delete(m.dirs, "node")
	m.gives["brew install node"] = [2]string{"node", "/opt/elsewhere"}
	_, stderr, err = applyIn(t, dir, "node")
	if exitCode(err) != ExitFailure {
		t.Errorf("exit %d", exitCode(err))
	}
	lacks(t, stderr, "ran `brew install node`, and a job's step still does not find Node")
}

// What only a person may do, for each reason there is.
func TestApplyTools_APersons(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		with func(*fakeMachine)
		want []string
	}{
		{"no Homebrew", []string{"go"}, func(m *fakeMachine) { m.notInstalled["brew"] = true },
			[]string{"needs Homebrew first", "https://brew.sh", "then: latem setup apply go"}},
		{"another account's Homebrew", []string{"go"}, func(m *fakeMachine) { m.brewOwner = "sam" }, []string{"Homebrew here is sam's", "brew install go   (as sam)"}},
		{"no Xcode", []string{"ios-simulator"}, func(*fakeMachine) {}, []string{"needs Xcode first", "install Xcode from the App Store", "then: latem setup apply ios-simulator"}},
		{"no Docker", []string{"docker"}, func(m *fakeMachine) { m.docker = &readiness.Docker{}; m.notInstalled["docker"] = true }, []string{"install Docker Desktop, OrbStack or Colima"}},
		{"Docker stopped", []string{"docker"}, func(m *fakeMachine) { m.docker = &readiness.Docker{} }, []string{"no daemon answers", "start Docker Desktop"}},
		{"the emulator, before the SDK's licence", []string{"android-emulator", "android-sdk"}, func(m *fakeMachine) {
			m.tc.JDKHomes = []system.JDKInstall{{Major: 17, Home: "/jdk"}}
			m.tc.AndroidSDK, m.tc.SDKManager = "/sdk", "/sdk/cmdline-tools/latest/bin/sdkmanager"
		}, []string{"android-sdk: ", "licence", "android-emulator: the rest is a person's to do: needs Android SDK first"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, m := bareMac(t, fstest.MapFS{})
			c.with(m)
			_, stderr, err := applyIn(t, dir, c.args...)
			if exitCode(err) != ExitNoTerminal || len(m.installs) != 0 {
				t.Errorf("exit %d, installs %q\n%s", exitCode(err), m.installs, stderr)
			}
			lacks(t, stderr, c.want...)
		})
	}
}

// A tool that is here and that no step finds is only told to the runner.
// macOS's own Ruby is not one.
func TestApplyTools_HereAndOutOfAStepsSight(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{})
	m.dirs["bun"], m.dirs["ruby"] = "/Users/me/.bun/bin", "/usr/bin"
	_, stderr, err := applyIn(t, dir, "bun", "ruby")
	if err != nil || !slices.Equal(m.installs, []string{"brew install ruby"}) {
		t.Fatalf("%v, installs %q\n%s", err, m.installs, stderr)
	}
	lacks(t, stderr, "bun: wrote path_prepend = ", "a job's step finds it, 1.4.2 at /Users/me/.bun/bin/bun", "ruby: ran brew install ruby; wrote ", "at /opt/homebrew/opt/ruby/bin/ruby")
	lacks(t, readConfigFile(t, dir), `"/Users/me/.bun/bin"`, `"/opt/homebrew/opt/ruby/bin"`)
}

// A JAVA_HOME somebody set is theirs, and a second JDK is still a success.
func TestApplyTools_ASecondJDK(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{})
	if _, _, err := applyIn(t, dir, "jdk-17"); err != nil {
		t.Fatal(err)
	}
	body := readConfigFile(t, dir)
	m.tc.JDKHomes = append(m.tc.JDKHomes, system.JDKInstall{Major: 21, Home: "/jdk21"})
	m.versions["javac"] = "21.0.1"
	_, stderr, err := applyIn(t, dir, "jdk-21")
	if err != nil || readConfigFile(t, dir) != body {
		t.Fatalf("%v\n%s", err, stderr)
	}
	lacks(t, stderr, "jdk-21: already here", "JAVA_HOME stays /opt/homebrew/", "a job that wants JDK 21 sets JAVA_HOME to /jdk21")
}

// A name that is a tool and an item is the tool (A125): it is installed
// whether or not a job here needs it, and an id that is no tool still works.
func TestApplyTools_ToolBeforeItem(t *testing.T) {
	dir, m := bareMac(t, macRepo)
	m.dirs["ruby"] = "/opt/homebrew/bin"
	_, stderr, err := applyIn(t, dir, "xcodegen")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	lacks(t, stderr, "xcodegen: ran brew install xcodegen; a job's step finds it, 2.44.1")
}

// goRelease serves one version of Go for a Mac, as its maker does.
func goRelease(t *testing.T, version string) toolstore.Store {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "go/bin/go", Mode: 0o755, Size: 2, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte("go"))
	_ = tw.Close()
	_ = gz.Close()
	name := "/go/go" + version + ".darwin-arm64.tar.gz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/":
			_, _ = fmt.Fprintf(w, `[{"version":"go%s","stable":true,"files":[{"os":"darwin","arch":"arm64","kind":"archive"}]}]`, version)
		case name:
			_, _ = w.Write(buf.Bytes())
		case name + ".sha256":
			sum := sha256.Sum256(buf.Bytes())
			_, _ = w.Write([]byte(hex.EncodeToString(sum[:])))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return toolstore.Store{Client: srv.Client(), Sources: map[string]string{"dl.google.com": srv.URL, "go.dev": srv.URL}, GOOS: "darwin", GOARCH: "arm64"}
}

// An exact version is for the repositories that pin it, or the one said, and
// the machine's own stays as it is.
func TestApplyTools_ExactVersions(t *testing.T) {
	pinned := fstest.MapFS{"go.mod": {Data: []byte("module x\n\ngo 1.26\n\ntoolchain go1.26.3\n")}}
	dir, m := bareMac(t, pinned)
	m.dirs["go"], m.versions["go"], m.store = "/opt/homebrew/bin", "1.26.3", goRelease(t, "1.26.3")
	_, stderr, err := applyIn(t, dir, "go-1.26.3")
	if err != nil || len(m.installs) != 0 {
		t.Fatalf("%v, installs %q\n%s", err, m.installs, stderr)
	}
	at := filepath.Join(dir, "tools", "go-1.26.3", "bin", "go")
	lacks(t, stderr, "go-1.26.3: downloaded it from dl.google.com/go; wrote [repos.app] tools = ", "1.26.3 at "+at, "only the jobs of app find it")
	body := readConfigFile(t, dir)
	lacks(t, body, `tools = ["go-1.26.3"]`)
	if strings.Contains(body, "path_prepend = [\""+dir) {
		t.Errorf("every job would find it:\n%s", body)
	}

	if _, stderr, err = applyIn(t, dir, "go-1.26.3"); err != nil || readConfigFile(t, dir) != body {
		t.Fatalf("again: %v\n%s", err, stderr)
	}
	lacks(t, stderr, "go-1.26.3: already here")

	// Another version, which no file pins: refused, until somebody says whose.
	m.store, m.versions["go"] = goRelease(t, "1.25.1"), "1.25.1"
	_, stderr, err = applyIn(t, dir, "go-1.25.1")
	if exitCode(err) != ExitFailure || readConfigFile(t, dir) != body {
		t.Errorf("exit %d\n%s", exitCode(err), stderr)
	}
	lacks(t, stderr, "no repository on this machine pins Go 1.25.1 (app has >=1.26.3 in go.mod)", "--repo <key>")
	if _, stderr, err = applyIn(t, dir, "go-1.25.1", "--repo", "me/app"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	lacks(t, readConfigFile(t, dir), `tools = ["go-1.25.1"]`)

	// A version its maker does not have.
	_, stderr, err = applyIn(t, dir, "go-1.99.9", "--repo", "app")
	if exitCode(err) != ExitFailure {
		t.Errorf("exit %d", exitCode(err))
	}
	lacks(t, stderr, "no such version")
}

// A line is the newest exact version its maker has. It is written nowhere:
// the jobs whose commits ask for it get it (A127).
func TestApplyTools_ALine(t *testing.T) {
	dir, m := bareMac(t, fstest.MapFS{"go.mod": {Data: []byte("module x\n\ngo 1.26\n")}})
	m.versions["go"], m.store = "1.26.3", goRelease(t, "1.26.3")
	body := readConfigFile(t, dir)
	_, stderr, err := applyIn(t, dir, "go-1.26")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	lacks(t, stderr, "go-1.26 is 1.26.3 today, says dl.google.com/go",
		"1.26.3 at "+filepath.Join(dir, "tools", "go-1.26.3", "bin", "go"), "the jobs of app get it, and of any other repository that asks")
	if got := readConfigFile(t, dir); got != body {
		t.Errorf("config.toml was written:\n%s", got)
	}
	// Another step finds another version than the one that was put here.
	m.versions["go"] = "1.26.9"
	if _, stderr, err = applyIn(t, dir, "go-1.26"); exitCode(err) != ExitFailure {
		t.Errorf("exit %d\n%s", exitCode(err), stderr)
	}
	lacks(t, stderr, "a job's step runs 1.26.9, and not 1.26.3")
	if _, _, err := applyIn(t, dir, "go-1.26", "--repo", "app"); exitCode(err) != ExitUsage {
		t.Errorf("--repo with a line: exit %d", exitCode(err))
	}
}

// The real check, with programs of its own: a step's environment and nothing
// of this process's.
func TestRunStep(t *testing.T) {
	t.Setenv("LATEM_LEAKS", "yes")
	bin := t.TempDir()
	fakeTool(t, bin, "go", "go version go1.27.5 darwin/arm64", 0)
	env := map[string]string{"PATH": bin + ":/usr/bin:/bin", "HOME": t.TempDir()}
	out, err := runStep(context.Background(), false, env, toolProbes["go"]+`; echo "[$LATEM_LEAKS]"`)
	if want := bin + "/go\ngo version go1.27.5 darwin/arm64\n[]\n"; err != nil || out != want {
		t.Errorf("%q, %v; want %q", out, err, want)
	}
	if out, err := runStep(context.Background(), false, env, toolProbes["bun"]); err == nil {
		t.Errorf("a tool that is not there: %q", out)
	}
	if got := findIn("go", "/nowhere:"+bin); got != bin+"/go" {
		t.Errorf("findIn: %q", got)
	}
	if err := os.Chmod(filepath.Join(bin, "go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := findIn("go", bin); got != "" {
		t.Errorf("found a file nobody can run: %q", got)
	}
}

// firstSetup is a Mac nothing has set up, with fakes for all it reaches.
func firstSetup(t *testing.T) (string, *setupRecorder) {
	t.Helper()
	rec := fakeSetup(t, false)
	rec.goos = "darwin"
	noAgentRunning(t)
	m := rec.machine
	m.versions = map[string]string{"go": "1.27.5", "node": "24.9.0"}
	m.dirs["node"] = "/opt/homebrew/bin"
	m.gives["brew install go"] = [2]string{"go", "/opt/homebrew/bin"}
	return filepath.Join(privateTempDir(t), "new"), rec
}

// The command latem.dev gives for a machine and its tools: one line for each
// after the approval, what is a person's at the end, and setup goes on.
func TestSetupTools(t *testing.T) {
	cp := newControlPlane(t, "token")
	noSleep(t)
	dir, rec := firstSetup(t)
	out, err := latemIn(t, dir, "", "setup", "--url", cp.agentURL(), "--name", "m", "--tools", "ios-simulator, go,node")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !slices.Equal(rec.machine.installs, []string{"brew install go"}) || rec.svc.installs != 1 || rec.doctors != 1 {
		t.Errorf("installs %q, service %d, doctor %d", rec.machine.installs, rec.svc.installs, rec.doctors)
	}
	at := 0
	for _, want := range []string{"3/6 register", "approved", "4/6 tools", "✓ Node           already here, 24.9.0", "✓ Go             brew install go  0s",
		"! iOS simulator  needs Xcode first  yours", "5/6 service", "6/6 doctor", "yours to do", "1  iOS simulator",
		"install Xcode from the App Store and open it once", "then run:  latem setup apply ios-simulator"} {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("lacks %q, or has it too early:\n%s", want, out)
		}
		at += i
	}
	if strings.Contains(out, "toolchains") || strings.Contains(out, "[Y/n]") {
		t.Errorf("it asked about toolchains:\n%s", out)
	}
}

// A machine its person did not approve gets nothing.
func TestSetupTools_NothingBeforeTheApproval(t *testing.T) {
	cp := newControlPlane(t, "access_denied")
	noSleep(t)
	dir, rec := firstSetup(t)
	out, err := latemIn(t, dir, "", "setup", "--url", cp.agentURL(), "--name", "m", "--tools", "go")
	if err == nil || len(rec.machine.installs) != 0 {
		t.Errorf("%v, installs %q\n%s", err, rec.machine.installs, out)
	}
}

// One that fails is said with what it printed, the rest of setup goes on, and
// the exit says that something is left.
func TestSetupTools_AFailure(t *testing.T) {
	dir, rec := firstSetup(t)
	delete(rec.machine.gives, "brew install go")
	out, err := latemIn(t, dir, "", "setup", "--no-register", "--tools", "go,node")
	if exitCode(err) != ExitFailure || !strings.Contains(err.Error(), "not installed: go; ") || !strings.Contains(err.Error(), "latem setup apply go") {
		t.Errorf("exit %d, %v", exitCode(err), err)
	}
	if rec.svc.installs != 1 || rec.doctors != 1 {
		t.Errorf("setup stopped: service %d, doctor %d", rec.svc.installs, rec.doctors)
	}
	lacks(t, out, "✗ Go    `brew install go` failed: exit status 1", "$ brew install go", "✓ Node  already here")
}

// Four tools that wait for one thing are one thing to do.
func TestSetupTools_OneThingForSeveral(t *testing.T) {
	dir, rec := firstSetup(t)
	rec.machine.notInstalled["brew"] = true
	out, err := latemIn(t, dir, "", "setup", "--no-register", "--tools", "go,jdk-17,android-sdk")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lacks(t, out, "1  Go, JDK 17, Android SDK", "install Homebrew, from https://brew.sh", "then run:  latem setup apply go jdk-17 android-sdk")
	if strings.Contains(out, "\n  2  ") {
		t.Errorf("more than one:\n%s", out)
	}
}

func TestSetupTools_UsageErrors(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--tools", "go,cobol"}, `"cobol": it is not a tool latem installs. The tools are node, bun`},
		{[]string{"--tools", ""}, "--tools takes names"},
		{[]string{"--tools", "go", "--json"}, "--json changes nothing"},
	} {
		dir, rec := firstSetup(t)
		_, err := latemIn(t, dir, "", append([]string{"setup"}, c.args...)...)
		if exitCode(err) != ExitUsage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v", c.args, err)
		}
		if _, err := os.Stat(dir); err == nil || rec.svc.installs != 0 {
			t.Errorf("%q: something was written", c.args)
		}
	}
}
