package needs

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Abyssinia-Labs/latem/internal/workflow"
)

// sureOf reads a job whose steps are given as YAML, on a Mac.
func sureOf(t *testing.T, files fstest.MapFS, job string) Report {
	t.Helper()
	wf, err := workflow.Parse([]byte("on: push\njobs:\n  j:\n    runs-on: macos-latest\n"+job), "w.yml")
	if err != nil {
		t.Fatal(err)
	}
	return Job(files, wf, "j", Leg{Labels: []string{"macos-latest"}, Computed: workflow.ComputedMatrix(wf, "j")})
}

func TestSure(t *testing.T) {
	files := fstest.MapFS{
		"ci/build.sh":  {Data: []byte("#!/usr/bin/env bash\nset -e\ngo build ./...\n")},
		"ci/tool.py":   {Data: []byte("#!/usr/bin/env python3\ngo build\n")},
		"package.json": {Data: []byte(`{"scripts":{"build":"go build ./..."}}`)},
	}
	steps := func(lines ...string) string {
		out := "    steps:\n"
		for _, l := range lines {
			if strings.HasPrefix(l, "uses:") {
				out += "      - " + l + "\n"
				continue
			}
			out += "      - run: |\n          " + strings.ReplaceAll(l, "\n", "\n          ") + "\n"
		}
		return out
	}
	for _, tc := range []struct {
		name, job, key string
		want           Certainty
	}{
		{"a step runs it", steps("go build ./..."), Go, Called},
		{"after a checkout and a cache", steps("uses: actions/checkout@v4", "uses: actions/cache@v4", "go test ./..."), Go, Called},
		{"in a script of the repository", steps("./ci/build.sh"), Go, Called},
		{"in a script of package.json", steps("bun run build"), Go, Called},
		{"after a cd", steps("cd app && go build"), Go, Called},
		{"into a file", steps("go vet ./... > out.txt 2>&1"), Go, Called},
		{"in a substitution", steps(`echo "$(go env GOPATH)"`), Go, Called},
		{"before the job changes PATH", steps("go install x.dev/y\nexport PATH=\"$PATH:$(go env GOPATH)/bin\""), Go, Called},
		{"and again after it was skipped", "    steps:\n      - if: github.ref == 'refs/heads/main'\n        run: go build\n      - run: go test ./...\n", Go, Called},
		{"a condition that always holds", "    steps:\n      - if: ${{ !cancelled() }}\n        run: go build\n", Go, Called},
		{"pnpm wants Node", steps("pnpm install"), Node, Used},
		{"npm is Node's", steps("npm ci"), Node, Called},
		{"gradlew runs on a JDK", steps("./gradlew test"), JDK, Called},
		{"a simulator", steps("xcrun simctl boot 'iPhone 18'"), IOSSimulator, Called},

		{"a step that may be skipped", "    steps:\n      - if: github.ref == 'refs/heads/main'\n        run: go build\n", Go, Perhaps},
		{"a step that may fail", "    steps:\n      - continue-on-error: true\n        run: go build\n", Go, Perhaps},
		{"a job that may fail", "    continue-on-error: true\n" + steps("go build"), Go, Perhaps},
		{"another shell's text", "    steps:\n      - shell: python\n        run: go build\n", Go, Perhaps},
		{"another language's script", steps("./ci/tool.py"), Go, Perhaps},
		{"only if it is there", steps("if command -v go; then\n  go build\nfi"), Go, Perhaps},
		{"only if it is there, on one line", steps("command -v go && go build"), Go, Perhaps},
		{"or something else", steps("go build || true"), Go, Perhaps},
		{"in a function", steps("build() {\n  go build\n}\necho no"), Go, Perhaps},
		{"after a script may have ended", steps("if [ -z \"$X\" ]; then exit 0; fi\ngo build"), Go, Perhaps},
		{"after set +e", steps("set +e\ngo build"), Go, Perhaps},
		{"after an action nobody read", steps("uses: some/action@v1", "go build"), Go, Perhaps},
		{"after an installer", steps("curl -fsSL https://x.dev/i | sh", "go build"), Go, Perhaps},
		{"after a version manager", steps("mise install", "go build"), Go, Perhaps},
		{"after the job installs it", steps("brew install go@1.26", "go build"), Go, Perhaps},
		{"after a script writes to GITHUB_PATH", steps(`echo "$HOME/go/bin" >> "$GITHUB_PATH"`, "go build"), Go, Perhaps},
		{"with a PATH of its own", "    env:\n      PATH: /opt/go/bin\n" + steps("go build"), Go, Perhaps},
		{"by a path", steps("/usr/local/go/bin/go build"), Go, Perhaps},
		{"with a JAVA_HOME of its own", "    steps:\n      - env:\n          JAVA_HOME: /x\n        run: ./gradlew test\n", JDK, Perhaps},
		{"which a setup action brings", steps("uses: actions/setup-go@v5", "go build"), Go, Perhaps},
		{"through bunx", steps("bunx pod install"), CocoaPods, Perhaps},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, ok := sureOf(t, files, tc.job).Get(tc.key)
			if !ok {
				t.Fatalf("the job was not read to need %s at all", tc.key)
			}
			if q.Sure != tc.want {
				t.Errorf("Sure = %d, want %d (%+v)", q.Sure, tc.want, q.Evidence)
			}
		})
	}
}

// Installing another tool leaves this one as sure as it was, and so does a
// step's own variable for the steps after it.
func TestSure_IsLostForWhatMayHaveComeOnly(t *testing.T) {
	r := sureOf(t, nil, `    steps:
      - run: brew install xcbeautify swiftlint
      - run: npm install -g eas-cli
      - env: {GOROOT: /x}
        run: go version
      - run: go build
`)
	for _, key := range []string{Go, Node} {
		if q, _ := r.Get(key); q.Sure != Called {
			t.Errorf("%s: Sure = %d, want Called", key, q.Sure)
		}
	}
}

// A version that an expression gives is no version of the commit's.
func TestJob_AMatrixValueFromAnInputIsNoVersion(t *testing.T) {
	const job = `    strategy:
      matrix:
        api: %s
    steps:
      - uses: reactivecircus/android-emulator-runner@v2
        with: {api-level: "${{ matrix.api }}"}
`
	for in, want := range map[string]string{"[36]": "36", "${{ fromJSON(inputs.levels) }}": ""} {
		wf, err := workflow.Parse([]byte("on: push\njobs:\n  j:\n    runs-on: macos-latest\n"+strings.Replace(job, "%s", in, 1)), "w.yml")
		if err != nil {
			t.Fatal(err)
		}
		r := Job(nil, wf, "j", Leg{Matrix: map[string]any{"api": 36}, Computed: workflow.ComputedMatrix(wf, "j")})
		if q, _ := r.Get(AndroidSDK); q.Version != want {
			t.Errorf("matrix api: %s read as version %q, want %q", in, q.Version, want)
		}
	}
}
