package needs

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/internal/workflow/expr"
)

// Bounds on what one job's reading follows.
const (
	maxScriptDepth = 2
	maxScriptFiles = 32
	maxScriptBytes = 64 << 10
	maxActionDepth = 3
)

// Leg is a job as one matrix leg of it runs: the labels the plan resolved for
// it, and its matrix values.
type Leg struct {
	Labels []string
	Matrix map[string]any
	// Computed are the matrix's keys whose values an expression gives, "*"
	// for all of them: an input's, the event's. The file does not say them, so
	// no version is read from one ([workflow.ComputedMatrix]).
	Computed []string
}

// Job reads one leg of a workflow job. fsys is the repository, for the
// scripts its steps run and the local actions they use.
func Job(fsys fs.FS, wf *workflow.Workflow, key string, leg Leg) Report {
	r := newReader(fsys, leg)
	j := wf.Jobs[key]
	if j == nil {
		return Report{Kind: KindUnknown}
	}
	if j.Uses != "" {
		r.unread(Evidence{File: wf.Path, Where: "job " + key,
			Snippet: "calls the reusable workflow " + j.Uses + ", which is not read here"})
	}
	if present(j.Services) {
		r.c.add(Requirement{Key: Services, Strength: Declared,
			Evidence: Evidence{File: wf.Path, Where: "job " + key, Snippet: "services:"}})
	}
	if present(j.Container) {
		r.c.add(Requirement{Key: Container, Strength: Declared,
			Evidence: Evidence{File: wf.Path, Where: "job " + key, Snippet: "container:"}})
	}
	wd := ""
	if wf.Defaults != nil && wf.Defaults.Run != nil {
		wd = wf.Defaults.Run.WorkingDirectory
	}
	if j.Defaults != nil && j.Defaults.Run != nil && j.Defaults.Run.WorkingDirectory != "" {
		wd = j.Defaults.Run.WorkingDirectory
	}
	r.perhaps = maybe(j.ContinueOnError)
	maps.Copy(r.brought, elsewhere(wf.Env))
	maps.Copy(r.brought, elsewhere(j.Env))
	r.shell = shellOf(wf.Defaults, "")
	r.shell = shellOf(j.Defaults, r.shell)
	r.steps(wf.Path, j.Steps, wd, 0)
	r.repoFacts()
	return r.c.report(r.platform)
}

// RegistryJob reads a .latem/jobs.yaml job.
func RegistryJob(fsys fs.FS, job *registry.Job) Report {
	r := newReader(fsys, Leg{Labels: job.RunsOn})
	for i, st := range job.Steps {
		where := fmt.Sprintf("step %d", i+1)
		if st.Name != "" {
			where = fmt.Sprintf("step %q", st.Name)
		}
		if st.Container != nil {
			r.c.add(Requirement{Key: Container, Strength: Declared,
				Evidence: Evidence{File: registry.Path, Where: where, Snippet: "image: " + st.Container.Image}})
			continue
		}
		r.set = elsewhere(st.Env)
		r.script(st.Run, registry.Path, where, "", 0)
		r.set = nil
	}
	r.repoFacts()
	return r.c.report(r.platform)
}

type reader struct {
	fsys     fs.FS
	leg      Leg
	platform string
	c        *collector
	files    int
	// gradle notes a gradle build, which the repository's build files
	// qualify as Android's or not.
	gradle bool

	// perhaps: what is being read may not run. brought are the keys of what
	// something before it may have brought, set those the step at hand says
	// for itself, and shell what the job's steps run in.
	perhaps bool
	brought map[string]bool
	set     map[string]bool
	shell   string
}

// anything is the key in reader.brought for every tool there is.
const anything = "*"

// add records a requirement, with how sure it is.
func (r *reader) add(q Requirement, sure Certainty) {
	if r.perhaps || r.brought[anything] || r.brought[q.Key] || r.set[anything] || r.set[q.Key] || q.ProvidedBy != "" || q.Strength < Invoked {
		sure = Perhaps
	}
	q.Sure = sure
	r.c.add(q)
}

func (r *reader) bring(keys ...string) {
	for _, k := range keys {
		r.brought[k] = true
	}
}

// unread records what could not be read, which may bring anything.
func (r *reader) unread(ev Evidence) {
	r.c.unknown = append(r.c.unknown, ev)
	r.bring(anything)
}

