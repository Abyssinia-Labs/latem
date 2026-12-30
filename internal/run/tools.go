package run

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/Abyssinia-Labs/latem/internal/executor"
	"github.com/Abyssinia-Labs/latem/internal/jobtools"
	"github.com/Abyssinia-Labs/latem/internal/needs"
	"github.com/Abyssinia-Labs/latem/internal/system"
	"github.com/Abyssinia-Labs/latem/internal/tools"
	"github.com/Abyssinia-Labs/latem/internal/toolstore"
	"github.com/Abyssinia-Labs/latem/internal/versions"
	"github.com/Abyssinia-Labs/latem/internal/workflow"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// decideTools works out which version of each tool the job gets (A127): what
// its commit asks for, compared with what the machine has as the job starts.
// Nil on any runner but a native one, where a job has what its image has.
func (x *execution) decideTools(ctx context.Context, env map[string]string) []jobtools.Tool {
	return x.decide(ctx, env, x.needs)
}

// decide is decideTools for what report says the job needs.
func (x *execution) decide(ctx context.Context, env map[string]string, report *needs.Report) []jobtools.Tool {
	if x.o.cfg == nil || executorName(x.runner) != needs.ExecutorNative {
		return nil
	}
	m := jobtools.Machine{
		Login:       x.workflow == nil,
		GoToolchain: env["GOTOOLCHAIN"],
		Store:       toolstore.Store{Dir: x.o.cfg.Paths.Tools},
		Toolchains: func() system.Toolchains {
			if tc := x.toolchains(); tc != nil {
				return *tc
			}
			return system.Toolchains{}
		},
	}
	m.Asker, _ = x.runner.Executor.(executor.ToolAsker)
	if x.ws != nil {
		m.Dir = x.ws.Path
	}
	if repo := x.o.config().Repos[x.run.Repo]; repo != nil {
		m.Config = repo.Tools
	}
	return jobtools.Decide(ctx, x.asks(ctx), report, m)
}

func (x *execution) toolchains() *system.Toolchains {
	if x.probed != nil {
		return x.probed
	}
	if x.o.toolchains == nil {
		return nil
	}
	return x.o.toolchains()
}

// asks is what the run's commit asks for of each tool, read from the commit
// and not from a workspace that was kept.
func (x *execution) asks(ctx context.Context) jobtools.Asks {
	if x.mirror == nil || x.sha == "" {
		return nil
	}
	fsys, err := x.mirror.RootFiles(ctx, x.sha, versions.Files(), versions.Limit)
	if err != nil {
		x.note("could not read which versions this commit asks for, so its tools are not chosen by it: %v", err)
		return nil
	}
	return jobtools.Read(fsys)
}

// takeTools decides the job's versions, holds latem's copies of them until the
// job is over, and returns the folders that go first on its PATH, with what
// else its steps need put into env. What it did is in the run's log and in
// x.versions.
func (x *execution) takeTools(ctx context.Context, env map[string]string) []string {
	list := x.decideTools(ctx, env)
	if len(list) == 0 {
		return nil
	}
	store := toolstore.Store{Dir: x.o.cfg.Paths.Tools}
	var path []string
	for i := range list {
		j := &list[i]
		if j.Use.Copy != nil {
			release, err := store.Use(*j.Use.Copy)
			if err != nil {
				// It went between the look and now.
				x.note("%s: %v", j.Use.Copy.Title(), err)
				*j = j.Without()
			} else {
				x.onTeardown(j.Use.Copy.Title(), func(context.Context) error { release(); return nil })
				bin, _ := store.Bin(*j.Use.Copy)
				path = append(path, bin)
				if j.Tool.Name == tools.Node && !j.Use.Config && j.Own.Path != "" {
					// An action runs with the Node it had: the repository's
					// is for what the repository runs.
					env[workflow.ActionNodeVar] = j.Own.Path
				}
			}
		}
		if j.Own.JavaHome != "" && env["JAVA_HOME"] == "" && !x.runnerSets("JAVA_HOME") {
			env["JAVA_HOME"] = j.Own.JavaHome
			path = append(path, filepath.Join(j.Own.JavaHome, "bin"))
		}
	}
	if tc := x.toolchains(); tc != nil && x.needs != nil {
		for _, g := range jobtools.Gaps(needs.Gaps(*x.needs, *tc, needs.ExecutorNative), list) {
			if g.File == "" && hasVersions(g.Requirement.Key) && !x.saidLacking(g.Requirement.Key) {
				x.noteGap(g)
			}
		}
	}
	for _, j := range list {
		lines, v := j.Say()
		for _, l := range lines {
			x.note("%s", l)
		}
		if v != nil {
			x.versions = append(x.versions, *v)
		}
	}
	return path
}

// hasVersions reports a need that takeTools looks into, and so what noteNeeds
// leaves to it: latem may have a copy of what the machine lacks.
func hasVersions(key string) bool {
	t, ok := tools.ForNeed(key)
	return ok && len(t.Version.Pins) > 0
}

// saidLacking reports a need that gate 17a has said this machine lacks.
func (x *execution) saidLacking(key string) bool {
	return slices.ContainsFunc(x.installs, func(i protocol.JobInstall) bool {
		c, err := tools.Parse(i.Name)
		return err == nil && c.Tool.Need == key
	})
}

// runnerSets reports a variable that the runner's own env has, which is its
// owner's to say (A60).
func (x *execution) runnerSets(name string) bool {
	r, ok := x.o.config().Runner(x.runner.Name)
	return ok && r.NativeEnv()[name] != ""
}
