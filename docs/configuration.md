# Configuration

`~/.latem/config.toml`, mode `0600`. One agent owns a config directory, a
machine identity, and a set of labelled runners — "two roles on one box" means
two `[[runner]]` blocks, not two agents.

```toml
schema_version = 1

[machine]
name   = "mac-mini"
labels = ["macos", "arm64", "xcode-26", "ios"]

[agent]
shutdown_grace = "30m"           # an iOS build is long
metrics_addr   = "127.0.0.1:9838"  # loopback only; "" disables (INV-1)

[repos.myapp]
url          = "git@github.com:me/myapp.git"   # ssh, https, or a local path
allowed_refs = ["main", "release/*"]     # expands to refs/heads/* (INV-5)
require_approval_otherwise = true

[[runner]]
name        = "ios"
executor    = "native"           # the default; Tart is the isolation upgrade
labels      = ["macos", "arm64", "xcode", "ios"]
concurrency = 1                  # enforced — parallel Xcode builds contend

  [runner.native]
  min_free_gb = 60
```

**`url` may also be an absolute path to a repository on this machine** —
`/Users/me/src/myapp` or a bare `…/myapp.git`. latem mirrors a path exactly as
it mirrors a remote, and it is the one form that needs no credential at all,
which makes it the fastest way to try latem against real code before deciding
how the machine should authenticate.

`require_approval_otherwise = true` is shown here because it is the setting most
worth knowing about, and **`latem init` writes it commented out**. Without it, a
ref outside `allowed_refs` is rejected rather than parked:

```console
latem: r_… rejected (E_INVALID_REF): ref "refs/heads/feature/x" is outside allowed_refs for "myapp" and approval is disabled
```

**To add a repository, use `latem repo add`:**

```console
$ latem repo add me/myapp
checking https://github.com/me/myapp.git the way the agent will fetch it …
added repos.myapp to /Users/me/.latem/config.toml
  url           https://github.com/me/myapp.git
  allowed refs  main, refs/pull/*/merge, refs/pull/*/head

the agent (pid 4182) reloaded config.toml
```

It writes `[repos.<name>]` with the https URL and the refs a build may use
without approval — the repository's default branch, and `refs/pull/*/merge` and
`refs/pull/*/head`, which are what a pull request's checks are built from: its
merge into the base, and its own commit (`--allowed-refs` replaces them all,
`--require-approval` parks anything else). A repository added before the head was
written gets it by hand: add `"refs/pull/*/head"` to its `allowed_refs`, then
`latem service reload`. **A pull request's
build gets none of this machine's secrets unless you approve its commit**
(A85). A pull request's job builds without approval only when it asks for no
secret and its runner isolates it (docker). One that asks for a secret, or
would run on a native runner, waits in `awaiting_approval` until someone on
this machine reads the commit and runs `latem approve <run-id>`. That is
because its job definition is the pull request's own: a fork can name any
secret, and any environment, in it. The approval covers that one commit,
and the next push is asked about again. It checks the
repository first with `git ls-remote` the way the agent runs git: no terminal
to prompt on, and none of your shell's ssh agent, which a service does not
inherit — so a repository only your terminal can read is refused here rather
than failing every run at fetch. `latem repo list` shows what is allowed and
`latem repo remove <key|owner/name>` takes one out. All three edit `config.toml` as
text and leave the rest of the file, comments included, as you wrote it.

### Branches an agent writes

A fix that an agent makes ships from its own branch. In `allowed_refs` every job of
that branch would be trusted like `main`'s. **`release_refs` is for such branches**: their jobs
build on a docker runner, and one deploys only when you signed that exact
job with your passkey (A129).

```toml
[release_key]
public_key = "pQECAyYgASFYIA…"      # your passkey's, copied from Gatherd
origin     = "https://gatherd.dev"

[repos.myapp]
allowed_refs = ["main", "refs/pull/*/merge", "refs/pull/*/head"]
release_refs = ["*-incident-fix-*"]
```

Both are off unless written, and both are yours to write, at this machine's terminal:

```bash
latem release-key set
latem repo release-refs myapp '*-incident-fix-*'
```