// elsewhere is what variables may give another copy of, or the wrong one.
func elsewhere(env map[string]string) map[string]bool {
	out := map[string]bool{}
	bring := func(keys ...string) {
		for _, k := range keys {
			out[k] = true
		}
	}
	for name, value := range env {
		// A toolchain that an input or the event names is not the commit's.
		if expr.Has(value) {
			switch name {
			case "GOTOOLCHAIN":
				bring(Go)
			case "RUSTUP_TOOLCHAIN":
				bring(Rust)
			}
		}
		switch name {
		case "PATH", "BASH_ENV", "ENV":
			bring(anything)
		case "JAVA_HOME":
			bring(JDK)
		case "ANDROID_HOME", "ANDROID_SDK_ROOT":
			bring(AndroidSDK, AndroidEmulator)
		case "DEVELOPER_DIR":
			bring(IOSSimulator)
		case "GOROOT":
			bring(Go)
		}
	}
	return out
}

// maybe reports a continue-on-error that is not plainly false.
func maybe(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "false"
}

func shellOf(d *workflow.Defaults, shell string) string {
	if d != nil && d.Run != nil && d.Run.Shell != "" {
		return d.Run.Shell
	}
	return shell
}

// plainShell reports a `shell:` whose text is a shell script.
func plainShell(shell string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(shell), " ")
	switch path.Base(name) {
	case ".", "bash", "sh", "zsh": // "." is path.Base of nothing
		return true
	}
	return false
}

func newReader(fsys fs.FS, leg Leg) *reader {
	return &reader{fsys: fsys, leg: leg, platform: platformOf(leg.Labels), c: newCollector(),
		brought: map[string]bool{}}
}

func (r *reader) steps(file string, steps []workflow.Step, wd string, depth int) {
	outer := r.perhaps
	defer func() { r.perhaps = outer }()
	for i, st := range steps {
		where := fmt.Sprintf("step %d", i+1)
		if st.Name != "" {
			where = fmt.Sprintf("step %q", st.Name)
		}
		if r.skippedHere(st.If) {
			continue
		}
		r.perhaps = outer || !runsAlways(st.If) || maybe(st.ContinueOnError)
		stepWD := wd
		if st.WorkingDirectory != "" {
			stepWD = st.WorkingDirectory
		}
		if st.Uses != "" {
			r.action(file, where, st, depth)
			continue
		}
		r.set = elsewhere(st.Env)
		shell := st.Shell
		if shell == "" && depth == 0 {
			shell = r.shell
		}
		r.perhaps = r.perhaps || !plainShell(shell)
		r.script(r.substitute(st.Run), file, where, stepWD, 0)
		r.set = nil
	}
}

// runsAlways reports an if: that is true as long as nothing has failed,
// whatever else the run finds.
func runsAlways(cond string) bool {
	cond = strings.TrimSpace(cond)
	if inner, ok := strings.CutPrefix(cond, "${{"); ok && strings.HasSuffix(inner, "}}") {
		cond = strings.TrimSpace(strings.TrimSuffix(inner, "}}"))
	}
	switch strings.ReplaceAll(cond, " ", "") {
	case "", "true", "success()", "always()", "!cancelled()", "success()&&!cancelled()":
		return true
	}
	return false
}

// skippedHere reports whether an if: is false on this leg whatever the run
// finds: one that reads only runner.os and the matrix, as A58 decides at
// compile.
func (r *reader) skippedHere(cond string) bool {
	cond = strings.TrimSpace(cond)
	if cond == "" || r.platform == "" {
		return false
	}
	if expr.Has(cond) {
		spans, err := expr.Spans(cond)
		if err != nil || len(spans) != 1 || spans[0].Start != 0 || spans[0].End != len(cond) {
			return false
		}
		cond = spans[0].Prog.Source()
	}
	prog, err := expr.Parse(cond)
	if err != nil {
		return false
	}
	contexts, funcs := prog.References()
	for _, c := range contexts {
		if c != "runner" && c != "matrix" {
			return false
		}
	}
	for _, f := range funcs {
		switch f {
		case "contains", "startswith", "endswith", "format", "join", "tojson", "fromjson":
		default:
			return false
		}
	}
	if keys, computed := prog.ContextKeys("runner"); computed || slices.ContainsFunc(keys, func(k string) bool {
		return !strings.EqualFold(k, "os")
	}) {
		return false
	}
	v, err := prog.Eval(expr.Scope{Contexts: map[string]expr.Value{
		"runner": map[string]any{"os": r.platform}, "matrix": r.leg.Matrix,
	}})
	return err == nil && !expr.IsTruthy(v)
}

