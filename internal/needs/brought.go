package needs

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// What a command may put on a machine, for whatever comes after it: a job
// that installs its own Go asks nobody for one (A128).

// managers are the programs that bring versions of many tools, from a file
// of the repository or one of their own.
var managers = []string{
	"mise", "rtx", "asdf", "proto", "nix", "nix-shell", "nix-env", "devbox", "devenv", "direnv", "flox",
	"nvm", "fnm", "volta", "n", "nodenv", "nodebrew", "sdk", "jenv", "jabba", "rbenv", "rvm", "chruby",
	"pyenv", "conda", "mamba", "micromamba", "goenv", "gvm", "pixi", "hermit",
}

// packages are what package managers call the tools of latem's list.
var packages = []struct {
	names *regexp.Regexp
	keys  []string
}{
	{regexp.MustCompile(`^(go|golang.*)$`), []string{Go}},
	{regexp.MustCompile(`^(node|nodejs.*|npm)$`), []string{Node}},
	{regexp.MustCompile(`^bun$`), []string{Bun}},
	{regexp.MustCompile(`^(rust|rustc|rustup.*|cargo)$`), []string{Rust}},
	{regexp.MustCompile(`^(ruby.*|bundler)$`), []string{Ruby, Bundler}},
	{regexp.MustCompile(`^python.*$`), []string{Python}},
	{regexp.MustCompile(`^(.*jdk.*|.*jre.*|temurin.*|zulu.*|corretto.*|java-.*)$`), []string{JDK}},
	{regexp.MustCompile(`^cocoapods$`), []string{CocoaPods}},
	{regexp.MustCompile(`^fastlane$`), []string{Fastlane}},
	{regexp.MustCompile(`^xcodegen$`), []string{XcodeGen}},
	{regexp.MustCompile(`^android.*$`), []string{AndroidSDK, AndroidEmulator}},
}

// broughtBy is what a command may leave behind, by requirement.
func broughtBy(c command) []string {
	name, args := path.Base(c.words[0]), c.words[1:]
	if slices.Contains(managers, name) {
		return []string{anything}
	}
	sub := firstNonFlag(args)
	switch name {
	case "rustup":
		return []string{Rust}
	case "uv":
		return []string{Python}
	case "corepack":
		return nil
	case "sdkmanager":
		return []string{AndroidSDK, AndroidEmulator}
	case "xcodebuild":
		if slices.Contains(args, "-downloadPlatform") || slices.Contains(args, "-downloadAllPlatforms") {
			return []string{IOSSimulator}
		}
		return nil
	case "xcodes", "xcversion":
		return []string{IOSSimulator}
	case "brew":
		if sub == "bundle" {
			return []string{anything}
		}
		if sub != "install" && sub != "reinstall" && sub != "upgrade" && sub != "link" && sub != "unlink" {
			return nil
		}
	case "apt-get", "apt", "dnf", "yum", "apk", "port", "pip", "pip3", "pipx", "gem":
		if sub != "install" && sub != "add" && sub != "reinstall" {
			return nil
		}
	case "pacman", "yay":
	case "npm", "pnpm", "yarn", "bun":
		// Into the project's own folder, it is on nobody's PATH.
		if !slices.Contains(args, "-g") && !slices.Contains(args, "--global") && sub != "global" {
			return nil
		}
	default:
		return nil
	}
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if strings.Contains(a, "$") {
			return []string{anything}
		}
		a, _, _ = strings.Cut(strings.ToLower(path.Base(a)), "@")
		for _, p := range packages {
			if p.names.MatchString(a) {
				out = append(out, p.keys...)
			}
		}
	}
	return out
}
