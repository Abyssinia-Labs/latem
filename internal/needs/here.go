package needs

import (
	"strconv"

	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Here are the tools of latem's list this machine has for a job's step, by
// name and in the list's order (A125): what `latem setup apply` says is
// already here. A JDK is named by its number, and the Android SDK once for
// itself and once for each platform. docker is whether a daemon answers.
func Here(tc system.Toolchains, docker bool) []string {
	var out []string
	for _, t := range tools.List() {
		here := false
		switch t.Name {
		case tools.JDK:
			for _, major := range tc.JDKs {
				out = append(out, t.Name+"-"+strconv.Itoa(major))
			}
		case tools.AndroidSDK:
			if tc.AndroidSDK == "" || !tc.AndroidPlatformTools || !tc.AndroidLicensed {
				continue
			}
			out = append(out, t.Name)
			for _, api := range tc.AndroidPlatforms {
				out = append(out, t.Name+"-"+strconv.Itoa(api))
			}
		case tools.AndroidEmulator:
			here = tc.AndroidEmulator
		case tools.IOSSimulator:
			here = tc.HasIOSRuntime() && tc.XcodeSelected()
		case tools.Docker:
			here = docker
		default:
			at := tc.StepTools[t.Command]
			here = at != "" && !t.StandIn(tc.Host, at, func() bool { return tc.LineTools })
		}
		if here {
			out = append(out, t.Name)
		}
	}
	return out
}