var matrixRef = regexp.MustCompile(`\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}`)
var anyExpr = regexp.MustCompile(`\$\{\{[^}]*\}\}`)

// substitute puts the leg's matrix values into a step's text, and a
// placeholder word for any other expression.
func (r *reader) substitute(s string) string {
	s = matrixRef.ReplaceAllStringFunc(s, func(m string) string {
		key := matrixRef.FindStringSubmatch(m)[1]
		if v, ok := r.leg.Matrix[key]; ok && !slices.Contains(r.leg.Computed, key) && !slices.Contains(r.leg.Computed, "*") {
			return fmt.Sprint(v)
		}
		return "$EXPR"
	})
	return anyExpr.ReplaceAllString(s, "$EXPR")
}

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}" && s != "[]"
}

// --- actions

type provider struct{ key, versionInput string }

// providers install a tool for the job: a requirement they meet asks the
// machine for nothing but what the action itself needs.
var providers = map[string]provider{
	"actions/setup-node":            {Node, "node-version"},
	"oven-sh/setup-bun":             {Bun, "bun-version"},
	"actions/setup-go":              {Go, "go-version"},
	"actions/setup-python":          {Python, "python-version"},
	"actions/setup-java":            {JDK, "java-version"},
	"android-actions/setup-android": {AndroidSDK, ""},
	"ruby/setup-ruby":               {Ruby, "ruby-version"},
	"gradle/actions/setup-gradle":   {Gradle, "gradle-version"},
	"dtolnay/rust-toolchain":        {Rust, "toolchain"},
	pnpmAction:                      {Node, ""},
}

// silent actions need nothing of the machine that the job does not already.
var silent = map[string]bool{
	"actions/checkout": true, "actions/cache": true, "actions/upload-artifact": true,
	"actions/download-artifact": true, "dorny/paths-filter": true, "actions/github-script": true,
	"actions/cache/restore": true, "actions/cache/save": true,
}

// installsNothing are the common actions that are not read either, and are
// known to put no tool of latem's list anywhere.
var installsNothing = map[string]bool{
	"swatinem/rust-cache": true, "golangci/golangci-lint-action": true, "codecov/codecov-action": true,
	"softprops/action-gh-release": true, "actions/labeler": true, "actions/configure-pages": true,
	"actions/upload-pages-artifact": true, "actions/attest-build-provenance": true, "github/codeql-action/upload-sarif": true,
}

func (r *reader) action(file, where string, st workflow.Step, depth int) {
	uses := st.Uses
	ev := Evidence{File: file, Where: where, Snippet: "uses: " + uses}
	with := map[string]any{}
	_ = json.Unmarshal(st.With, &with)
	input := func(k string) string {
		if v, ok := with[k]; ok {
			return r.substitute(fmt.Sprint(v))
		}
		return ""
	}

	if strings.HasPrefix(uses, "docker://") {
		r.c.add(Requirement{Key: Container, Strength: Invoked, Evidence: ev})
		return
	}
	if strings.HasPrefix(uses, "./") {
		r.localAction(file, where, uses, depth)
		return
	}
	name, _, _ := strings.Cut(strings.ToLower(uses), "@")
	if p, ok := providers[name]; ok {
		q := Requirement{Key: p.key, Strength: Invoked, ProvidedBy: name, Evidence: ev}
		if p.versionInput != "" {
			if v := input(p.versionInput); v != "" && !strings.Contains(v, "$EXPR") {
				q.Version, q.VersionStrength = v, Declared
			}
		}
		if p.key == Ruby && input("bundler-cache") == "true" {
			r.c.add(Requirement{Key: Bundler, Strength: Invoked, ProvidedBy: name, Evidence: ev})
		}
		r.c.add(q)
		r.bring(p.key)
		return
	}
	switch {
	case silent[name]:
	case name == "maxim-lobanov/setup-xcode":
		q := Requirement{Key: Xcode, Strength: Invoked, Evidence: ev}
		if v := input("xcode-version"); v != "" && !strings.Contains(v, "$EXPR") {
			q.Version, q.VersionStrength = majorOf(v), Declared
		}
		r.c.add(q)
	case name == "reactivecircus/android-emulator-runner":
		// It brings what it lacks of the SDK itself.
		r.add(Requirement{Key: AndroidEmulator, Strength: Invoked, Evidence: ev}, Perhaps)
		level := input("api-level")
		if strings.Contains(level, "$") {
			level = ""
		}
		r.add(Requirement{Key: AndroidSDK, Strength: Invoked, Version: level, Evidence: ev}, Perhaps)
		r.bring(AndroidSDK, AndroidEmulator)
		r.script(input("script"), file, where, "", 0)
	case strings.HasPrefix(name, "docker/"):
		r.add(Requirement{Key: DockerDaemon, Strength: Invoked, Evidence: ev}, Called)
	case name == "cloudflare/wrangler-action":
		r.add(Requirement{Key: Node, Strength: Invoked, Evidence: ev}, Used)
		cmd := input("command")
		if cmd == "" {
			cmd = "deploy"
		}
		r.wrangler(append([]string{"wrangler"}, strings.Fields(cmd)...), input("workingDirectory"), ev)
	case name == "expo/expo-github-action":
		r.add(Requirement{Key: Node, Strength: Invoked, Evidence: ev}, Used)
	default:
		had := r.brought[anything]
		r.unread(Evidence{File: file, Where: where,
			Snippet: "uses: " + uses + " — a remote action, whose contents are not read here"})
		if installsNothing[name] && !had {
			delete(r.brought, anything)
		}
	}
}

