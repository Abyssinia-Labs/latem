package needs

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Gap is something a job needs that the runner it would run on does not have
// (A59).
type Gap struct {
	Requirement Requirement
	// Missing is what is wanting: "Xcode 27", "an iOS simulator runtime".
	Missing string
	// Have is what the machine has instead, when it has something.
	Have string
	// File is set on a tool that is there in another version than the job's
	// commit asks for, and is the file that asks (A127). Missing is then the
	// version it wants and Have the one it gets, and the job runs all the same.
	File string
	// Fix are commands that would close it, each an argv: `latem setup` runs
	// one as it is, once asked, and never through a shell (INV-3). Yours are
	// commands too, for a person to type: they want sudo, or a licence read
	// and accepted, which latem never does (A60). Manual are steps for a
	// person that no command is.
	Fix    [][]string
	Yours  [][]string
	Manual []string
}

// Another is a gap that is only another version, said whole: "Bun has
// another version: .bun-version asks for 1.3.3, this machine has 1.4.5". got
// is the words between the two: "this machine has".
func (g Gap) Another(got string) string {
	tool := strings.TrimSuffix(g.Missing, " "+g.Requirement.Version)
	return fmt.Sprintf("%s has another version: %s asks for %s, %s %s", tool, g.File, g.Requirement.Version, got, g.Have)
}

// Fixes renders Fix as command lines a person could type.
func (g Gap) Fixes() []string { return commandLines(g.Fix) }

// YourLines renders Yours as lines to type.
func (g Gap) YourLines() []string { return commandLines(g.Yours) }

func commandLines(argvs [][]string) []string {
	out := make([]string, len(argvs))
	for i, argv := range argvs {
		out[i] = CommandLine(argv)
	}
	return out
}

// CommandLine renders argv as one line to type, quoting what a shell would
// otherwise read: sdkmanager "platforms;android-36".
func CommandLine(argv []string) string { return tools.CommandLine(argv) }

// Executors, as a runner's config names them.
const (
	ExecutorNative = "native"
	ExecutorDocker = "docker"
	ExecutorTart   = "tart"
)

// bundlerPackages is Bundler in each Linux family's packages. It is not on
// latem's own list (A125): it comes with a Ruby.
var bundlerPackages = map[string]string{
	system.FamilyArch: "ruby-bundler", system.FamilyDebian: "ruby-bundler", system.FamilyFedora: "rubygem-bundler",
}

// gapOf is a gap closed by steps of latem's list.
func gapOf(q Requirement, missing, have string, steps []tools.Step) Gap {
	g := Gap{Requirement: q, Missing: missing, Have: have}
	for _, s := range steps {
		switch {
		case len(s.Argv) > 0 && s.Person:
			g.Yours = append(g.Yours, s.Argv)
		case len(s.Argv) > 0:
			g.Fix = append(g.Fix, s.Argv)
		case s.Line != "":
			g.Manual = append(g.Manual, s.Line)
		}
		if s.Words != "" {
			g.Manual = append(g.Manual, s.Words)
		}
	}
	return g
}

// InstallLine is the command that installs a requirement on host, for doctor
// to say: a package on Linux, Homebrew on a Mac. "" when latem knows none.
func InstallLine(host system.Host, key, version string) string {
	t, ok := tools.ForNeed(key)
	if !ok {
		return ""
	}
	steps, _ := tools.Choice{Tool: t, Version: version}.Steps(host)
	if len(steps) == 0 {
		return ""
	}
	return CommandLine(steps[0].Argv)
}

// PackageLine is the line that installs a package a family calls name.
func PackageLine(family, name string) string {
	return CommandLine(tools.PackageInstall(family, name))
}

// AndroidJDK is the JDK an Android job gets when it does not name one, which
// few do. 17 is AGP 9's minimum and its default, not its maximum. What turns
// a newer JDK away is Gradle: each release runs on the Javas it lists, and
// Java 27 needs Gradle 9.8.0, where Expo's generated android/ has 9.4.1. So
// 17 is the one every project here builds with, and what the mini uses.
const AndroidJDK = 17

// WantedJDK is the major a job's JDK requirement comes to: the one it names,
// or Android's. 0 asks for any.
func WantedJDK(r Report, q Requirement) int {
	if n, err := strconv.Atoi(q.Version); err == nil {
		return n
	}
	if r.Kind == KindAndroid {
		return AndroidJDK
	}
	return 0
}

// joinInts is versions as a person lists them: "17, 21".
func joinInts(ns []int) string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ", ")
}

