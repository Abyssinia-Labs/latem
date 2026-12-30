package main

import (
	"context"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/cache"
	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/dockerhost"
	"github.com/Abyssinia-Labs/latem/internal/executor/docker"
	"github.com/Abyssinia-Labs/latem/internal/sharing"
	"github.com/Abyssinia-Labs/latem/internal/source"
)

// engineWait bounds how long a machine without a docker runner is asked whether
// it has a Docker engine.
const engineWait = 5 * time.Second

// openCacheInventory is openCacheManager for the commands that list caches or
// delete the ones they are asked to. A machine without a docker runner may have
// had one, so its engine is asked too, when it answers. unseen is why Docker's
// volumes are missing from what the manager lists, and "" when they are not.
func openCacheInventory(ctx context.Context, cfg *config.Config) (mgr *cache.Local, closeFn func(), unseen string, err error) {
	api, closeFn, err := openDockerCacheAPI(cfg.Docker.Host)
	switch {
	case err != nil:
		unseen = err.Error()
	case !hasDockerRunner(cfg) && !engineAnswers(ctx, cfg.Docker.Host):
		closeFn()
		host, _ := dockerhost.Resolve(cfg.Docker.Host, os.Getenv)
		unseen = "no Docker engine answers at " + host + " (DOCKER_HOST can name another)"
	}
	if unseen != "" {
		api, closeFn = nil, func() {}
	}
	mgr, closeFn, err = newCacheManager(cfg, api, closeFn)
	return mgr, closeFn, unseen, err
}

func engineAnswers(ctx context.Context, host string) bool {
	cli, err := dockerhost.NewClient(host)
	if err != nil {
		return false
	}
	defer func() { _ = cli.Close() }()
	ctx, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()
	_, err = cli.Ping(ctx)
	return err == nil
}

// warmUsers is whose runs build in a warm workspace, and whether that is none:
// its runner is gone, or keeps them somewhere else now.
func warmUsers(cfg *config.Config, w source.WarmInfo) (string, bool) {
	r, known := cfg.Runner(w.Runner)
	if !known {
		return "no job: its runner is gone", true
	}
	if r.Executor == config.ExecutorDocker {
		return sharing.Group{Kind: w.For, Repo: w.Repo}.String(), w.For == sharing.Unused
	}
	switch w.For {
	case sharing.Unused:
		return sharing.ForBranches().String(), false
	case sharing.Changes:
		return sharing.ForChanges(w.Repo).String(), false
	}
	return "no job", true // from when it was a docker runner
}

// cacheUsers is whose jobs use a cache.
func cacheUsers(cfg *config.Config, in cache.Info) string {
	if in.ToolCache && !in.Unused() {
		return toolCacheUsers(cfg, in.Source)
	}
	r, known := cfg.Runner(in.Runner)
	switch {
	case in.Unused() && !known && !in.IsVolume():
		return "no job: its runner is gone"
	case in.Unused():
		return "no job"
	case !in.IsVolume():
		return "every job on the runner"
	case !known:
		// Its labels say whose it was. Another agent on this engine may have
		// the runner, so nobody can say that it is unused.
		return in.Group.String() + ", on a runner that config.toml doesn't have"
	case r.Executor != config.ExecutorDocker:
		return in.Group.String() + ", when the runner was docker"
	}
	return in.Group.String()
}

// toolCacheUsers finds the group whose tool cache a volume is, by the names this
// machine's runners and repositories give them. The volume does not say it.
func toolCacheUsers(cfg *config.Config, volume string) string {
	for _, r := range cfg.Runners {
		groups := []sharing.Group{sharing.ForBranches()}
		for repo := range cfg.Repos {
			groups = append(groups, sharing.ForPulls(repo), sharing.ForChanges(repo))
		}
		for _, g := range groups {
			if strings.HasPrefix(volume, docker.ToolCacheBase(g, r.Name)+"-") {
				if r.Executor != config.ExecutorDocker {
					return g.String() + ", when " + r.Name + " was docker"
				}
				return g.String() + ", on " + r.Name
			}
		}
	}
	return "unknown: no runner here has it"
}

// printUnseen says that the listing is without the Docker volumes, and why.
func printUnseen(out io.Writer, why string) {
	if why != "" {
		printf(out, "\nDocker volumes were not looked at: %s\n", why)
	}
}