func (r *reader) localAction(file, where, uses string, depth int) {
	dir := path.Clean(strings.TrimPrefix(uses, "./"))
	if depth >= maxActionDepth || !fs.ValidPath(dir) {
		r.unread(Evidence{File: file, Where: where, Snippet: "uses: " + uses})
		return
	}
	for _, name := range []string{"action.yml", "action.yaml"} {
		data, err := fs.ReadFile(r.fsys, path.Join(dir, name))
		if err != nil {
			continue
		}
		a, err := workflow.ParseAction(data, dir)
		if err != nil {
			break
		}
		actionFile := path.Join(dir, name)
		switch strings.ToLower(a.Runs.Using) {
		case "composite":
			r.steps(actionFile, a.Runs.Steps, "", depth+1)
		case "docker":
			r.c.add(Requirement{Key: Container, Strength: Invoked,
				Evidence: Evidence{File: file, Where: where, Snippet: "uses: " + uses + " (a Docker action)"}})
		default:
			r.add(Requirement{Key: Node, Strength: Invoked,
				Evidence: Evidence{File: file, Where: where, Snippet: "uses: " + uses + " (a JavaScript action)"}}, Called)
			r.bring(anything) // what it does is not read
		}
		return
	}
	r.unread(Evidence{File: file, Where: where,
		Snippet: "uses: " + uses + " — no action.yml there"})
}

// --- scripts

// script reads the commands a shell script runs. file and where name it for
// evidence; wd is the directory it runs in, relative to the repository.
func (r *reader) script(text, file, where, wd string, depth int) {
	outer := r.perhaps
	defer func() { r.perhaps = outer }()
	for _, c := range commands(text) {
		if c.finds {
			r.bring(anything)
			continue
		}
		r.perhaps = outer || c.perhaps
		ev := Evidence{File: file, Where: where, Snippet: c.text}
		if where == "" {
			ev = Evidence{File: file, Line: c.line, Snippet: c.text}
		}
		r.command(c, ev, wd, depth)
	}
}

