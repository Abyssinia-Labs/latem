//go:build !linux

package native

// startOOMWatch has nothing to read off Linux: macOS has no cgroups and does
// not say whether a SIGKILL was the memory pressure killer's (LAT-39). The
// zero watch sees no kill, so an exit of 137 stays E_STEP.
func startOOMWatch() oomWatch { return oomWatch{} }
