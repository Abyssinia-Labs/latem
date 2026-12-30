package install

import (
	"slices"
	"strings"
)

// proxies are the variables a download behind a proxy needs, which programs
// read in either case.
var proxies = []string{"http_proxy", "https_proxy", "ftp_proxy", "all_proxy", "no_proxy"}

// Environ is all of an installer's environment, but for what is Homebrew's:
// made here, and not the agent's with things taken out. The agent's can hold
// LATEM_SECRET_* values, and whatever else its service was given. from is the
// agent's, for the proxies and the temporary directory alone.
func Environ(from []string, home, user, path string) []string {
	env := []string{"HOME=" + home, "PATH=" + path, "LANG=en_US.UTF-8"}
	if user != "" { // Homebrew's sandbox looks it up, and "" is nobody
		env = append(env, "USER="+user)
	}
	for _, kv := range from {
		name, _, ok := strings.Cut(kv, "=")
		if ok && (name == "TMPDIR" || slices.Contains(proxies, strings.ToLower(name))) {
			env = append(env, kv)
		}
	}
	return env
}