func (r *reader) command(c command, ev Evidence, wd string, depth int) {
	// A command run through bundle exec, bunx or npx comes from the
	// project's Gemfile or package registry, not from the machine's PATH.
	var provider string
	for _, w := range c.wrappers {
		switch w {
		case "bundle exec":
			provider = "bundler"
		case "bunx", "bun x":
			provider = "bunx"
		case "npx", "pnpm dlx", "pnpm exec", "yarn dlx", "yarn exec":
			provider = w
		}
	}
	words := c.words
	name := path.Base(words[0])
	args := words[1:]
	need := func(key string, sure Certainty) {
		if strings.Contains(words[0], "/") && name != "gradlew" {
			sure = Perhaps // that copy of it, wherever a step finds another
		}
		r.add(Requirement{Key: key, Strength: Invoked, ProvidedBy: provider, Evidence: ev}, sure)
	}
	add := func(key string) { need(key, Used) }
	// call is for the commands that are the tool's own.
	call := func(key string) { need(key, Called) }
	defer r.bring(broughtBy(c)...)
	if dd := c.env["DEVELOPER_DIR"]; dd != "" {
		if v := xcodeVersionIn(dd); v != "" {
			r.c.add(Requirement{Key: Xcode, Version: v, Strength: Invoked, VersionStrength: Declared, Evidence: ev})
		}
	}
	switch name {
	case "xcodebuild":
		add(Xcode)
		r.xcodebuild(args, ev)
	case "xcrun":
		add(Xcode)
		if tool := firstNonFlag(args); tool != "" {
			switch tool {
			case "simctl":
				call(IOSSimulator)
			case "notarytool", "stapler":
				add(Notarize)
			}
		}
	case "xcode-select":
		add(Xcode)
		for i, a := range args {
			if (a == "-s" || a == "--switch") && i+1 < len(args) {
				if v := xcodeVersionIn(args[i+1]); v != "" {
					r.c.add(Requirement{Key: Xcode, Version: v, Strength: Invoked, VersionStrength: Declared, Evidence: ev})
				}
			}
		}
	case "simctl":
		call(IOSSimulator)
	case "codesign":
		add(Codesign)
	case "security":
		switch firstNonFlag(args) {
		case "create-keychain", "import", "set-key-partition-list", "find-identity", "unlock-keychain":
			add(Codesign)
		}
	case "notarytool", "stapler":
		add(Notarize)
	case "swift":
		add(Swift)
	case "xcodegen":
		call(XcodeGen)
	case "pod":
		call(CocoaPods)
	case "fastlane":
		call(Fastlane)
		add(Ruby)
	case "bundle":
		add(Bundler)
		call(Ruby)
	case "gem", "ruby":
		call(Ruby)
	case "gradlew", "gradle":
		add(Gradle)
		call(JDK)
		r.gradle = true
		for _, a := range args {
			if strings.Contains(a, "assemble") || strings.Contains(a, "bundle") || strings.Contains(a, "AndroidTest") {
				add(AndroidSDK)
			}
		}
	case "sdkmanager", "avdmanager", "adb", "aapt", "aapt2", "apksigner", "zipalign":
		call(AndroidSDK)
	case "bundletool":
		add(AndroidSDK)
	case "emulator":
		call(AndroidEmulator)
		call(AndroidSDK)
	case "java", "javac", "keytool", "jarsigner":
		call(JDK)
	case "expo":
		r.expo(args, ev)
	case "eas", "eas-cli":
		if slices.Contains(args, "build") && slices.Contains(args, "--local") {
			r.nativeBuild(flagValue(args, "--platform", "-p"), ev)
		}
	case "docker", "docker-compose", "podman":
		if sub := firstNonFlag(args); sub != "" || name != "docker" {
			add(DockerDaemon)
		}
	case "wrangler":
		add(Node)
		r.wrangler(words, wd, ev)
	case "node", "npm", "npx":
		call(Node)
		r.packageScript(name, args, wd, depth)
	case "pnpm", "yarn", "corepack":
		add(Node)
		r.packageScript(name, args, wd, depth)
	case "bun":
		call(Bun)
		r.packageScript(name, args, wd, depth)
	case "go", "gofmt":
		call(Go)
	case "python3", "pip3":
		call(Python)
	case "python", "pip", "pipx", "uv", "poetry":
		add(Python)
	case "cargo", "rustc":
		if len(args) > 0 && strings.HasPrefix(args[0], "+") {
			add(Rust)
			r.bring(Rust) // +nightly is rustup's, which fetches it
		} else {
			call(Rust)
		}
	case "rustup":
		add(Rust)
	case "playwright":
		if slices.Contains(args, "install") {
			add(Playwright)
			if slices.Contains(args, "--with-deps") {
				add(Apt)
			}
		}
	case "brew":
		add(Brew)
	case "apt-get", "apt", "dpkg":
		add(Apt)
	case "eval":
		r.unread(Evidence{File: ev.File, Line: ev.Line, Where: ev.Where,
			Snippet: ev.Snippet + " — eval runs text read at run time"})
	case "bash", "sh", "zsh", "source", ".":
		// A script's own `bash -c '…'`: its text is the script. Nothing here
		// runs it.
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				r.script(args[i+1], ev.File, ev.Where, wd, depth)
				return
			}
		}
		if s := firstNonFlag(args); s != "" {
			r.follow(s, wd, ev, depth)
			if strings.HasPrefix(s, "/") {
				r.bring(anything)
			}
		} else {
			r.bring(anything) // what is piped in: curl … | sh
		}
	default:
		if strings.Contains(words[0], "/") || strings.HasSuffix(words[0], ".sh") {
			r.follow(words[0], wd, ev, depth)
		}
		if strings.Contains(strings.ToLower(name), "xcode") {
			for _, a := range args {
				if versionWord.MatchString(a) {
					r.c.add(Requirement{Key: Xcode, Version: majorOf(a), Strength: Inferred, Evidence: ev})
				}
			}
		}
	}
	provider = ""
	if slices.Contains(c.wrappers, "sudo") {
		add(Sudo)
	}
	switch {
	case slices.Contains(c.wrappers, "bundle exec"):
		add(Bundler)
		call(Ruby)
	case slices.Contains(c.wrappers, "bunx") || slices.Contains(c.wrappers, "bun x"):
		call(Bun)
	case slices.Contains(c.wrappers, "npx"):
		call(Node)
	}
}