[Commands](commands.md#latem-release-key-and-latem-repo-release-refs-a-fixs-branch) has what each
asks. A job on such a branch that asks for a secret, an environment, a token that can
write or a native runner waits for `latem approve`, unless it comes with a release.
The two are different in what they give: a release gives that job the secrets of its
environment alone, on a docker runner, and `latem approve` gives it all it asks for.

- `release_refs` wins over `allowed_refs`. A branch that both match is held.
- Its jobs share no cache with other jobs, so each one installs its packages again. Only
  one that you approve for a native runner uses the caches there.
- The release names the repository as GitHub does. When `url` is not a github.com one, write
  `github = "owner/name"` under `[repos.myapp]`.
- An older latem refuses a config that has either setting. [Before you go back to
  one](#before-you-go-back-to-an-older-latem):
  `latem release-key remove`, and `latem repo release-refs myapp --off` for each repository
  that has the list. A repository with `release_refs` and nothing else needs another rule
  first, or none of its refs could run: `--off` then changes nothing and says which lines to
  choose from.

`latem doctor` says what is still missing.

### Environments only you deploy to

`release_environments` are environments that no job deploys to unless you signed that exact job
with your passkey, on any branch and whoever sent it (A132).

```toml
[repos.myapp]
release_environments = ["production"]
```

It is yours to write, at this machine's terminal, and applies at once:

```bash
latem release-key set
latem repo release-environments me/myapp production
latem repo release-environments me/myapp --off production    # takes it away again
```

[`latem release-setup`](commands.md#latem-release-setup-the-passkey-and-an-environment-at-once)
does the first two in one.

- **Every job that names the environment is refused without your release**: each push to `main`,
  and `latem run`, `latem try` and `latem approve` too. Without a pinned passkey all of them are.
- A released job runs on a docker runner, shares no cache, and gets the secrets stored for that
  environment and no others. Store what a deploy needs with `--env production`.
  `latem workflows check` checks such a job as the released one it will be, and says so.
- **Some jobs no release covers**, and so they can't deploy there: one leg of a matrix, a job of a
  workflow that another one calls, a pull request's, and one that takes files or outputs from
  another job. `latem workflows check` fails such a job and names the reason.
- **A job that doesn't name the environment isn't held by this.** On a native runner a job can read
  every secret store of the machine. So keep that environment's secrets off a machine with a native
  runner, or protect the branches that may build there.
- Your release is good for an hour at most, and only while the agent runs that was running when you
  were shown the job. After an update or a restart, release again.
- The list is the repository's on GitHub, and holds for every entry here of that repository.
- `prod-eu` and `Prod EU` are one environment.

### Before you go back to an older latem

An older latem doesn't start with `[release_key]`, `release_refs` or `release_environments` in its
config, and keeps none of their promises. In this order:

1. Let every released job end, or cancel it. One that waits would run by the older latem's rules.
2. For each repository that has them: `latem repo release-environments <key> --off <environment>…`
   and `latem repo release-refs <key> --off`.
3. `latem release-key remove`.

Until you are back and the lists are too, this machine deploys to those environments without your
passkey. Latem Cloud sees that the machine has no list.

What this machine can run of a repository it allows, and how to run one of its
jobs before you push, are in [Jobs](jobs.md#github-workflows).

**A workflow's `${{ vars.NAME }}` is `[repos.<key>.vars]`**, with
`[repos.<key>.environments.<env>.vars]` over it for a job in that
environment, and `latem vars set --repo R [--env E] NAME VALUE` writes them.
They are this machine's own copy. With `[secrets] vault = true`
(`openvault = true` before A104, still read), the vault's variables come
first in each scope, so a value set once in the vault reaches every machine
that reads it (A96); see
[Variables](secrets.md#variables) for moving them there.

**`tools` under a repository are exact versions only its jobs have**, on a
native runner: `latem setup apply rust-1.100.1` downloads the version to
`~/.latem/tools` and writes `tools = ["rust-1.100.1"]` for each repository whose
files pin it. They come before the machine's own on the job's PATH. A version
that the job's commit asks for comes before both, where this machine has it, so
the line decides for a commit that names none, and stands in for one whose
version is not here ([Commands](commands.md), RUNNER_SPEC A127). An older
latem than this refuses the key, so take the line out before going back to one.

**Edit `config.toml` by hand for anything else**, then tell the running
agent, or the edit does nothing:

```console
$ latem service reload
the agent (pid 4182) reloaded config.toml
```

The agent validates `config.toml` when it starts, because a bad config has to
be fatal at load rather than forty minutes into somebody's build, and until it
re-reads the file it is running what it loaded — so a repo you have just added
is still `E_UNKNOWN_REPO` to a run. `service reload` checks the file first,
sends nothing if it does not load, and prints what the agent applied: repos
(with their refs, vars, environments and tools), `[label_aliases]`, `[actions]` and
`log_retention`. Anything else it read — a `[[runner]]` above all — is listed
as needing `latem service restart`. A file that fails to load is refused and
the agent keeps the config it had.

Every rule is validated at load and fatal there: a runner that starts on a
broken config does not fail at startup, it fails forty minutes into somebody's
build. Disk floors are per runner — 40 GB for docker, 60 for native, 200 for
tart — because a global 20 GB admits an iOS build the machine cannot finish.

**`agent_changes = true` under a repository lets an agent build its own
unpushed changes there**, through `latem mcp` (A91):

```toml
[repos.myapp]
url           = "git@github.com:acme/myapp.git"
allowed_refs  = ["main"]
agent_changes = true
```

It is your approval, given once, of that repository's `.latem/jobs.yaml` jobs
running on a commit of an allowed ref with an agent's files changed on top. The
agent cannot change the registry that way, and cannot pick a base your
`allowed_refs` do not hold. It can change every script and source file the job
runs, and on a native runner a step runs as you, so give it for a repository
whose jobs you would let that agent run. Without the line the tool refuses and
names it. `latem run --changes`, typed by a person, needs no line: running it is
the approval, as with `latem try`.

**`install_tools = true` under `[agent]` lets latem.dev have tools installed on this
machine** (A124): by name, from latem's own list, and nothing else. It also lets a
job on a branch or tag in `allowed_refs` have a tool that its commit needs installed before
its first step ([Jobs](jobs.md#a-tool-the-machine-lacks)), and never a pull request's. Leave it to
`latem setup apply install-tools`, which says what you agree to and asks
([Commands](commands.md#latem-setup-apply-install-tools-let-latemdev-install-tools-here)).
It is off without the line, and read from the file before every install, so it
needs no reload.

A latem from before it refuses a config.toml with the line in it. Before you go
back to an older version, run `latem setup apply install-tools --off`, which takes
the line out.

**`auto_update = true` under `[agent]` has latem update itself**, once a day and only
while no job runs. The machine's page on latem.dev has the same switch, and writes this
line. It can also ask the machine to look now. It can't say which version: the machine
takes only a newer release signed with latem's key (A136).

**`web_updates = false` under `[agent]` keeps that to the machine**: latem.dev then shows
the setting and can't change it. Both lines are read from the file when they count, so
neither needs a reload. A latem from before `web_updates` refuses a config.toml with the line
in it, so take it out before you go back to an older version.

**`[docker] host` is where this machine's Docker daemon is** (A111), for an
engine that does not answer at `/var/run/docker.sock`: Colima, OrbStack, Kiri,
Rancher Desktop.

```toml
[docker]
host = "unix:///Users/me/.colima/default/docker.sock"
```

The agent dials it before `DOCKER_HOST` and the system socket, for every docker
runner, the volume caches, doctor and setup, and gives it to native steps as
`DOCKER_HOST`, beneath a runner's `[runner.native] env` and the job's own. It is
the machine's, not a runner's: one engine serves every runner here. It takes a
Unix socket only — `unix:///…`, an absolute path, or one under `~/` — because a
`tcp://` daemon needs TLS settings this key does not carry; `DOCKER_HOST` still
reaches one. `latem setup` writes it when it finds an engine's socket. Changing
it needs a restart. It belongs here rather than in the agent's LaunchAgent or
systemd unit, which `latem service install` rewrites whole.

`warm_retention` (7 days unless set) is how long a warm workspace, one a job
keeps with `workspace: warm`, stays on disk with no run using it. It needs a
restart to change.

## Metrics

`metrics_addr` serves Prometheus text at `/metrics` and a JSON snapshot at
`/debug/vars`, on loopback and nowhere else. INV-1 forbids a routable listener;
it does not forbid this one. Anyone wanting the numbers off-machine points a
local Prometheus at it or tunnels — the agent does not grow a remote surface
for observability.

Exposed: runs by terminal state, run duration, queue depth, cache sizes, disk
free per runner, runner availability, broker connection state, and dropped log
frames.
