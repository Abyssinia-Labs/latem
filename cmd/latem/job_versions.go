package main

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/executor/native"
	"github.com/Abyssinia-Labs/latem/internal/jobtools"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/registry"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/workflow/ghcmd"
)

// Which version of each tool a job would get here (A127), said before it runs
// by the rule a run goes by.

// stepTools is how this machine's tools are asked what they are, as a step of
// a native runner finds them. A seam: no test runs what this Mac has.
var stepTools = func(r *config.Runner) executor.ToolAsker {
	env := maps.Clone(r.NativeEnv())
	if env == nil {
		env = map[string]string{}
	}
	if env["PATH"] == "" {
		env["PATH"] = servicePath(system.New(system.Options{})) // the agent's, and not this shell's
	}
	e, err := native.New(native.Options{Env: env, PathPrepend: r.NativePathPrepend()})
	if err != nil {
		return nil
	}
	return e
}

// askedOnce keeps each tool's answer, for the many jobs of one repository.
type askedOnce struct {
	executor.ToolAsker
	said map[string]executor.ToolAnswer
}

func (a askedOnce) AskTools(ctx context.Context, login bool, queries []executor.ToolQuery) []executor.ToolAnswer {
	out := make([]executor.ToolAnswer, len(queries))
	key := func(q executor.ToolQuery) string { return fmt.Sprint(login, q.Program, q.Args, q.Env) }
	var ask []executor.ToolQuery
	var at []int
	for i, q := range queries {
		have, ok := a.said[key(q)]
		if !ok {
			ask, at = append(ask, q), append(at, i)
			continue
		}
		if q.Skip != nil && q.Skip(have.Path) {
			have.Said = ""
		}
		out[i] = have
	}
	if len(ask) == 0 {
		return out
	}
	for n, got := range a.ToolAsker.AskTools(ctx, login, ask) {
		out[at[n]] = got
		if ask[n].Skip == nil || !ask[n].Skip(got.Path) {
			a.said[key(ask[n])] = got
		}
	}
	return out
}

// checkVersions puts into each job of rep that would run on a native runner
// here what it has of the tools its repository pins.
func checkVersions(ctx context.Context, cfg *config.Config, t checkTarget, fsys fs.FS, rep *checkReport) {
	asks := jobtools.Read(fsys)
	var named []string
	if repo := cfg.Repos[t.repoKey]; repo != nil {
		named = repo.Tools
	}
	if len(asks) == 0 && len(named) == 0 {
		return
	}
	askers := map[string]executor.ToolAsker{}
	for i := range rep.workflows {
		wr := &rep.workflows[i]
		for n := range wr.jobs {
			jr := &wr.jobs[n]
			r, ok := cfg.Runner(jr.carrier)
			if jr.carrier == "" || !ok || r.Executor != config.ExecutorNative || jr.needs == nil {
				continue
			}
			if _, made := askers[r.Name]; !made {
				askers[r.Name] = nil
				if a := stepTools(r); a != nil {
					askers[r.Name] = askedOnce{a, map[string]executor.ToolAnswer{}}
				}
			}
			jr.tools = jobtools.Decide(ctx, asks, jr.needs, jobtools.Machine{
				Asker: askers[r.Name], Login: wr.file == registry.Path, Dir: os.TempDir(),
				Store: toolstore.Store{Dir: cfg.Paths.Tools}, Config: named,
				Toolchains: func() system.Toolchains {
					sys := system.New(system.Options{})
					if len(asks[tools.JDK]) > 0 {
						return sys.Toolchains(ctx, ghcmd.PrependPath(r.NativePathPrepend(), servicePath(sys)))
					}
					return system.Toolchains{LineTools: sys.IsMacOS() && haveLineTools(ctx)}
				},
			})
			for _, g := range jobtools.Gaps(nil, jr.tools) {
				f := finding{level: levelWarn, text: g.Another("this machine has") + "; the job runs with that", fixes: g.Fixes()}
				if len(g.Manual) > 0 {
					f.text += ". " + strings.Join(g.Manual, "; ")
				}
				jr.findings = append(jr.findings, f)
			}
		}
	}
}

// gapsOf is what a job lacks on a runner whose toolchains are tc, with the
// tools that are there in another version than its repository asks for.
func (j jobReport) gapsOf(tc system.Toolchains, executorName string) []needs.Gap {
	return jobtools.Gaps(needs.Gaps(*j.needs, tc, executorName), j.tools)
}

// copied are the needs of a job that a copy of latem's own meets.
func (j jobReport) copied() []string {
	var out []string
	for _, t := range j.tools {
		if t.Use.Copy != nil && !slices.Contains(out, t.Tool.Need) {
			out = append(out, t.Tool.Need)
		}
	}
	return out
}