var versionWord = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)

func (r *reader) xcodebuild(args []string, ev Evidence) {
	add := func(key string) { r.add(Requirement{Key: key, Strength: Invoked, Evidence: ev}, Called) }
	test := slices.Contains(args, "test") || slices.Contains(args, "test-without-building")
	for i, a := range args {
		if i+1 >= len(args) {
			break
		}
		v := args[i+1]
		switch a {
		case "-destination":
			switch {
			case strings.Contains(v, "platform=iOS"), strings.Contains(v, "platform=iPadOS"):
				add(IOSSDK)
				if strings.Contains(v, "Simulator") && !strings.Contains(v, "generic/") && test {
					add(IOSSimulator)
				}
			case strings.Contains(v, "id=") && test:
				add(IOSSDK)
				add(IOSSimulator)
			case strings.Contains(v, "platform=macOS"):
				add(MacOSApp)
			}
		case "-sdk":
			switch {
			case strings.HasPrefix(v, "iphone"):
				add(IOSSDK)
			case strings.HasPrefix(v, "macosx"):
				add(MacOSApp)
			}
		}
	}
	if slices.Contains(args, "-exportArchive") {
		add(Codesign)
	}
}

func (r *reader) expo(args []string, ev Evidence) {
	r.add(Requirement{Key: Node, Strength: Invoked, Evidence: ev}, Used)
	switch sub := firstNonFlag(args); sub {
	case "prebuild":
		r.nativeBuild(flagValue(args, "--platform", "-p"), ev)
	case "run:ios":
		r.nativeBuild("ios", ev)
	case "run:android":
		r.nativeBuild("android", ev)
	}
}

// nativeBuild is a React Native build done on this machine, for platform —
// ios, android, or both when it is all or not said.
func (r *reader) nativeBuild(platform string, ev Evidence) {
	add := func(key string) { r.add(Requirement{Key: key, Strength: Invoked, Evidence: ev}, Used) }
	if platform == "" || platform == "all" || platform == "ios" {
		add(Xcode)
		add(IOSSDK)
		add(CocoaPods)
	}
	if platform == "" || platform == "all" || platform == "android" {
		add(AndroidSDK)
		add(JDK)
	}
}

func (r *reader) wrangler(words []string, wd string, ev Evidence) {
	args := words[1:]
	if slices.Contains(args, "containers") {
		r.c.add(Requirement{Key: DockerDaemon, Strength: Invoked, Evidence: ev})
		return
	}
	if !slices.Contains(args, "deploy") {
		return
	}
	// A deploy builds the image of a Worker with containers, so it talks to
	// a daemon whenever the Worker's config declares one.
	cfg := flagValue(args, "--config", "-c")
	var candidates []string
	if cfg != "" {
		candidates = []string{path.Join(wd, cfg)}
	} else {
		for _, n := range []string{"wrangler.jsonc", "wrangler.json", "wrangler.toml"} {
			candidates = append(candidates, path.Join(wd, n))
		}
	}
	for _, p := range candidates {
		p = path.Clean(p)
		data, err := readCapped(r.fsys, p)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), `"containers"`) || strings.Contains(string(data), "[[containers]]") {
			r.c.add(Requirement{Key: DockerDaemon, Strength: Inferred,
				Evidence: Evidence{File: ev.File, Line: ev.Line, Where: ev.Where,
					Snippet: ev.Snippet + " — " + p + " declares containers"}})
		}
		return
	}
}