// Gaps compares what a job needs with what the machine has, for a job that
// would run on a runner of executor. Only a native runner's needs are the
// host's: a docker runner's are its image's, which this does not open, save
// for what no image can give — a Docker daemon, and services; a tart
// runner's live in its VM, and are not known here.
func Gaps(r Report, t system.Toolchains, executor string) []Gap {
	var gaps []Gap
	add := func(q Requirement, missing, have string, fix [][]string, manual ...string) {
		gaps = append(gaps, Gap{Requirement: q, Missing: missing, Have: have, Fix: fix, Manual: manual})
	}
	// The machine says, when it has been asked; a report's platform is what
	// the job's labels hoped for.
	host := t.Host
	if host.OS == "" && r.Platform == "Linux" {
		host.OS = r.Platform
	}
	linux := host.Linux()
	for _, q := range r.Requires {
		switch q.Key {
		case DockerDaemon:
			if executor == ExecutorDocker {
				add(q, "a Docker daemon", "", nil,
					"latem's docker runner gives a step no Docker daemon; run this job on a native Linux runner")
				continue
			}
		case Services, Container:
			add(q, q.Key+":", "", nil, "latem does not run a job's "+q.Key+": (A44); it needs a job of its own")
			continue
		}
		if executor != ExecutorNative || q.ProvidedBy != "" {
			continue
		}
		switch q.Key {
		case Xcode:
			switch {
			case len(t.Xcodes) == 0:
				add(q, xcodeName(q.Version), "", nil, "install "+xcodeName(q.Version)+" from the App Store, or with xcodes")
			case q.Version != "" && !t.HasXcode(q.Version):
				add(q, xcodeName(q.Version), "Xcode "+t.XcodeVersions(), nil,
					"install "+xcodeName(q.Version)+" beside the one there; a step selects it with DEVELOPER_DIR")
			case !t.XcodeSelected():
				gaps = append(gaps, xcodeSelectGap(q, t))
			}
		case IOSSimulator:
			// With the Command Line Tools selected, simctl answers nothing and
			// xcodebuild cannot download one: selecting Xcode comes first.
			if len(t.Xcodes) > 0 && t.XcodeSelected() && !t.HasIOSRuntime() {
				add(q, "an iOS simulator runtime", "", [][]string{{"xcodebuild", "-downloadPlatform", "iOS"}})
			}
		case JDK:
			want := WantedJDK(r, q)
			if !t.HasJDK(want) {
				have := ""
				if len(t.JDKs) > 0 {
					have = "JDK " + joinInts(t.JDKs)
				}
				if want == 0 {
					want = AndroidJDK
				}
				c := toolFor(JDK, strconv.Itoa(want))
				steps, _ := c.Steps(host)
				gaps = append(gaps, gapOf(q, c.Title(), have, steps))
			}
		case AndroidSDK:
			gaps = append(gaps, androidGaps(q, t, linux)...)
		case AndroidEmulator:
			if !t.AndroidEmulator {
				add(q, "the Android emulator", "", [][]string{{"sdkmanager", "emulator"}},
					"accept the SDK's licences first, by hand: sdkmanager --licenses")
			}
		case DockerDaemon:
			if !t.Tools["docker"] {
				steps, _ := toolFor(DockerDaemon, "").Steps(host)
				gaps = append(gaps, gapOf(q, "Docker", "", steps))
			}
		case Bundler:
			if t.Tools["bundle"] {
				continue
			}
			if argv := tools.PackageInstall(host.Family, bundlerPackages[host.Family]); linux && argv != nil {
				gaps = append(gaps, Gap{Requirement: q, Missing: "bundle", Yours: [][]string{argv}})
				continue
			}
			add(q, "bundle", "", [][]string{{"gem", "install", "bundler"}})
		case Brew:
			if !t.Tools["brew"] {
				add(q, "brew", "", nil, tools.Prerequisites()[0].Steps[0].Words)
			}
		case Sudo:
			if !t.PasswordlessSudo {
				add(q, "sudo without a password", "", nil,
					"the job runs sudo, and the agent has no terminal to type a password at")
			}
		default:
			tool, ok := tools.ForNeed(q.Key)
			if !ok || t.Tools[tool.Command] {
				continue
			}
			steps, _ := tools.Choice{Tool: tool}.Steps(host)
			gaps = append(gaps, gapOf(q, tool.Command, "", steps))
		}
	}
	return gaps
}

// androidGaps is what stands between a machine and a working Android SDK, one
// step at a time and in the order they can be done: what is needed next
// depends on the step before, and sdkmanager runs on a JDK.
// XcodeSelectedGap is what a Mac wants when Xcode is installed and
// xcode-select still points at the Command Line Tools (A108).
const XcodeSelectedGap = "Xcode selected"

