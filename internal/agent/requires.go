package agent

import (
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"regexp"
	"slices"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/source"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// What a control plane is told about needs (A61): each planned job's
// requirements, and the machine's toolchains on its heartbeat. Keys and
// versions from a closed vocabulary — never evidence, a path or a step — and
// only for a control plane that said 2.2. Both explain; neither routes a job,
// and admission never reads them (INV-5 is unchanged).

// requiresSpeaker is a transport that can say whether its control plane takes
// 2.2's fields. Only the remote broker is one.
type requiresSpeaker interface{ SpeaksRequires() bool }

func speaksRequires(t transport) bool {
	s, ok := t.b.(requiresSpeaker)
	return ok && s.SpeaksRequires()
}

// callsSpeaker is a transport that can say whether its control plane
// schedules a called workflow's jobs, keyed by job path (A82, 2.8).
type callsSpeaker interface{ SpeaksCalls() bool }

func speaksCalls(t transport) bool {
	s, ok := t.b.(callsSpeaker)
	return ok && s.SpeaksCalls()
}

// artifactsSpeaker is a transport that can say whether its control plane
// places a job with the artifacts it downloads (A84, 2.9).
type artifactsSpeaker interface{ SpeaksArtifacts() bool }

func speaksArtifacts(t transport) bool {
	s, ok := t.b.(artifactsSpeaker)
	return ok && s.SpeaksArtifacts()
}

// maxRequires is how many requirements a job carries; the control plane
// refuses a plan with more.
const maxRequires = 32

// Patterns the control plane decodes a requirement with. A version that does
// not fit is left off, and the key kept.
var (
	requirementKey     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	requirementVersion = regexp.MustCompile(`^[0-9][0-9.]{0,15}$`)
)

// addRequires says, on each planned job, what it needs of a machine that
// nothing in it provides, read from the commit as `latem workflows check`
// reads it — the scripts its steps run included — through the mirror's tree.
// Best effort: a job it cannot read carries none.
func addRequires(ctx context.Context, mirror *source.Mirror, sha string, workflows []protocol.PlannedWorkflow) {
	fsys, _, err := mirror.Tree(ctx, sha, source.DefaultTreeLimits)
	if err != nil {
		return
	}
	for i := range workflows {
		pw := &workflows[i]
		data, err := fs.ReadFile(fsys, pw.File)
		if err != nil {
			continue
		}
		wf, err := workflow.Parse(data, pw.File)
		if err != nil {
			continue
		}
		for j := range pw.Jobs {
			pj := &pw.Jobs[j]
			if pj.Error != "" {
				continue
			}
			// A called workflow's job is read from its own file (A82).
			declaredIn, key, err := workflow.CalledJob(fsys, wf, pj.Key)
			if err != nil {
				continue
			}
			leg := needs.Leg{Labels: pj.Labels}
			if len(pj.Matrix) > 0 {
				_ = json.Unmarshal(pj.Matrix, &leg.Matrix)
			}
			pj.Requires = requirementsOf(needs.Job(fsys, declaredIn, key, leg))
		}
	}
}

// requirementsOf is a report's requirements that the machine must meet: not
// those an action provides.
func requirementsOf(r needs.Report) []protocol.Requirement {
	var out []protocol.Requirement
	for _, q := range r.Requires {
		if q.ProvidedBy != "" || !requirementKey.MatchString(q.Key) || len(out) == maxRequires {
			continue
		}
		req := protocol.Requirement{Key: q.Key}
		if requirementVersion.MatchString(q.Version) {
			req.Version = q.Version
		}
		if !slices.Contains(out, req) {
			out = append(out, req)
		}
	}
	return out
}

// toolsAdvert is which of latem's own list of tools this machine has (A125):
// the names `latem setup --tools` takes, never a path. An exact version is
// named when it is in the store, with the repositories that have it.
func toolsAdvert(t system.Toolchains, docker bool, cfg *config.Config) *protocol.Tools {
	out := &protocol.Tools{Have: []protocol.Tool{}}
	for _, name := range needs.Here(t, docker) {
		out.Have = append(out.Have, protocol.Tool{Name: name})
	}
	store := toolstore.Store{Dir: cfg.Paths.Tools}
	exact := map[string][]string{}
	for _, key := range slices.Sorted(maps.Keys(cfg.Repos)) {
		for _, name := range cfg.Repos[key].Tools {
			c, err := tools.Parse(name)
			if err != nil {
				continue
			}
			if _, here := store.Bin(c); here {
				exact[name] = append(exact[name], key)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(exact)) {
		out.Have = append(out.Have, protocol.Tool{Name: name, Repos: exact[name]})
	}
	return out
}

// toolchainsAdvert is what the heartbeat says of the machine's toolchains:
// versions and names, never a path.
func toolchainsAdvert(t system.Toolchains) *protocol.Toolchains {
	out := &protocol.Toolchains{
		IOSSimulator:     t.HasIOSRuntime(),
		JDK:              slices.Clone(t.JDKs),
		AndroidSDK:       t.AndroidSDK != "",
		AndroidPlatforms: slices.Clone(t.AndroidPlatforms),
		AndroidEmulator:  t.AndroidEmulator,
		PasswordlessSudo: t.PasswordlessSudo,
	}
	for _, x := range t.Xcodes {
		out.Xcode = append(out.Xcode, x.Version.Text)
	}
	for tool, found := range t.Tools {
		if found {
			out.Tools = append(out.Tools, tool)
		}
	}
	slices.Sort(out.Tools)
	return out
}
