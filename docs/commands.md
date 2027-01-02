# Commands

The [README](../README.md#commands) lists every command and its flags, and
`latem <command> --help` is the full text of each. This page is what is worth
knowing beyond that. Every command also answers to `ltm`, latem's short name:
`ltm run myapp test` is `latem run myapp test`.

## `latem list`

**`latem list` shows only runs that have not finished.** A run that has already
succeeded or failed needs `--all`, which is how you confirm a build worked:

```console
$ latem list --all
RUN ID                      #   STATE      REPO   JOB   REF              STARTED   DURATION
r_a0d1c0b8aae59b84287b3729  42  succeeded  myapp  test  refs/heads/main  just now  1s
```

`--limit` caps the number printed and defaults to 50.

**`#` is the build number**, and a job gets it as `$LATEM_BUILD_NUMBER` so that
an artefact in TestFlight can be traced back to the run that produced it. It
comes from a sequence rather than a row count, so it is never reused even after
old runs are pruned — reissuing a build number App Store Connect has already
accepted is the failure that rule exists to prevent (amendment A36).

The columns above are aligned because this was a terminal. **Piped or
redirected, the same command emits raw tab-separated fields** — no padding, no
colour — so `latem list --all | cut -f3` is the state of every run and stays
that way whatever the values are.

## Run states

`--state S` takes one of these. Three of them are worth knowing about because
they are **not** `failed`, and a script that filters for `failed` alone misses
every one:

| State | Means |
|---|---|
| `queued` | admitted, waiting for a runner |
| `awaiting_approval` | outside `allowed_refs`; needs `latem approve` (INV-5) |
| `claimed` · `preparing` · `running` · `collecting` | in flight |
| `succeeded` | every step exited 0 |
| `failed` | a step exited non-zero |
| `timed_out` | exceeded the job or step budget — **not** `failed` |
| `cancelled` | `latem cancel` — **not** `failed` |
| `rejected` | refused at admission, e.g. `E_INVALID_REF` — **not** `failed` |
| `interrupted` | the agent stopped mid-run |

## `latem service install --print`

`--print` on `service install` renders the unit or plist to stdout without
installing it. Read it before you install it: that flag is what caught a
LaunchAgent pointing its log destination at a directory nothing created, which
launchd reports by failing to start and writing the reason to the file it could
not open.

latem writes no `DOCKER_HOST` into the definition: the agent's Docker daemon is
config.toml's `[docker] host` (A111). An install that finds a `DOCKER_HOST`
added to the installed definition by hand, while config.toml has no
`[docker] host`, writes it there first and says so; `--dry-run` says it would.
`--print` writes nothing.

## Exit codes

Exit codes are contract:

| | |
|---|---|
| `0` | success |
| `1` | failure — a check failed, a run failed, an operation did not complete |
| `2` | usage — an unknown flag, a missing argument, an unknown subcommand |
| `3` | no agent is listening (`E_AGENT_DOWN`) |
| `4` | a person has to act: `latem approve` with no terminal on stdin or stdout, or `latem setup apply` naming something that is a person's to do, `install-tools` with no terminal among it, or `latem release-key set`, `latem repo release-refs`, `latem repo release-environments` or `latem release-setup` with no terminal |

Three is the interesting one. A `latem run` finding no agent to wait for is
not the same event as a build that failed, and a script has to be able to tell
them apart without parsing English. Four is the same kind of answer: nothing
was tried, and the next step is a person's.

## `latem run`: following, waiting, and queueing

**On a terminal, `latem run` follows the run**: it prints the run id, then the
run's log as it is produced, and exits with the run's result, as `--follow`
does. Ctrl-C stops the following and leaves the run going; `latem logs -f
<run-id>` follows it again and `latem cancel <run-id>` stops it.

**When stdout is not a terminal, `latem run` exits `0` as soon as the run is
accepted**, before it has done anything: it prints the run id and returns, so
`id=$(latem run myapp test)` works. That `0` means "queued", not "succeeded",
and a run that fails a second later has already exited `0`. **Use `--wait` or
`--follow` in anything that checks the result**; only those make the exit code
describe the build:

```console
$ latem run myapp test --wait
latem: r_90782d84ba6689ec1739424c failed (E_NO_REGISTRY): …
$ echo $?
1
```

`--detach` is that queue-and-exit at a terminal. A run that is only queued is
queued even with no agent running, and starts when one does. A run that is
followed or waited for, with no agent listening, is exit `3` and nothing is
queued (RUNNER_SPEC §7.3, A81).

`latem logs` also exits `0` for a run that failed — it succeeded in printing the
logs. The state is in the output, not the status.

## `latem approve`: a person, at a terminal

A run waits in `awaiting_approval` when its ref is outside `allowed_refs`, or
when it is a pull request's job that asks for one of the machine's secrets or
would run on a native runner (A85), or a job of a branch in `release_refs` that asks
for more than that allows (A129). **`latem approve <run-id>` releases it, and
only a person at a terminal can run it.** It shows the commit the run would
build and why it is held, then asks for the commit's short sha:

```console
$ latem approve r_6f1c0e2a9b7d4c3e8a5f1b2d
A run is waiting for your approval

  run       r_6f1c0e2a9b7d4c3e8a5f1b2d  myapp / deploy
  ref       refs/pull/7/merge
  commit    0123456789abcdef0123456789abcdef01234567
  workflow  .github/workflows/deploy.yml, on pull_request
  from      remote by octocat
  held      a pull request's job asks for secrets DEPLOY_KEY of environment production; …
  expires   2026-11-13 09:00, in 23h

Its log so far: latem logs r_6f1c0e2a9b7d4c3e8a5f1b2d

To approve this commit, type its short sha (Enter leaves it held): 0123456
approved r_6f1c0e2a9b7d4c3e8a5f1b2d at 0123456789ab (refs/pull/7/merge) — it is queued
```

Seven characters or more of the commit, from the start, in either case: what
`git log --oneline` or the pull request's page shows, or latem's twelve.
Anything else, or Enter, leaves the run held and exits `1`. What was typed
before the question is thrown away. What you approve is that commit and no
other. If the run is held again at another commit while you answer, nothing is
approved, and running the command again shows the new one.

**Without a terminal on stdin and stdout it refuses, with exit `4`**, before it
reads anything, and no flag skips the question. That is what keeps an agent
from approving in the course of its work: Claude Code's shell, `ssh host
latem …` with no `-t` (which is how `latem mcp` is reached), a script and a
pipe have no terminal. It does not stop an agent that makes a terminal for
itself with `ssh -tt` or `script`. It is a guard against an agent approving,
not a wall against whoever holds the account, who could edit `config.toml`
instead (RUNNER_SPEC A89). Over ssh, log in and run it at the prompt.

## `latem release-key` and `latem repo release-refs`: a fix's branch

A branch that an agent writes deploys here only when you signed that very job with your
passkey (A129). Two settings make a machine take such a release. **Both need you at its
terminal**: without one they change nothing and exit `4`.

```console
$ latem release-key set
Whoever holds this passkey can deploy on this machine: a branch in release_refs, and to release_environments.
Copy its public key from Gatherd, and from nowhere else.

public key: pQECAyYgASFYIG6ynhGL38HTkv74FIAouPs35YJt8_amdgnqFfc0WMKEIlggaWt-2EPsh2iqw2wYxo8_FZyF-6ereibB6Pxe6Rs02zI

  fingerprint  F524-902F-C40B-5D3D
  signs on     https://gatherd.dev

Compare that with the fingerprint Gatherd shows. If they are the same, type its first four characters: f524
pinned F524-902F-C40B-5D3D in /Users/me/.latem/config.toml
```

`latem release-key show` prints the pinned key and the branches it releases. `latem release-key
remove` takes it away, and every release is refused from then on. That one needs no
terminal. Setting another key replaces the first. `--origin` is for a page that is not
Gatherd's.

`latem repo release-refs <key> <pattern>…` writes the branches, and replaces the ones there
were. Quote a pattern, or your shell reads it as file names. `--off` takes them all away. Both
show what changes and ask, `--off` too: a branch that `allowed_refs` also matches is trusted
again afterwards. A pattern that takes in a branch `allowed_refs` names, such as `main`, is refused,
because `main` would then wait for a signature too. When another command changed the repository's
entry while this one asked, nothing is written: type it again.

Each of these ends with exit `1` when `config.toml` is written and the running agent did not say
that it goes by it, for example because another line of the file is wrong. **Until it does, a key
you removed may still release.** The message says what is known, and what to type: that the agent
still has other settings, when it said so, or that it is *not confirmed yet*, when it didn't answer.
It is exit `1` too when the agent has these settings and refused the rest of the file, and when
another command changed the file again before the agent read it: the message then lists what holds.

They write just what you agreed to, or nothing. When `config.toml` is written in a way they can't make
that one change in, such as a value over several lines, they say so and you edit it by hand. A
name that could change what the screen shows, or pass for another, is shown in quotes and escaped.

When a job's release may not be used, the run ends with `E_RELEASE` and says why. You cannot
approve that run: start the job again and release the new one. If the reason names a time, look
at this machine's clock first.

## `latem repo release-environments`: what only you deploy to

`latem repo release-environments <key|owner/name> <environment>…` lists environments that a job
deploys to only when you signed that very job (A132), from `main` too. **It needs you at the
machine's terminal**, shows what changes and asks:

```console
$ latem repo release-environments me/myapp production
me/myapp, repos.myapp
  needs a release, new  production

Every job that names one of these will be refused here without your passkey: each push to main,
and `latem run` too. A released job runs on a docker runner, with the secrets stored for its
environment alone.

Write this to config.toml? [y/N] y
wrote release_environments of repos.myapp
the agent (pid 4711) reloaded config.toml

still running, and begun before this applied:
  r_6f1c0e2a9b7d4c3e8a5f1b2d  deploy of .github/workflows/deploy.yml, on linux
Until these are over, Latem Cloud sends this machine no job of the repository. `latem cancel <id>` stops one.
```

New names are added to the ones there are. `--off <environment>…` takes them away, and asks as
well. Both change those names and no other, also when another command changed the list meanwhile.
When the entry has no name on GitHub, it asks for one first. Like `release-refs`, it ends with
exit `1` when the running agent did not take the change, or did not say.

`--close` is for a job whose clean-up failed, on a runner that is gone or that doesn't answer. It
lists what may still run. Look on the machine, and answer `y` once nothing of it is left.

[Configuration](configuration.md#environments-only-you-deploy-to) has what the list does and what
it doesn't.

## `latem release-setup`: the passkey and an environment at once

`latem release-setup <owner/name> <environment> --key <public key>` is `latem release-key set` and
`latem repo release-environments` in one (A137). It carries your passkey's public key, which you
copy from Gatherd. **It needs you at the machine's terminal**, and without one it exits `4`:

```console
$ latem release-setup me/myapp production --key pQECAyYgASFYIG6ynhGL38HTkv74FIAouPs35YJt8_amdgnqFfc0WMKEIlggaWt-2EPsh2iqw2wYxo8_FZyF-6ereibB6Pxe6Rs02zI
  machine      studio
  repository   me/myapp, repos.myapp
  environment  production

Every job that names this environment will be refused here without your passkey: each push to main,
and `latem run` too. A released job runs on a docker runner, with the secrets stored for its
environment alone.

Whoever holds this passkey can deploy on this machine: a branch in release_refs, and to release_environments.
These need a release here already, and this passkey decides them too:
  repos.shop    *-incident-fix-*

  passkey      new here
  fingerprint  F524-902F-C40B-5D3D
  signs on     https://gatherd.dev

Check the machine, the repository and the environment too. Return alone cancels.
Compare that with the fingerprint Gatherd shows. If they are the same, type its first four characters: f524
pinned F524-902F-C40B-5D3D in /Users/me/.latem/config.toml
wrote release_environments of repos.myapp: production
the agent (pid 4711) reloaded config.toml
this machine goes by it now
check on Latem that this machine is ready
```

- **It only adds**, and writes both settings or neither. Where the passkey is pinned already, it
  adds the environment, and asks all the same. Typed again, it changes nothing and says so.
- Where another passkey is pinned, it stops: `latem release-key set` replaces one, for everything
  that `latem release-key show` lists.
- A repository that this machine doesn't build has to be added first, with `latem repo add`.
- When `config.toml` changed while it asked, nothing is written: type it again.
- Exit `0` with an agent running means that this machine goes by both settings now. Whether it has
  what a release needs, such as a docker runner, is on its page on Latem: look there afterwards.
- It ends with exit `1` when the running agent did not take the change, did not say, or is too old
  to say. Both settings then stay in the file, and the message says which it is and what to type.
- It is for a passkey that signs on Gatherd's page. For another page, use the two commands.

## `latem setup apply`: tools by name

`latem setup apply go jdk-17` installs tools, and checks that a job finds them.

```console
$ latem setup apply go jdk-17
$ brew install go
…
go: ran brew install go; a job's step finds it, 1.27.5 at /opt/homebrew/bin/go
$ brew install openjdk@17
…
jdk-17: ran brew install openjdk@17; wrote path_prepend = […]; JAVA_HOME = "…"; a job's step finds it, 17.0.15 at …
```

The names are `node`, `bun`, `python`, `go`, `rust`, `ruby`, `jdk-17` (any
number), `android-sdk` (or `android-sdk-36` with a platform),
`android-emulator`, `cocoapods`, `fastlane`, `xcodegen`, `ios-simulator` and
`docker`. Several at a time is fine. One that is here already is said and left
alone. A name that is not on the list is exit `2` with the list, and nothing is
done.

**The check is a job's, not your shell's.** Each tool is run as a native step
would run it, with the service's PATH. A tool that is installed where no step
looks, such as a keg-only JDK or `~/.bun/bin`, is added to the native runner's
`path_prepend`, `JAVA_HOME` or `ANDROID_HOME` in config.toml first. A `JAVA_HOME`
you set stays yours.

**What only a person can do is printed, with exit `4`**: every package on
Linux, since it wants `sudo`, Homebrew and Xcode themselves, the Android SDK's
licence, and Docker on a Mac. Do it, then run the command it prints.

```console
$ latem setup apply go        # on Debian
go: the rest is a person's to do
  sudo apt-get install -y golang-go
  then: latem setup apply go
```

**An exact version is a project's.** `node-24.9.0`, `bun-1.4.2`, `go-1.27.5` and
`rust-1.100.1` come from the tool's maker into `~/.latem/tools`, and only the jobs
of the repositories whose files pin that version find it. `--repo <key>` names
the repository when no file does. Your own Node or Rust stays as it is.

**A line is its newest version.** `node-22`, `bun-1.3`, `go-1.27` and
`rust-1.100` are looked up at the maker, and the exact version is installed and
named: `node-22 is 22.21.0 today`. Every job whose commit asks for `22` then has
it, where the machine's own is another. It moves to a newer one when you run the
command again, and never by itself. `bun-1`, `latest` and `lts` are refused: they
would mean the newest there is.

**Which version a job gets** is read from its commit as it starts: from
`.bun-version`, `.node-version`, `.nvmrc`, `.tool-versions`, `package.json`,
`go.mod`, `rust-toolchain.toml`, `.python-version`, `.ruby-version` and
`.java-version`. A job that sets the tool up itself, with `setup-node` or
`setup-bun`, has what that action puts there. Where the right version is not on
the machine, the job runs with the machine's own, and its log says so with the
command that closes it:

```
asked for Bun 1.3.3 (.bun-version), used 1.4.5, the machine's own; `latem setup apply bun-1.3.3` puts it here
```

`latem doctor` and `latem workflows check` say the same beforehand (RUNNER_SPEC
A127).

The same names go to `latem setup --tools node,go,jdk-17`, for a new machine
([Install](install.md)).

A few names, such as `go` and `xcodegen`, are also ids of items in `latem setup
--json`. The tool is meant, which closes the item too; with `--kind` it is the
item (RUNNER_SPEC A125).

## `latem setup apply install-tools`: let latem.dev install tools here

Off unless you turn it on. With it on, latem.dev can ask this machine to install
tools by the names above, and nothing else: it sends no command, no package and
no download address. A job on a branch or tag you allow gets a tool that its commit needs
as well ([Jobs](jobs.md#a-tool-the-machine-lacks)), and a pull request's job never does.

```console
$ latem setup apply install-tools
May latem.dev install tools on this machine?
…
  it writes [agent] install_tools = true
Write this to config.toml? [y/N]
```

It asks only at a terminal, and exits `4` anywhere else. The first `latem setup`
on a machine asks too, if it gave the machine a native runner: tools are for steps
that run on the machine itself, and without one every install is refused.

`latem setup apply install-tools --off` turns it off from anywhere, and a setup that
is running stops after the tool it is on. No restart is needed: the agent reads the
file before every install.

An install that latem.dev asks for is stricter than one you type:

- It never changes the version of a tool you installed or of one on latem's list.
  Homebrew refuses, and the log says what would have moved and what to type if you
  want it. A library that the new tool needs may be upgraded, and the log names it.
- It never writes config.toml. A keg-only JDK or Ruby is installed, and the log
  gives the `latem setup apply` line that puts it on every job's PATH.
- Its installer has none of the agent's environment, so no secret.
- One setup runs at a time, and 20 installs start in 24 hours.
- Whatever needs `sudo`, a licence or Xcode stays yours.

It is a run like any other: `latem list` shows it, and `latem logs <id>` and
`latem cancel <id>` work on it. RUNNER_SPEC A124 has the threat model.

## `latem setup apply`: closing what is in the way, from a shell

`latem setup --json` says what stands in the way of each kind of build and how
each thing closes. **`latem setup apply <id>...` closes them as the setup
screen would**, for an agent with a shell on the machine, or a script, and no
screen. `--kind K` alone is every item of the kind and then the kind itself:
its label goes on its runner once its check passes in a step's environment.
With ids, `--kind K` only says to find them in K, since one id can be in more
than one kind.

```console
$ latem setup apply java-home android-home
java-home: wrote JAVA_HOME = /opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home; closed
android-home: wrote ANDROID_HOME = /Users/me/Library/Android/sdk; closed
The agent has it.
now android is off, ready to turn on

$ latem setup apply --kind android
android: the check passed (the JDK compiles, the SDK's tools run), and the macos runner gains the label android; on
The agent restarted with it.
now android is ready
```

An item's commands run as the screen runs them, with stdin closed and never
with sudo. Its config.toml changes are written as the screen writes them, and
the running agent is reloaded, or restarted once nothing is running when only
a restart applies the change. `--json` prints the plan afterwards, as `setup
--json` does, and the lines above go to stderr.

**What is a person's exits `4`**, with what they would type: a command with
sudo in it, a licence, Xcode, a secret's value. So do `unisolated`,
`moving-refs` and a `label-alias-<label>` item, which give something up,
unless stdin and stdout are a terminal. Then it asks, and the answer defaults
to no.

**A job whose `runs-on` no runner here carries** is an item of its kind,
`label-alias-<label>`, when the label's name says which runner should take it:
`blacksmith-6vcpu-macos-26` is the `macos` runner's. It writes the alias
`workflows check --fix` suggests, `[label_aliases] "blacksmith-6vcpu-macos-26"
= ["macos"]`, and the kind is not ready while it is open. An alias sends this
machine every job that asks for the label, so it is written only on a
person's yes at a terminal (RUNNER_SPEC A100, A101). Exit `1` is something
that did not close: a command failed, the check failed (no label is written),
or the answer was no. What came after it was not tried. An id the plan does
not have is exit `2`, and the message lists the ids there are (RUNNER_SPEC
A94).

**The agent's Docker** has three items, each latem's to close by writing
config.toml (A111):

| Item | When | What it writes |
|---|---|---|
| `no-linux-runner` | no runner here takes Linux jobs, and a Docker daemon answers | the linux docker runner, sized for that daemon, and `[docker] host` first when the daemon is an engine's at its own socket (Colima's, OrbStack's, Kiri's) or a `DOCKER_HOST` the service carries |
| `docker-agent` | a docker runner's daemon does not answer where the agent looks, and an engine answers at its own socket | `[docker] host` = that socket; with none answering, it says which engine to start |
| `docker-host` | the agent reaches Docker through a `DOCKER_HOST` in its environment, usually added to the service by hand | `[docker] host` = that address, which `latem service install` cannot drop. Soft: nothing is in the way today |

**A secret or a variable no store here holds is closed where it will be
read** (A97). Setup looks at the vault first, and the item names the step in
the way. Each command is the vault's as latem found it here: `kist`, or
`pinkvault`, `latem-vault` or `openvault` on a machine whose vault is not on
Kist yet (A104, A113, A115):

| Item | When | Whose |
|---|---|---|
| `vault-install` | the config reads the vault and no vault command is here | latem's, with Homebrew: runs `brew trust --formula abyssinia-labs/tap/kist`, then `brew install abyssinia-labs/tap/kist` (A110, A115), or the same with `abyssinia-labs/tap/pinkvault` while the tap here has no `kist` formula yet; without Homebrew, the person's |
| `vault-on` | a vault here answers and holds one of this machine's repositories, and `config.toml` does not read it | latem's: writes `[secrets] vault = true`, and the agent restarts for it |
| `vault-service` | the config reads the vault and its service does not answer | latem's: runs `kist service install` |
| `vault-join` | the config reads the vault and this device has no vault | the person's: `kist join` here, then `kist approve` on a device already in it |
| `vault-collection-R` | this device holds no collection `R` | the person's, on an admin device: `kist scope <this device> R read` |
| `secrets-R`, `vars-R` | the collection lacks a name a job reads | the person's, on a device that may write `R`: `kist set R/E/NAME --secret`, or `--var` |
| `secrets-R`, `vars-R` | no vault on this machine | the person's: `latem secrets set`, or `latem vars set` |
| `machine-secrets` | a job of `.latem/jobs.yaml` reads a name that is not stored for the whole machine, vault or not | the person's: `latem secrets set NAME`, here (A131) |
| `secret-refused-R-NAME` | a run of the job is refused at that secret, for example because its stored name can be read in two ways | the person's: what the item says, after a look at which secret it is (A131) |

These were `openvault-on`, `openvault-service`, `openvault-join` and
`openvault-collection-R` until A104, and `setup apply` takes those ids for one
release.

```console
$ latem setup apply vault-on
vault-on: wrote [secrets] vault = true; closed
The agent restarted with it.
$ latem setup apply vault-collection-tsedal
vault-collection-tsedal: a person's to type; latem never runs sudo, accepts a licence or sets a secret's value:
  kist scope Mini tsedal read
  on an admin device of the vault, not this one; …
```

Until the service answers, the names it might hold cannot be said, so a
service down or a device not joined is the one item, and the next plan says
what is left. On a machine that does not read the vault yet, joining it or
starting its service is shown beside `latem secrets set`, as soft: either
closes the gap.

## `latem result`: what broke, and where

**`latem result <run-id>` prints how the run went**, step by step, and the
errors its output named, each with the file and line the tool put on it:

```console
$ latem result r_a9ebf5ded6aac0b56fe40fbc
r_a9ebf5ded6aac0b56fe40fbc failed (E_STEP): step "test" exited 101
  job tier2 of anvers at 3b10592fa747, changes on cc276f84bc76, on macos, warm workspace, 1.8s

STEP  OUTCOME            TIME  ERRORS  WARNINGS
test  failure, exit 101  1.5s  1       0

1 error(s), 0 warning(s)
error crates/anvers-gate/tests/gate.rs:458:5  latem_e2e_fails  (cargo-test, step test)
    assertion `left == right` failed: the change broke arithmetic
      left: 2
     right: 3
```

`--json` is the same result as one document, for a program. It is read off the
run's log, after the redactor, by readers for rustc and clippy, `cargo test`,
go's compiler, vet and `go test`, tsc, `bun test`, vitest, biome, pytest, and
anything that prints `file:line:col: error:` the way clang and xcodebuild do.
A script of your own names a problem with
`echo "::error file=src/x.c,line=3::what is wrong"`. A suggested fix is shown
when the tool printed one, and is the tool's. A problem has a line when the
tool gave one: a file a formatter would change has only the file. A problem a
step names with `::error` and its tool also prints is shown once (A93). It
exits 0 whatever the run's state, as `latem logs` does (amendment A92).

**Once a run has ended, it also says what its steps used** (amendment A134):

```console
CPU     3.2 cores on average, 5.8 at its busiest, of 6; waited for one 14% of the time
memory  1.8 GB at its peak, 1.7 GB or less for 95% of the time, of 12 GB
  measured on its containers, 28 times in 13.2s; up to 2 other job(s) ran beside it for 9.1s
```

On a Docker runner the numbers are the job's containers' and nothing else's. On a native
Mac runner they are of the processes its steps started and of the simulators that booted
meanwhile. A simulator that was up before is not counted, and the last line says so. A
service that ran before the job, such as a Gradle daemon an earlier one left, or a container
that a native step starts, is not counted and not known of. On a native Linux runner there is
CPU and no memory. A job of less than a second has its average alone. Nothing is
decided by any of this: which jobs run, where and when is as it was. In `--json` it is `usage`.

## `latem mcp`: an agent on another machine

**An agent working on your laptop can watch and drive the builds on a build
machine** through `latem mcp`, which speaks the Model Context Protocol on stdin
and stdout. The agent's client starts it over ssh, so the machine opens no port:

```console
$ claude mcp add --scope user mini -- ssh mini .local/bin/latem mcp
```

latem is named by its path because ssh runs a command with a short `PATH` (on
a Mac, `/usr/bin:/bin:/usr/sbin:/sbin`), which has neither `~/.local/bin` nor
Homebrew's bin, so `ssh mini latem mcp` is `command not found`.
`.local/bin/latem` is where `install.sh` puts it, relative to the ssh login's
home. With Homebrew on a Mac with Apple silicon it is `/opt/homebrew/bin/latem`.
`latem mcp --help` on the build machine prints the line with its own path.

Then `/mcp` in Claude Code lists `mini` and its tools. `ssh mini` must log in
without a prompt — a key, and the host already in `known_hosts` — because
nobody is at the terminal to answer one. Add one server per machine.

The tools are the commands an operator would type over ssh: `listRuns` (by
repository, state, or the commit an agent just pushed), `getRun`,
`getRunLogs`, `waitForRun`, `startRun` (a `.latem/jobs.yaml` job, as
`latem run`), `cancelRun`, `checkWorkflows` (as
`latem workflows check --repo`), and `getReadiness` (as `latem setup --json`,
with `repo` to keep only that repository's kinds).

**`getReadiness` reads; nothing here applies.** It says what this machine can
build and what stands in the way of the rest, each thing with how it closes.
What latem can close is closed in a shell on the machine with
`latem setup apply <id>`, and the rest is for the person who runs it
(amendment A95).

**`waitForRun` is one call, and it answers with the result.** It waits up to
ten minutes for the run to settle and returns it with what `latem result`
prints: the steps, and each error by file and line. There is nothing to poll.
A client that sends a progress token is told each step as it ends.

**It never approves.** A run held for approval waits for a person at the
machine to run `latem approve`, and the agent is told so. `latem try`, secrets,
vars, repositories and the service are not offered either (amendment A87). Nor
can the agent run `latem approve` over the same ssh: with no terminal it refuses
(A89).

**An agent can have its own unpushed change built**, by giving `startRun` the
commit it started from and the files it changed (`changes`), where the machine
allows it: `agent_changes = true` under the repository in config.toml, a base in
the history of an allowed ref, and a job the base's `.latem/jobs.yaml`
declares. [`jobs.md`](jobs.md) has the JSON and
[`configuration.md`](configuration.md) the line (amendment A91).