// xcodeSelectGap is Xcode installed and not selected: the person's sudo,
// naming the Xcode the job asks for, or the newest.
func xcodeSelectGap(q Requirement, t system.Toolchains) Gap {
	x, ok := t.NewestXcode(q.Version)
	if !ok {
		x, _ = t.NewestXcode("")
	}
	return Gap{Requirement: q, Missing: XcodeSelectedGap,
		Have:  "Xcode " + x.Version.String() + " installed, and xcode-select points at " + t.DeveloperDir,
		Yours: [][]string{{"sudo", "xcode-select", "-s", x.Path + "/Contents/Developer"}}}
}

func androidGaps(q Requirement, t system.Toolchains, linux bool) []Gap {
	add := func(g Gap) []Gap {
		g.Requirement = q
		return []Gap{g}
	}
	licences := "accept the SDK's licences first, by hand: sdkmanager --licenses"
	switch {
	case t.AndroidSDK == "" && !linux:
		return add(Gap{Missing: "an Android SDK", Fix: [][]string{sdkSteps(system.Host{OS: "macOS"})},
			Manual: []string{"or install the SDK with Android Studio, and set ANDROID_HOME for the agent"}})
	case t.AndroidSDK == "" || (linux && t.SDKManager == "" && !t.Tools["sdkmanager"]):
		// No package gives this on every distribution, and the ones that do
		// put it where only root can install into it.
		return add(Gap{Missing: "the Android command-line tools", Fix: [][]string{sdkSteps(system.Host{OS: "Linux"})}})
	}
	if t.SDKManager != "" {
		sdkmanager := func(args ...string) []string {
			argv := append([]string{t.SDKManager}, args...)
			if home := t.JDKAtLeast(AndroidJDK); home != "" {
				return append([]string{"env", "JAVA_HOME=" + home}, argv...)
			}
			return argv
		}
		if t.JDKAtLeast(AndroidJDK) == "" {
			return nil // the JDK's own gap comes first
		}
		// platform-tools before the licences. sdkmanager is now a wrapper
		// over Google's Android CLI, whose --licenses says it is "no longer
		// needed" and writes nothing, and whose first install writes
		// licenses/android-sdk-license itself. Asking for the licences first
		// asked for something that command could not do, and held
		// platform-tools behind it for good. With no licence on file, the
		// install is the person's to type: an older sdkmanager asks them to
		// accept one first, and latem never answers that for them.
		switch {
		case !t.AndroidPlatformTools && !t.AndroidLicensed:
			return add(Gap{Missing: "Android platform-tools", Yours: [][]string{sdkmanager("platform-tools")}})
		case !t.AndroidPlatformTools:
			return add(Gap{Missing: "Android platform-tools", Fix: [][]string{sdkmanager("platform-tools")}})
		case !t.AndroidLicensed:
			// platform-tools from somewhere else, a distribution's package:
			// Gradle still reads the licence before it downloads a platform.
			return add(Gap{Missing: "the Android SDK's licences accepted", Yours: [][]string{sdkmanager("--licenses")}})
		}
		if q.Version != "" && !hasInt(t.AndroidPlatforms, q.Version) {
			return add(Gap{Missing: "Android platform " + q.Version, Have: "platforms " + joinInts(t.AndroidPlatforms),
				Fix: [][]string{sdkmanager("platforms;android-" + q.Version)}})
		}
		return nil
	}
	if q.Version != "" && !hasInt(t.AndroidPlatforms, q.Version) {
		return add(Gap{Missing: "Android platform " + q.Version, Have: "platforms " + joinInts(t.AndroidPlatforms),
			Fix:    [][]string{{"sdkmanager", "platforms;android-" + q.Version}},
			Manual: []string{licences}})
	}
	return nil
}

// toolFor is the tool of latem's list that meets key, which has one.
func toolFor(key, version string) tools.Choice {
	t, _ := tools.ForNeed(key)
	return tools.Choice{Tool: t, Version: version}
}

// sdkSteps is what puts the command-line tools on host, the first step of the
// SDK's: the rest depends on what is there, which androidGaps reads.
func sdkSteps(host system.Host) []string {
	steps, _ := toolFor(AndroidSDK, "").Steps(host)
	return steps[0].Argv
}

func xcodeName(version string) string {
	if version == "" {
		return "Xcode"
	}
	return "Xcode " + version
}

func hasInt(list []int, s string) bool {
	n, err := strconv.Atoi(s)
	if err != nil {
		return false
	}
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}