// packageScript follows `bun run X`, `npm run X`, `pnpm X` and the like to
// package.json's script X.
func (r *reader) packageScript(tool string, args []string, wd string, depth int) {
	if depth >= maxScriptDepth || len(args) == 0 {
		return
	}
	name := args[0]
	if slices.Contains([]string{"install", "i", "ci", "add"}, name) {
		r.installScripts(wd)
		return
	}
	if name == "run" || name == "run-script" {
		if len(args) < 2 {
			return
		}
		name = args[1]
	} else if tool == "npm" || tool == "node" || tool == "npx" || tool == "corepack" {
		return // npm X is a command of npm's, not a script
	}
	file := path.Clean(path.Join(wd, "package.json"))
	data, err := readCapped(r.fsys, file)
	if err != nil {
		return
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	if body, ok := pkg.Scripts[name]; ok && r.files < maxScriptFiles {
		r.files++
		r.script(body, file, "scripts."+name, wd, depth+1)
	}
}

// lifecycleScripts are the scripts a package manager runs during an install.
var lifecycleScripts = []string{"preinstall", "install", "postinstall", "prepare"}

// installScripts is what an install runs besides fetching: each package's
// lifecycle scripts, the root's and its workspaces'. They run whatever CLI
// they name from node_modules/.bin, and those start with `#!/usr/bin/env
// node`: `bun install` in take-one ran the extension's `wxt prepare` on a
// Mac whose only Node was too old for it, and no needs said Node at all.
func (r *reader) installScripts(wd string) {
	root := path.Clean(path.Join(wd, "package.json"))
	data, err := readCapped(r.fsys, root)
	if err != nil {
		return
	}
	var pkg struct {
		Scripts    map[string]string `json:"scripts"`
		Workspaces json.RawMessage   `json:"workspaces"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	files := []string{root}
	var globs []string
	if json.Unmarshal(pkg.Workspaces, &globs) != nil {
		var nested struct {
			Packages []string `json:"packages"`
		}
		_ = json.Unmarshal(pkg.Workspaces, &nested)
		globs = nested.Packages
	}
	for _, g := range globs {
		matches, err := fs.Glob(r.fsys, path.Clean(path.Join(wd, g, "package.json")))
		if err == nil {
			files = append(files, matches...)
		}
	}
	for _, file := range files {
		if r.files >= maxScriptFiles {
			return
		}
		r.files++
		data, err := readCapped(r.fsys, file)
		if err != nil {
			continue
		}
		var p struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(data, &p) != nil {
			continue
		}
		for _, name := range lifecycleScripts {
			if body, ok := p.Scripts[name]; ok {
				r.c.add(Requirement{Key: Node, Strength: Inferred,
					Evidence: Evidence{File: file, Where: "scripts." + name, Snippet: body}})
				return
			}
		}
	}
}

// follow reads a script a step runs, when it is in the repository.
func (r *reader) follow(p, wd string, ev Evidence, depth int) {
	for _, prefix := range []string{"$EXPR/", "$GITHUB_WORKSPACE/", "${GITHUB_WORKSPACE}/", "./"} {
		p = strings.TrimPrefix(p, prefix)
	}
	if strings.ContainsAny(p, "$*?") {
		r.unread(Evidence{File: ev.File, Line: ev.Line, Where: ev.Where,
			Snippet: ev.Snippet + " — a script named at run time"})
		return
	}
	full := path.Clean(path.Join(wd, p))
	if strings.HasPrefix(p, "/") || !fs.ValidPath(full) {
		return // a system command by path
	}
	if depth >= maxScriptDepth || r.files >= maxScriptFiles {
		r.unread(Evidence{File: ev.File, Line: ev.Line, Where: ev.Where,
			Snippet: ev.Snippet + " — not followed: too deep or too many scripts"})
		return
	}
	data, err := readCapped(r.fsys, full)
	// A script that cds first names the next one from where it went, which
	// this does not track: ci/prebuild.sh, from packages/app/ci/android/,
	// after a cd to packages/app. So the folders above the script are tried.
	for dir := wd; err != nil && dir != "." && dir != ""; dir = path.Dir(dir) {
		if up := path.Clean(path.Join(path.Dir(dir), p)); fs.ValidPath(up) {
			if b, e := readCapped(r.fsys, up); e == nil {
				data, full, err = b, up, nil
			}
		}
	}
	if err != nil {
		r.unread(Evidence{File: ev.File, Line: ev.Line, Where: ev.Where,
			Snippet: ev.Snippet + " — " + full + " is not in the repository"})
		return
	}
	r.files++
	outer := r.perhaps
	defer func() { r.perhaps = outer }()
	// Another language's file is read for the commands in it all the same,
	// and none of them is sure.
	if first, _, _ := strings.Cut(string(data), "\n"); strings.HasPrefix(first, "#!") && !shellLine.MatchString(first) {
		r.perhaps = true
	}
	r.script(string(data), full, "", path.Dir(full), depth+1)
}

var shellLine = regexp.MustCompile(`\b(ba|z|da|k)?sh\b`)

func readCapped(fsys fs.FS, p string) ([]byte, error) {
	if fsys == nil {
		return nil, fs.ErrNotExist
	}
	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}
	if len(data) > maxScriptBytes {
		return data[:maxScriptBytes], nil
	}
	return data, nil
}

// --- repository facts

var (
	compileSdk   = regexp.MustCompile(`compileSdk(?:Version)?\s*[=(]?\s*([0-9]+)`)
	jvmToolchain = regexp.MustCompile(`jvmToolchain\s*\(\s*([0-9]+)\s*\)`)
)

// repoFacts qualifies what the commands asked for with what the repository
// declares: the Xcode in .xcode-version, an Android project behind a gradle
// build, the SDK and JDK its build files name.
func (r *reader) repoFacts() {
	if q, ok := r.c.reqs[Xcode]; ok && q.VersionStrength < Declared {
		if data, err := readCapped(r.fsys, ".xcode-version"); err == nil {
			if v := majorOf(strings.TrimSpace(string(data))); v != "" {
				r.c.add(Requirement{Key: Xcode, Version: v, Strength: Inferred, VersionStrength: Declared,
					Evidence: Evidence{File: ".xcode-version", Line: 1, Snippet: strings.TrimSpace(string(data))}})
			}
		}
	}
	if !r.gradle {
		return
	}
	for _, f := range []string{"app/build.gradle.kts", "app/build.gradle", "android/app/build.gradle.kts", "android/app/build.gradle"} {
		data, err := readCapped(r.fsys, f)
		if err != nil || !strings.Contains(string(data), "android") {
			continue
		}
		q := Requirement{Key: AndroidSDK, Strength: Inferred, Evidence: Evidence{File: f, Snippet: "an Android build"}}
		if m := compileSdk.FindSubmatch(data); m != nil {
			q.Version, q.VersionStrength = string(m[1]), Declared
		}
		r.c.add(q)
		if m := jvmToolchain.FindSubmatch(data); m != nil {
			r.c.add(Requirement{Key: JDK, Version: string(m[1]), Strength: Inferred, VersionStrength: Declared,
				Evidence: Evidence{File: f, Snippet: "jvmToolchain(" + string(m[1]) + ")"}})
		}
		return
	}
}

// --- helpers

var xcodePath = regexp.MustCompile(`Xcode[_-]?([0-9]+(?:\.[0-9]+)*)(?:[-_ ]?[Bb]eta)?\.app`)

// xcodeVersionIn reads the Xcode a path names: /Applications/Xcode_27.app.
func xcodeVersionIn(p string) string {
	if m := xcodePath.FindStringSubmatch(p); m != nil {
		return majorOf(m[1])
	}
	return ""
}

// majorOf is a version's first number: 27 of 27.0.1.
func majorOf(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, '.'); i >= 0 {
		v = v[:i]
	}
	if !versionWord.MatchString(v) {
		return ""
	}
	return v
}

func firstNonFlag(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// flagValue reads --flag value or --flag=value.
func flagValue(args []string, names ...string) string {
	for i, a := range args {
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, n+"="); ok {
				return v
			}
		}
	}
	return ""
}
