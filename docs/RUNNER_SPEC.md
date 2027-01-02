# Latem Runner — Technical Specification

**Status:** Draft 02 · implementation-ready
**Licence:** Apache-2.0 for the runner stack. The patent grant is the reason to prefer it over MIT for a project that ships binaries; the hosted control plane is licensed separately.
**Module path:** `github.com/Abyssinia-Labs/latem`
**Scope:** the open-source runner stack only (agent, job registry, executors, cache, mobile pipeline, local trigger)
**Out of scope:** the hosted control plane (auth, Convex schema, web app). It is referenced here only through the `Broker` interface in §7.

> **Draft 02 resolves fourteen findings from the draft 01 review.** The material changes: source acquisition moved from git worktrees to hardlinked local clones (§12), the broker gained a command channel so cancellation has a path at all (§7), log frames gained sequence numbers (§7, §16), multi-line secret redaction became normative (§16), per-step process semantics are now stated correctly (§9, §13.1), and `awaiting_approval` acquired an exit (§11). §27 lists every change with its rationale.

> **Naming.** The project is `latem` — "metal" reversed — pronounced **LAY-tem**. Use that spelling in the first line of the README, since the name is otherwise ambiguous between LAY-tem and LAT-em and inconsistent pronunciation fragments word of mouth.
>
> The name appears in exactly three places in code: the binary name, the config directory `~/.latem`, and the `LATEM_` env prefix. Everything else refers to "the agent," "the runner," or "the registry." Do not scatter it further — a rename should stay a three-line change.
>
> Reserved: GitHub org, `latem.dev`, `latem.sh`, and placeholder packages on npm / crates.io / PyPI. Unrelated and non-conflicting: Latem Industries (Canadian metal finishing, holds `latem.com` and the same wordplay) and Polish *latem*, "in the summer."

---

## Table of contents

1. [Goals and non-goals](#1-goals-and-non-goals)
2. [Glossary](#2-glossary)
3. [Technology choices](#3-technology-choices)
4. [Repository layout](#4-repository-layout)
5. [Security invariants](#5-security-invariants-normative)
6. [Agent lifecycle](#6-agent-lifecycle)
7. [Broker interface](#7-broker-interface)
8. [Configuration](#8-configuration)
9. [Job registry format](#9-job-registry-format)
10. [Job resolution and admission](#10-job-resolution-and-admission)
11. [Run state machine](#11-run-state-machine)
12. [Source acquisition](#12-source-acquisition)
13. [Executors](#13-executors)
14. [Cache subsystem](#14-cache-subsystem)
15. [Secrets](#15-secrets)
16. [Log pipeline and redaction](#16-log-pipeline-and-redaction)
17. [Artifacts](#17-artifacts)
18. [Mobile build pipeline](#18-mobile-build-pipeline)
19. [Local trigger and CLI](#19-local-trigger-and-cli)
20. [Health, heartbeat, self-update](#20-health-heartbeat-self-update)
21. [Error taxonomy](#21-error-taxonomy)
22. [Persistence](#22-persistence)
23. [Installation and service management](#23-installation-and-service-management)
24. [Testing requirements](#24-testing-requirements)
25. [Work breakdown](#25-work-breakdown)
26. [Open questions](#26-open-questions)
27. [Changes from draft 01](#27-changes-from-draft-01)

---

## 1. Goals and non-goals

### Goals

- G1 — Run named jobs on hardware the operator owns, triggered locally or remotely, with no per-minute quota.
- G2 — Work fully standalone. No account, no network dependency on any hosted service, for every feature except remote triggering and remote log viewing.
- G3 — Build, sign, and ship iOS and Android applications without a third-party build service.
- G4 — Keep caches warm across runs while keeping the run workspace disposable.
- G5 — Be safe to point at an untrusted control plane. Compromise of the control plane must not yield arbitrary code execution on the machine.
- G6 — Install in under five minutes on a clean machine, with no inbound network configuration.

### Non-goals

- N1 — Not a GitHub Actions workflow-syntax reimplementation. There is no `uses:` marketplace, no composite actions, no expression language. Jobs shell out to scripts.
- N2 — Not a scheduler across machines. Each run targets exactly one machine, chosen by the trigger. Fan-out is a v2 concern.
- N3 — Not a hosted artifact store. Artifacts stay local or are pushed to their real destination (TestFlight, Play, a registry, S3) by the job itself.
- N4 — Not multi-tenant on a single machine. One machine, one owner, one set of credentials.

---

## 2. Glossary

| Term | Meaning |
|---|---|
| **Agent** | Long-lived daemon process on a machine. One per machine per role. |
| **Runner** | A configured execution slot inside the agent, with an executor, labels, and a concurrency limit. An agent hosts one or more runners. |
| **Job** | A named, statically-defined unit of work declared in the job registry. |
| **Run** | One execution of a job. Has an id, a state, logs, and a result. |
| **Executor** | The strategy that provides an environment for a run (docker, tart, native). |
| **Broker** | The source of run requests. Local or remote; the agent does not care which. |
| **Job registry** | `.latem/jobs.yaml`, checked into the repo, the sole source of what may execute. |
| **Machine token** | Per-machine credential authenticating the agent to a remote broker. |

---

## 3. Technology choices

**Language: Go 1.26+.** Single static binary, trivial cross-compilation to `darwin/arm64` and `linux/amd64`, first-class process and signal handling, mature Docker SDK. No runtime to install on the target machine, which matters for G6. Pin the toolchain line in `go.mod`: Go supports only the two most recent releases, and shipping the security-critical paths in §5 on an unsupported toolchain is not defensible.

**One binary, subcommands.** `latem agent`, `latem run`, `latem register`, `latem doctor`, `latem cache`, `latem logs`. Ships as `latem`. Avoids a second artifact and keeps the CLI and daemon on identical config-parsing code.

**Dependencies — keep this list short and justify additions in review.**

| Purpose | Library |
|---|---|
| Docker control | `github.com/docker/docker/client` |
| Config (TOML) | `github.com/BurntSushi/toml` |
| Job registry (YAML) | `sigs.k8s.io/yaml` (parses YAML via JSON tags, gives strict-mode for free) |
| Local state | `modernc.org/sqlite` (cgo-free — required, cgo breaks static cross-compilation) |
| Structured logging | `log/slog` (stdlib) |
| CLI | `github.com/spf13/cobra` |
| WebSocket | `github.com/coder/websocket` |
| BLAKE2b | `golang.org/x/crypto/blake2b` (§20's minisign verification) |

**One note on the eighth entry.** The minisign verifier in
`internal/selfupdate` is 150 lines of format parsing over `crypto/ed25519`, and
it would have needed no dependency at all but for one measured fact: **minisign
0.12 prehashes by default**, so the signature is over BLAKE2b-512 of the file
rather than over the file. Implementing BLAKE2b here was not on the table, and
accepting only the legacy PureEdDSA form would mean rejecting every signature
the current tool produces. A verifier that handles one of the two forms its
signing tool can emit is a verifier that one day calls a legitimate release
forged, with no diagnosis available to the operator beyond "minisign says it is
valid and latem says it is not".

**One note on YAML.** `sigs.k8s.io/yaml` routes YAML through JSON, and JSON has no duration type. Every duration field in §8 and §9 (`timeout`, `shutdown_grace`, `log_retention`, `boot_timeout`, `approval_ttl`, retention strings) is a `protocol.Duration` — a wrapper over `time.Duration` with a custom `UnmarshalJSON` accepting Go duration strings. Define it once in `pkg/protocol` and use it in both the TOML and YAML paths. Three independent implementations of this is the predictable failure.

**Explicitly rejected:** any embedded scripting engine, any expression evaluator, any plugin system loading code at runtime. Each is a route around §5.

---

## 4. Repository layout

```
latem/
├── cmd/latem/                  # cobra entrypoint, subcommand wiring only
├── internal/
│   ├── agent/                  # supervisor, runner pool, shutdown
│   ├── broker/
│   │   ├── broker.go           # the interface (§7)
│   │   ├── local/              # unix socket + sqlite queue
│   │   └── remote/             # websocket client, reconnect, backoff
│   ├── registry/               # jobs.yaml parse + validate (§9, §10)
│   ├── run/                    # state machine, orchestration (§11)
│   ├── executor/
│   │   ├── executor.go         # the interface (§13)
│   │   ├── docker/
│   │   ├── tart/
│   │   └── native/
│   ├── source/                 # mirrors, hardlinked run clones (§12)
│   ├── cache/                  # volume management, locks, prune (§14)
│   ├── secrets/                # provider chain (§15)
│   ├── logstream/              # framing, redaction, sinks (§16)
│   ├── artifact/               # collection, retention (§17)
│   ├── config/                 # config.toml
│   ├── store/                  # sqlite; migrations embedded
│   ├── metrics/                # loopback-only expvar handler (§20)
│   ├── usage/                  # the CPU and memory a job uses (A134)
│   ├── system/                 # platform detection, service install
│   └── tools/                  # the tools latem installs by name (A125)
├── pkg/protocol/               # wire types shared with the control plane
├── docs/
├── examples/
│   ├── expo-app/               # reference jobs.yaml for §18
│   └── go-service/
└── test/
    ├── integration/
    └── fixtures/
```

`pkg/protocol` is the only exported package. Everything else is `internal/`.

**Everything that crosses the wire is defined in `pkg/protocol`** — `Command`, `RunRequest`, `CancelRequest`, `Origin`, `Update`, `MachineHealth`, `RunnerInfo`, `ArtifactRef`, `RunState`, `LogFrame`, `Duration`, and the error-code constants of §21. `internal/broker` defines the *interface* and the two transports; it defines no types that appear on the wire. The control plane imports `pkg/protocol` and nothing else. This is what makes the two halves independently buildable, the protocol independently versionable, and the trust boundary reviewable by reading one package.

---

## 5. Security invariants (normative)

These are requirements, not guidance. Each has a test in `test/integration/invariants_test.go` and a review checklist item. A pull request that weakens one is rejected regardless of its other merits.

### INV-1 — The agent only makes outbound connections

The agent MUST NOT bind a TCP listener on any non-loopback interface. The local broker listens on a Unix domain socket at `~/.latem/agent.sock`, mode `0600`. There is no HTTP server, no port to forward, no inbound firewall rule.

*Test:* start an agent, enumerate listening sockets for the process, assert every entry is a Unix socket or bound to `127.0.0.1`.

> **The obvious implementation of that test is vacuous on macOS.** `getsockopt(SO_ACCEPTCONN)` returns `ENOPROTOOPT` on Darwin **for a genuine listening socket** — verified on macOS 26. A detector written that way enumerates zero descriptors, finds nothing to object to, and reports the invariant clean having examined nothing.
>
> A conformant test therefore falls back to `SOCK_STREAM` plus no peer (`ENOTCONN`) plus a non-zero port, asserts explicitly that it enumerated *something*, and carries a negative control that binds `0.0.0.0:0` and requires the detector to see it. Without the control there is nothing to distinguish "no violations" from "no vision" — which is the same failure the INV-4 test has, for the same reason.

### INV-2 — The broker supplies names, never definitions

The inbound command set is **closed at six kinds**: `run`, `cancel`, `plan` (A52), `fetch` (A120), `setup` (A124) and `self_update` (A136) (§7). A seventh kind is a §5 change requiring a written threat model, not a feature.

A `run` carries `{id, repo, job, ref, inputs, origin}`. It MUST NOT carry commands, scripts, images, environment definitions, file paths, executor selection, cache configuration, timeouts, or label overrides. `RunRequest` has no field capable of expressing any of those.

A `run` may also carry `release`: a text that the owner signed with a passkey, and the signature (A129). It is no definition. It is checked for every run that comes with one, on any ref (A132), against the passkey that a person pinned at the machine's terminal, and all it can do is let one job start, once, that the pinned commit defines. A field in it that the agent does not know changes nothing.

A `cancel` carries `{id, actor, reason}` and nothing executable. `reason` is display-only: capped at 200 runes, never interpolated, never passed to a shell, redacted before it is logged or persisted. It exists so a build stopped from a phone says why.

A `fetch` carries `{id, run_id, path}` and asks for one artifact the agent itself reported (A120). The agent matches `(run_id, path)` exactly against its own artifacts table and opens only a regular file it finds there, under `artifacts/<run-id>/`; the path is never joined to anything before that match. It runs nothing, carries no address, and the file goes back on a connection the agent dials (INV-1).

A `setup` carries `{id, tools, repo, origin}` and asks for tools by the names in a list compiled into the agent (A124). It MUST NOT carry a command, a package, a source, an option or a path. The agent refuses the whole command if a name is not on its list, and refuses every one unless a person at this machine's terminal has set `[agent] install_tools`, which no inbound command can change or ask to change. `repo` and `origin` are display-only. What runs is the list's own argv.

A `self_update` carries `{id, action, origin}`, and its `action` is `on`, `off`, `now` or `stop` (A136). It MUST NOT carry a version, an address, a key, a checksum, a path or an option. What there is to install the agent reads from the feed compiled into it, and installs only a newer release that the key compiled into it signed (§20). `on` and `off` change one line of config.toml, `[agent] auto_update`, which is the only byte of it an inbound command can change. The agent refuses every one where the file says `web_updates = false`. `origin` is display-only.

An `ack` may carry an identity token (A121). That is not a seventh kind: it answers an `id_token` request the agent itself sent, for a job it is running, and a control plane still sends only `hello`, `command` and `ack`. An `ack` with nobody waiting on it is discarded, so a control plane cannot use one to start, change or name work. A121 records the threat model.

The agent resolves `job` against the registry it read from disk. An unknown name is rejected with `E_UNKNOWN_JOB` before any process starts.

*Test:* fuzz every field of every command kind with hostile values, a fetch's path with traversals, absolute paths and paths the run did not report, a setup's names with options, paths, URLs and taps, a self_update with a version, an address and a key, and both fields of a release, among them; assert no execution occurs outside the registry-declared command set, and assert the JSON decoder rejects any `kind` outside the closed set rather than defaulting.

### INV-3 — Broker-supplied values are never interpolated into a shell

`ref` and `inputs` originate outside the trust boundary. They are passed to the executor as environment variables only. The agent MUST NOT build a command string by concatenating them, and MUST NOT pass them to `sh -c`.

Validation, applied before use:

- `id` — must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`. Draft 02 omitted this and it was a real hole: the agent builds `work/<id>`, `logs/<id>.log`, `artifacts/<id>/`, and the container and VM name `latem-run-<id>` from this field, so an id of `../../../../tmp/x` writes wherever the agent's user can write. The class excludes every separator **and every dot**, so no id can traverse a directory or collide with `.` or `..`. Enforced in `protocol.ValidateID`, at decode, before a command is ever acted on — and re-checked by each consumer that turns an id into a path, because one validation point everything else trusts is the shape of the next incident.
- `repo` — must match a `[repos.*]` key present in local config. Exact string match against a map. No path construction from this value.
- `ref` — must match `^[A-Za-z0-9._/-]{1,255}$`, must not begin with `-`, must not contain `..`, must not be `HEAD@{…}`. This blocks git argument injection (`--upload-pack=`, `--exec=`).
- `inputs` — every key must be declared in the job's `inputs:` block. Values are type-checked per declaration. Undeclared keys are a hard rejection, not a warning.

All git invocations pass argv as a slice via `exec.Command`, with an **options terminator** before any user-influenced argument. Never `exec.Command("sh", "-c", …)`.

**The terminator is `--` or `--end-of-options`, and which one is not a style choice** (amendment A7). Draft 02 said `--` universally, which is wrong for exactly the two commands §12 depends on, because to git `--` means "a pathspec follows" rather than "options are over":

```console
$ git checkout --detach -- "$SHA"
fatal: git checkout: --detach does not take a path argument
$ git rev-parse --verify -- "${SHA}^{commit}"
fatal: Needed a single revision
```

So: use `--` where the following arguments really are paths, and `--end-of-options` (git ≥ 2.24) everywhere a revision or a ref name follows. Both stop option parsing, which is the property INV-3 needs; only one of them also claims the remaining arguments are files.

*Test:* table-driven, with `--upload-pack=/bin/sh`, `; rm -rf /`, `$(id)`, `../../etc/passwd`, `refs/heads/x\nrefs/heads/y`, 10 KB refs, and unicode homoglyphs.

### INV-4 — Secrets never leave the machine

Secret values MUST NOT appear in any structure sent to a broker, including run metadata and error messages. Every log line passes the redactor (§16) before reaching any sink. The redactor is applied at the point of emission, not at the sink, so a sink cannot be added that bypasses it.

**Multi-line secrets are redacted line by line.** The log pipeline splits into lines before redacting, so registering only the whole value of a multi-line secret redacts nothing but the first line. `APP_STORE_CONNECT_KEY_P8` is a PEM block and is declared in this spec's own example job; leaking its body is losing the App Store Connect key. Registration of a secret whose value contains a newline MUST additionally register every non-empty line of it, and the whitespace-stripped concatenation, as independent redaction targets. See §16 for the exact rule.

*Test:* run a job that echoes every loaded secret, including a fixture secret shaped like a real multi-line PEM (`-----BEGIN PRIVATE KEY-----`, ≥4 base64 body lines, footer). Assert that no line of it appears in the broker transcript, the persisted log file, `inputs_json`, or the run's error field. A test that only exercises single-line secrets does not satisfy INV-4.

### INV-5 — The registry comes from disk, at the pinned commit

`jobs.yaml` is read from the checked-out workspace after checkout, never fetched from the broker. Jobs are resolved against the registry at the resolved commit, so a run is reproducible from the commit alone.

A job's definition is the pinned commit's. A checkout step may move its working tree to the pinned commit or to one reachable from a ref the policy admits, and the run's log names it (amendment A53). A run is reproducible from its commit and the commits its log names.

Because a `ref` can point at a branch a contributor controls, config gates which refs may run without approval:

```toml
[repos.myapp]
allowed_refs = ["main", "develop", "release/*"]
require_approval_otherwise = true
approval_ttl = "24h"                              # unapproved → rejected
```

#### Ref normalization, stated exactly

Draft 01 said the glob was "matched after resolution," which is meaningless — resolution produces a SHA, and globbing `release/*` against a SHA matches nothing. The order is **normalize, resolve, then match policy**:

1. **Validate** the raw `ref` string (INV-3 regex).
2. **Normalize to a fully-qualified ref name** against the mirror, in this order: if it already begins with `refs/`, take it as-is; otherwise try `refs/heads/<ref>`, then `refs/tags/<ref>`. Exactly one must exist. Zero is `E_INVALID_REF`; more than one is `E_AMBIGUOUS_REF` — never guess.
3. **Expand each `allowed_refs` entry** the same way: an entry without a `refs/` prefix means `refs/heads/<entry>`. So `main` matches `refs/heads/main` and does **not** match `refs/tags/main`. To allow tags, write `refs/tags/v*` explicitly.
4. **Resolve** the normalized name to an immutable SHA, and record both in the run row.
5. **Match** the expanded globs against the normalized *name* — never against the SHA — with path-aware globbing, where `*` does not cross `/`. `release/*` matches `refs/heads/release/1.2` and not `refs/heads/release/1.2/hotfix`; use `release/**` for that.

Draft 02 had steps 4 and 5 the other way round, and amendment A27 swapped them. Matching still happens against the name, so nothing about the policy answer changes; what changes is that the commit is known *before* the policy decision, which is what lets a run refused by step 5 be parked with the commit an operator is being asked to approve. Resolving first costs a `git rev-parse` against a mirror that has already been fetched — a local read, no clone, and nothing in the commit is looked at, let alone executed.

Two consequences worth stating because they are the point of the rule. `refs/heads/main` and `main` are the same ref and get the same policy answer — a fully-qualified spelling cannot smuggle a branch past a short-form allowlist. And `refs/pull/*`, `refs/merge-requests/*`, and every other server-synthesised namespace fail step 3 by construction, so an untrusted pull request cannot execute without an explicit, deliberate config entry. A54's `latem repo add` writes that entry, as `refs/pull/*/merge` and `refs/pull/*/head` (A129), so that a pull request's checks run. Since A85, such a run still waits for approval of its commit when it asks for a secret or would run on a runner that does not isolate it.

#### Approval

Runs on non-matching refs enter `awaiting_approval` and require a local `latem approve <run-id>`. Approval is a local action only; a broker cannot grant it, and no inbound command kind can express it (INV-2). It is a person's: `latem approve` refuses without a terminal on its stdin and stdout, and at one it shows the commit and approves only when the person types it (A89).

A release (A129) is the other approval, and the only one that is not typed at the machine. The owner's passkey signs one job of a ref in `release_refs`, a broker carries what was signed, and the machine checks it against a public key that a person pinned at its terminal. So a broker still cannot grant an approval. It can deliver one, for that job at that commit, once.

A ref in `release_refs` is never trusted as one in `allowed_refs` is, also when it matches both. Its jobs run on an isolated runner when they ask for nothing, and wait for `latem approve` or a release otherwise.

An environment in a repository's `release_environments` (A132) is deployed to by released jobs alone. A job that names one and has no release is refused, on every ref and whoever sent it, `latem run`, `latem try` and `latem approve` included.

`latem try` (A76) approves locally too: the run it queues is a commit it has just made from the operator's working tree, and it is created approved for exactly that commit, in the row, where no broker can write.

**Approval is bound to a commit, not to a ref.** `latem approve` records `approved_at` and `approved_sha` (§22), where `approved_sha` is the commit the run was parked at, and gate 8 admits an out-of-policy run only while the freshly resolved commit still equals it. This is the whole content of the mechanism rather than an implementation detail. The reason this invariant exists at all is that a `ref` can point at a branch a contributor controls — so an approval that granted the *ref* could be obtained for a benign commit and spent on a hostile one: push, ask, get approved, force-push, and the run builds what arrived last. That is a time-of-check-to-time-of-use hole wide enough to defeat the invariant completely, and an approval mechanism with it is decoration.

If the ref moves between the approval and the build, the run is **parked again** rather than built, the approval is discarded, and the message says the ref moved. The operator is then asked about the commit that actually arrived. Two consequences follow:

- **A run is never parked without a resolved commit.** Gate 4 — the conservative pre-check, which runs before anything has been fetched — therefore does not park. It rejects when the repo does not permit approval at all, and otherwise queues the run for gate 8 to decide once the commit is known. A run parked with no commit would be one nothing could ever approve, since there would be nothing to pin.
- **`latem approve` refuses a run with no `sha`.** In practice that is a row parked by an agent older than amendment A27; there is no safe reading of such an approval, because the only commit it could name is "whatever the ref points at by the time a runner picks this up".

`awaiting_approval` is not terminal, so it needs an exit or it accumulates forever and the partial index in §22 grows without bound. A run unapproved after `approval_ttl` (default 24h) transitions to `rejected` with `E_APPROVAL_EXPIRED`. The same applies to `queued`: `queue_ttl` (default 72h) → `rejected` with `E_QUEUE_EXPIRED`. Both are swept by the daily ticker and at agent startup.

---

## 6. Agent lifecycle

```
latem agent
  │
  ├─ 1. load config.toml; fail fast on invalid
  ├─ 2. acquire ~/.latem/agent.lock (flock) — exactly one agent per config dir
  ├─ 3. open sqlite, run migrations
  ├─ 4. preflight (§20): docker reachable, tart present, git present,
  │       disk headroom, keychain unlocked (macOS native)
  ├─ 5. reconcile: any run left in a non-terminal state from a crash is
  │       marked `interrupted`; orphaned containers/VMs/workspaces are reaped
  │       and expired queued/awaiting_approval runs are swept (§11)
  ├─ 6. start runner pool (as many workers as the runners have places; no worker waits
  │       for a runner, A133)
  ├─ 7. connect brokers; local always, remote if configured
  ├─ 8. start heartbeat ticker
  └─ 9. block until SIGINT/SIGTERM → graceful shutdown
```

**Graceful shutdown.** Stop accepting new runs, send a run that was claimed and has not had its turn (gate 16) back to the queue (A135), mark the machine `draining`, allow in-flight runs to finish up to `shutdown_grace` (default 30m, since an iOS build is long), then send the run's process group SIGTERM, wait 30s, SIGKILL. Always tear down containers and VMs, even on the kill path — leaked Tart VMs consume disk fast. Release the lock last.

**Crash recovery.** Step 5 is not optional. On startup, list containers with label `latem.run-id`, list Tart VMs matching `latem-run-*`, list workspaces under `~/.latem/work/`, and delete anything whose run id is not in a non-terminal state in sqlite. Because §12's workspaces are standalone clones, deleting one is a plain `rm -rf` with no administrative state left behind in the mirror.

---

## 7. Broker interface

The single seam between the runner stack and any control plane. Both implementations satisfy it; the agent contains no branch on which is in use.

The interface lives in `internal/broker`. Every type it mentions lives in `pkg/protocol` (§4), because those types are the wire and the wire is the trust boundary.

```go
package broker

import "github.com/Abyssinia-Labs/latem/pkg/protocol"

type Broker interface {
    // Commands yields inbound commands. It closes only on ctx cancellation.
    // Implementations reconnect internally; a dropped connection is not
    // an error the caller sees.
    Commands(ctx context.Context) (<-chan protocol.Command, error)

    // Claim attempts exclusive ownership. Returns ErrAlreadyClaimed if
    // another runner won. MUST be atomic at the broker.
    Claim(ctx context.Context, runID string) error

    // Report publishes a state transition. Idempotent by (runID, state).
    Report(ctx context.Context, runID string, u protocol.Update) error

    // Logs returns a sequenced sink for streamed output.
    Logs(ctx context.Context, runID string) (LogSink, error)

    // Heartbeat publishes liveness and capacity.
    Heartbeat(ctx context.Context, h protocol.MachineHealth) error
}

// LogSink replaces draft 01's io.WriteCloser. A plain writer cannot
// express resumption: after a reconnect the agent must know what the
// far side already has, or it duplicates whatever it re-sends.
type LogSink interface {
    // Write submits a batch. Frames carry monotonic sequence numbers.
    Write(ctx context.Context, frames []protocol.LogFrame) error

    // Acked is the highest sequence THIS TRANSPORT'S far side has durably
    // accepted for this run. The transport persists it under its own key in
    // broker_state (§22) and resumes from Acked()+1.
    Acked() uint64

    Close(ctx context.Context) error
}
```

**The ack position belongs to a transport, not to a machine** (amendment A28). Both implementations satisfy one interface and the agent fans every run's frames out to all of them, so two sinks are live for one run at once and they are at different positions: the local one is at whatever this disk holds, the remote one at whatever the network has confirmed. §22 originally gave the machine one `last_acked_seq`, which made the higher of the two win — silently, and in the direction that loses the frames covering an outage. `broker_state` keys both the resume point and `reported_state` by transport; see §22.

### 7.1 Inbound — the complete trust boundary

Six command kinds: `run` and `cancel` below, `plan` (A52), `fetch` (A120), `setup` (A124) and `self_update` (A136). This is a closed set (INV-2); the decoder rejects anything else rather than zero-valuing it.

```go
package protocol

type CommandKind string

const (
    CommandRun    CommandKind = "run"
    CommandCancel CommandKind = "cancel"
)

type Command struct {
    Kind   CommandKind    `json:"kind"`
    Run    *RunRequest    `json:"run,omitempty"`
    Cancel *CancelRequest `json:"cancel,omitempty"`
}

// RunRequest is the complete set of data crossing the trust boundary
// inbound for an execution. Adding a field here is a security review.
type RunRequest struct {
    ID     string            `json:"id"`
    Repo   string            `json:"repo"`             // must exist in local config
    Job    string            `json:"job"`              // must exist in registry
    Ref    string            `json:"ref"`              // validated, INV-3
    Inputs map[string]string `json:"inputs,omitempty"` // declared inputs only
    Origin Origin            `json:"origin"`           // for audit only
    // Release lets one job deploy that is of a ref in release_refs (A129), or
    // names an environment in release_environments (A132). Absent for
    // every other run.
    Release *Release         `json:"release,omitempty"`
}

// Release is what the owner's passkey signed, byte for byte and at most 64 KiB,
// and its answer, at most 8 KiB. Verified here, against the pinned key.
type Release struct {
    Intent    string           `json:"intent"`
    Assertion ReleaseAssertion `json:"assertion"` // authenticator_data, client_data, signature: base64url
}

// CancelRequest carries an identifier and nothing executable.
type CancelRequest struct {
    ID     string `json:"id"`
    Actor  string `json:"actor,omitempty"`
    Reason string `json:"reason,omitempty"` // display only, ≤200 runes, redacted
}

// FetchRequest names one artifact the agent reported (A120). Matched exactly
// against the agent's own artifacts table; never joined to a path before that.
type FetchRequest struct {
    ID    string `json:"id"`     // ValidateID: becomes the stream's URL segment
    RunID string `json:"run_id"` // ValidateID
    Path  string `json:"path"`   // as reported: relative, no "." or ".." segment
}

// SetupRequest asks for tools by the names in the agent's own list (A124).
// CommandSetup is "setup".
type SetupRequest struct {
    ID     string   `json:"id"`             // ValidateID: it becomes a run id
    Tools  []string `json:"tools"`          // 1 to 16, no name twice
    Repo   string   `json:"repo,omitempty"` // display only
    Origin Origin   `json:"origin"`         // display only
}

// SelfUpdateRequest is about the agent's own updates (A136). It has no field
// for what to install. CommandSelfUpdate is "self_update".
type SelfUpdateRequest struct {
    ID     string           `json:"id"`     // ValidateID
    Action SelfUpdateAction `json:"action"` // "on" | "off" | "now" | "stop"
    Origin Origin           `json:"origin"` // display only
}

type Origin struct {
    Kind        string    `json:"kind"` // "manual" | "webhook" | "schedule" | "cli"
    Actor       string    `json:"actor,omitempty"`
    RequestedAt time.Time `json:"requested_at"` // audit/display only — never trusted
}
```

**Why cancel is a command and not a hole in INV-2.** Draft 01 defined a `cancelled` state reachable by "operator or broker cancellation" but gave the broker no channel to express it — the product promises a Stop button on a phone that the protocol could not deliver. A cancel carries a run id the broker already knows, and its entire effect is to context-cancel work the agent itself started. It cannot name a job, a ref, a command, or a machine. It is the smallest possible inbound verb.

Cancel semantics: idempotent, and a no-op for an unknown, unclaimed, or already-terminal id. A cancel arriving during `preparing` or `running` cancels the run context, which triggers the §11 teardown path. A cancel arriving during `collecting` is ignored — artifacts and logs from a build that already ran are worth more than a few seconds of teardown latency.

**Inputs are strings on the wire.** `map[string]string` is deliberate: JSON's type system is not the registry's. Values are coerced to the declared type (`string`|`bool`|`int`|`enum`) at gate 9 (§10); a coercion failure is `E_BAD_INPUT`. Nothing downstream of gate 9 ever sees an uncoerced value.

### 7.2 Outbound

```go
package protocol

type Update struct {
    State      RunState      `json:"state"`
    ExitCode   *int          `json:"exit_code,omitempty"`
    ErrorCode  ErrorCode     `json:"error_code,omitempty"`
    ErrorMsg   string        `json:"error_message,omitempty"` // redacted
    StartedAt  *time.Time    `json:"started_at,omitempty"`
    FinishedAt *time.Time    `json:"finished_at,omitempty"`
    Artifacts  []ArtifactRef `json:"artifacts,omitempty"`     // names+sizes, not content
    Usage      *ResourceUsage `json:"usage,omitempty"`        // CPU and memory used (A134)
}

// Resume is the first frame after a reconnect (§7.4). Without it the agent
// cannot tell the control plane where its log stream left off, and the
// sequence numbers below have nothing to resume from.
type Resume struct {
    MachineID string      `json:"machine_id"`
    Runs      []RunResume `json:"runs"`
}

type RunResume struct {
    RunID        string   `json:"run_id"`
    State        RunState `json:"state"`
    LastAckedSeq uint64   `json:"last_acked_seq"`
}

// LogFrame is the unit of log transport. Seq is per-run, monotonic
// from 1, assigned at the point of emission — after redaction (§16),
// so a frame that reaches this struct is already safe to send.
type LogFrame struct {
    RunID  string    `json:"run_id"`
    Seq    uint64    `json:"seq"`
    Stream string    `json:"stream"` // "stdout" | "stderr" | "agent"
    At     time.Time `json:"at"`
    Line   string    `json:"line"`
}

type MachineHealth struct {
    MachineID  string       `json:"machine_id"`
    AgentVer   string       `json:"agent_version"`
    OS         string       `json:"os"`
    Arch       string       `json:"arch"`
    Runners    []RunnerInfo `json:"runners"`
    DiskFreeGB float64      `json:"disk_free_gb"`
    Draining   bool         `json:"draining"`
}
```

**Why sequence numbers.** The remote broker buffers logs across a partition and flushes on reconnect, and the agent is required to tolerate replays. State transitions are idempotent by `(runID, state)`, so replaying them is free. Log lines are idempotent by nothing — replaying them duplicates output, and the duplicated region is exactly the interesting part of a build that was happening when the network dropped. `(run_id, seq)` gives the server a dedupe key and the agent a resume point. The server keeps the first frame it sees for a given pair and discards later ones.

Sequence numbers are assigned once per run, by the emitter, before fan-out (§16), so every transport sees the same numbering. Resume *points* are per transport (§22): the numbers are machine-wide, the positions in them are not.

### 7.3 Local broker

Unix socket at `~/.latem/agent.sock`, mode `0600`, newline-delimited JSON, backed by the sqlite queue in §22. Claim is a conditional `UPDATE … WHERE state='queued'`, relying on sqlite's write serialization.

The queue is not only a buffer for a busy agent — it is also what `latem run` writes to when **no agent is running at all**. Draft 01 said "momentarily busy," which under-promises. Concretely:

- Agent up → `latem run` connects to the socket, enqueues, and the run starts.
- Agent down → the socket connect fails; a `latem run` that only queues — `--detach`, or a bare `latem run` whose stdout is not a terminal — enqueues directly into sqlite, prints `queued (agent not running)` and the run id, and exits 0. The agent picks it up at step 6 of §6.
- A `latem run` that follows or waits — `--follow`, `--wait`, or a bare `latem run` whose stdout is a terminal, which follows (A81) — against a down agent is an error, not a hang: `E_AGENT_DOWN`, exit 3, with the start command in the message.

Cancel arrives on the local broker as the same `protocol.Command`, emitted by `latem cancel`. One code path, both transports.

### 7.4 Remote broker

WebSocket to the control plane. `Authorization: Bearer <machine-token>`.

- Reconnect with exponential backoff: 1s → 2s → 4s … capped at 60s, ±20% jitter.
- Ping the control plane every 15s, §20's heartbeat interval. Give a connection up when nothing — no frame, no pong — has arrived on it for 30s, or when a frame cannot be written in 30s; log why, and reconnect as above. A dead link is otherwise invisible: a write succeeds once it is in the kernel's buffer (amendment A98).
- On reconnect the agent sends a resume frame carrying, for every non-terminal run it owns and for every run whose end the control plane has not answered (A119), `{run_id, state, last_acked_seq}`. The server replays commands the agent missed and resumes log ingestion from `last_acked_seq + 1`. Every handler is idempotent by run id. The `last_acked_seq` in that frame is **this transport's own** — the live sink's position when there is one, and `broker_state` under `broker = 'remote'` otherwise (§22, amendment A28). It is never the machine's high-water mark, which a local broker writing to the same disk keeps far ahead of any network.
- A transition the control plane has not answered stays owed: no ack, a timeout, a dropped link, and a server that threw while handling it are all no answer. Every reconnect replays what is owed, and while connected a run's end is sent again on the reconnect schedule above until it is answered. An ack is an answer whether it accepts or refuses, and an answer is recorded in `broker_state` under `broker = 'remote'`, which ends the replay (A119).
- Log frames buffer to disk while disconnected, bounded at 50 MB per run; beyond that, drop and emit one marker frame recording how many lines were lost. Sequence numbers keep incrementing across the gap so the gap is visible rather than silent.
- If the token is rejected (`401`), stop retrying, log loudly, and continue serving the local broker. A revoked token must never disable local operation.
- `[agent] remote_logs = "always" | "on_failure"` (default `always`) controls whether frames ship live or are buffered and sent only if the run reaches a failing terminal state. `on_failure` exists for verbose Gradle output; it trades live viewing for bandwidth.

---

## 8. Configuration

`~/.latem/config.toml`, mode `0600`. Reloaded on `SIGHUP` — `latem service reload` sends it and prints the answer — which applies `[repos.*]` with their refs, vars and environments, `[label_aliases]`, `[actions]` and `log_retention`; changes to `[[runner]]`, `[machine] id`, `[broker.*]`, `[secrets]`, `[docker]` and the other `[agent]` keys require a restart, and the agent names each one it read and did not apply (amendment A54).

```toml
schema_version = 1

[machine]
name  = "mac-mini"                 # display only
id    = "mch_01HQZX3N8G4K2MVBWT"  # assigned at register; stable
labels = ["macos", "arm64", "xcode-16", "ios"]

[agent]
shutdown_grace = "30m"
work_dir       = "~/.latem/work"
log_retention  = "14d"
warm_retention = "7d"               # a warm workspace unused this long is removed (A90)
queue_ttl      = "72h"              # queued longer than this → rejected
auto_update    = false   # true needs a build with an embedded signing key (§20)
web_updates    = true    # false keeps auto_update, and when to look, to this machine: latem.dev can then only show them (A136)
install_tools  = false   # true lets latem.dev have tools of latem's own list installed here; a person's, at a terminal: `latem setup apply install-tools` (A124)
remote_logs    = "always"           # "always" | "on_failure"
metrics_addr   = "127.0.0.1:9838"   # loopback only; "" disables (INV-1)

[broker.local]
enabled = true
socket  = "~/.latem/agent.sock"

# The machine's Docker daemon (A111). Every docker runner and the volume
# caches dial it before DOCKER_HOST and the system socket, and a native step
# is given it as DOCKER_HOST. Needed where nothing answers at
# /var/run/docker.sock: Colima, OrbStack, Kiri, Rancher Desktop. `latem setup`
# writes it when it finds one of their sockets.
[docker]
host = "unix:///Users/me/.colima/default/docker.sock"

[broker.remote]
enabled    = true
url        = "wss://api.example.com/agent"
token_file = "~/.latem/agent.key"   # 0600, never inline in this file

# --- repos: the allowlist. A repo absent here cannot be built. ---
# `agent_changes = true` in a repo lets an agent reaching this machine through
# `latem mcp` build its own unpushed changes there (A91). Off unless written.
[repos.myapp]
url          = "git@github.com:me/myapp.git"
allowed_refs = ["main", "release/*"]   # expanded to refs/heads/* — INV-5
require_approval_otherwise = true
approval_ttl = "24h"

# `release_refs` are branches an agent writes, such as a fix's (A129). Their jobs
# are held as a pull request's are, also where allowed_refs matches them, and one
# deploys only with its owner's signature. Off unless written:
# `latem repo release-refs myapp '*-incident-fix-*'`, at this machine's terminal.
# release_refs = ["*-incident-fix-*"]

# `release_environments` are deployed to only with the owner's signature, from
# every ref and whoever sent the job (A132). They hold for each entry here of the
# same repository on GitHub. Off unless written:
# `latem repo release-environments myapp production`, at this machine's terminal.
# release_environments = ["production"]

# `tools` are exact versions this repository's jobs have on a native runner, in
# front of the machine's own. `latem setup apply rust-1.100.1` writes it (A125).
# What the commit itself asks for, in .bun-version, .nvmrc and the like, comes
# before it (A127).
# tools = ["rust-1.100.1"]

[repos.api]
url          = "ssh://git@forgejo.internal/me/api.git"
allowed_refs = ["main", "refs/tags/v*"]

# The passkey whose signature releases a deploy (A129, A132). Off unless written:
# `latem release-key set`, at this machine's terminal.
# [release_key]
# public_key = "pQECAyYgASFYIA…"
# origin     = "https://gatherd.dev"

# --- runners: execution slots ---
[[runner]]
name        = "linux-x64"
executor    = "docker"
labels      = ["linux", "amd64", "docker"]
concurrency = 2

  [runner.docker]
  default_image = "ghcr.io/me/ci-base:latest"
  gpu           = false
  network       = "bridge"
  cpus          = 4.0
  memory        = "8g"
  min_free_gb   = 40                # refuse new runs below this (§14.4)

[[runner]]
name        = "gpu"
executor    = "docker"
labels      = ["linux", "amd64", "gpu", "cuda"]
concurrency = 1

  [runner.docker]
  default_image = "nvidia/cuda:12.4.0-devel-ubuntu22.04"
  gpu           = true
  memory        = "32g"

# The default macOS runner: the host's own OS, no VM (§13.3). This is what
# `latem init` writes, and it needs nothing installed that a Mac with Xcode on
# it does not already have. Read §13's opening before deploying it — it has no
# isolation, and that is a decision about whose code you let run here, not a
# detail.
[[runner]]
name        = "ios"
executor    = "native"
labels      = ["macos", "arm64", "xcode", "ios"]
concurrency = 1                     # enforced; §13.3

  [runner.native]
  min_free_gb = 60
  # Where a toolchain lives that the service's environment does not reach
  # (A60): a keg-only Homebrew install is on no PATH launchd gives the agent.
  # Beneath the job's env, which wins; never a secret.
  # path_prepend = ["/opt/homebrew/opt/openjdk@17/bin"]
  # env          = { JAVA_HOME = "/opt/homebrew/opt/openjdk@17/libexec/openjdk.jdk/Contents/Home" }

# The isolation upgrade (§13.2). Uncomment — and delete the native block above,
# since both carry the same labels — when this machine builds a ref anyone
# outside your team can influence. It costs a ~69 GB image pull, ~140 GB of
# disk, and 30–60s of boot per run.
#
# [[runner]]
# name        = "ios"
# executor    = "tart"
# labels      = ["macos", "arm64", "xcode", "ios"]
# concurrency = 1                   # hard ceiling is 2 — Apple's licence, §13.2
#
#   [runner.tart]
#   base_image   = "latem-xcode-26"
#   cpus         = 6
#   memory_gb    = 16
#   ssh_user     = "admin"
#   boot_timeout = "3m"
#   min_free_gb  = 200              # provisioned size is ~140 GB; §13.2
#   derived_data = "vm"             # "vm" | "shared" — set by measurement, §13.2
```

**One agent, several runners.** The example above is one machine — an Apple silicon Mac — hosting three execution slots, one of them Docker and one of them the host's own macOS. That is the model: an agent owns a config directory, a machine id, and a set of labelled runners. "Two roles on one box" does **not** mean two agents; it means two `[[runner]]` blocks with different labels, and Apple work never lands on the container runner because the labels do not match.

**On the two macOS blocks carrying identical labels.** That is deliberate: a job asking for `[macos, xcode]` should not have to know which executor answers, so switching a machine from native to Tart is a config edit and not a change to every repo's `jobs.yaml`. Gate 13 picks the first runner in config order whose labels match, so enabling both is not ambiguous — it is worse than ambiguous. The second block never runs, and reads in the config file as though it does. Enable one.

Running two agents on one machine is possible and unsupported-by-default: pass `--config-dir` or set `LATEM_CONFIG_DIR`, which relocates the lock, socket, sqlite, work dir, and caches together. Each such agent is a distinct machine to the control plane, with its own token. Reach for it only when the two agents genuinely need different owners, which N4 says they should not.

**Validation at load.** All of these are fatal, not warnings — a runner that starts with a broken config fails later, in a build, where it is expensive to diagnose.

- Unknown keys are an error (strict decode). `schema_version` mismatch is fatal with a migration hint.
- Every `[[runner]]` name is unique. Every `allowed_refs` glob compiles.
- `executor = "tart"` requires `concurrency <= 2` (Apple's licence, §13.2). `executor = "native"` requires `concurrency == 1` (§13.3). Both are enforced here rather than discovered at runtime.
- Every `release_refs` glob compiles and is of a branch or a tag; `refs/pull/…` has A85. No `release_environments` entry is empty, no two are one environment, and a repository that has any has a name on GitHub (A132). `[release_key]` has both of its lines or neither: an ES256 key on P-256 in COSE's form as base64url, and an `https://` origin with no path (A129).
- `token_file` is mode `0600`, and `~/.latem` itself is mode `0700`. A world-readable config directory holding `secrets.env` and a machine token is the whole threat model failing quietly.
- `metrics_addr`, when non-empty, resolves to a loopback address. A non-loopback value is rejected at load — that is INV-1 enforced in the parser, which is the only place it can be enforced cheaply.
- `remote_logs` is one of the two declared values; `derived_data` is one of `vm`|`shared`.
- `[docker] host`, when set, is a Unix socket: `unix:///abs/path`, or a bare absolute path or one under `~/`, stored as `unix://<absolute path>`. A `tcp://` daemon is refused here and reached through `DOCKER_HOST`, with its TLS settings beside it (A111).

---

## 9. Job registry format

`.latem/jobs.yaml`, committed to the repo. Strict-decoded; unknown fields are errors.

```yaml
version: 1

defaults:
  timeout: 30m
  shell: bash

caches:
  - name: pnpm
    path: /home/runner/.pnpm-store
    lock: shared            # content-addressed: runs mount it together (§14.3, A117)
  - name: gradle
    path: /home/runner/.gradle
  - name: cocoapods
    path: ~/Library/Caches/CocoaPods
  - name: derived-data
    path: ~/Library/Developer/Xcode/DerivedData

jobs:
  test:
    description: Unit tests
    runs_on: [linux, docker]
    image: ghcr.io/me/ci-base:20
    timeout: 15m
    caches: [pnpm]
    steps:
      - name: Install
        run: ./ci/install.sh
        timeout: 5m
      - name: Test
        run: ./ci/test.sh
        timeout: 10m

  ios-release:
    description: Build and upload an iOS release to TestFlight
    runs_on: [macos, xcode]
    timeout: 90m
    caches: [cocoapods, derived-data, pnpm]
    concurrency_group: ios          # serialises across jobs, not just runners
    inputs:
      channel:
        type: enum
        values: [internal, external]
        default: internal
      notes:
        type: string
        max_length: 500
        default: ""
    secrets:
      - MATCH_PASSWORD
      - APP_STORE_CONNECT_KEY_ID
      - APP_STORE_CONNECT_ISSUER_ID
      - APP_STORE_CONNECT_KEY_P8
    artifacts:
      - path: build/*.ipa
        retain: 7d
    steps:
      - name: Unlock keychain
        run: ./ci/ios/unlock-keychain.sh
        timeout: 2m
      - name: Sync certificates
        run: ./ci/ios/match.sh
        timeout: 5m
      - name: Build and upload
        run: ./ci/ios/build.sh
        timeout: 75m
        env:
          RELEASE_CHANNEL: ${input.channel}
          RELEASE_NOTES: ${input.notes}
```

### Field reference

| Field | Type | Notes |
|---|---|---|
| `runs_on` | `[]string` | Label set. A runner must carry **all** listed labels. |
| `image` | string | Docker executors only. Overrides `default_image`. Ignored by tart/native. |
| `timeout` | duration | Wall clock, whole job. Enforced by the agent, not the executor. |
| `caches` | `[]string` | References `caches[].name`. Undefined name is a parse error. |
| `concurrency_group` | string | At most one run per group per machine. Queued, not rejected. |
| `workspace` | `fresh` \| `warm` | `fresh`, the default, is §12's new clone per run. `warm` keeps the directory between this job's runs on a runner, with every tracked file at the run's commit and what the repository ignores left in place (A90). |
| `inputs` | map | Declares name, type (`string`\|`bool`\|`int`\|`enum`), constraints, default. |
| `secrets` | `[]string` | Names resolved by §15. Undeclared secrets are not injected. |
| `artifacts` | list | Glob relative to workspace, plus retention. |
| `steps[].run` | string | **Literal.** The only place a command may be written. |
| `steps[].env` | map | May reference `${input.NAME}`. May not reference secrets. |
| `steps[].timeout` | duration | Optional. Wall clock for one step. Defaults to the remaining job budget. |

### Step execution semantics

Draft 01 claimed that because steps run in one container, "`cd`, `export`, and installed tools persist across steps." Only the last of those is true, and shipping the claim would generate a bug report from the first user who writes `export PATH=…` in one step and reads it in the next.

The accurate contract, identical across all three executors:

- **Each step is a new process.** Docker runs a fresh `exec` into the same container; Tart opens a fresh `ssh` session; native spawns a fresh `bash -lc`. Working directory, exported variables, shell functions, and `trap`s do not survive the end of a step.
- **The filesystem persists** for the whole run. Tools installed in step 1 are on `PATH` in step 3, files written are still there, and caches mounted at `preparing` stay mounted through `collecting`.
- **Every step starts in the workspace root** with the same environment: the run environment (§15 secrets, `LATEM_*`, `steps[].env`), regardless of what the previous step did.
- **The environment carries a locale.** `LANG` is set to `en_US.UTF-8` beneath everything else, so `steps[].env` and the run's own variables both override it. It is a default rather than an assertion, unlike `LATEM_*`, which a job may not redefine. **Amendment A33**, and the reason it is spelled out here: a step is a new process with only the environment the agent hands it, which is correct and was missing something every interactive shell has. `pod install` aborts with `Unicode Normalization not appropriate for ASCII-8BIT` — a message naming Unicode rather than the locale — and Ruby, Python and Java tools each fail differently for the same cause. The macOS executor (§13.3) supplies it; the Docker executor does not, because an image brings its own locale and forcing one an image never generated makes glibc worse rather than better.

This is GitHub Actions' model, so it is already what people expect; it just has to be written down. The consequence for job authors is the obvious one: if two commands must share shell state, they are one step, and the sequencing belongs in the shell script. That is N1 working as intended.

**Passing values between steps.** Because shell state does not survive, there is one sanctioned channel. The agent creates an empty file per run and exports its path as `$LATEM_ENV` — and, since A43, as `$GITHUB_ENV` too, the same file under the name a workflow written for GitHub reads. A step may append `KEY=value` lines to it, or a `KEY<<DELIMITER` block for a value that spans lines; between steps, the agent reads, truncates, and merges them into the run environment for every subsequent step.

```bash
echo "BUILD_NUMBER=$(git rev-list --count HEAD)" >> "$LATEM_ENV"
{ echo "NOTES<<EOF"; git log -3 --format=%s; echo "EOF"; } >> "$LATEM_ENV"
```

Constrained, because this is a file a job can write and the agent then trusts:

- Keys must match `^[A-Za-z_][A-Za-z0-9_]*$`. Malformed lines are dropped with a warning, not silently. A `KEY<<DELIMITER` block that is never closed sets nothing — where the value was meant to end is not knowable, and "end of file" would be a guess.
- Keys colliding with a declared secret name, or with any `LATEM_*` name, are **ignored** — a job cannot overwrite an injected credential or spoof the agent's own variables.
- The file is capped at 64 KB per step; values pass through the redactor before appearing in any log.
- It does not cross the trust boundary in either direction. It is job-authored data affecting the job's own environment, which is a different thing from §5's concern.

**Step timeouts.** Draft 01 tracked wall clock only at the job level, which means a 90-minute iOS job hiding a hung 5-minute step wastes an hour before anyone learns anything. `steps[].timeout` defaults to whatever remains of the job budget, so it is opt-in and never makes a job stricter by accident. Exceeding it kills the step's process group, fails the run with `E_STEP_TIMEOUT`, and still runs `collecting` — a hung step's partial logs are the diagnostic.

### Interpolation rules

`${input.NAME}` is the **only** interpolation syntax, and it is legal **only** inside `steps[].env` values. It is substituted into the env map after type-checking, never into `run`. There is no `${{ }}`, no expressions, no conditionals, no `if:`. Branching belongs in the shell script.

Secrets are never interpolated. They arrive in the environment by name because they were declared in `secrets:`.

---

## 10. Job resolution and admission

Ordered. Every gate before "execute" must pass, and each failure is a distinct error code (§21).

Two gates from draft 01 are split in two here, because each had a cheap conservative half and an authoritative half that needs I/O. Ref policy cannot be decided without knowing whether the ref is a branch or a tag, and input types are declared in a registry that does not exist until a commit is checked out. Doing the cheap half first keeps a hostile request cheap to reject; doing the authoritative half later keeps the answer correct.

```
                              ─── no I/O, no process, no network ───
 1. repo lookup                 → E_UNKNOWN_REPO    map hit in config; no path building
 2. ref syntax                  → E_INVALID_REF     regex + prefix + ".." (INV-3)
 3. input sanity                → E_BAD_INPUT       ≤64 keys, identifier-shaped, ≤4 KB each
 4. ref policy — conservative   → E_INVALID_REF     no expansion can match, approval disabled
 5. disk headroom               → E_DISK            agent floor = min(runner min_free_gb)

                              ─── first contact with the outside world ───
 6. mirror fetch                → E_SOURCE          per-repo mutex (§12)
 7. ref normalization           → E_INVALID_REF     exactly one of heads/tags must exist
                                → E_AMBIGUOUS_REF   both exist — never guess
 9. resolve to SHA              → E_SOURCE          ${REF}^{commit} — before 8, see below
 8. ref policy — authoritative  → awaiting_approval glob vs normalized name, and the
                                                    approved commit, if any (INV-5)
10. workspace clone + checkout  → E_SOURCE          hardlinked local clone at that SHA (§12)
11. read .latem/jobs.yaml       → E_NO_REGISTRY / E_BAD_REGISTRY
12. job lookup                  → E_UNKNOWN_JOB
13. label match                 → E_NO_RUNNER       runner labels ⊇ job.runs_on
14. input validation — typed    → E_BAD_INPUT       declared, coerced, bounded
16. the run's turn              → queued            wait, do not fail: a place on its runner,
                                                    and its concurrency group (A133)
15. secret resolution           → E_MISSING_SECRET  all declared names resolve non-empty
17. runner disk headroom        → E_DISK            selected runner's own min_free_gb
17a. a job's own installs       → goes on           a listed tool the commit needs and a native
                                                    runner lacks, if its owner allows it (A124)
18. cache mount prep            → E_CACHE           volume create + flock (§14.3)
19. execute
```

Gates 1–5 run **before** any network or filesystem activity, so a hostile request costs a few microseconds and a rejected row. Gate 6 is the first action that touches the outside world.

**Gates 8 and 9 run in the order shown**, which is not their numbering (amendment A27). Gate 8 is the gate that parks a run for a human, and a park has to name the commit being approved — approval is approval *of a commit* (INV-5), so parking before resolving produces a run nobody can approve. Gate 9 is a `git rev-parse` against the mirror gate 6 has already fetched: a local read, no clone, no execution, and nothing from the commit is trusted or even looked at. The numbering is left alone because the codes and the prose elsewhere refer to it.

**Gate 10 checks out the SHA gate 8 admitted**, rather than resolving the ref a second time. Two resolutions are two answers, and the interval between them is exactly the interval an approval is supposed to close.

**Gate 16 runs before gate 15**, which is not its numbering either (amendment A133). It asks for two things and waits for neither: the job's concurrency group, and a place on the runner gate 13 chose. A run that can't have both goes back to the queue, and comes through the gates again when they are free. So it stands before everything that is spent once or fetched for this job alone: its release is not used, no secret of its is read and nothing is installed for it until it has its turn. What gate 15 *holds* a job for (A129) is still looked at first: a job that has to be approved is not kept waiting to be told so.

**Gate 4, the conservative pre-check.** The ref is not yet known to be a branch or a tag, so expand it both ways — `refs/heads/<ref>` and `refs/tags/<ref>`, plus the literal value if it is already fully qualified — and test all candidates against the policy globs. If *none* can match:

- when the repo sets `require_approval_otherwise = false`, no fetch can change the answer and the run is rejected with `E_INVALID_REF`, having touched nothing;
- otherwise the run is **queued**, and gate 8 decides once gate 9 knows the commit.

Draft 02 had this gate park the run instead, and amendment A27 removed that. A run parked here carries no `sha` — nothing has been fetched, so the ref has not been resolved and cannot be — and `latem approve` binds an approval to a commit. The invariant's second half was therefore unreachable from its first: the runs the cheap gate parked were precisely the ones no approval could release. The cost of deferring is one incremental mirror fetch and one `rev-parse` for an out-of-policy ref on a repo that permits approval. That is bounded by the runner pool and is strictly less than what the same repo already spends on a ref that *is* in policy, which is a full clone and a build.

If *any* expansion could match, proceed and let gate 8 decide for real against the one that actually exists. The check is sound in the direction that matters: it never lets something through that gate 8 would admit on its own.

**`release_refs` at the gates** (A129). At gates 4 and 8 a ref in it is as admissible as one in `allowed_refs`. A `run` with a `release`, on any ref (A132), is checked in three places, and refused with `E_RELEASE` at the first check that fails: at gate 8 the signature, that it is a release, its times, and that it names this machine, repository, ref, commit, file, job, event, attempt and inputs; where the file is compiled, its digest, and then the job's environment and what the job reads; at gate 15 that the runner isolates it and that the release was never used. Gate 13 gives a released job the first runner with its labels *that isolates it*. Gate 15 holds a job without a release that asks for a secret, an environment, a token that can write or a native runner. Gate 18 mounts no cache for either.

**`release_environments` at the gates** (A132). Where the file is compiled, a job that has no release and names a listed environment is `rejected` with `E_RELEASE`, before gate 15 could hold it. List, release and clock are looked at again as the release is used, before the first secret, and once more right before the first step, each time in one step with a reload of the config. After the last look the run is written down as begun, on the disk, and then its first step starts.

**Gate 5 vs gate 17.** The runner is not selected until gate 13, so gate 5 can only enforce the weakest floor across enabled runners. Gate 17 re-checks the selected runner's own `min_free_gb` — the Tart runner's 150 GB is not a sensible bar for admitting a Docker job. Checking twice costs one `statfs` and prevents both a false rejection and a build that dies at 80% with a full disk.

**Gate 17a installs, and refuses nothing** (A124, A128). Where `[agent] install_tools` is on and the runner is native, a tool of latem's list that the job's commit surely needs, and that a step would not find, is installed before the first step, as a step of its own in the run's log. It is decided from what this machine knows and never from what a broker says: the ref it normalized has to be under `refs/heads/` or `refs/tags/` and match `allowed_refs` itself, the commit has to be on that ref, and the run may be neither local nor for a pull request's event. **Nothing is ever installed for a pull request, approved or not.** Where nothing is installed the job runs all the same, and the run says which tool is missing, why, and what a person can type. The one way it ends a job is gate 17's own: installs that leave the runner below `min_free_gb` end it with `E_DISK`.

---

## 11. Run state machine

```
                       ┌───────────────────┐
   gate 8 (only) ───▶  │ awaiting_approval │──── latem approve ────┐
   from preparing      └───────────────────┘     (pins the SHA)    │
                                 │                                 │
                    approval_ttl │                                 │
                                 ▼                                 ▼
  queued ── claim ──▶ claimed ──────────────────────▶ preparing ──────▶ running ──▶ collecting ──▶ succeeded
     │                   │                               │                 │            │
     │ queue_ttl         │ cancel                        │ fail            │            └──▶ failed
     ▼                   ▼                               ▼                 ├──▶ failed
  rejected ◀── gates 1-3,5 ──  cancelled              failed               ├──▶ timed_out
     ▲                                                                     ├──▶ cancelled
     └──────────── gates 6-18 reject/fail ─────────────────────────────────┴──▶ interrupted
```

Both non-terminal waiting states have an exit. Draft 01's `awaiting_approval` had none: a run nobody approved sat forever, and since §22's partial index deliberately covers only non-terminal states, every abandoned run stayed in the hot index permanently. `approval_ttl` and `queue_ttl` close that.

| State | Terminal | Meaning |
|---|---|---|
| `queued` | no | Accepted, waiting for a place on its runner or for its concurrency group |
| `awaiting_approval` | no | Ref outside policy (INV-5) |
| `claimed` | no | This runner owns it; nothing has executed |
| `preparing` | no | Fetch, checkout, registry read, cache mount, env build |
| `running` | no | Steps executing |
| `collecting` | no | Artifact globbing, cache flush, teardown |
| `succeeded` | yes | Every step exited 0 |
| `failed` | yes | A step exited non-zero, or a gate failed |
| `timed_out` | yes | Wall clock exceeded |
| `cancelled` | yes | Operator or broker cancellation |
| `rejected` | yes | Admission gate failure (§10), or an `approval_ttl` / `queue_ttl` expiry |
| `interrupted` | yes | Agent died mid-run; set during startup reconciliation |

**Rules.**

- Transitions are persisted to sqlite **before** being reported to the broker. A broker failure never loses local truth.
- `Report` is retried with backoff; the run does not block on it.
- `collecting` always runs, including after `failed`, `timed_out`, and `cancelled`, so artifacts and logs from a broken or stopped build survive. Only a hard agent kill skips it, and that path produces `interrupted`.
- Teardown is `defer`-registered at resource creation, so no path leaks a container or VM.
- **Cancellation.** A `cancel` command (§7.1) cancels the run's context. In `queued`, `awaiting_approval`, or `claimed` the effect is immediate — nothing has executed. In `preparing` or `running` it propagates to the executor, which signals the step's process group `SIGTERM`, waits 30s, then `SIGKILL`, then proceeds to `collecting`. In `collecting` it is ignored. Cancelling an unknown or already-terminal run is a no-op that reports success, so a phone tapping Stop twice is not an error.
- **TTL sweep.** The daily ticker and agent startup both sweep `awaiting_approval` older than `approval_ttl` and `queued` older than `queue_ttl` into `rejected`, with `E_APPROVAL_EXPIRED` and `E_QUEUE_EXPIRED`. Sweeping at startup matters because an agent that was off for a week comes back to a queue full of runs nobody wants any more.
- **Step timeouts** fail the run with `E_STEP_TIMEOUT` and terminal state `timed_out`, distinct from the job-level `E_TIMEOUT` only by error code. Both run `collecting`.
- **`preparing` → `queued` is legal**, and the diagram above does not draw it (amendments A14 and A133). Gate 16 sends a run whose runner is full or whose concurrency group is occupied back to `queued` — "wait, do not fail" — and gates 6 through 18 all execute while the run is in `preparing`. Any implementation validating transitions against the diagram alone will reject a legal one.
- **A run that goes back keeps its place in the queue and its deadline** (A133): the priority, the time it was queued and `queue_ttl` counted from then. `started_at` is cleared, and is the attempt's that builds. What it waits for is in its log once, and it is not claimed again before that is free.
- **`preparing` → `awaiting_approval` is the only way into `awaiting_approval`** (amendments A17 and A27). Gate 8 is the only gate that parks a run, it runs during `preparing` because it needs a fetched mirror, and the edge had to be added for it (A17). Gate 4 no longer parks anything: a run parked before a commit is resolved cannot be approved (INV-5).
- **Entering `awaiting_approval` clears `approved_at` and `approved_sha`.** A run parked a second time — because its ref moved after it was approved — must not carry the earlier approval, or the next attempt would compare a fresh commit against a pin the operator has not been shown since. The clear happens in the same statement that records the new commit, so there is no window in which the row says "approved" about a commit nobody was asked about.

---

## 12. Source acquisition

**Mirror plus hardlinked clone.** A persistent bare mirror per repo, a disposable *self-contained clone* per run. Fetches are incremental, checkouts are clean, parallel runs share no working directory, and the workspace is a real git repository from any vantage point.

### Why not worktrees

Draft 01 specified `git worktree add`, which is the obvious choice and is wrong here for one specific reason. `git worktree` writes a `.git` **file**, not a directory, containing an absolute path:

```
gitdir: /Users/me/.latem/mirrors/api.git/worktrees/run_01H...
```

The executors bind-mount or share **only** the workspace. That path does not exist inside a container or a Tart VM, so every `git` command run by a build script fails with `not a git repository`. Build scripts call `git rev-parse HEAD`, `git describe --tags`, and `git status --porcelain` constantly — version stamping, build numbers, dirty-tree checks. This breaks on the first real repo, and the workarounds (mounting the mirror at an identical absolute path, splitting read-only and read-write mounts across the worktree admin directory) all end up with a different `.git` shape per executor.

A local clone is self-contained, costs almost nothing, and gives all three executors identical behaviour with one code path.

```
~/.latem/
  mirrors/<repo-key>.git/      # bare, persistent, --mirror
  work/<run-id>/               # full clone, deleted after collecting
```

```bash
# once per repo
git clone --mirror -- "$URL" "$MIRRORS/$KEY.git"
git -C "$MIRRORS/$KEY.git" config gc.auto 0
git -C "$MIRRORS/$KEY.git" config maintenance.auto false   # A112

# per run
git -C "$MIRRORS/$KEY.git" fetch --prune --tags --no-auto-maintenance -- origin
SHA=$(git -C "$MIRRORS/$KEY.git" rev-parse --verify --end-of-options "${NORMALIZED_REF}^{commit}")

git clone --local --no-checkout -- "$MIRRORS/$KEY.git" "$WORK/$RUN_ID"
git -C "$WORK/$RUN_ID" checkout --detach --end-of-options "$SHA"
git -C "$WORK/$RUN_ID" remote set-url origin -- "$URL"
git -C "$WORK/$RUN_ID" config gc.auto 0
git -C "$WORK/$RUN_ID" config maintenance.auto false
```

Note the two `--end-of-options` (amendment A7). Draft 02 wrote `--` on both of those lines and neither command would have run: to `checkout` and `rev-parse`, `--` announces a pathspec. `clone` and `remote set-url` genuinely do take paths and URLs, so they keep `--`.

### What this costs

`git clone --local` hardlinks the object store rather than copying it, so cloning a 2 GB repo writes a few hundred kilobytes of refs and index metadata plus the working tree — which a worktree checkout writes anyway. The saving worktrees offered over this was never the significant number.

Three requirements make the hardlinking safe and keep it fast:

- The mirror and `work/` must be on the **same filesystem**. Enforced at config load and reported by `latem doctor`; if they differ, git silently falls back to copying the whole object store and every run gets slower in a way nobody attributes to the right cause.
- `--no-checkout` then `checkout --detach` does exactly one checkout. Cloning without it checks out the mirror's default branch first and then the target — doubling I/O on large repos for nothing.
- Git objects are immutable, so a hardlinked object can be read by many runs at once. A `git gc` inside a run creates new packs and unlinks old paths, which only decrements a link count; the mirror is unaffected.

### Notes

- `${REF}^{commit}` fails loudly on annotated tags and non-commit refs rather than checking out something surprising. `$NORMALIZED_REF` is the fully-qualified name from gate 7 (§10), never the raw broker-supplied string.
- Every invocation passes argv as a slice with an options terminator before user-influenced arguments — `--` for paths, `--end-of-options` for revisions and refs (INV-3, amendment A7).
- **LFS needs a fetch in the workspace, not only in the mirror** (amendment A7). `git clone --local` hard-links `objects/` and nothing else, so `.git/lfs/objects` does not come across and the workspace starts with an empty LFS store; `git lfs checkout` alone will not populate it. The sequence is `git lfs fetch --all` in the mirror, then `git lfs fetch` **in the workspace while origin still points at the mirror**, then `git lfs checkout` — and only then `remote set-url`. Draft 02 omitted the middle step. This is untested against a real LFS repository and belongs in the M3 integration suite.
- `remote set-url origin` points the workspace at the real upstream, so `git fetch` inside a build behaves sensibly instead of pointing at a host path that does not exist in the container.
- **`gc.auto 0` on the mirror is not optional.** A force-push followed by `fetch --prune` can make the previously-fetched tip unreachable, and git's automatic gc is free to collect it — mid-run, 40 minutes into a build, on a repo the run already resolved. Disable automatic gc and run `git gc --prune=30.days.ago` from the daily ticker (§14.4) only when no run holds that mirror.
- Submodules: `git submodule update --init --recursive --depth 1` inside the workspace, only when `.gitmodules` exists.
- LFS: `git lfs fetch --all` in the mirror, `git lfs checkout` in the workspace, only when `.gitattributes` mentions LFS.
- A per-repo mutex serialises fetches into one mirror; concurrent `fetch` into a bare repo is not reliably safe. Clones out of the mirror take its lock shared, and fetches and gc take it exclusive, so parallel runs on the same repo do not queue behind each other and none clones a pack a repack is deleting (amendment A112).
- Credentials are the machine's own — SSH agent or a credential helper. The agent never stores or forwards git credentials, and receives two kinds, both held in memory only: a workflow run's job token (A52), which a checkout step makes the workspace's credential for that job, from a file outside the workspace (A53); and a read-only fetch token that comes with a plan or a job (A72), which the agent's own fetches into the mirror authenticate with, through one git process's environment.
- The agent exports `LATEM_SHA`, `LATEM_REF` (normalized), `LATEM_REPO`, `LATEM_RUN_ID`, `LATEM_JOB`, and `LATEM_BUILD_NUMBER` (§22's run counter, amendment A36) into the run environment regardless, so a job that wants the commit does not have to shell out to git at all.
- Startup reconciliation deletes `work/<run-id>` for any run id not in a non-terminal state. With clones there is no worktree administrative state in the mirror, so there is nothing to prune and nothing to leak — one of the smaller reasons this model is easier to make crash-safe.
- **An Xcode scheme must be committed, and `latem doctor` checks it** (amendment A34). This section guarantees a fresh clone for every run, which turns an uncommitted scheme from a machine quirk into a certainty: `xcodebuild -scheme X` fails with "does not contain a scheme named X" because Xcode auto-creates schemes into `xcuserdata/`, which nobody commits. It must be under `<project>.xcodeproj/xcshareddata/xcschemes/`. `doctor` reads it from the repo's own bare mirror rather than from a checkout, since between runs that is the only copy this machine has; before the first fetch it reports that it has nothing to read yet rather than passing.

---

## 13. Executors

```go
package executor

type Executor interface {
    // Prepare provisions an environment. Returned Env is used for all steps
    // in one run, then closed.
    Prepare(ctx context.Context, spec Spec) (Env, error)
    Name() string
    Preflight(ctx context.Context) error  // called at agent startup (§20)
}

type Env interface {
    // Exec runs one step. argv is NOT shell-parsed by the agent; steps[].run
    // is handed to the configured shell as a single argument.
    Exec(ctx context.Context, step Step, out io.Writer) (exitCode int, err error)
    // Fetch copies a path out of the environment (artifacts).
    Fetch(ctx context.Context, glob string) ([]File, error)
    Close(ctx context.Context) error   // MUST be idempotent
}

type Spec struct {
    RunID      string
    Workspace  string            // host path to the run workspace (§12)
    Image      string
    Env        map[string]string // includes secrets, registered with the redactor
    Caches     []CacheMount
    Labels     map[string]string // includes latem.run-id for reaping
    Resources  Resources
}

type Step struct {
    Name    string
    Run     string            // literal; handed to the shell as ONE argument
    Env     map[string]string // merged over Spec.Env for this step only
    Timeout time.Duration     // 0 means "remainder of the job budget"
    EnvFile string            // container-visible path exported as $LATEM_ENV
}
```

**Every `Env` implementation obeys the same step contract (§9).** A step is a new process: no working directory, exported variable, or shell function survives it. The filesystem persists for the run. `Exec` starts each step in the workspace root with `Spec.Env` overlaid by `Step.Env`, plus whatever previous steps wrote to `$LATEM_ENV`. Implementations that cannot honour this — by, say, reusing a persistent shell — are not conformant, because job authors would then get different behaviour per executor.

### 13.0 Choosing one

Two executors ship: Docker (§13.1) and native (§13.3). Both are choices on every OS that runs them — native is Linux and macOS today, Windows being the gap A47 names — and the spec ships a default per platform. Tart (§13.2) is specified and backlogged (A31, A47).

**The default for macOS is `native` (§13.3) — the host's own OS, no VM.** It requires nothing beyond a Mac that already has Xcode on it, adds no boot latency, and costs no disk. `latem init` writes it.

**One question decides whether that default is wrong for a given machine: whose code runs on it?**

If the answer is "repositories my team controls, and nothing else", native is correct and the rest of this section is a v2 concern. If the answer includes a fork, a pull request from outside the team, or any ref a contributor can move, native is not defensible and the machine needs `tart` (§13.2).

The reason is that native's blast radius is the operator's account. A step runs as the logged-in user with that user's keychain — which on a Mac mini doing iOS work is the machine holding the signing certificates and the App Store Connect key. INV-5's approval mechanism (§5, §10) still applies under native and still stops unapproved code from running at all, but it is the *only* thing standing there: once a commit is approved, native gives it everything. A pull request's ref that `allowed_refs` admits is still held for approval before it runs natively (A85). Under Tart the same commit gets a VM that is deleted afterwards. The invariant is unchanged; what changes is the cost of it being wrong once.

This is a deliberate reversal of draft 02, which made Tart the default and described native as a fallback. See amendment A31 for why the ordering was wrong: Tart is a ~69 GB pull and ~140 GB of provisioned disk to isolate against a threat that a single-team, self-hosted runner does not have, and making it the default meant every operator paid for a boundary most of them did not need before their first green build. The section numbers are unchanged — 54 code comments cite `§13.2` and `§13.3` by number, and renumbering to reflect precedence would be churn with real regression risk in comments for a purely cosmetic gain.

### 13.1 Docker executor

Target: Linux x86_64 (desktop) and Linux arm64 (the container role on an Apple silicon Mac).

- Workspace bind-mounted at `/workspace`, `rw`. Container `WORKDIR` is `/workspace`.
- Cache volumes mounted at the paths from `caches[].path` (§14).
- Label every container `latem.run-id=<id>` and `latem.managed=true`. Startup reconciliation depends on this.
- `--rm` is **not** used; the agent removes containers explicitly after `Fetch`, so artifacts remain retrievable if a step fails.
- Resources: `--cpus`, `--memory`, `--pids-limit 4096`.
- GPU: when `runner.docker.gpu = true`, add `DeviceRequests` for all GPUs (equivalent to `--gpus all`). Preflight must verify NVIDIA Container Toolkit by running `nvidia-smi` in a throwaway container; fail the runner at startup, not mid-build.
- Android emulator jobs need `--device /dev/kvm`; preflight checks it exists and is readable by the daemon's user (§18.2).
- Disk floor `min_free_gb` defaults to 40 for a docker runner — enough for a base image, a layer cache, and one build's intermediates.
- The daemon is the machine's: `[docker] host` in config.toml, else `DOCKER_HOST` in the agent's environment, else the system socket, `/var/run/docker.sock` (**A111**). Every Docker client latem builds — the executor's, the volume caches', doctor's, setup's, capacity's — goes through one helper, `internal/dockerhost`, in that order. `docker context` is read by none of them.

**Step execution.** Each step is one `docker exec` into the run's container. Per §9, that means a **new process every step**: `cd` and `export` do not carry over, the filesystem does. The exec sets `WorkingDir` to `/workspace` and passes the full merged environment explicitly rather than relying on anything the previous exec did. `Step.Run` is passed to the configured shell as a single argument — `["bash", "-c", step.Run]` as an argv slice, never a concatenated string (INV-3). Before the first step, the executor waits until the container takes an exec (**A105**): an engine may return from the start before the container has a shell.

**Base image contract.** The container image is the operator's, but three things are required of it, and `latem doctor` checks them by running the image once:

1. A non-root user `runner` with uid 1000 and gid 1000, and a **writable `$HOME` that exists**. Passing `--user` for a uid with no `/etc/passwd` entry leaves `$HOME` unset or unwritable, and the resulting failures surface as npm, Gradle, and CocoaPods errors that look like tooling bugs.
2. `bash`, `git`, and `ca-certificates` present. The agent shells out to none of these itself, but effectively every job does.
3. Every path named in `caches[]` either exists and is owned by uid 1000, or is absent so the agent can create it with the right ownership.

On Linux the agent additionally passes `--user $(id -u):$(id -g)` so bind-mounted workspace files are owned by the invoking user. On Docker Desktop for macOS, ownership is virtualised by the VM's filesystem layer and this flag is neither needed nor harmful — document both, because the difference is exactly the kind of thing that makes a job pass on one machine and fail on another.

### 13.2 Tart executor (macOS, ephemeral)

Target: a Mac building refs the team does not control. This is the isolation upgrade over §13.3, not the default — see §13.0 for which one a given machine wants.

```
Prepare:
  tart clone <base_image> latem-run-<run-id>
  tart set latem-run-<run-id> --cpu N --memory M
  tart run --no-graphics --dir=workspace:<host-workspace> latem-run-<run-id> &
  poll `tart ip latem-run-<run-id>` until routable or boot_timeout
  ssh -o StrictHostKeyChecking=accept-new <ssh_user>@<ip> true   # readiness

Exec:
  ssh … 'bash -lc <step>'    # step passed as a single argv element

Fetch:
  rsync from the shared dir, or scp by glob

Close:
  tart stop  → wait → tart delete   (both idempotent; delete even if stop fails)
```

- Apple's licence permits **two** guest VMs per host. `concurrency` for a tart runner MUST be `<= 2`, enforced by the config loader (§8). The reference config uses 1 for a different reason — parallel Xcode builds contend — but 2 is the licence ceiling, and §8's draft-01 comment pointing at §13.3 for this was a cross-reference error.
- Each step is a fresh `ssh` session, which gives the §9 step contract for free: no shell state survives, the VM's filesystem does.
- Caches cannot be Docker volumes here. Use host directories shared with `--dir`, one per cache name (§14.2) — with the exception below.
- The base image (`latem-xcode-*`) is built once by a documented Packer-style script in `examples/`: Xcode, command-line tools, Homebrew, Node, fastlane, CocoaPods. Rebuilding on Xcode upgrades is a documented operator task.
- Boot cost is real (30–60s). Acceptable against a 20-minute iOS build; do not use tart for short jobs.
- **Disk.** Draft 02's "on the order of 90 GB" was a single number standing in for two that differ by a factor of two, and it was wrong in both directions. Measured against `cirruslabs/macos-tahoe-xcode:latest`:

  | Quantity | Measured | What it costs you |
  |---|---|---|
  | Compressed download | **68.8 GB** (261 layers) | One-time, per image version, over your network |
  | Provisioned disk | **140 GB** (`org.cirruslabs.tart.uncompressed-disk-size`) | Permanent, on the runner |
  | Base image, no Xcode | 27.1 GB | The floor if you build your own |

  The 113 GB between the base image and the full one is mostly simulator runtimes — iOS 18.5 is 19 GB and iOS 26.0 is 15 GB installed, against 4.6 GB for Xcode.app itself. An image carrying one runtime instead of four is dramatically smaller, which is the main lever if the number matters to you.

  `tart clone` is an APFS copy-on-write clone, so cloning is fast and initially near-free, but a running VM diverges and DerivedData is tens of gigabytes on its own. `min_free_gb` therefore defaults to **200**, not draft 02's 150: that figure was derived from the wrong 90 GB and left under 10 GB of headroom above a single provisioned image. `latem doctor` reports the base image's real size rather than assuming any of this.

  If the download rather than the disk is what you object to, `tart create --from-ipsw` builds the image locally from a ~15 GB restore image and you install Xcode into it yourself. Same end state, a fifth of the transfer, several hours of your time.

#### The DerivedData question — measure before implementing the tart executor

`--dir` is VirtioFS, and Xcode's DerivedData over VirtioFS is materially slower than the VM's own disk. §18.1 asserted DerivedData was "the largest single win" from shared cache directories. Both things cannot be true: if the share is slow enough, a warm cache over VirtioFS loses to a cold build on local disk, and the iOS caching story inverts.

**This no longer blocks M5.** It blocks the tart executor, and only that. Native is the default (§13.0) and has no VirtioFS anywhere in it — the workspace is the clone and DerivedData sits on local APFS — so a machine running the default never meets this question. Draft 02 put this measurement on the critical path because it assumed every macOS deployment was a VM.

**Half of it is now measured.** The native baseline, on an M4 Max with DerivedData on local APFS, building a 900-file SwiftUI/UIKit target for the iOS simulator:

| | Wall clock |
|---|---|
| Cold (DerivedData removed) | **13.79 s** |
| Warm (one file touched) | **4.97 s** (4.91 / 5.05 / 4.96) |

DerivedData was 651 MB across 13,975 files. The cache is worth **2.8×** on this workload, which is the number the remaining measurement has to beat:

> **VirtioFS must be less than 2.8× slower than local APFS, or `derived_data = "shared"` is the wrong default.**

Stated that way it is one comparison rather than draft 02's three-way table, and it can be run on any Mac with Tart installed rather than on the target hardware specifically — the ratio is what matters, not the absolute times. The harness is a generated Swift project rather than a real app, chosen so the result is reproducible and not a statement about one codebase's module graph.

`derived_data = "vm" | "shared"` (§8) exists so the answer is a config value rather than a rewrite. If `"vm"` wins, keeping DerivedData warm across runs additionally requires snapshotting the VM rather than cloning from a clean base — a real scope change to this section, and still worth knowing before the tart executor is written rather than during it.

### 13.3 Native executor (macOS, no VM)

**The default macOS executor** (§13.0). The host's own macOS, running steps as the logged-in user. Correct when this machine builds only refs your team controls; wrong when it does not, and §13.0 is the decision.

Being the default raises the stakes on everything below rather than lowering them. Draft 02 wrote these as caveats on a fallback nobody was expected to run; they are now the operating conditions of the shipped configuration, and every one of them is a `latem doctor` check for that reason.

- Runs directly on the host as the logged-in user. **There is no isolation of any kind** — no filesystem, network, process, or resource boundary. A job's `run` can read `~/.ssh`, delete `~/Library`, install a launch agent, or use every core. On a Mac doing iOS work that includes the keychain holding the signing certificates. This is not a caveat to be softened in the README; it is the thing the operator is agreeing to, and §13.0 states the criterion for when agreeing is reasonable.
- `concurrency` MUST be 1. Parallel Xcode builds contend on DerivedData and the keychain and produce failures that look like code bugs. This is the one respect in which the default is *less* capable than Tart, which permits 2 — a machine that needs macOS throughput needs §13.2, or a second machine.
- **Nothing resets between runs.** A VM is cloned from a base image and is identical every time; this host accumulates — Homebrew upgrades, keychain state, a `xcode-select` someone changed weeks ago, files a previous job left outside the workspace. §12 makes the *workspace* clean per run, and that is the boundary: everything outside it persists. A build that passes here and fails elsewhere is usually this.
- Requires a **LaunchAgent under an auto-login user**, not a LaunchDaemon. `codesign` needs a real user session with keychain access; daemon contexts fail with errors that point nowhere useful. This is the single most common install failure — `latem doctor` must detect and name it.
- Requires **auto-login enabled**, and auto-login is defeated by FileVault. See §23 — this interacts badly enough with "survives reboots" that it is a `latem doctor` check, not a footnote.
- Every step runs `bash -lc` as a **new process**, so the login environment (Homebrew paths, rbenv, nvm) is present and, per §9, nothing else carries between steps.
- **`LANG=en_US.UTF-8` is set in the step's environment** (§9, amendment A33), below the run environment so a job can override it. The hole this leaves is worth stating: `-lc` is a *login* shell, and a profile runs after execve, so an `export LC_ALL=C` in `~/.bash_profile` still wins. `latem doctor` therefore probes the locale by running this same shell the same way rather than by reading the executor's code — the only answer that accounts for the profile is the one the shell gives.
- **The runner's `[runner.native]` `env` and `path_prepend`** (amendment A60) lie beneath the run environment, with `LANG`: `env` is set unless the job or step sets the name, and `path_prepend` goes in front of the PATH the step inherits from the agent — a job that sets PATH replaces both, and `$GITHUB_PATH` additions go in front of them. They say where a toolchain lives that launchd's PATH does not reach, which on a Mac is every keg-only Homebrew install.
- **The versions the run's commit asks for** (amendment A127), and where it asks for none the exact versions in `[repos.<key>] tools` (A125), go in front of `path_prepend`, for that run only. A login shell's profile is followed by one assignment that puts them first again, because macOS's `path_helper` moves them behind the system's.
- **`[docker] host` is set as `DOCKER_HOST`** (amendment A111), beneath the runner's `env` and the job's: a native step that runs `docker` or `docker buildx` reaches the daemon the agent's docker runners use. With no `[docker] host`, the step inherits the agent's own `DOCKER_HOST`, if it has one, as before.
- Workspace is the run's clone directly; no copy. Because §12 produces a self-contained repository, the workspace looks identical here and inside a container.
- Disk floor defaults to 60 GB.

---

## 14. Cache subsystem

The design point: hosted CI needs save/restore because its machines are ephemeral. Ours are not. Caches are **mounted**, not archived. There is no tarball, no upload, no size ceiling, and no cache step in the job.

### 14.1 Docker caches

One named volume per runner, cache and group of jobs that share it (A130):

```
latem-cache.branches-<runner-name>-<cache-name>-<digest>
latem-cache.pulls-<runner-name>-<repo-key>-<cache-name>-<digest>
latem-cache.changes-<runner-name>-<repo-key>-<cache-name>-<digest>
```

- **Branches and tags** share, across repositories. Scoping by runner rather than by repo is deliberate: package stores are content-addressed and benefit from sharing across repos, while per-runner scoping avoids the concurrency hazard below without a lock in the hot path.
- **A repository's pull requests** share among themselves, and **its changes runs** (A91) among themselves.
- **An approved pull request's job**, and a job on any other ref, shares with none: no cache is mounted, and the log says so.

The digest is what makes the names different: the first 12 hex digits of the SHA-256 of the runner, the repository (empty for branches) and the cache, each written as its length in bytes, a colon and itself. All three may hold hyphens, so runner `mac`'s cache `mini-pnpm` and runner `mac-mini`'s cache `pnpm` read the same without it. The volume's labels say what it is; the name is for people.

A job on a ref in `release_refs` mounts none of them, no tool cache of the runner's and no warm workspace, released or not (A129). What it needs it fetches, and what it leaves goes with the run.

### 14.2 Tart / native caches

Host directories, shared into the VM with `--dir`, or used in place for native:

```
~/.latem/caches/<runner-name>/<cache-name>/
```

Such a runner has one group, shared by every job on it. A pull request's job, or one on a ref in `release_refs` (A129), runs there only once it is approved (A85), and takes the same caches and locks as a branch's (A130).

### 14.3 Concurrency

Two runs writing one `~/.gradle` or `~/.cargo` corrupt each other, and the resulting failures are confusing and intermittent. Required behaviour:

- Runners never share a cache volume — the name embeds the runner. Nor do two groups of jobs on a Docker runner (§14.1), so a run waits only for runs of its own group. A volume's lock is a host file named for the volume.
- Within a runner, concurrency > 1 requires per-cache `flock` on `<cache-root>/.latem-lock`, acquired during `preparing` and released at `collecting`. A run asks for it once it has its place on the runner (A133), so one that waits for a place holds no cache.
- Each cache has a lock mode (A117). `exclusive`, the default, takes `LOCK_EX`: one run at a time. `shared` takes `LOCK_SH`: any number of runs mount the cache together. `shared` is for content-addressed package stores, which write each entry under a temporary name and rename it into place, so concurrent processes never see a partial entry. `~/.gradle` and `~/.cargo` rewrite shared index files in place and stay exclusive.
- The mode is `caches[].lock` in `jobs.yaml`. For `uses: actions/cache` it is the `latem-lock` input, else `shared` when the path is a known content-addressed store (bun's install cache, npm's `_cacache`, the pnpm store, Go's module cache, pip's http cache), else `exclusive`.
- Eviction takes `LOCK_EX`, so it waits for every run holding the cache, shared or not. Prune tries without waiting and leaves a held cache for its next pass; `latem cache rm` waits, up to the same timeout.
- Within one agent, a cache's in-process gate is a reader/writer gate. While a run waits for a cache exclusively, new shared holders wait behind it, so a stream of shared runs cannot starve it.
- Lock acquisition has a 10-minute timeout, after which the run fails `E_CACHE` rather than hanging forever.

### 14.4 Pruning

`latem cache prune`, plus an internal daily ticker:

- Docker build layers: `docker buildx prune --filter until=168h --force`.
- Cache volumes exceeding `max_size` (default 25 GB per volume): evict by atime, oldest first, down to 80% of the cap.
- Workspaces under `work/` older than 24h with no live run: delete. Nothing else to clean — §12's clones leave no administrative state behind in the mirror.
- Warm workspaces under `warm/` that no run has used for `agent.warm_retention` (default 7d): delete, never one a run holds. Below a runner's disk floor, every one not in use goes (A90).
- The volumes a latem before A130 filled are not deleted for being old. The size limit above holds for them too, and `latem cache rm --old` deletes them.
- Mirror maintenance: `git gc --prune=30.days.ago` per mirror, skipped for any mirror a live run is reading, since automatic gc is disabled there (§12).
- Tart: `tart list` for VMs matching `latem-run-*` with no live run; delete. A leaked VM starts as a near-free copy-on-write clone and grows toward the image's provisioned 140 GB (§13.2) as the build writes, which is the fastest way to fill a Mac mini.
- Mirrors untouched for 90 days: report in `latem doctor`, never auto-delete (a mirror may be the only local copy).
- When free disk drops below the runner's `min_free_gb`, prune aggressively and refuse new runs with `E_DISK` rather than failing halfway through a build. The floor is **per runner**, not global — 40 GB for docker, 150 GB for tart, 60 GB for native (§13). Draft 01's single global 20 GB was sized for containers and would admit an iOS build onto a machine that cannot hold one.

---

## 15. Secrets

Resolution chain, first hit wins. Only names declared in the job's `secrets:` block are looked up.

1. `LATEM_SECRET_<NAME>` in the agent's own environment
2. The vault (Kist, formerly PinkVault, latem vault and OpenVault; A113, A115), with `[secrets] vault = true`, or `openvault = true` as before A104 — a workflow job's secret of repo `R` in environment `E` as entry `E/NAME`, then `NAME`, of collection `R`, from the service's local socket (A86); a name that is no secret or variable there may be a file, which a step reads as the path of a private copy (A88)
3. `~/.latem/secrets.env` — `KEY=value`, mode `0600` enforced, agent refuses to start otherwise
4. macOS Keychain — `security find-generic-password -s latem -a <NAME> -g`
5. `pass` / `gopass`, if configured
6. A shell command per secret, defined in config

```toml
[secrets.commands]
# An argv array, not a string (amendment A15).
MATCH_PASSWORD = ["op", "read", "op://Private/match/password"]
```

**Commands are argv arrays.** Draft 02 wrote them as shell-ish strings while INV-3 requires an argv slice and forbids `sh -c`, and never said how one becomes the other — leaving every implementation to write its own tokeniser and its own answer to what `"op read 'my vault/pw'"` means. An array deletes the question: the operator writes the split themselves, quoting is TOML's problem, and there is no layer that could accidentally interpret a metacharacter.

A string form remains accepted for one release, tokenised by shell *quoting* rules with no shell *semantics* — any of `| & ; < > ( ) $ \` newline`, a leading `~`, or `$`/backtick inside double quotes is rejected at config load rather than passed through as a literal that looks like it worked.

Draft 02's `[secrets] provider = "chain"` key is **removed**: §15 defines exactly one legal value, so the key could only ever be set to its default or be wrong.

Rules:

- **Secret values are `[]byte`, not `string`, everywhere inside `internal/secrets`.** Draft 01 promised values "zeroed on run completion where the language allows," which Go does not: a `string` is immutable and lives until the GC decides otherwise, so the promise was unenforceable as written. Holding `[]byte` makes it real — the buffer is explicitly zeroed when the run reaches a terminal state. Conversion to `string` happens exactly once, at the last moment, when building the executor's environment map, and that map is dropped with the run.
- Registered with the redactor (§16) **before** the first step starts, and before the value is used for anything else.
- Never written to sqlite, never included in `Update.ErrorMsg`, never sent to a broker (INV-4).
- A declared secret that resolves empty is `E_MISSING_SECRET` at admission, not a runtime surprise 40 minutes in.
- `latem doctor --secrets` reports resolvable/unresolvable **names only**, never values.
- A pull request's job resolves no secret from any link of the chain until its commit is approved on the machine with `latem approve`. Until then it waits in `awaiting_approval`, and no store is asked anything (A85).
- A job that its owner released (A129) gets the secrets of the environment it was signed for and no others: in every link of the chain only the name scoped `R/E` is asked, never `R/NAME` or a bare `NAME`. A name that is only there reads as empty, and the log says so. The release is written down as used before the first is read.
- `latem secrets set [--repo R] [--env E] NAME` writes a value where links 2 and 3 read it, under the scoped name the run's lookup builds (A50, A54); the value arrives on stdin or at a prompt that does not echo, never in argv. `latem secrets list` prints names and scopes and reads no value. A value with a control character in it other than tab and a line ending is refused, and so is a variable's (A73).
- A workflow job's variables are read from the vault too, with `[secrets] vault = true` (A104): a variable entry, never a secret's, in each scope before config.toml's (A96).
- A secret is asked for by its parts, a repository, an environment and a name, in every link of the chain. A link that holds one flat name for it answers only when that name can be read as those parts and no others; one that can be read in two ways is given to no job, which is refused with the command that renames it (A131).
- `latem secrets copy --to HOST [--repo R] [--env E] NAME...` reads each value from secrets.env or the Keychain here, under exactly that scope, and hands it to `latem secrets set` on HOST over ssh, on its stdin (A73).
- A name secrets.env defines twice has no value, and the error names its lines; every other name in the file still resolves. `secrets set --store file` keeps one line and `secrets rm --store file` removes them all (A73); the error gives both with the name's repository and environment as flags (A131).

---

## 16. Log pipeline and redaction

```
step stdout/stderr
   → line splitter (64 KB max line; longer lines truncated with a marker)
   → REDACTOR  ← every secret value, every secret LINE, every token, every pattern
   → sequencer (assigns run-scoped monotonic seq, from 1)
   → fan-out ─┬─ local file  ~/.latem/logs/<run-id>.log
              ├─ broker LogSink (batched: 100 frames or 250 ms)
              └─ `latem logs -f` subscribers (ring buffer, 1000 lines)
```

Redaction is applied **once, at the point of emission**, before sequencing and before fan-out. A new sink therefore cannot bypass it (INV-4), and a `LogFrame` that exists at all is already safe to transmit.

Sequence numbers are assigned after redaction and before fan-out, so the local file, the broker, and a `-f` subscriber all agree on numbering. `LogFrame.Seq` is what makes resumption after a partition non-duplicating (§7.2). A run that waited in the queue has one log: its next attempt writes on after the last line, and numbers on from it (A133).

### Multi-line secrets

The pipeline splits into lines and then redacts each line. It follows that registering only the whole value of a multi-line secret redacts **nothing** — the whole value never appears in any single line. Draft 01 did exactly this while also declaring `APP_STORE_CONNECT_KEY_P8` in its own example job, and listing a `-----BEGIN [A-Z ]*PRIVATE KEY-----` pattern that matches the header line and lets every base64 body line through. `echo "$APP_STORE_CONNECT_KEY_P8"` would have printed a usable App Store Connect key into the log file and shipped it to the control plane, with the INV-4 test passing.

Normative rule. When a secret value is registered, the redactor registers:

1. The **whole value**, verbatim.
2. If the value contains a newline: **every non-empty line of it**, individually, after trimming trailing whitespace.
3. The value with all whitespace stripped — tooling frequently re-emits PEMs as one long line.
4. The base64 and URL-encoded forms of items 1 and 3.

Items 2 and 3 are what draft 01 was missing. Lines shorter than the minimum length below are skipped, which for a PEM means the `-----BEGIN`/`-----END` delimiters are handled by the always-on pattern list rather than by value matching.

### Redactor contents

- Every resolved secret value, expanded per the four rules above.
- The machine token, and the contents of `CancelRequest.Reason` are redacted before that string is logged or persisted. The token is **not** a declared secret — nothing in `internal/secrets` resolves it, because it is the credential that authenticates the machine rather than anything a job asks for — so the agent registers it explicitly, at startup, with both the store's redactor and every run's (amendment A28). Registering only declared secrets left it unregistered entirely, and a build that printed the file wrote the token to `~/.latem/logs/<run-id>.log` and shipped it to the control plane over the link it authenticates. A rotation takes effect on the transport at the next reconnect and on redaction at the next restart; the previous value stays registered, which is the safe direction.
- Always-on patterns: AWS keys `AKIA[0-9A-Z]{16}`, PEM delimiters `-----BEGIN [A-Z ]*PRIVATE KEY-----`, GitHub tokens `gh[pousr]_[A-Za-z0-9]{36,}`, Slack tokens `xox[baprs]-`, JWTs `eyJ[A-Za-z0-9_-]{10,}\.`.
- Replacement is `***` plus a stable 6-char hash of the matched value, so `***a3f9c1` lets an operator correlate occurrences without learning the secret. The hash is over the value, so the same secret reads the same everywhere.
- **Values shorter than 6 characters are not redacted** — matching them produces log soup where every occurrence of `true` or `dev` becomes `***`. Warn at config load when a declared secret resolves to a short value, naming the secret and not the value.
- The matcher is a single Aho-Corasick pass over the literal set plus one compiled alternation for the patterns. A per-line loop over N secrets is O(N × line length) and shows up as measurable overhead on verbose Gradle output, which is precisely the log volume this has to survive.

Retention: `agent.log_retention` (default 14d), enforced by the daily ticker. Logs are gzipped after 24h.

---

## 17. Artifacts

- Globs are relative to the workspace root and MUST NOT escape it. Resolve, then verify the result is within the workspace; reject symlinks pointing outside (`E_ARTIFACT`).
- **Glob semantics match the ref policy globs of §5**, so a job author learns one set of rules: `*` matches within a single path segment and does not cross a `/`; `**` matches zero or more whole segments.
- **A declaration naming a directory is `E_BAD_REGISTRY`** (amendment A30). `artifacts: [dist]` is refused, and the message names the two spellings that work — `dist/**` for everything beneath, `dist/*` for the immediate children.

  Both silent alternatives are worse than failing. Expanding a directory is unbounded against the artifact budget below, which is evicted oldest-first — so one `artifacts: [dist]` pointed at a directory of build intermediates quietly deletes *other runs'* artifacts, and the cost lands somewhere the author never looks. Matching nothing leaves an operator believing a release was collected when it was not. The author's intent is unknowable from `dist` alone; asking, in seconds, beats guessing.

  This applies only to a **literal path**. A pattern that matches a directory simply does not collect it — a directory is not an artifact — which is what makes `*` stop at one segment.
- Copied to `~/.latem/artifacts/<run-id>/`, preserving relative paths.
- Retention per declaration, enforced daily.
- Only `ArtifactRef{name, size, sha256}` is reported to a broker. Content crosses the boundary only when a control plane asks for one artifact by name with `fetch`, and then on a connection of its own (A120); it is never pushed, and never sent unasked.
- `latem artifacts <run-id>` is how an operator finds a file: it prints each recorded artifact with its path under `artifacts/<run-id>/` on this machine, and copying it off is theirs to do. It stats each file and opens none, and a file retention has removed is shown as missing, because the record outlives it.
- Large-artifact hygiene: `.ipa` and `.aab` files are 50–300 MB. Default total artifact budget 50 GB, evicted oldest-first, surfaced in `latem doctor`.

---

## 18. Mobile build pipeline

The wedge feature. Everything here lives in the repo's own `ci/` directory — the agent has no mobile-specific code. `examples/expo-app/` is the reference implementation and should be treated as part of the deliverable.

### 18.1 iOS

Runner: `ios` (native by default, concurrency 1 — §13.0). Nothing below changes if that machine is switched to `tart`: the job matches on labels, and both blocks in §8 carry the same ones.

> **This section describes the Expo pipeline, which has never run** — see §18.3
> and amendment A32. The pipeline that *has* run end to end, to a TestFlight
> build installed on a physical device, is `examples/ios-native/`: plain
> `xcodebuild archive` → `-exportArchive` → `fastlane pilot upload`, no Expo and
> no hosted account. Where the two disagree, the one that ran wins.

**Credentials via fastlane match.** Certificates and profiles live encrypted in a private repo the operator controls. The agent supplies `MATCH_PASSWORD`; nothing else about signing touches the agent, and nothing at all touches a control plane.

```bash
# ci/ios/unlock-keychain.sh
security unlock-keychain -p "$KEYCHAIN_PASSWORD" "$HOME/Library/Keychains/login.keychain-db"
security set-keychain-settings -t 3600 -u "$HOME/Library/Keychains/login.keychain-db"
```

```bash
# ci/ios/match.sh
bundle exec fastlane match appstore --readonly
```

```bash
# ci/ios/build.sh
npx eas build --platform ios --profile production --local --non-interactive \
  --output "build/app.ipa"
bundle exec fastlane pilot upload --ipa build/app.ipa \
  --changelog "$RELEASE_NOTES"
```

Required environment: `MATCH_PASSWORD`, `MATCH_GIT_URL`, `APP_STORE_CONNECT_KEY_ID`, `APP_STORE_CONNECT_ISSUER_ID`, `APP_STORE_CONNECT_KEY_P8`, `KEYCHAIN_PASSWORD`.

Caches: `cocoapods` and `pnpm` unconditionally — both are content-addressed, cheap to share, and unambiguously a win.

`derived-data` depends on the executor, and under the default it is no longer a question. **Native** mounts nothing: the cache is a host directory on local APFS (§14.2), which is the configuration the §13.2 baseline measured at **2.8× faster warm than cold**, so it is on and there is no trade-off to weigh. **Tart** puts it behind VirtioFS, which is where draft 01's claim that DerivedData was "the largest single win" collides with the share possibly being slower than the win — that is `runner.tart.derived_data`, and §13.2 requires it be settled by measurement before the tart executor is written. Do not design around either answer for Tart until that number exists.

**The build number comes from the run, not the project** (amendment A36). The agent exports `LATEM_BUILD_NUMBER` into every step — the run's own number from §22 — and a release job passes it as `CURRENT_PROJECT_VERSION`. A project that keeps its build number in the `.xcodeproj` uploads once and then fails forever, because App Store Connect refuses a build number it has already accepted for a marketing version, and it refuses it *after* the archive, the export and the upload.

Two things an operator needs to know before the first upload, because both fail at the end of a long build rather than the start:

- **It counts runs on one machine.** Two agents building the same app both count from 1. Release from one machine, or set the value in the job's own `steps[].env`, which overrides the agent's (§9).
- **It goes down, not up, on an app that has already uploaded time-based numbers.** A machine that uploaded build `1786501043` cannot then upload build `7`: Apple wants the newest build in a train to be the highest. Bump the marketing version, or override for that app until its version changes. This is the one-time cost of moving from a value that was unique to a value that means something.

**Known failure modes to document in `docs/ios.md`:**

| Symptom | Cause |
|---|---|
| `The build number must be higher than the previously uploaded build` | The app already carries a larger, time-based build number; see above |
| `User interaction is not allowed` | Keychain locked, or running under a LaunchDaemon rather than a LaunchAgent |
| `No signing certificate "iOS Distribution" found` | `match` not run, or wrong `MATCH_GIT_URL` |
| Build hangs at the end | `--non-interactive` missing; EAS is waiting on a prompt |
| `xcrun: error: SDK "iphoneos" cannot be located` | Xcode CLT selected instead of full Xcode; `xcode-select -s` |

### 18.2 Android

Runner: `linux-x64` (docker) or the GPU box.

```bash
# ci/android/build.sh
npx eas build --platform android --profile production --local --non-interactive \
  --output build/app.aab
bundle exec fastlane supply --aab build/app.aab --track internal
```

Required: `ANDROID_KEYSTORE_B64`, `ANDROID_KEYSTORE_PASSWORD`, `ANDROID_KEY_ALIAS`, `ANDROID_KEY_PASSWORD`, `PLAY_SERVICE_ACCOUNT_JSON`.

Caches: `gradle` (largest win), `pnpm`, and the Android SDK baked into the image rather than cached.

Emulator tests need `/dev/kvm` — add `--device /dev/kvm` and confirm in preflight. This is a capability the hosted services largely do not offer, and worth calling out in the README.

### 18.3 What depending on `--local` actually costs

Draft 02 titled this section "Why `--local` is safe to depend on" and argued: it is a supported Expo flag running the same pipeline locally, the runner invokes it as an ordinary command, there is no reverse engineering and no private API, and if Expo changes the flag the blast radius is one shell script in `ci/` rather than the agent.

**All of that is true and it answered the wrong question.** Running it found two exposures the argument does not cover (amendment A32):

1. **`eas build --local` requires an Expo account.** It fails before compiling anything with `EAS project not configured. Must configure EAS project by running 'eas init'`, and `eas init` requires a login. So a "local" build has a hosted dependency and a login the operator must hold — on a runner whose entire pitch is that it works with no account. That is not a flag-compatibility risk, which is what the original argument bounded; it is a second service in the critical path of every iOS build.
2. **The Expo SDK constrains the Xcode version.** SDK 57.0.12 does not compile against Swift 6.2 (Xcode 26.0.1): 31 errors inside `expo-modules-jsi`, in three distinct classes of Swift 6 strictness. Xcode on a macOS runner is a shared, slow-moving, operator-managed resource — §13.3's whole point is that nothing resets it between runs — so "upgrade Xcode" and "upgrade the SDK" are coupled in a way a single `ci/` script cannot absorb.

Neither makes Expo a wrong choice for a repository that already uses it. Both mean **the mobile story cannot rest on Expo alone**, so §18 now carries two reference examples:

| Example | Builds today | Needs an account | Toolchain surface |
|---|---|---|---|
| `examples/ios-native/` | **yes** — 20.2 s to a simulator `.app`, archives to arm64 | no | `xcodebuild` + `fastlane` |
| `examples/expo-app/` | no — blocked on the SDK/Xcode incompatibility above | yes, an Expo account | `xcodebuild` + `fastlane` + Node + pnpm + CocoaPods + EAS |

`examples/ios-native/` is the one to bring a new Mac runner up on, because it isolates the question. It needs no Apple credential either — a simulator build is unsigned — so it answers "is this machine configured correctly?" without waiting on Apple credential lead times. If it passes and the signed job fails, the problem is credentials, not the machine.

The original argument survives for what it did cover: the runner still invokes `eas` as an ordinary command, and there is still no private API anywhere in this.

---

## 19. Local trigger and CLI

```
latem setup [--url U] [--repo owner/name …] [--like HOST|FILE] [--code XXXX-XXXX] [--tools a,b] [--no-register] [--no-service]   config, repositories, register, service, doctor; idempotent (A54, A57). --like copies another machine's allowlist, and at a terminal its aliases and the two settings (A102). --code registers with a code the web app minted, approved on that page (A118). --tools installs tools by name once the machine is approved (A125)
latem setup apply <tool>... [--repo R]   Install tools by name, and check that a job's step finds each: go, jdk-17; rust-1.100.1 for the repositories that pin it. A person's step exits 4 (A125)
latem setup apply install-tools [--off]   Let latem.dev install tools here by name: asks at a terminal, `[y/N]`, and off one exits 4. --off needs no terminal (A124)
latem setup apply <item-id>... [--kind K] [--json]   Close what `setup --json` says is in the way, as the setup screen would, without it; a person's item, or one of the two settings that give something up off a terminal, exits 4 (A94). A secret or variable no store holds is closed where it will be read, OpenVault first (A97)
latem agent                          Run the daemon (foreground; service wrappers in §23)
latem run <repo> <job> [--ref R] [--input k=v] [--follow | --wait | --detach]   Follows the run's log on a terminal and exits with its result; for a script, or with --detach, queues it and prints its id (A81)
latem try [-C dir] [--workflow F] [--event E] [--input k=v] [--ref R] [--matrix k=v] [--repo R] [--detach] <job>   One workflow job from this working tree, uncommitted changes included; no push, no control plane (A76)
latem list [--state S] [--repo R]
latem logs <run-id> [-f]
latem artifacts <run-id>             A run's recorded artifacts and their local paths; reads no content (§17)
latem cancel <run-id>
latem approve <run-id>               Local-only, at a terminal: shows the commit and pins it once a person types it (INV-5, A89)
latem register [--url U] [--token-file F] [--code XXXX-XXXX]   Write config + machine token, verify connectivity; no token: approve in the browser (A54), or on the web app page that minted --code (A118)
latem service reload                 Apply config.toml to the running agent (SIGHUP, A54)
latem repo add <owner/name> | list | remove <key>   Edit [repos.*] and reload (A54)
latem repo release-refs <key> <pattern>… | --off   Branches an agent writes: their jobs are held, and one deploys only with a release; asks at a terminal, and off one exits 4 (A129)
latem repo release-environments <key|owner/name> [--off] <environment>… | --close   Environments that only a release deploys to; asks at a terminal, and off one exits 4. --close: nothing is left of what a failed clean-up may have left (A132)
latem release-key set [--origin O] | show | remove   Pin the passkey that releases them: at a terminal, once its fingerprint is compared and typed; off one exits 4. remove needs none (A129)
latem release-setup <owner/name> <environment> --key K   Both of these at once, from a command that carries the public key: only adds, never replaces a key; at a terminal, once the fingerprint is compared and typed; off one exits 4 (A137)
latem secrets set | list | rm [--repo R] [--env E] NAME   Values from stdin or a hidden prompt (A54)
latem secrets rename --stored STORED [--repo R] [--env E] NAME   Say which secret a stored name with two readings is (A131)
latem secrets copy --to HOST [-i KEY] [--repo R] [--env E] NAME...   To another machine's `secrets set`, on ssh's stdin (A73)
latem vars set | list | rm --repo R [--env E] NAME [VALUE]   Edit [repos.*.vars] and reload (A54); list shows OpenVault's too, and which answers (A96)
latem vault <args>...               The vault's own command, kist (else pinkvault, else latem-vault, else openvault), run with these arguments; says how to install it when it is missing (A110, A113, A115)
latem workflows check [path] [--repo R] [--offline] [--json] [-v] [--fix]   Plan and compile a checkout's workflows, or with --repo and no path a repository's, read without a checkout, and say what each job needs (A54, A57, A59); --fix writes a label alias only on a person's yes at a terminal (A100)
latem store check [path | --repo R] [--env E] [--app D] [--bundle-id B] [--package P] [--track T] [--platform ios|android] [--offline] [--json]   Whether a preview would reach testers from this machine, and the fix for what would stop it; read-only (A65); with no Play key when the auth step's credentials are in the environment (A122)
latem doctor [--secrets] [--fix]     Preflight, diagnose, name the fix
latem mcp                            This machine's builds to an agent over MCP, on stdin and stdout, started by ssh; never approves (A87). Its getReadiness tool reads what `setup --json` says and applies nothing (A95)
latem cache ls | prune | rm <name>
latem update [--check]               Install the latest release; the agent moves onto it when idle (A56). Refused for a Homebrew install, which `brew upgrade latem` updates (A78)
latem version
```

**`ltm` is latem** (A79): the same binary by its short name, a link beside it that install.sh, `latem update` and the Homebrew formula put there. Every command above works under either name. Run as `ltm`, the root command calls itself that, so its usage and its completion script are for the name typed.

**`latem doctor` is a first-class deliverable, not a nice-to-have.** It is what makes G6 achievable and what turns the failure table in §18.1 into a self-service fix. It must check, and for each failure print the exact command to run:

- git, docker, tart availability and versions
- Docker daemon reachable; current user in the `docker` group. The daemon is the agent's: `[docker] host`, else `DOCKER_HOST`, else the system socket. One that does not answer names the fix setup's `docker-agent` item does: with an engine answering at a socket of its own, `latem setup apply docker-agent`, which writes `[docker] host`; otherwise starting the engine (A106, A111)
- **`docker` and the agent reach one daemon**, compared by daemon id: the agent ignores `docker context`, which Docker Desktop moves, so a step's `docker` command can be asking another daemon. A warning, because a job that does not call `docker` is unaffected. With `[docker] host` set it passes: a native step is given it as `DOCKER_HOST`, which the command reads before its context (A111)
- **A `DOCKER_HOST` in the service definition**, which latem never writes and `latem service install` drops, while config.toml has no `[docker] host`: a warning, with `latem setup apply docker-host` as its fix (A111)
- Docker base image satisfies the §13.1 contract — runs the image once and checks uid 1000 exists, `$HOME` is writable, and `bash`/`git` are present
- NVIDIA toolkit functional when `gpu = true`; `/dev/kvm` present and readable when an emulator job is configured
- macOS: LaunchAgent vs LaunchDaemon context, auto-login enabled, **FileVault status** (§23), keychain unlockable, Xcode selected, licence accepted
- Tart base image exists, and its actual on-disk size versus `min_free_gb`
- **Mirrors and `work_dir` are on the same filesystem** — if not, §12's clones silently stop hardlinking and every run gets slower for no visible reason
- Every configured repo reachable with current credentials. One this machine's login cannot read is a warning rather than a failure when it is an https GitHub repository and a control plane is configured, because jobs bring a token for it (A72)
- For each repository with `release_refs`: the refs, the pinned passkey's fingerprint, and what is missing before a release can run: a pinned passkey, the repository's name on GitHub, a docker runner. A pattern that takes in a plain name in `allowed_refs` is a warning, since that branch is then held too (A129)
- For each repository with `release_environments`: which they are, the pinned passkey's fingerprint, the same things that a release still needs, and each clean-up of an earlier run that is still open (A132)
- **A GitHub login the agent cannot reach at boot**, on Linux (A72): `gh` keeps its login in a desktop keyring, which stays locked until someone logs in, and the agent starts before that. doctor runs in the session with the keyring open, so the repo check above passes on the machine this is about
- Every declared secret resolvable (names only), with a warning for any resolving shorter than 6 characters (§16)
- **App Store Connect credential *agreement*, not presence** (amendment A35). Under `--secrets`, and only when all three of `APP_STORE_CONNECT_KEY_ID`, `APP_STORE_CONNECT_ISSUER_ID` and `APP_STORE_CONNECT_KEY_P8` resolve: the key id's shape, the issuer id being a UUID rather than a key id pasted into the wrong field, the `.p8` parsing as EC P-256, whether the key material fingerprints to an `AuthKey_*.p8` on this machine whose name *disagrees* with the key id, and finally a read-only `GET /v1/apps` with both token forms so Apple can say which kind of key this is. Every one of those failures is the same 401 from `fastlane pilot upload`, two minutes into an upload, after a full build. Diagnostics print key ids, fingerprints and bundle ids and never key material (INV-4)
- **The locale a step's shell resolves to**, on macOS runners (amendment A33), probed through the same `bash -lc` a step gets
- **A committed shared Xcode scheme**, per repo with a mirror, on macOS runners (amendment A34)
- Disk headroom against each runner's own `min_free_gb`
- `~/.latem` is mode `0700`; `token_file` and `secrets.env` are `0600`
- `metrics_addr` is loopback (INV-1)
- Clock skew against the broker (token validation fails confusingly otherwise)
- **The release feed, when and only when `auto_update` is on** (amendment A41). It is the one setting whose failure mode is silence: everything it needs is off the machine, and when any of it is unreachable the agent does the correct thing — warns, once a day, into a log nobody is reading. The config loaded, the value was accepted, and nothing happens for months. doctor therefore asks the question the agent's ticker will ask, through the same code, at the moment somebody is watching the answer. Measured on this repository: a **private** repo answers 404 to `releases/latest`, because the agent sends no credential to the feed and holds none — so a machine with `auto_update = true` on a private repo never updates and never says why

---

## 20. Health, heartbeat, self-update

**Heartbeat** every 15s carrying `MachineHealth`. The control plane marks a machine offline after 3 missed beats (45s). Heartbeats continue while draining, with `Draining: true`.

**Preflight** runs at startup, per executor, and every 5 minutes thereafter. A runner failing preflight is marked unavailable and stops accepting runs; recovery is automatic when the check passes again. Never accept a run onto a runner that cannot execute it. A run that waits in the queue for a runner that goes dark stays there until it is back (A133). A runner's `active` is the runs that have a place on it, from gate 16 until what they had there is gone.

**Self-update** is opt-in and off by default (`[agent] auto_update = false`). When enabled: check a release feed daily, verify a minisign signature, download to a temp path, atomic rename, re-exec only when no run is active. Never update mid-run.

The five things that turn that sentence into something implementable, each recorded here because a reimplementation needs all five and none of them is obvious (amendment A41):

1. **What is signed is the checksums manifest, not the binary.** One signature covers every platform's archive, and the manifest binds each archive to a filename that contains the version. The consequence is the useful part: the *release feed does not have to be trusted*. It supplies a version string, and every byte that reaches disk is covered by a signature from a key compiled into the running binary. A hostile feed can deny service or offer a version this key signed, and nothing else.
2. **A downgrade is refused.** An update must be strictly newer than the running binary, compared as `vMAJOR.MINOR.PATCH` with semver's prerelease ordering. Without this, replaying an old and perfectly genuine release is an attack.
3. **A relabelled release is refused** — v0.1.0's real signed manifest, republished under a tag claiming v0.9.0 — because the asset name is derived from the claimed version and looked up *inside* the signed manifest. `latem_0.9.0_darwin_arm64.tar.gz` is not a line anyone but the signer can produce. The version is bound by signed content rather than by the feed's word for it.
4. **The downloaded binary is asked what it is** before it replaces anything. The signature proves who built it; it says nothing about whether the release was assembled correctly. An archive built from the wrong tag, or published under the wrong platform's name, is signed exactly as faithfully as a correct one.
5. **"No run active" is arranged, not observed.** Checking that nothing is in flight and then re-execing is a race with a worker about to claim, and losing it orphans a build — which §6's reconciliation then correctly marks `interrupted` and reaps. So the agent *stops claiming first*, in one step with any claim under way (A135), then waits for idle, with two constraints: the pause must be reversible (`draining` is a one-way latch whose only caller is shutdown, and a machine that failed to download an update must go back to work), and the wait must be bounded. Ten minutes: this is capacity given up for an update rather than for a shutdown, and an update that does not happen today happens tomorrow.

**A build that trusts no signing key refuses `auto_update = true` at load.** The signing key is embedded at build time, so this is a property of the binary rather than of the machine: a `go build` from a tree whose `internal/selfupdate/trusted.pub` is still the placeholder can verify nothing, and would check a feed daily and decline every release into a log nobody reads. That is the same decision A27 made about an approval that recorded nothing and A38 made about a documented `~` no executor expanded — **a control that reads as a control and does nothing is worse than an absent one**, because it stops the operator looking. The refusal is narrow: it is keyed on the key, not on the calendar, so a release binary accepts the value and a hand-built one does not.

**By hand, and the notice.** `latem update` is the same chain run once, on request, against the binary the command runs from; SIGUSR2 then moves the running agent onto it without cancelling a run. Every other command says once a day, on a terminal, when a newer release exists. A build from commits after a tag compares as newer than that tag. Amendment A56.

**Homebrew's.** A binary in a Homebrew keg is Homebrew's to replace. `latem update` and `auto_update` write nothing into the keg, and the notice names `brew upgrade latem`; the agent moves onto what that installs by itself, at the first moment no run is in flight. Amendment A78.

**From the web, and one machine first.** A control plane can turn `auto_update` on and off and have the agent look now, and cannot say what it installs. Before the agent installs a release it found by itself, it asks the control plane whether another machine of the owner's goes first. Right before it replaces the binary it reads config.toml once more, and installs nothing if the file doesn't load. Amendment A136.

**Metrics.** INV-1 forbids binding a non-loopback listener; it does not forbid loopback. `metrics_addr` (default `127.0.0.1:9838`, empty to disable) serves counters and gauges — runs by terminal state, run duration, queue depth, cache volume sizes, disk free per runner, broker connection state, log frames dropped. The config loader rejects a non-loopback value, so the invariant is enforced where it cannot be forgotten. Anyone wanting these off-machine points a local Prometheus at it or tunnels; the agent does not grow a remote surface for observability.

---

## 21. Error taxonomy

Stable codes; the web app maps them to human copy, and they appear in `Update.ErrorCode`.

| Code | State | Retryable | Meaning |
|---|---|---|---|
| `E_UNKNOWN_REPO` | rejected | no | Repo not in local config allowlist |
| `E_INVALID_REF` | rejected | no | Ref failed validation, or normalized to nothing (INV-3, §10 gates 2 and 7) |
| `E_AMBIGUOUS_REF` | rejected | no | Both `refs/heads/<ref>` and `refs/tags/<ref>` exist; the agent will not guess |
| `E_UNKNOWN_JOB` | rejected | no | Job absent from the registry at that commit |
| `E_NO_RUNNER` | rejected | no | No runner carries all `runs_on` labels |
| `E_RELEASE` | rejected; failed when the last look before the first step finds it | no | The job names an environment that only a release deploys to, and has none (A132). Or it came with one that may not be used here: not signed by the pinned passkey, for another job, too late, on a runner that does not isolate it, or used already. The message says which, and it cannot be approved: the owner starts the job again and releases that one (A129) |
| `E_BAD_INPUT` | rejected | no | Undeclared input, or a type/bound violation |
| `E_MISSING_SECRET` | rejected | no | Declared secret did not resolve, or the name it is stored under has two readings (A131) |
| `E_SETUP_OFF` | rejected | no | A `setup` on a machine whose `[agent] install_tools` is not on, as config.toml is on disk now (A124) |
| `E_SETUP_UNKNOWN_TOOL` | rejected | no | A `setup` names a tool that is not on this agent's list, or not for this machine's system. None of its tools is installed (A124) |
| `E_SETUP_BUSY` | rejected | **yes** | Another `setup` is waiting or running here (A124) |
| `E_SETUP_LIMIT` | rejected | **yes** | 20 installs that nobody at the machine asked for have started in 24 hours. The message says when the next may (A124) |
| `E_INSTALL` | failed | yes | At least one tool of a `setup` was not installed. `Update.Tools` says which, and the log why (A124) |
| `E_NO_REGISTRY` | failed | no | `.latem/jobs.yaml` missing at that commit |
| `E_BAD_REGISTRY` | failed | no | Registry failed strict parse or validation |
| `E_SOURCE` | failed | yes | Fetch, resolve, or checkout failed |
| `E_EXECUTOR` | failed | yes | Container or VM would not start |
| `E_CACHE` | failed | yes | Volume mount or lock acquisition failed |
| `E_DISK` | failed | yes | Below `min_free_gb` |
| `E_STEP` | failed | no | A step exited non-zero (`ExitCode` carries it) |
| `E_TIMEOUT` | timed_out | no | Job wall clock exceeded |
| `E_STEP_TIMEOUT` | timed_out | no | A single step exceeded `steps[].timeout` (§9) |
| `E_ARTIFACT` | failed | no | Glob escaped the workspace, or collection failed |
| `E_INTERRUPTED` | interrupted | yes | Agent died mid-run; set at reconciliation |
| `E_APPROVAL_EXPIRED` | rejected | no | Unapproved for longer than `approval_ttl` (INV-5) |
| `E_QUEUE_EXPIRED` | rejected | no | Queued for longer than `queue_ttl` |
| `E_SECRET_BACKEND` | failed | **yes** | A secret backend is unusable: keychain locked, `op` not signed in, `secrets.env` world-readable |
| `E_OOM` | failed | **yes** | A step was killed out of memory: it exited 137 and the executor has evidence the OOM killer did it (`ExitCode` carries the 137) |

`E_SECRET_BACKEND` is new in amendment A16. Draft 02 mapped every secrets failure to `E_MISSING_SECRET` — rejected, non-retryable — which is right for a name nobody configured and wrong for the most common case on a Mac mini: a keychain that is locked because the machine rebooted. That is a machine condition, it resolves without anyone editing a commit, and it should offer a retry. Distinguishing "you never set this" from "I cannot reach where you set it" is the difference between a useful error and a misleading one.

`E_OOM` is new in amendment A116. A step the kernel killed for memory used to be `E_STEP`, "step exited 137", not retryable, which sent the author to their code when the machine was the problem. It is retryable because another machine may have the memory. Exit 137 alone is not enough: it is any SIGKILL. The docker executor takes the run container cgroup's `oom_kill` count, compared with the last time it looked, else the daemon's `State.OOMKilled`; a `uses: docker://` step's own container's `State.OOMKilled`. The native executor takes the `oom_kill` count of the agent's cgroup v2, read before the step and after; with no cgroup v2 to read (macOS) a 137 stays `E_STEP`. The run's error and the step's last log line read `out of memory on <machine> (<limit> limit, peak <peak>)`, each part left out when it is not known.

Retryable errors are safe for the control plane to offer as a one-click retry. Non-retryable ones need a human or a commit.

Twelve codes answer a request rather than end a run, and never appear in `Update.ErrorCode` either: they deny an identity token (A121), in the `code` of the `ack` that answers an `id_token` frame. The control plane checks in this order and answers with the first that fails; the first two are the agent's, decided before it asks.

| Code | Decided by | Meaning |
|---|---|---|
| `E_ID_TOKEN_UNKNOWN_JOB` | agent | No running job made the request |
| `E_ID_TOKEN_UNSUPPORTED` | agent | Not a control-plane workflow job, or not on the native executor |
| `E_ID_TOKEN_AUDIENCE` | agent, control plane | Audience missing, not printable ASCII, over 256 characters, or not in the repository's allowlist for the job's environment |
| `E_ID_TOKEN_DISABLED` | control plane | Issuance is off, or there is no active signing key |
| `E_ID_TOKEN_MACHINE` | control plane | Machine token invalid, revoked, or not this machine's |
| `E_ID_TOKEN_NOT_RUNNING` | control plane | The run does not exist, is on another machine, or is not `running` |
| `E_ID_TOKEN_NOT_WORKFLOW` | control plane | Not a workflow job of its workflow run's current attempt |
| `E_ID_TOKEN_TENANT` | control plane | The installation is missing, or not the run's tenant's |
| `E_ID_TOKEN_PERMISSION` | control plane | The job does not have `id-token: write` |
| `E_ID_TOKEN_FORK` | control plane | The event is a pull request, from a fork or not, or the ref is neither a branch nor a tag |
| `E_ID_TOKEN_ENVIRONMENT` | control plane | The job's environment no longer allows its ref, or lacks a required approval |
| `E_ID_TOKEN_LIMIT` | control plane | The job has had as many tokens as one job may |

Four more answer a request about the agent's own updates (A136), and never appear in `Update.ErrorCode`. The agent refuses a `self_update` with the first three, and the control plane answers the agent's own question with the last:

| Code | Decided by | Meaning |
|---|---|---|
| `E_UPDATE_CONFIG` | agent | config.toml does not load, or could not be written |
| `E_UPDATE_OFF` | agent | The machine keeps its updates to itself: `[agent] web_updates = false` |
| `E_UPDATE_UNAVAILABLE` | agent | Homebrew installed this latem, or it was built by hand |
| `E_UPDATE_HELD` | control plane | Another machine of the same owner takes this release first |

One code never appears in `Update.ErrorCode` because it never belongs to a run: `E_AGENT_DOWN` is what a `latem run` that follows or waits exits with (exit 3) when no agent is listening (§7.3, A81). It is a CLI condition, not a run outcome. So is exit 4, `latem approve`, `latem release-key set` or `latem repo release-refs` with no terminal on stdin or stdout (A89, A129), and `latem setup apply` naming an item that is a person's to do (A94).

---

## 22. Persistence

sqlite at `~/.latem/state.db`, WAL mode, embedded migrations run at startup.

```sql
CREATE TABLE runs (
  id                TEXT PRIMARY KEY,
  repo              TEXT NOT NULL,
  job               TEXT NOT NULL,
  ref               TEXT NOT NULL,  -- as supplied, post-validation
  ref_normalized    TEXT,           -- refs/heads/main — what policy matched (INV-5)
  sha               TEXT,
  runner            TEXT,
  state             TEXT NOT NULL,
  exit_code         INTEGER,
  error_code        TEXT,
  error_message     TEXT,           -- redacted
  origin_kind       TEXT NOT NULL,
  origin_actor      TEXT,
  cancel_reason     TEXT,           -- redacted, display only
  inputs_json       TEXT NOT NULL DEFAULT '{}',
  created_at        INTEGER NOT NULL,
  started_at        INTEGER,
  finished_at       INTEGER,
  expires_at        INTEGER,        -- approval_ttl / queue_ttl deadline (§11)
  approved_at       INTEGER,        -- local `latem approve` (INV-5, amendment A27)
  approved_sha      TEXT,           -- the commit that approval pinned
  number            INTEGER NOT NULL DEFAULT 0,  -- this machine's run counter (amendment A36)
  began             INTEGER,        -- 0: no step was let through; 1: one may have run; NULL: not known (A132)
  github            TEXT NOT NULL DEFAULT '',  -- the repository that was for, as GitHub names it, in lower case; '': not known (A132)
  UNIQUE(id)
);
CREATE INDEX runs_state_idx ON runs(state) WHERE state NOT IN
  ('succeeded','failed','cancelled','rejected','timed_out','interrupted');
CREATE INDEX runs_repo_created_idx ON runs(repo, created_at DESC);
CREATE INDEX runs_expiry_idx ON runs(expires_at)
  WHERE state IN ('queued','awaiting_approval');

-- What each transport has acknowledged about each run (amendment A28).
CREATE TABLE broker_state (
  run_id          TEXT NOT NULL REFERENCES runs(id),
  broker          TEXT NOT NULL,  -- "local" | "remote"
  reported_state  TEXT,           -- last state THIS transport acked
  last_acked_seq  INTEGER NOT NULL DEFAULT 0,  -- THIS transport's resume point (§7.2)
  PRIMARY KEY (run_id, broker)
);

-- Monotonic counters, none of which retention may prune (amendment A36).
CREATE TABLE sequences (
  name  TEXT PRIMARY KEY,   -- "run_number"
  value INTEGER NOT NULL    -- the highest value ever issued on this machine
);

CREATE TABLE queue (
  run_id      TEXT PRIMARY KEY REFERENCES runs(id),
  priority    INTEGER NOT NULL DEFAULT 0,
  enqueued_at INTEGER NOT NULL
);

CREATE TABLE artifacts (
  run_id     TEXT NOT NULL REFERENCES runs(id),
  path       TEXT NOT NULL,
  size_bytes INTEGER NOT NULL,
  sha256     TEXT NOT NULL,
  expires_at INTEGER,
  PRIMARY KEY (run_id, path)
);

CREATE TABLE cache_meta (
  name          TEXT PRIMARY KEY,   -- volume or directory name
  runner        TEXT NOT NULL,
  size_bytes    INTEGER,
  last_used_at  INTEGER
);

-- The owner's releases that a run here has used (A129). One row for each, and
-- none is ever removed.
CREATE TABLE releases (
  approval_id TEXT PRIMARY KEY,   -- the owner's, from what they signed
  run_id      TEXT NOT NULL,
  repo        TEXT NOT NULL,
  sha         TEXT NOT NULL,
  environment TEXT NOT NULL,
  spent_at    INTEGER NOT NULL
);

-- The environments that need a release, by the repository's GitHub name in lower
-- case and the folded environment, and since when, as sent (A132).
CREATE TABLE release_environments (
  github      TEXT NOT NULL,
  environment TEXT NOT NULL,
  since       TEXT NOT NULL,
  PRIMARY KEY (github, environment)
);

-- The runs from before that each of them waits for.
CREATE TABLE release_waits (
  github      TEXT NOT NULL,
  environment TEXT NOT NULL,
  run_id      TEXT NOT NULL,
  PRIMARY KEY (github, environment, run_id)
);

-- What a run may have left running, until its runner or a person says otherwise.
CREATE TABLE open_cleanups (
  run_id TEXT PRIMARY KEY,
  repo   TEXT NOT NULL,
  github TEXT NOT NULL,
  runner TEXT NOT NULL,
  what   TEXT NOT NULL,
  at     INTEGER NOT NULL
);
```

`runs.began`, `release_environments` and `open_cleanups` are written the way a row of `releases` is (A132), which is this:

A row of `releases` is written before the job's first secret is read, and is on disk when the write returns. The database's own commits survive the agent and not a power cut (`synchronous = NORMAL`). This one is synced as part of its commit: `synchronous = FULL` on a connection of its own, and on macOS `fullfsync` too, which flushes the drive's own cache. It waits for no checkpoint, so nobody who reads the database holds it up. When it fails, no secret is read.

`broker_state` is keyed by `(run_id, broker)`, and the key is the whole point (amendment A28). Draft 02 put `reported_state` and `last_acked_seq` on `runs`, one of each for the machine, which is correct for a machine with one broker and wrong for a machine with two — and §7 defines two.

`reported_state` is what makes broker reporting recoverable: on reconnect, replay every run where that transport's `reported_state != runs.state`. The two transports mean different things by the word. The local broker's honest meaning is "persisted on this disk", and it marks a transition reported the moment `Transition` returns; the remote broker's is "the control plane has durably accepted it", which a partition can leave arbitrarily far behind. Sharing a column meant the local broker satisfied the remote transport's replay condition on every transition, so a run that finished while the network was down was never reported to anybody, and the control plane showed it as running forever.

`last_acked_seq` is the log equivalent, and it is why §7 returns a `LogSink` rather than an `io.WriteCloser`. On reconnect the agent resumes streaming from that transport's `last_acked_seq + 1` instead of re-sending a buffer the server already has. Persisting it means the resume point survives an agent restart, not just a reconnect. Here the shared column was worse than merely wrong: the write is monotonic, the local broker advances it on every batch it writes to disk, and the remote transport is behind by however much the network is — so the resume frame told the server "you already have everything up to N" for an N it had never seen, and ingestion restarted past exactly the frames covering the outage. That is the failure `LogSink` and finding F6 exist to prevent, reintroduced by the schema.

Each transport writes and reads only its own row, and nothing else chooses a key for it: "what has this transport acknowledged" is a question only that transport can answer. A row is created lazily, because a run nobody has reported and nobody has streamed reads identically whether the row is absent or present and zero.

A keyed table rather than `reported_state_local` / `reported_state_remote` columns: per-transport columns do not scale past two and encode the list of transports in the schema, where adding one is a migration rather than a constant.

Migration `0003` moves the existing values under `broker = 'local'` — the only transport that ever wrote them — and then **drops** the two columns. Leaving them would be a second source of truth for exactly the values a partition depends on, and no reader could tell which was live.

`ref_normalized` is stored separately from `ref` because policy was evaluated against the normalized form (INV-5). Keeping both makes an audit answerable — "this run was requested as `main` and matched `refs/heads/main`" — without re-deriving it from a mirror that has since moved on.

`expires_at` is set when a run enters `queued` or `awaiting_approval` and cleared when it leaves. The partial index over it makes the TTL sweep a single indexed scan rather than a table walk.

`approved_at` and `approved_sha` are what a local `latem approve` recorded (amendment A27), and `approved_sha` is a commit rather than a ref on purpose — see INV-5. They are written together with the `awaiting_approval` → `queued` transition and the queue row, in one transaction, because reading the commit and pinning it must not be separable: a sequence that read `sha` and then wrote it back as approved would have a window in it, and that window is the one a force-push exploits. Entering `awaiting_approval` clears both. Nothing on the wire carries them; approval is local-only (INV-2, INV-5), and a broker learns only that the run reached `queued`.

`number` is this machine's run counter, and the agent exports it to every step as `LATEM_BUILD_NUMBER` (amendment A36, §9). App Store Connect refuses a build number it has already accepted for a marketing version, so a project with `CURRENT_PROJECT_VERSION` pinned uploads exactly once and fails forever afterwards — after archiving, exporting and uploading. Unix time solves that and says nothing: a build in TestFlight cannot be traced back to the run that produced it, which is most of what this table is for.

It is issued from the `sequences` table rather than derived from the rows, and the difference is retention. §14.4 deletes old runs, so `MAX(number) + 1` — and sqlite's implicit rowid, which reuses the largest deleted value without `AUTOINCREMENT` — both reissue a number after a prune. The reissued value is precisely the one an upload already carries, and the rejection arrives months later from Apple rather than from a test. The sequence row is never pruned, so it holds the highest number ever issued rather than the highest currently stored. Issuing happens inside the same `BEGIN IMMEDIATE` transaction as the insert, so two concurrent creates cannot be given one number and a crash between the two is not a reachable state.

**It is unique on this machine and nowhere else.** Two agents building the same app both count from 1 and collide at upload. That is a deployment question rather than a schema one — §18.1 states it where an operator meets it — and the answer is to release from one machine, or to set the build number in the job's own `steps[].env`, which overrides the agent's (§9).

They are nullable with no default, so migration `0002` applies forward over an existing history: every run already on disk reads as never approved, which is what it is. A row left in `awaiting_approval` by a pre-A27 agent has no `sha` and cannot be approved — there is nothing to pin — and the honest answer is to cancel it and submit the run again.

`inputs_json` and `cancel_reason` MUST be scrubbed through the redactor before persistence.

---

## 23. Installation and service management

**Linux — systemd user unit** at `~/.config/systemd/user/latem.service`, with `loginctl enable-linger $USER` so it survives logout.

A user unit has the groups its user manager started with, and linger keeps that manager running through a logout. So a group added to the account reaches every new login and does not reach the agent: `docker` in particular has to be in place before the manager starts, or the machine rebooted after. `latem doctor` compares the running agent's own groups with the Docker socket's (A66).

```ini
[Unit]
Description=Latem runner agent
After=network-online.target docker.service

[Service]
ExecStart=%h/.local/bin/latem agent
Restart=always
RestartSec=5
KillSignal=SIGTERM
TimeoutStopSec=1830        # shutdown_grace + margin

[Install]
WantedBy=default.target
```

**macOS — LaunchAgent** at `~/Library/LaunchAgents/com.latem.agent.plist`, `RunAtLoad`, `KeepAlive`, `ProcessType` `Interactive` (A62).

Three things `latem doctor` must verify and explain, because getting any of them wrong produces opaque signing failures (§13.3) or a machine that silently never comes back:

1. **This is a LaunchAgent, not a LaunchDaemon.** `codesign` needs a real user session with keychain access; a daemon context fails with errors that point nowhere useful.
2. **Auto-login is enabled** for the user, so a session exists after reboot.
3. **FileVault is off, or the operator knows what it costs.** This is the one draft 01 missed, and it quietly falsifies "survives reboots." With FileVault enabled, an unattended reboot stops at the pre-boot unlock screen: no login, no session, no LaunchAgent, no builds — until somebody walks over to the machine and types a password. A headless Mac mini in a cupboard is exactly the deployment this breaks, and the symptom is "my machine went offline overnight and nothing in the logs explains it," because the agent never started to log anything.

   `latem doctor` reports FileVault status and, when it is on, names the two options rather than picking one: disable FileVault (accepting that a stolen machine yields its certificates and keystores), or reboot only via `sudo fdesetup authrestart`, which unlocks the disk for exactly the next boot. The trade-off is genuinely the operator's — a machine holding signing certificates is a reasonable thing to want encrypted — but it has to be a decision rather than a surprise. Document both in `docs/ios.md`.

**Directory and file modes**, created by the installer and enforced at startup: `~/.latem` is `0700`; `config.toml`, `secrets.env`, and the token file are `0600`; `agent.sock` is `0600`. The agent refuses to start otherwise rather than warning, because a world-readable directory holding a machine token and every secret is the threat model failing silently.

**Install script** `curl -fsSL … | sh`: detect OS/arch, download the matching binary, verify checksum, place in `~/.local/bin` with an `ltm` link beside it (A79), run `latem doctor`, print the next command. Never run as root.

**Homebrew** `brew install abyssinia-labs/tap/latem` installs the same release archive. The service a Homebrew binary installs starts `<prefix>/opt/latem/bin/latem`, the link each `brew upgrade` moves, not the keg the next one deletes (A78).

---

## 24. Testing requirements

**Unit** — registry parsing (valid, invalid, unknown-field); the ref validation table (§5 hostile inputs); **ref normalization and policy matching** as a table covering `main` vs `refs/heads/main` vs `refs/tags/main`, `release/*` vs `release/**`, the ambiguous heads-and-tags case, and `refs/pull/*` rejection; input coercion and bounds; redactor correctness including encoded forms **and multi-line values**; `$LATEM_ENV` parsing including malformed lines, secret-name collisions, and `LATEM_*` collisions; state machine transition legality including both TTL expiries; cache name derivation; log sequence assignment and resume arithmetic.

**Integration** (`test/integration`, build-tagged, needs Docker) — full run against a fixture repo; **`git rev-parse HEAD` and `git describe` succeed inside the container**, which is the regression test for §12; a failing step produces `failed` with the right exit code; job timeout produces `timed_out` and tears down; a step timeout produces `E_STEP_TIMEOUT` and still collects artifacts; shell state does *not* leak between steps while filesystem state does; a cancel mid-run terminates within the grace window and still collects; agent killed mid-run leaves nothing orphaned after restart; concurrent runs on one runner do not corrupt a shared cache; artifact glob escaping is rejected; a broker disconnect mid-run produces no duplicated and no missing log frames after reconnect.

**Invariant tests** (`invariants_test.go`) — one per rule in §5, named `TestINV1_NoInboundListeners` and so on, so a failure names the rule it broke. `TestINV4_SecretsNeverLeave` MUST include a multi-line PEM fixture; a version that only covers single-line secrets passes while the leak in §16 is live, which is how draft 01 shipped it.

**Shell checks** (`test/scripts`) — A37's rule, made mechanical rather than remembered. Every `.sh` file this repository owns is scanned: a script that enables `pipefail` may not pipe a producer into a stage that exits early — `grep -q`, `grep -m`, `grep -l`, `head` — because the producer then takes SIGPIPE and the pipeline reports failure on input that matched. The escape hatches are a `# pipefail-safe: <reason>` comment and an explicit `|| true`, both of which require somebody to have looked. Vendored and generated shell is excluded by path, because a check that flagged CocoaPods' scripts would be switched off within a week.

The test carries its own negative controls: a planted hazard it must find, the fixed form it must not flag, and a script without `pipefail` it must leave alone. It earned them immediately — the first pass at fixing the six findings replaced `tool | grep -q` with `printf … | grep -q`, which has the same defect for a large enough value, and the check refused it. The answer in bash is no pipeline at all: capture the output and use `[[ $out == *pattern* ]]`.

**Manual matrix** (documented in `docs/testing.md`; not automatable) — iOS build end to end on real hardware with real signing; Tart VM lifecycle including forced kill; GPU passthrough; reboot recovery on both platforms.

---

## 25. Work breakdown

Milestones are ordered by dependency and sized to be independently reviewable. Each is complete only when its acceptance criteria pass.

> **These milestones are acceptance gates, not an assignment plan.** They describe *what must be true* at each stage, not who builds it or in what order.

### M0 — Prove the hard part manually (no code)

Not an engineering task, but it gates everything after it. Run `eas build --platform ios --local` by hand on the Mac, with match, and get an `.ipa` to TestFlight. Do the Android equivalent.

It also carries the one measurement that can change an architecture rather than a constant: the §13.2 DerivedData-over-VirtioFS timing, three configurations, on this hardware. Doing it here costs an afternoon. Discovering it during M5 costs the tart executor.

*Acceptance:* a build lands in TestFlight and in Play internal testing; every command used is written down; the three timings are recorded and `derived_data` has a defensible default. Those commands become the `ci/` scripts in `examples/`.

### M1 — Skeleton and config

`cmd/latem`, cobra wiring, `config.toml` load with strict decode and validation, sqlite with migrations, `latem version`, `latem doctor` covering git/docker/disk.

*Acceptance:* `latem doctor` on a clean machine reports accurate findings and exits non-zero when a dependency is missing.

### M2 — Registry and admission

`.latem/jobs.yaml` parsing, strict validation, the §10 gate chain, the full error taxonomy, `${input.NAME}` substitution confined to `steps[].env`.

*Acceptance:* the hostile-input table in §5 passes; every gate returns its documented code; INV-2 and INV-3 tests are green.

### M3 — Docker executor and source

Mirror + hardlinked clone acquisition (§12), docker Prepare/Exec/Fetch/Close, container labelling, cache volume mounting, log streaming to file and terminal, `latem run --follow`.

*Acceptance:* `latem run api test` builds a real repo end to end with no broker configured, warm caches on the second run, a `git status`-clean workspace, and `git rev-parse HEAD` working **inside** the container.

### M4 — Agent daemon and local broker

Runner pool, concurrency limits, concurrency groups, run state machine, graceful shutdown, crash reconciliation, unix socket broker, service install for both platforms.

*Acceptance:* `kill -9` mid-run leaves zero orphaned containers, VMs, or workspaces after restart, and the run shows `interrupted`.

### M5 — macOS executors and the mobile pipeline

Tart executor, base image build script, native executor, keychain handling, host-directory caches, `examples/expo-app/` with working `ci/` scripts, `docs/ios.md`.

*Acceptance:* `latem run myapp ios-release` produces a TestFlight build on a clean checkout, and the second run is measurably faster from warm DerivedData.

### M6 — Remote broker

WebSocket client, reconnect with backoff and jitter, resume-and-replay, buffered log flush, heartbeat, `latem register`, `latem approve`.

*Acceptance:* the agent survives a 10-minute network partition mid-run, reports correct terminal state on reconnect, and continues serving the local broker with a revoked token.

### M7 — Operational polish

Cache pruning and disk guards, artifact retention, log rotation, `latem doctor --fix`, install script, release pipeline with signed binaries, README and quickstart.

*Acceptance:* a new machine goes from `curl | sh` to a green run in under five minutes, following only the README.

The release pipeline is `.github/workflows/release.yml`: four cross-compiled targets from one runner, a sha256 manifest, a minisign signature over that manifest, a smoke job that runs the built binary on a real machine of each of the two common platforms, and a publish step that is deliberately not idempotent. Two parts of it are worth stating as requirements rather than leaving in the file:

- **The tag's shape is a contract.** §20's version comparison is strict, so a tag it cannot parse — `v1.2`, a branch name, a bare SHA — produces a release no agent can ever update to, with the failure appearing days later in an unread log. The workflow refuses such a tag before it builds anything.
- **Cross-compiling is verified by running the result, not by reasoning about it.** All four targets come off one Linux runner, which is sound because nothing here needs cgo, and which stands on one measured fact: Go's internal linker ad-hoc signs `darwin/arm64` binaries (`codesign -dv` reports `adhoc,linker-signed`), and macOS refuses to execute an arm64 binary without at least that. A paragraph is not evidence, so a smoke job unpacks the artefact on a real Mac and a real Linux box and runs `version --short`, `init` and `doctor` on it — reading the platform off `uname` rather than from the matrix, because a runner label is a promise about a machine and only `uname` is the machine. The other two archives ship untested by that job, which is a stated gap rather than an oversight; the job prints which one it opened so the gap is visible in the log.

---

## 26. Open questions

Draft 01 carried six. Two are now decided and moved into the body: step-level timeouts are in §9 as `steps[].timeout`, and remote log volume is in §7.4 as `[agent] remote_logs`. Both were cheap to settle now and awkward to retrofit, which is what made them worth closing rather than tracking.

1. **Registry location for polyrepo setups.** `.latem/jobs.yaml` in the repo is right for the common case, but a monorepo may want several. Proposal: allow `.latem/jobs.d/*.yaml`, merged, with duplicate job names an error. Defer to post-M7.
2. **Matrix jobs.** Explicitly out of scope (N1), but multi-arch builds want them. Watch whether `examples/` ends up duplicating jobs; if so, reconsider with a strictly declarative, non-expression form.
3. **Windows.** No current need. The executor interface should not acquire assumptions that make it impossible, but no work until someone asks.
4. **Approval UX.** INV-5 requires local approval, which is safe but awkward when travelling — precisely the case the hosted layer exists for. A signed approval from an authenticated session may be acceptable, but it weakens the rule and needs a written threat model before it ships. Note that granting approval remotely would require a third inbound command kind, which §7.1 declares closed; that is the size of the change, and it is the right size.
5. **Non-Expo mobile projects.** §18 is written entirely around `eas build --local`, while the product describes itself as building iOS and Android applications generally. Nothing in the agent is Expo-specific — steps are shell — but `examples/` currently would be. A bare `xcodebuild` + Gradle example is cheap insurance against the wedge being narrower than the pitch. Decide by M5.
6. ~~**Control plane licence.**~~ **Closed.** The hosted layer now lives in its own repository. This one is Apache-2.0 throughout, and the hosted layer's licence is that repository's decision rather than a question this one has to hold open. The worry recorded here — "a public repo with an implied answer" — is exactly what a commercial layer sitting inside an Apache-2.0 tree would have produced, so the split is the answer rather than a deferral of it.

   One consequence is worth naming: the two halves can now drift. `pkg/protocol` and [`docs/PROTOCOL.md`](./PROTOCOL.md) are the contract between them, and `docs/PROTOCOL.md` is descriptive of `internal/broker/remote` rather than aspirational — where it and this document disagree, the Go side is what ships.

---

## 27. Changes from draft 01

Fourteen findings, all resolved in the text above. Recorded here because several are corrections to statements draft 01 made confidently, and a reader who learned the old version needs to know what moved.

| # | Section | Draft 01 said | Draft 02 says | Why it mattered |
|---|---|---|---|---|
| F1 | §9, §13.1 | `cd` and `export` persist across steps | Each step is a new process; only the filesystem persists. `$LATEM_ENV` is the sanctioned channel between steps | False as written. `docker exec`, `ssh`, and `bash -lc` all start fresh processes |
| F2 | §12 | Mirror + `git worktree add` | Mirror + `git clone --local` (hardlinked) | A worktree's `.git` is a file pointing outside the mount; every `git` call inside a container failed |
| F3 | §5, §16 | Redact each secret value | Also redact every **line** of a multi-line value, and the whitespace-stripped form | `APP_STORE_CONNECT_KEY_P8` is a PEM. Per-line redaction of a whole-value match redacts nothing |
| F4 | §7 | `Runs()` yields `RunRequest`; `cancelled` reachable by "broker cancellation" | `Commands()` yields a closed two-kind union: `run` and `cancel` | The protocol could not express the Stop button the product promises |
| F5 | §5, §10 | `allowed_refs` "glob, matched after resolution" | Normalize → match policy → resolve, with expansion rules stated exactly (reordered to normalize → resolve → match by A27; the match is still against the name) | Globbing against a SHA is meaningless; short vs fully-qualified spellings had no defined answer |
| F6 | §7, §16, §22 | Logs are an `io.WriteCloser`; tolerate replays | `LogSink` with per-run monotonic `Seq` and a persisted `last_acked_seq` | State was idempotent; log lines were idempotent by nothing, so every partition duplicated output |
| F7 | §5, §11, §21 | `awaiting_approval` with no exit | `approval_ttl` and `queue_ttl` → `rejected`, swept daily and at startup | Unapproved runs accumulated forever inside the partial index that exists to stay small |
| F8 | §4, §7 | Wire types declared in `package broker` | All wire types in `pkg/protocol`; `internal/broker` holds only the interface | §4 already said protocol was the shared package; §7 contradicted it |
| F9 | §8 | Two machine "roles" implying two agents | One agent, several labelled runners. `LATEM_CONFIG_DIR` for the rare exception | The architecture overview and the spec described different deployment models |
| F10 | §15 | Secrets "zeroed where the language allows" | `[]byte` inside `internal/secrets`, converted to `string` once at env-build | Go strings cannot be zeroed; the guarantee was unenforceable |
| F11 | §12, §14.4 | `fetch --prune` on mirrors | Plus `gc.auto 0`, with explicit gc from the daily ticker | Automatic gc could collect the run's commit mid-build after a force-push |
| F12 | §8, §13, §14.4 | Global `min_free_gb = 20` | Per-runner floors: docker 40, native 60, tart 150 — **tart revised to 200 by A31**, once the image was measured rather than estimated | A Tart Xcode image was believed to be ~90 GB (it is 140 GB provisioned); 20 admitted builds the machine could not finish |
| F13 | §19, §23 | LaunchAgent + auto-login | Plus FileVault status and the two options it forces | FileVault stops an unattended reboot before login, so "survives reboots" was false on any encrypted machine |
| F14 | §8, §13.2 | Tart `concurrency = 1` "see §13.3" | Ceiling is 2 (§13.2); §13.3 is the native executor's separate constraint | Wrong cross-reference on a licence-derived limit |

Two open questions from draft 01 were closed into the body rather than carried: step-level timeouts (§9) and remote log volume (§7.4). Two were added: non-Expo mobile projects, and the control plane licence.

### Amendments since draft 02 was written

Implementing WS-00 surfaced four gaps between the §7 snippets and code that compiles. Each is recorded here rather than silently corrected, because `pkg/protocol` is frozen and the whole value of freezing it is that changes are visible.

| Amendment | Change | Reason |
|---|---|---|
| A1 | `Origin.RequestAt` → `Origin.RequestedAt` | Grammatical slip in the Go identifier. The JSON tag `requested_at` was already correct and is unchanged, so this is not a wire change. |
| A2 | `Update.ErrorCode` typed as `ErrorCode`, not `string` | The §21 table already defines a closed set with a retryability column. Typing the field lets `Retryable()` and `TerminalState()` derive from one table instead of two switch statements that drift. |
| A3 | `Resume` and `RunResume` added | §7.4 describes the resume frame in prose — "for every non-terminal run it owns, `{run_id, state, last_acked_seq}`" — but no §7.2 type expressed it. It crosses the wire, so per F8 it belongs in `pkg/protocol`. |
| A4 | `protocol.Version` constant added | The spec calls the protocol independently versionable without giving it a version. Because inbound decoding is strict, even an additive change is visible to an older agent as a decode failure; a version makes that diagnosable rather than mysterious. |
| A5 | `protocol.Duration` accepts a leading day component | §8 and §9 write retention as `log_retention = "14d"` and `retain: 7d`, and Go's `time.ParseDuration` rejects the unit outright — both would have failed at load. Only a leading component is accepted, so `1d12h` parses and `12h1d` does not. |
| A6 | **`RunRequest.ID` and `CancelRequest.ID` are validated** (INV-3 above) | Found by `gosec` G304 during WS-02 and confirmed by hand: a control plane sending `{"id": "../../../../tmp/x"}` made the agent open a log file outside `~/.latem` entirely. INV-3 enumerated `repo`, `ref`, and `inputs` and never mentioned `id`, while `id` is the field every path is built from. |

A1, A4, and A5 are not wire changes. A2 and A6 narrow a field's legal values, and A3 formalises a frame the spec already required. **A6 is a security fix, not a tidy-up** — it closes a path traversal reachable from a compromised or buggy control plane, which is precisely the threat §5 exists to bound.

### Amendments from Wave 1

Seven implementations built simultaneously against the frozen contracts, each pushing on a different part of the spec. A7 through A16 are what they found. None was discovered by re-reading the document; every one came from something refusing to compile, refusing to run, or refusing to be expressible.

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A7 | §5 (INV-3), §12 | Options terminator is `--` **or** `--end-of-options`; §12's `checkout` and `rev-parse` lines corrected; LFS gains a workspace-side fetch | §12's own shell sketch does not run. `git checkout --detach -- $SHA` fails outright, because to git `--` means "a pathspec follows". Verified on git 2.50.1 |
| A8 | §7.2, §22 | `Update` gains `Runner`, `ExpiresAt`, `CancelReason` | Three columns of §22's schema were unreachable through the interface that owns them. `Transition` could clear an expiry but never set one |
| A9 | §13 | `Env.Exec` takes separate stdout and stderr; `Env` gains `EnvFile()`; `Step.EnvFile` removed | One writer made `LogFrame.Stream` unfillable. And only the executor knows the `$LATEM_ENV` path, so the caller filling it forced the orchestrator to import a concrete executor |
| A10 | §9, §13 | `Spec` gains `Secrets []string` | §9 requires `$LATEM_ENV` to ignore "a declared secret name", and nothing told the executor which keys those were. It had to protect the entire injected environment — safe, but it silently refused legal overrides of ordinary variables |
| A11 | §14 | `cache.Manager.Acquire` takes `Request{Name, Target}`, not names | Mount paths live in the registry, which the cache manager cannot read. It returned mounts with an empty target — silent at every layer, and the only symptom is a build that stays cold forever |
| A12 | §22 | `ClaimNext` documented as claiming *unpinned or pinned-to-me*, not label-matched | The old wording contradicted INV-5: a job's `runs_on` lives in `jobs.yaml` at the resolved commit, which is not on disk until after the claim |
| A13 | §16 | `TooShort` moved beside the `Registrar` interface | It sat in the implementation file while the constant it uses sat in the seam, so `internal/secrets` reached past the interface it was given |
| A14 | §8, §11 | `[runner.native]` block added; `preparing → queued` documented as legal | §13.3 required a native disk floor the schema could not express. Gate 16 requires a state transition the diagram does not draw |
| A15 | §15 | `[secrets.commands]` are argv arrays; `provider` key removed | The spec wrote commands as strings, INV-3 demands argv, and nothing said how one becomes the other. `provider` had exactly one legal value |
| A16 | §21 | `E_SECRET_BACKEND` added, retryable | Every secrets failure collapsed to a non-retryable `E_MISSING_SECRET`, including a locked keychain after a reboot — a machine condition that resolves on its own |

Three of these (A7, A9, A11) describe things that could not have worked as written. Two (A10, A12) are places the spec asked for a guarantee it gave no way to implement. That is the return on freezing contracts first and building against them in parallel: the defects surfaced in a week of implementation rather than in month three of integration.

### Amendments from Wave 2

Four more implementations — the orchestrator, the local broker, the CLI, and the native executor — against the same contracts. A28 is the odd one out and came later, from the first integration in which both transports were live at the same time; it is the only amendment so far that changes the §22 schema of an already-shipped table.

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A17 | §10, §11 | `preparing → awaiting_approval` is legal (its account of gate 4 is superseded by A27, which stopped gate 4 parking anything) | **Gate 8 could not park a run.** §11 draws "gate 4 / 8 ──▶ awaiting_approval" as though both gates sat in one place; they do not. Gate 4 runs before a row exists, so `Admit` creates it parked. Gate 8 is the *authoritative* INV-5 check, runs during `preparing` because it needs a fetched mirror, and had no edge out. A ref gate 4 admitted optimistically — a tag under a branch policy — could never be parked by the check that decides |
| A18 | §7 | `protocol.Ack` added | `Command` was a one-way vocabulary, so every transport had to invent its own "accepted, run id r_123". The local broker did; the WebSocket broker would have invented a different one |
| A19 | §7 | `Broker` gains `Close()` | Both transports need shutdown, so the agent had to hold a concrete type — undercutting the one property the interface exists for |
| A20 | §7.3, §21 | `protocol.ErrNoAgent` sentinel added | Two packages had each defined their own value for "nothing is listening". The exit code stays in the CLI: §7.3 fixes it at 3, but an exit status is a property of a process, not of the wire |
| A21 | §7.2, §22 | `Update` gains `RefNormalized` and `SHA` | Both are decided at gates 7 and 9, long after `Create`. §22 has columns for exactly this pair and nothing could write them, so the audit trail INV-5 exists to leave was permanently NULL |
| A22 | §15, §21 | `secrets` distinguishes `E_SECRET_BACKEND` from `E_MISSING_SECRET` | A16 added the code; the package predated it and collapsed both, telling an operator to fix a commit when the answer was to unlock a keychain |
| A23 | §6, §13 | `Executor` gains `Reap` | §6 step 5 says reconciliation is not optional, and each executor had grown its own shape — docker `Discover`+`Remove`, native `Reap` — so the agent would have type-switched on a concrete executor to clean up after a crash |
| A24 | §14 | `cache.Options` gains `WorkDir`/`MirrorDir` | `work/` was derived from the cache root while `agent.work_dir` is relocatable, so a relocated tree made `FreeGB` measure the wrong filesystem — silently, on exactly the gate that exists to stop a build dying at 80% with a full disk |
| A25 | §5 (INV-1) | The INV-1 test recipe carries the Darwin caveat | `SO_ACCEPTCONN` returns `ENOPROTOOPT` on macOS for a real listening socket, so the obvious detector reports the invariant clean having enumerated nothing |
| A26 | §19 | `config.DerivePaths` exported | `doctor` exists for the machine whose config does not parse, and `Load` returns nil on failure — taking the paths with it |
| A27 | §5 (INV-5), §10, §11, §22 | **Approval is implemented, and bound to a commit.** `runs` gains `approved_at` and `approved_sha`; `store.Store` gains `Approve`; `registry.AdmitRef` gains an approval input; gates 8 and 9 swap so the SHA is resolved before the policy decision; gate 4 no longer parks | **`latem approve` did nothing.** It moved a parked run to `queued`; the run was claimed, prepared, and parked again by the same gate 8, having paid for another mirror fetch and clone. Nothing recorded that a human had said yes — §22 had no column for it and `AdmitRef` had no input for it — so the loop never terminated and INV-5's second sentence was unimplemented. The fix could not be "approved runs skip gate 8": approval had to name a *commit*, because INV-5 exists precisely because a `ref` can point at a branch a contributor controls, and a ref-scoped approval is spent by force-pushing after it is granted. Pinning the commit forced the rest: the SHA must exist before a run is parked (so 9 moves ahead of 8), gate 4 cannot park at all (nothing is fetched yet, so it has no commit), gate 10 must check out the SHA gate 8 admitted rather than resolving again, and parking must clear any earlier approval |

| A28 | §7, §7.2, §7.4, §16, §22 | **Reporting state becomes per transport.** `runs.reported_state` and `runs.last_acked_seq` are replaced by a `broker_state` table keyed `(run_id, broker)`; migration `0003` moves the old values under `broker = 'local'` and drops the columns. `store.Store`'s `Unreported`, `MarkReported` and `SetLastAckedSeq` each take a broker key, `LastAckedSeq` is added so a transport can read its own position back, and `store.Run` loses both fields. `internal/run` takes `Brokers []broker.Broker` instead of one, and the agent consumes commands from every transport. Separately, §16's machine token is now actually registered with the redactor | **Two transports existed and the schema had room for one.** The two mean different things by both words. `internal/broker/local` marks `reported_state` the moment a transition is persisted — the honest local meaning of "durably accepted", where the far side is the same disk — and advances `last_acked_seq` on every batch it writes. `internal/broker/remote` needs both to mean "what the control plane has accepted", which a partition leaves arbitrarily far behind. With both live they collided in the direction that loses data: `store.Unreported` came back empty for the remote transport on every machine that had a local broker, so a run that finished during an outage was never reported to anybody; and the resume frame claimed the control plane held frames it had never seen, so ingestion restarted **past the gap**. The lost region is precisely the output covering the outage — the failure `LogSink` and finding F6 exist to prevent, reintroduced by the schema. The agent's consequence was visible in the code: it did not read the remote command stream and did not fan reports or log frames out to it, because accepting a run from a control plane it could not report back to would leave that run showing as queued forever. Per-transport columns were rejected as the fix: they do not scale past two and put the list of transports in the schema |

**A27 is a security fix, not a feature.** The half of INV-5 that worked — parking — is the half that costs nothing to get right. The half that did not is the one an operator relies on, and the obvious implementation of it, a boolean "approved" consulted by gate 8, would have been worse than none: it reads as a control, and it grants execution of whatever a branch points at whenever a runner gets round to the run. The whole design follows from refusing that. F5's ordering (normalize → match → resolve) is corrected to normalize → resolve → match; matching still happens against the ref *name*, so no policy answer changes.

### Amendment from the integration suite

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A29 | §13, §17 | **`executor.Env.Fetch` and `executor.File` removed** | `Fetch` had no production caller and never had one: artifacts are collected by `internal/artifact` against the host workspace path, and all three executors share that path — docker bind-mounts it, native uses the clone directly, and §13.2 shares it into the VM with `--dir`, which is why that section's own Fetch line says "rsync from the shared dir". So two implementations of glob resolution and symlink containment existed, ran never, and disagreed with the one that does run. Removing them deleted ~1,240 lines and resolved the §17 divergence below by construction |

| A30 | §17, §21 | **A literal artifact path naming a directory is `E_BAD_REGISTRY`**; a glob matching one collects nothing rather than expanding | `artifacts: [dist]` had no defensible silent meaning. Expanding is unbounded against a 50 GB budget evicted oldest-first, so it deletes other runs' artifacts; matching nothing tells an operator a release was collected when it was not. Removing the expansion also made `*` stop crossing a `/`, which §17 had claimed all along and this package had never done |

A29 is worth stating as a rule rather than an incident: **an abstraction with no caller is not "ready for the third implementation", it is untested code that has already drifted.** Both copies had containment checks written for a workspace sitting next to `~/.ssh` and `~/Library/Keychains`, and neither was the code protecting anything.

A29 left one question behind — what a bare directory in `artifacts:` *should* mean — and **A30 answers it: nothing, loudly.** The two are worth reading together. A29 removed the disagreement between implementations; A30 chose the behaviour. Neither would have been safe alone: settling the policy while two globbers still existed would have settled it in only one of them.

Two further items are recorded but **not** amended, because neither is a contract defect:

- **`$LATEM_ENV` parsing, artifact containment, and the error triple are duplicated verbatim across the docker and native executors**, and will be a third copy with Tart — while §9 requires the step contract be identical across all three. The shared code has nowhere to live because `internal/executor` is frozen. This is tech debt with a known trigger point (the Tart executor), not a gap, and refactoring two working packages now buys nothing.
- ~~**Artifact glob semantics diverge**~~ — **resolved by A29.** The divergence existed because two glob implementations lived in the executors and never ran. With `Env.Fetch` removed there is one, so `artifacts: [dist]` has one meaning. What §17 still owes an answer to is whether that meaning is the right one; see A29.

### Amendment from deployment

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A31 | §8, §13, §18.1 | **Native becomes the default macOS executor; Tart becomes the isolation upgrade.** New §13.0 states the choice and the criterion that decides it. §8's reference config ships the native block enabled and the tart block commented. §13.2's disk figures are replaced with measured ones and `min_free_gb` goes 150 → 200. §13.2's DerivedData measurement is taken off M5's critical path and given a decision threshold from the measured native baseline | **The default cost 69 GB of download and 140 GB of disk to defend a boundary the first user does not have.** Draft 02 made Tart the default because it is the stronger configuration, which is true and was the wrong basis for the decision: a self-hosted runner's first deployment builds the operator's own repositories, where the threat Tart defends against — a contributor moving a ref you do not control — does not yet exist. Nothing in the code had to change; the native executor was already built, tested, and at 90.5% coverage, which is itself the evidence that the ordering was a documentation decision rather than an engineering one. The consequence that made it worth doing now is scheduling: §13.2's VirtioFS measurement was the last open question capable of changing an architecture, and it is a question only Tart asks — native has no VirtioFS, the workspace is the clone and DerivedData is on local APFS. Making native the default retires it from the critical path, unblocks M5, and moves WS-13 to v2 |

**Promoting the block found it was broken.** §8's `[runner.native]` carried `shell = "bash"`, and no runner schema has ever had a `shell` key — decoding is strict, so the reference config a new operator is told to start from would have been rejected at load, with an unknown-key error whose remedy text points back at §8. `machine.id = "mch_01H..."` failed the ID pattern for the same reason. Both had been wrong since draft 02 and neither could be caught, because no test had ever read the spec. `TestSpecReferenceConfigParses` (`internal/config/spec_test.go`) now extracts §8's fenced TOML and puts it through `config.Parse`, and additionally asserts *which* executor is enabled — "the reference config parses" would also hold for a file where the wrong block had been commented out, and which executor an operator gets by default is the substance of A31 rather than a detail of it. `native.Options.Shell` remains an internal seam with no config surface, which is what it always was.

### Amendments from the first real iOS build

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A32 | §18, §18.3 | **§18.3 is rewritten and §18 gains a second, Expo-free reference example** (`examples/ios-native/`, verified building). §18.1's runner line and cache list are split by example | **The first attempt to run §18.1 never reached a compiler.** `eas build --local` requires an Expo account — a hosted dependency in the critical path of every iOS build, on a runner that advertises working with no account — and §18.3's argument for depending on the flag had bounded the wrong risk: it reasoned about Expo *changing* the flag, not about what invoking it already requires. Separately, Expo SDK 57.0.12 does not compile against Swift 6.2 (Xcode 26.0.1) — 31 errors in `expo-modules-jsi` across three classes of Swift 6 strictness, of which mechanical patches fixed 30. Neither is a defect in this project, and that is the point: §18 had staked the wedge on a dependency whose failure modes it did not enumerate |
| A33 | §9, §13.3, §20 | **A step's environment must set `LANG`**, and `latem doctor` checks it on macOS runners | `pod install` aborts with `Unicode Normalization not appropriate for ASCII-8BIT`, which names Unicode rather than the locale. §9 says a step is a new process with the environment the agent hands it, and that environment had no `LANG` — correct per §9 and wrong in practice, because the interactive shell every operator tests in has one. The class is larger than CocoaPods: Ruby, Python, and Java tools all read it. It belongs in the executor's base environment rather than in each `ci/` script, which is where it currently is |
| A34 | §12, §20 | **A committed shared Xcode scheme is a hard requirement**, checked by `latem doctor` for macOS runners | `xcodebuild -scheme X` fails with "scheme not found" on a fresh clone unless the `.xcscheme` is committed under `xcodeproj/xcshareddata/xcschemes/`. Xcode auto-creates schemes into `xcuserdata/`, which nobody commits — so this works on every developer's machine and fails on every runner, and §12 guarantees a fresh clone every run, which guarantees the failure. It is the cheapest possible check and it fails a 90-minute job in the first ten seconds |

| A35 | §19, §20 | **`latem doctor` gains credential-agreement checks**, not just presence checks | Every value in an App Store Connect key can be individually valid while the set is unusable: the JWT's `kid` names one key and the signature comes from another, and Apple answers 401 without naming either. Verified 2026-08-11 — four `AuthKey_*.p8` files on one laptop, all 257 bytes, all valid, one of them the right one. `doctor` must check *relationships* (does this key id match this private key? does this key see this bundle id?) and not merely that each variable is set. `examples/ios-native/ci/ios/check-credentials.sh` is the working implementation; it answers in a second where the build answers in two minutes |
| A36 | §18.1, §22 | **A release job must derive its build number from the run, not the project** | App Store Connect rejects a build number it has already accepted for a marketing version, so a project with `CURRENT_PROJECT_VERSION` pinned uploads exactly once and then fails forever — after archiving, exporting, and uploading. The example now takes `LATEM_BUILD_NUMBER`, defaulting to Unix time. The agent should supply the run counter instead: §22 already stores it, and a TestFlight build traceable to the run that produced it is the whole point of an audit trail |

| A37 | §24, §25 | **A shell assertion must not put a producer into `grep -q` under `pipefail`**, and `latem doctor`'s own checks are covered by the same rule | Measured, not theorised: `unzip -l file \| grep -q PATTERN` under `set -o pipefail` returned a false negative **17 times in 200 runs**. `grep -q` exits at the first match, the producer takes SIGPIPE, and the pipeline reports failure on input that matched. It is timing-dependent, so it passes every hand test and fails on a loaded machine — which is exactly what a runner is. The project already had one instance, fixed, with an explanatory comment; the comment did not stop the identical bug being written again two hours later in a sibling script. Capture to a variable, or use a tool that answers the question directly (`jarsigner -verify` rather than grepping a zip listing) |

| A38 | §9, §13.3, §14.2 | **A leading `~` in `caches[].path` is expanded to the executing environment's home**, per executor, before the absolute-path check | Found by the first run an *agent* ever performed, in under a second: `E_CACHE: cache "derived-data" target "~/Library/Developer/Xcode/DerivedData" is not an absolute path`. Both reference registries used `~`, §9's own example used `~`, and no executor accepted it — so the documented form had never worked. It cannot simply be banned either: a committed `jobs.yaml` runs on every machine (§12), so an absolute `/Users/<someone>/Library/...` is correct on exactly one. Expansion is per-executor rather than central because `~` denotes a different directory in each — the agent user's home natively, the container's `runner` home under docker (§13.1) — and resolving it once would have to pick one and be wrong elsewhere |

| A39 | §8, §23 | **The service definition's log paths follow `--config-dir`, and `service install` creates the log directory** | Two defects in one plist, both found by rendering it before installing. (1) It carried `LATEM_CONFIG_DIR=<relocated>` while pointing `StandardOutPath` at `~/.latem/logs` — two config trees in one file, when §8 says `--config-dir` relocates the lock, socket, sqlite, work dir and caches *together*. (2) Nothing created the log directory, and **launchd does not create the parent of `StandardOutPath`**: when it is missing the job fails to spawn and the diagnostic is written to the file it could not open. On any machine that has not yet run `latem agent` — which is every machine at first install, and the Mac mini this targets — `service install` therefore produced a service that silently never started |

| A40 | §5 (INV-3), §12, §20 | **`git checkout --detach` takes no options terminator**, and INV-3's argv rule is satisfied for a resolved object name by *validation* rather than by punctuation | `git checkout --detach --end-of-options <sha>` works on git 2.50.1 and **fails on 2.43.0**: `--detach does not take a path argument '--end-of-options'`. checkout's own path/revision disambiguation did not learn the terminator until somewhere between those releases. A7 recorded the terminator as required having verified it on 2.50.1 *alone*, so every runner with an older git could fetch and then fail to check anything out — the first job on a fresh Mac mini died there. The value at that argv is not a broker-supplied string: `validateSHA` has already required `^[0-9a-f]{40}$` or `^[0-9a-f]{64}$`, so it provably cannot begin with a dash and cannot be read as an option however the argv is arranged. Both INV-3 argv tests now exempt values by that *shape*, and nothing else: a ref, a URL and a path are strings whose characters an attacker picks, and all three still fail without a terminator |

### Amendment from the release pipeline

| # | Section | Change | Why it surfaced |
|---|---|---|---|
| A41 | §20, §25 | **§20's self-update gains the five requirements its one sentence assumed**, and the `auto_update` load error narrows from "not implemented" to "this build trusts no signing key" | Written while building the thing, and every one of the five is a decision the original sentence leaves to the implementer with a wrong default available. *What gets signed* determines whether the release feed is part of the trust boundary — sign the manifest and it is not, sign nothing and the feed is the whole of it. *Strictly newer* is the difference between an update and a replay. *Asking the binary its version* catches the failure no signature can, because a release built from the wrong tag is signed as faithfully as a right one. And *"when no run is active"* is not a condition that can be observed — checking it and then acting is a race whose loss orphans a build, so the pool has to stop claiming first, with a pause that is reversible and bounded. The load error narrowed rather than disappearing because the key is embedded at build time: a hand-built binary still cannot verify anything, and an agent declining every release into an unread log is precisely the silent no-op the original refusal existed to prevent |

**The two copies of one key are held level by a test, not by a comment.** The signing key appears twice by necessity — `internal/selfupdate/trusted.pub`, embedded in the agent, and `PUBKEY` in `install.sh`, which is POSIX sh and cannot read Go. A populated `trusted.pub` beside an empty `PUBKEY` ships an installer that cannot check what the agent it installs will insist on, and the reverse ships an agent that refuses what the installer accepted. `test/scripts/install_test.go` requires them to be equal or both empty. That is A37's rule applied to a convention: a hazard that can recur needs something mechanical.

**The installer's checksum was overclaiming, and the fix was a paragraph rather than code.** `install.sh` said a checksum mismatch covers "a corrupted or substituted archive". It does not cover substitution: the checksums file arrives from the same server as the archive, so a match proves the download is intact and says nothing about who served it. The signature is what says that, and `minisign` is not installed on most machines — so the script verifies it when it can, says plainly what it did not check when it cannot, and no longer claims the stronger property. An installer that overstates its guarantees is worse than one that states a weaker guarantee accurately, for the same reason a control that does nothing is worse than an absent one.

**A40 corrects A7 rather than replacing it.** A7's finding stands — `git checkout --detach -- $SHA` really does fail, because to git `--` means a pathspec follows — and its correction to §12's `rev-parse` line is untouched, since `rev-parse` accepts the terminator on every version and carries a genuinely attacker-influenced ref. What A7 got wrong was scope: it verified one git version and wrote the result as a rule. **A version-dependent behaviour confirmed on one machine is a fact about that machine.** `latem doctor` already checks git ≥ 2.24 for `--end-of-options` support generally, and that check passed on 2.43 while the specific invocation did not work — a floor that is necessary and not sufficient.

**A39 is the failure mode §23 exists to prevent, in §23's own implementation.** The section's argument is that a runner which does not come back after a reboot is worse than one that was never installed, because nothing reports it. A plist whose log destination cannot be opened is exactly that: `launchctl list` shows the job, `service status` reports installed and loaded, and the agent is not running. It was caught only because `--print` renders the plist without installing it — a flag that exists so an operator can read what they are about to be given, and which turned out to be the review step that mattered.

**A38 is what the M0 → agent transition was for.** Eleven human-run invocations of the same scripts never touched this code path, because a person types `./ci/...` from a shell and never asks the agent to mount a cache. The defect sat in the two files most likely to be copied by a new user, in the form the spec itself recommends. It survived the entire manual baseline and died to the first automated run.

**A37 generalises past shell.** The rule is that *a fix recorded only as a comment is not a fix* — if a hazard can recur it needs something mechanical: a shared helper, a lint rule, or a test. The same reasoning is why §24's invariant suite exists rather than a document describing the invariants.

**A32 is the "Expo coupling" risk the build plan named, arriving on schedule**, not a surprise. That row said the response was to add a bare `xcodebuild` + Gradle example in WS-09 before M5; the row was right, and the example now exists and builds. What the row underestimated is that the coupling is not only about how *narrow* the wedge is — an Expo-only mobile story also inherits an account requirement that contradicts the project's own first sentence.

**A33 and A34 are the same shape and worth stating as a rule:** *the runner's environment is not the operator's shell, and its workspace is not the operator's checkout.* Both failures are invisible locally and certain on a runner, both were found within an hour of running a real build, and neither would ever have been found by testing the agent against itself. That is the argument for M0 existing.

**A31 is a decision about who the first user is, not about which executor is better.** Tart is better. It is also a boundary you buy before you need it, and defaults are what an operator gets when they have not yet formed an opinion — so the default should be the configuration that is correct for the deployment they actually have, with the stronger one one uncomment away and a stated criterion for when to reach for it. §13.0 is that criterion, and it is a question about provenance ("whose code runs here?") rather than about scale or hardware, because provenance is what actually changes the answer.

The invariants are untouched. INV-5 in particular means exactly what it did: unapproved code does not run. What native changes is not whether the invariant holds but what it costs when an approval is granted wrongly — under Tart, a VM that is deleted; under native, the operator's keychain. That is stated in §13.0 rather than left for an operator to infer, because it is the only part of this amendment that can hurt someone.

### Amendment from the Actions-compatibility decision

Every amendment above was forced by something refusing to compile, refusing to run, or
refusing to be expressible. **A42 is the first that is not.** It is a product decision,
recorded here because it reverses a non-goal and moves the trust boundary, and a reader
who finds N1 contradicted by the code deserves to find the reason next to it rather than
in a commit message.

| # | Section | Change | Why |
|---|---|---|---|
| A42 | §1 (N1), §5 (INV-3, INV-4, INV-5), §9, §13.0 | **N1 is reversed. Latem interprets GitHub Actions workflow syntax** — `.github/workflows/*.yml` as a job registry, `uses:`, composite actions, and the expression language — with `.latem/jobs.yaml` retained as the native format | Adoption, and the measurement that settles it. The user latem most needs to reach already has CI and wants to move one job — the expensive, macOS-bound one — onto hardware they own, without touching what already works. Asking them to re-author that job in a second format is the friction that ends the conversation, and it is a format cost, not a capability cost. A format that accepts only `run:` does not avoid this: **this repository's own two workflows are 22 `uses:` steps against 20 `run:`**, so a `uses:`-rejecting subset would refuse to load the workflows of the project shipping it. Half-compatibility is the one option that buys nothing |

**What A42 costs, stated now rather than discovered in an incident.** Each of these is a
claim currently made in §5 or the README that becomes narrower the moment a workflow names
a third-party action, and each needs its wording corrected in the same change that ships
the feature — an invariant that quietly stops holding is worse than one never claimed.

- **INV-5 no longer yields reproducibility from the commit alone.** `uses: actions/checkout@v5`
  is a *mutable tag on a repository that is not yours*, resolved at run time. The registry
  still comes from your disk at the resolved commit, which is the part INV-5 actually
  guarantees, but "a run is reproducible from the commit alone" is false for any workflow
  with an unpinned `uses:`. Reproducibility becomes a property of SHA-pinned references and
  must be described as one.
- **INV-4 holds for `run:` steps and not for actions.** Redaction at the point of emission
  keeps a secret out of a log. It does nothing about an action that receives the secret as
  an input and opens a socket. "Secrets never leave the machine" is true of the log
  pipeline, not of third-party code, and the distinction has to be in the sentence.
- **INV-3 inherits a known vulnerability class.** `${{ }}` substituted into `run:` is the
  script injection GitHub itself issues advisories about — `github.event.*` is attacker-authored
  text landing in a shell. The rule that keeps INV-3 true is therefore normative for the
  evaluator: **a context value reaches a step as an environment variable, never as
  substituted characters in a command string.** A37's principle applies — this needs a test,
  not a comment.
- **N3 is hit sideways.** `actions/cache` and `actions/upload-artifact` do not manipulate
  files; they call GitHub backend APIs. Supporting the two actions that appear in nearly
  every workflow means implementing those services locally.
- **§13.0's default inverts, and G6 pays for it.** "Your own repositories, native is right"
  was sound while the only code that ran was yours. A marketplace action runs third-party
  code as the agent user, with the login keychain unlocked and the signing identities
  present — which is the precise scenario §13.0 gives Tart as the answer to. For any
  workflow containing an action that is not vendored into the repository, **Tart is the
  floor and not the upgrade**, and a machine that has not pulled the image is a 69 GB
  download away from its first green build. G6's five minutes survives only on the
  `.latem/jobs.yaml` path and for workflows whose steps are all `run:`.

**Order of work, chosen so the trust boundary moves last.**

| Phase | Work | Boundary |
|---|---|---|
| 1 | The workflow parser and the expression evaluator, `uses:` a named error | none |
| 2 | Workflow commands: `$GITHUB_ENV`, `$GITHUB_OUTPUT`, `$GITHUB_PATH`, `$GITHUB_STEP_SUMMARY`, `::add-mask::`, `::group::`; step `id:`; the `steps` context | none |
| 3 | `if:` against run-time status, which needs a condition on the registry's step | none — a model change |
| 4 | `uses: ./path` and `uses: docker://` | INV-5 intact: both resolve at the commit the registry did |
| 5 | The marketplace, behind SHA-pinning and an operator allowlist, with the §13.0 inversion in the same change | **here** |
| 6 | The cache and artifact services | N3 |

Nothing in phase 5 ships before the §5 wording in phases 1–4 is already correct.

**This table replaces a four-item list written before any of it was built, and the
correction is the point of recording it.** The original had today's phase 4 as phase 2 and
went straight to the marketplace, because it was drawn from what *changes the trust
boundary* rather than from what *has to exist first*. Phase 1 surfaced the ordering it
actually has: `$GITHUB_OUTPUT` is what makes `steps.*.outputs` resolvable, and the compiler
refuses that context today — so a composite action, which communicates through exactly that
channel, cannot be implemented before the commands are. Phase 3 is separate from it because
`if: always()` is not an expression problem at all: `registry.Step` has no condition field,
so a cleanup step that must run after a failure cannot be compiled to one at any level of
expression support.

Phase 5 is larger than 1, 2, 4 and 6 together, and should be planned as such: resolving and
caching action repositories, parsing `action.yml`, three action kinds (node20/node24, Docker,
composite) and the pre/main/post hooks around each.

**Two constructs are deliberately unscheduled**, because neither is blocked on effort:

- **`strategy` / matrix** expands one job into several, and §11's run state machine has one
  run per job. Scheduling it means deciding what a matrix leg *is* — a run, a step, or
  something new — and that is a model question, not a parser one.
- **`needs`** is N2. A42 reversed N1 and said nothing about N2, so a workflow with a job
  graph stays refused until someone decides to reverse that too. It is listed here so the
  refusal reads as a decision rather than an omission.

### Amendment from wiring phase 2

| # | Section | Change | Why |
|---|---|---|---|
| A43 | §9, §13, §26 | **`$LATEM_ENV` is also `$GITHUB_ENV`, one file read by one parser, and the format gains the `KEY<<DELIMITER` heredoc** | The alias was the cheap part: a workflow written for GitHub appends to `$GITHUB_ENV`, and exporting the existing file under that name costs one line per executor. What it exposed was that the two files had two parsers — the executors' `parseEnvFile` and the workflow package's `ParseKeyValueFile` — and only the second spoke the heredoc form. Aliasing without unifying would have given a multi-line value written the documented GitHub way a "malformed line" warning and no variable, from a file the workflow was told it could write to. Both executors now read `$LATEM_ENV` through the shared parser, whose cap, key grammar and never-quote-a-value rules are §9's already. The native format acquires heredocs as a consequence, which is recorded here because it is a §9 change, however small. §26 had already named the verbatim duplication of `$LATEM_ENV` parsing across the two executors as debt with the Tart executor as its trigger; this retires it earlier, and the Tart executor will have one parser to call rather than a third copy to make |

### Amendment from designing phase 4

Recorded before the build, as A42 was, because it changes the registry's model and adds an
admission gate, and both should be findable next to the reason.

| # | Section | Change | Why |
|---|---|---|---|
| A44 | §9, §10 (gate 13), §13.1 | **Local actions (`uses: ./path`) and `uses: docker://` are compiled into the registry. A step may be a container instead of a command, and a job may require an executor** | The two were designed together because they are the two halves of one question — what a `uses:` step *becomes* — and because only one of them needs the model to change. Both resolve at the commit the registry did, read through the same `os.Root`, so INV-5 holds for each without a new argument |

**A composite action changes no model at all.** Its `runs.steps` are inlined as ordinary
steps. Three rewrites make that exact rather than approximate, and all three are rewrites of
an expression's *tree*, not of its value:

- `inputs.x` inside the action is replaced by the expression the caller wrote in `with: x:`,
  or the input's default. Because it is the tree that is substituted, a caller's
  `${{ steps.prev.outputs.sha }}` makes the action's own reference late through the
  classifier that already exists. There is no second late-binding mechanism.
- Inner step ids are namespaced `<outer id>/<inner id>`, so the registry's ordering check
  sees real ids and a collision with the job's own ids is impossible by construction.
- An action's `outputs.<name>.value` has its step references namespaced the same way, and a
  later `steps.<outer>.outputs.<name>` is replaced by it. Composite outputs therefore ride
  the inner step's `$GITHUB_OUTPUT` and need no support at run time.

The outer step's `if:` is and-ed into each inner condition; its `env:` lies under theirs. A
nested `./` action is allowed, with a depth cap and a cycle check. A nested remote `uses:`
is phase 5. Composite `run` steps name a `shell:`, and one that is not bash or sh is refused.

**`docker://` changes two things, both small.**

- *The registry.* `Step` gains `Container{Image, Entrypoint, Args}`, exclusive with `run` —
  validation requires exactly one. `with.args` is a list and each element is one argv entry,
  so a value containing `; rm -rf /` is an argument: INV-3's argv discipline, with nothing
  added. Written as GitHub's single string it is split into words the way a shell would
  split it, and then never seen by a shell — with one deliberate difference from GitHub,
  found while building it. GitHub substitutes expressions and *then* splits, so a value
  containing a space becomes several arguments and a pull request titled
  `x --config=/etc/passwd` becomes a flag. Here an expression is atomic: it is kept whole
  inside its word and evaluated there, so whatever it evaluates to is part of exactly one
  argument. `with:` inputs arrive as `INPUT_<NAME>`. The field is excluded from decoding. A
  native `container:` step is plausibly a real §9 feature and should arrive as one, not as a
  side effect of this.
- *Admission.* A job with a container step requires the docker executor, and gate 13 checks
  the runner's executor as well as its labels. A machine with only a native runner learns at
  admission — `E_NO_RUNNER`, naming the step — rather than in a build. The native and Tart
  executors still refuse a container step if handed one; that is a backstop, not the gate.

**In the docker executor, the four files move onto a per-run volume.** Today `$LATEM_ENV`,
`$GITHUB_OUTPUT`, `$GITHUB_PATH` and `$GITHUB_STEP_SUMMARY` are written into the run
container's own filesystem, where a second container cannot see them. They move to a named
volume mounted at the same path in the run container and in each container step, which is
then: create from the action's image with the run's workspace mount, caches, volume,
resource limits and labels — so §6's crash reaping collects it like the run container —
start, stream, wait, remove. Cancellation kills it.

**A tag is mutable, and that is said rather than discovered.** `docker://alpine:3.19` is the
same class of reference as a marketplace action at a tag: INV-5 yields reproducibility only
for a digest. The policy is permissive and honest rather than strict and surprising — the
reference is allowed, the run log records the digest `ImageInspect` reports so the run says
what it ran, and an operator option, `require_pinned_images`, refuses a non-digest reference
before anything is pulled — at the step rather than at `Prepare`, because `Prepare` is handed
the run's own image and not its steps', and the run's own image is the operator's choice in
config, which this does not second-guess. It ships off. That mirrors phase 5's SHA-pinning gate without pre-empting it.
`image: Dockerfile` in a local action is refused: building images is its own surface, and it
belongs with phase 5.

Of the action kinds, this is the safest. It is third-party code, but in a container of its
own with the workspace and one volume mounted — narrower than a marketplace JavaScript
action running natively with the login keychain unlocked, which is the whole of phase 5's
problem.

**Order.** The expression rewrites; the registry's container step and executor requirement;
runner selection by executor; the `action.yml` parser and the inliner; the run volume, then
the container step. Composite actions are usable after the fourth with no executor touched.

### Amendment from a step timeout on the docker executor

| # | Section | Change | Why |
|---|---|---|---|
| A45 | §9, §13.1 | **On the docker executor a step that exceeds its timeout has its process group stopped in place — SIGTERM, the grace the native executor gives, SIGKILL — and the run container is left standing** | An interaction between two things that were each right alone. The Docker API cannot signal an exec, so a timed-out step had always taken the run container with it; and A42 phase 3 made a step timeout a failure like any other, after which later steps consult their conditions. Together, an `if: always()` cleanup after a timeout ran against a container that was already dead — on docker only, which §9 forbids: the step contract is the same on every executor. It surfaced while building A44, was written down as a known defect rather than shipped quietly, and the cheaper fix — treat a timeout as ending the run on docker — was declined in favour of this one |

**The mechanism, and the measurement it rests on.** Every step now runs under a constant
wrapper, `echo "$$" > "$0"; exec "$@"`, which records the shell's pid on the per-run volume
and then becomes the step. No part of a step is ever written into the wrapper — `run` is
still one argv element, whole and untouched, so INV-3 is as it was. Stopping a step is a
second exec, as root, that signals the negative of that pid. That is correct only if the
recorded pid is the id of a process group containing the step and nothing else, which is
true because the daemon starts every exec as the leader of a session and group of its own.
That was measured against a daemon rather than recalled, and an integration test asserts it
on every run, because if it ever stops being true the stop would signal the wrong processes.

**Two details that exist because the obvious spelling is wrong.** There is no `--` before the
negative pid: busybox's `kill` rejects it, and an explicit signal is what keeps a negative
number from being read as one. And the pid is validated before it is used — digits only,
never 0 or 1 — because the file lives on a volume the step can write to, and `kill -TERM -1`
as root signals every process in the container. A step that forges the file can get its own
processes signalled, which it could do itself; it cannot turn the stop into the
container-wide kill this amendment exists to avoid.

**When a step cannot be stopped in place** — no pid file, a forged one, an image with no
`sh` — the container is killed after all, and the step's log says that later steps cannot
run and why. A step that cannot be stopped must not be left running against the job's
clock, and losing the later steps is the smaller of the two failures.

**What it does not do**, and neither does the native executor: a process that has left the
group — a daemon that called `setsid` — is not signalled. On docker it dies with the
container at the end of the run.

### Amendment from a flaky test that was not a flaky test

| # | Section | Change | Why |
|---|---|---|---|
| A46 | §7.2, §11, §22 | **A broker's report persists only while the run is still in the state the report describes.** `store.ReapplyIfCurrent` is the guarded form, and the local broker's `Report` uses it | `TestARefOutsidePolicyIsParkedAndRunsOnceApproved` had been failing intermittently on loaded Linux runners for weeks and was carried as a flake. It was not one. It was reproducible with `GOMAXPROCS=1 -race`, at about one run in twenty, and the instrumentation added for it — printing the approval columns on failure — named the mechanism on the first capture |

**The defect.** §11 has the agent write local truth before it reports, and the local broker's
`Report` applied the transition again, reasoning that this made it "a self-transition — legal
and idempotent by construction (§7.2)". The word carrying too much weight was *construction*.
Reports are queued per run and delivered on a goroutine, so between the agent's write and the
broker's re-application the run can legitimately move — and the run that moves furthest is
precisely the one this test exercises. A run parked at gate 8; a human approves it, which pins
the commit and re-queues it (A27); the pool claims it; and only then does the park's own report
arrive. Re-applying it rewound the row to `awaiting_approval`, and A27's rule that entering that
state clears the approval did exactly what it should to a row nobody had re-parked. The
operator's decision was gone, the in-flight execution was left transitioning from a state the
row no longer held, and the run sat waiting to be approved a second time.

**Why the state machine could not catch it.** `preparing → awaiting_approval` is a real edge —
it is how a park happens — so a rewind along it is indistinguishable from a park by legality
alone. Nothing in an `Update` says which moment it describes, and the states either side of the
rewind are both legitimate, so the graph has no opinion.

**The guard, and what it cost.** `ReapplyIfCurrent` writes only while the run is still in
`u.State`; otherwise it writes nothing and says so, because a late report is a true statement
about the past rather than a fault. That makes §11's ordering a *precondition* of `Report`
rather than an expectation of it, which is the contract change: the previous doc comment claimed
`Report` was "correct for a caller that has not already written", and it cannot be, because such
a caller is indistinguishable from a stale one. Four tests in `internal/broker/local` relied on
that claim and now persist first, as §11 requires of the agent — and so did one caller that was
not a test: `Agent.report`, which reconciliation uses to mark a crashed run interrupted, leaned
on `Report` to do the persisting. It now writes local truth and then reports, which is the
ordering §11 always specified and the reason that caller was the one to notice. A report is still marked
reported when it is skipped: what a transport has seen is a fact about delivery, not about the
row, and leaving it unmarked would keep the update in `store.Unreported`'s replay set forever.

**What this says about the other flakes.** The instrumentation that solved this was added by the
commit that gave up on solving it, and it worked on the first failure it saw. An intermittent
test that has been rationalised as a flake is an unread bug report; the cheap move is not to
re-run it but to make its next failure explain itself.

### Amendment from saying what the project is

| # | Section | Change | Why |
|---|---|---|---|
| A47 | §1, §13.0, §13.2, §13.3 | **Docker and native are the two shipping executors, and native's target is every OS an operator runs — Linux and macOS today, Windows named as unimplemented. Tart is backlogged and nothing depends on it** | A positioning correction, and it is recorded because the documents had drifted into describing a narrower product than the one being built. §13.0 opened "Linux is not a choice: it is Docker", which was true when the native executor was written for macOS and is not true now — native builds and runs on Linux. The README had drifted further, opening on iOS. The thesis is owning the machines your CI runs on, whatever you build; an iOS release is the hardest case it has to pass, not its subject |

**What this settles about isolation, which phase 5 needs.** Docker isolates: a job reaches the
workspace, the caches it declared, and nothing else. Native does not, on any OS — a step runs as
the agent's user with everything that user can reach, and that is a property of running on the
host rather than a gap waiting on a VM. A42's §13.0 inversion was written as "Tart becomes the
floor" for a workflow containing third-party actions; with Tart backlogged that sentence has no
referent. It is replaced by: such a job requires an isolating executor, docker is the one, and
on native it is a per-machine opt-in that ships off (`[actions] allow_unisolated`). Refusing
outright is not available, because native is a first-class target rather than a stopgap.

**Windows native is a goal and is unimplemented.** A Windows host can run Docker jobs today; it
cannot run native ones. The executor is Unix-only by construction rather than by omission, and
the list is what a separate workstream has to answer:

- `internal/executor/native/proc_unix.go` is `//go:build unix`, and `proc_other.go` is a stub.
  The process-group contract §9 requires — SIGTERM, a grace, SIGKILL, to a step's whole tree —
  has no direct Windows equivalent; a job object is the usual answer.
- Every step runs `bash -lc` (§9, A33). Windows needs a shell decision that is not a
  translation: PowerShell and `cmd` differ from a login shell in what they inherit, and §9's
  "each step is a new process, the filesystem persists" has to survive whichever is chosen.
- `$LATEM_ENV` and the four GitHub files are appended to with shell redirection in every example
  and in §9's own. The channel is a file and survives; the idiom in the docs does not.
- Paths, the agent's own service installation (§23), and `doctor`'s machine checks are all
  written against Unix shapes.

None of that is on phase 5's path, and phase 5 does not wait for it.

### Amendment from shimming the action everything starts with

| # | Section | Change | Why |
|---|---|---|---|
| A48 | §9, §12, §13 | **`uses: actions/checkout` is satisfied by the checkout gate 10 already performed, needs no allowlisting, and is refused by name when it asks for something that checkout did not do.** A fetched action's own files are reachable through a new per-executor path, `latem.action_dir` | Almost every workflow opens with it, so a marketplace implementation that could not answer it would be a marketplace implementation nobody could use. And running the real one is not merely wasteful: it re-resolves the ref, which is a second answer in exactly the window INV-5's approval exists to close |

**The shim is asked before the allowlist**, and that ordering is the decision. Nothing is
fetched and nothing third-party executes, so there is no judgement for an operator to make —
whereas requiring `actions/checkout` to be allowlisted would fail every workflow on a machine
that had deliberately opted into no actions at all, for a step that does nothing.

*A53 supersedes this paragraph's `fetch-depth` answer and the next paragraph's `ref:` answer:
the workspace was never one commit, and a checkout may now move to a commit the policy admits.*

**What it will stand in for is enumerated, and everything else is refused by name.**
`persist-credentials` either way, because nothing is left in the workspace; `clean`, because
§12 gives every run a fresh clone; `fetch-depth: 1`, because one commit is what §12 checks
out; `submodules: false`; `path` at the root. The case that decides the shape is
`fetch-depth: 0`: it asks for full history, the workspace has one commit, and a build that
silently got a shallow tree fails later inside `git describe` or a version derived from tags —
a failure nobody traces back to a checkout step that appeared to succeed. Refusing it names
the input.

**`ref:` gets its own answer**, because the honest one differs. A checkout at a ref other than
the one the run named would resolve it a second time, which is the window INV-5 closes, so the
fix is to name the ref when the run starts — `latem run <repo> <job> --ref <ref>` — rather
than to re-check-out inside it. This repository's own `release.yml` is the worked example: it
passes `ref: ${{ github.event.inputs.ref || github.ref }}`, and the refusal says what that is
here.

**`github.action_path` becomes late for a fetched action.** A local action's path is relative
to the workspace, which is where a step starts, so it stays a literal. A fetched action lives
in a cache that is at one absolute path on the host and another inside a container — and which
of those applies is not known until a runner is chosen at gate 13, after the job was compiled
at gate 11. So it resolves at step time against `latem.action_dir`, an agent-owned context
filled from the executor's own answer, through the late-binding machinery A44 already built.
The docker executor bind-mounts the cache read-only, because a fetched action is shared between
runs and keyed on the commit it came from: a step that could write there would be editing what
every later run believes that commit contains.

**Still refused, by name:** a JavaScript action, which waits on the runtime question and on
phase 6; and a fetched composite action's own `uses: ./path`, which is relative to *its*
repository rather than to the checkout and needs a loader rooted at the fetched tree.

### Amendment from phase 6: the cache and artifact services, as shims

| # | Section | Change | Why |
|---|---|---|---|
| A49 | §14, §17, A42 | **`actions/cache` compiles into a mounted cache and `upload-artifact`/`download-artifact` into a step the run loop performs itself. GitHub's cache and artifact services are not implemented** | Phase 6 was scheduled as "the cache and artifact services" and was built as two shims instead, because the services cost more than the protocol: GitHub's current actions speak an RPC API at `ACTIONS_RESULTS_URL`, upload to a signed blob-storage URL it hands back, and authenticate with a runtime token the client decodes — and a container cannot reach the host's loopback, where INV-1 permits a listener, without either binding a non-loopback interface (INV-1) or host networking (the isolation phase 5 relies on). Both protocols also changed within the last two years with the old versions switched off. §14 already said caches are mounted rather than archived; the shim takes it at its word |

**The cache.** The `path:` becomes a cache declaration mounted for the whole job, named from
the path alone so that every job on a runner caching `~/.npm` shares one mount — §14.1's own
reasoning. `actions/cache/restore` and `/save` are the same shim. `cache-hit` is `'false'`,
substituted at compile time through A44's output machinery, so a condition gated on it is
answered at admission; `false` is the safe answer, because the install it gates runs fast
against a warm mount where `true` would let a stale mount skip needed work.

The semantic difference is recorded rather than hidden: a keyed cache replaces, a mount
accumulates. `key` and `restore-keys` change nothing about what is mounted — `runner.os` in a
key is free, since §14 scopes per runner, and a lockfile hash is the part whose meaning
changes. For content-addressed stores accumulating is what was wanted. Refused at compile
time, naming the line: a path inside the workspace (it would shadow the checkout), a pattern,
an exclusion, an environment variable, a path only known once the job is running, and
`fail-on-cache-miss` or `lookup-only`, which ask for exact-key semantics a mount cannot give.

**Artifacts.** A registry step may be an `ArtifactStep`, exclusive with a command and a
container, performed by the run loop rather than an executor — both ends of the copy are host
paths the agent owns, and a container reaching the artifact store would cross the boundary §17
keeps. It is a step rather than an end-of-job declaration because its `if:` decides whether it
happens. A literal naming a directory is collected recursively, decided at collection time
since at compile time it usually does not exist yet; this does not contradict A30, which
refuses a bare directory only because the author's intent is unknowable, whereas
upload-artifact's documentation defines it. Hidden files are excluded unless
`include-hidden-files` is set, matching upload-artifact v4.4's default — §17's globs match a
leading dot, so the default has to be written down. Download restores within the run; another
run's artifacts, and a selection across a matrix or job graph (N2), are refused by name.

**What this does to JavaScript actions.** Actions such as `setup-node` with `cache: npm`, and
`setup-go`, call the cache service themselves rather than through a `uses:` the compiler can
see, so no shim reaches them. The expectation — to be verified against the toolkit's source
when JavaScript actions are built — is that the toolkit finds no service configured and skips
caching with a warning rather than failing, in which case a latem mount on the same directory
does the job. The services remain possible later, under the same action names, if a workflow
needs exact-key semantics; native could have them cheaply on loopback, and docker would need a
relay inside the container's network namespace.

### Amendment from running a workflow the way GitHub runs it

| # | Section | Change | Why |
|---|---|---|---|
| A50 | §9, §15, A42, A47 | **A step compiled from a workflow runs under GitHub's contract rather than §9's: GitHub's shells, GitHub's environment variables, a per-run temporary directory, the repository as `owner/name`, `defaults.run.working-directory`, the `env` context, a 360-minute default, step `continue-on-error`, `runs-on` aliases, and `${{ secrets.* }}` and `${{ vars.* }}` resolved on the machine. `.latem/jobs.yaml` is unchanged** | A42 made a workflow file a registry and then ran its steps the way §9 runs a jobs.yaml step. The two contracts differ in places a workflow depends on without saying so. The one that decided this amendment: §9 hands `run` to `bash -c` (`-lc` natively), and GitHub hands it to `bash -e`, so a multi-line step whose middle line fails *succeeds* on latem and fails on GitHub: `bun test` followed by `bun run lint` in one `run:` reports whatever lint reports. Surveying the workflows of the first fleet this is meant to carry (79 files, 237 jobs) found the rest: `RUNNER_TEMP` read 96 times and never set, `defaults.run.working-directory` in 32 jobs and ignored, `${{ env.X }}` evaluating to "" although the job declares X, `github.repository` naming the config key rather than the repository, and `${{ secrets.X }}` in 46 files with no way for a workflow job to receive a secret at all |

**Shells.** A compiled step carries one of GitHub's three shells, and the executor builds the
argv from it: no `shell:` is `bash -e`, `shell: bash` is `bash --noprofile --norc -eo pipefail`,
and `shell: sh` is `sh -e`. `run` is still the last element of the argv, whole (INV-3). None of
them is a login shell, which is GitHub's behaviour and a departure from §13.3's `bash -lc`: on
the native executor a workflow step sees the agent's own environment — the service's PATH,
which `latem service install` writes with Homebrew's prefix in it — and not the operator's
profile. A step that needs a tool the profile would have put on PATH gets it the way it would
on GitHub, from a setup action or `$GITHUB_PATH`. A jobs.yaml step keeps `bash -lc`; §9's
contract for it is unchanged.

**The environment.** Every executor sets, beside the four `GITHUB_*` file paths it already
sets, `GITHUB_WORKSPACE` (the workspace as the step sees it) and `RUNNER_TEMP` (a directory per
run, emptied with the run, outside the workspace so that it never reaches `git status` or a
collected artifact). `runner.temp` reads the same directory. The run adds, for a workflow job
only: `CI` and `GITHUB_ACTIONS` set to `true`; `GITHUB_REPOSITORY`, `GITHUB_REPOSITORY_OWNER`,
`GITHUB_SHA`, `GITHUB_REF`, `GITHUB_REF_NAME`, `GITHUB_REF_TYPE`, `GITHUB_EVENT_NAME`,
`GITHUB_ACTOR`, `GITHUB_JOB`, `GITHUB_WORKFLOW`, `GITHUB_RUN_ID`, `GITHUB_RUN_NUMBER`,
`GITHUB_RUN_ATTEMPT`, `GITHUB_SERVER_URL`, `GITHUB_API_URL`, `GITHUB_GRAPHQL_URL`; and
`RUNNER_OS`, `RUNNER_ARCH` and `RUNNER_NAME`, from the runner as `runner.*` already is and in
the same spelling (`Linux`, `macOS`, `X64`, `ARM64`).
`GITHUB_ACTIONS=true` is a statement about the contract, not about the host: workflows and the
tools they call test it to decide whether they are in CI, and a workflow adopted onto latem is.
The agent's own `LATEM_*` names still win over all of these.

**The repository.** `github.repository` and `GITHUB_REPOSITORY` are `owner/name`. They come from
`[repos.<key>] github`, when set, and otherwise from the repository URL when it names a GitHub
host; a URL that names neither (a local path) falls back to the config key, as before, and the
run log says so. The config key remains what `latem run` takes.

**Defaults, `env`, timeouts.** `defaults.run.working-directory` and `defaults.run.shell` apply
at workflow and job level, a step's own setting winning. The `env` context holds the workflow's
and job's `env:` while the job compiles and adds the step's own for that step, which is what
GitHub evaluates `${{ env.X }}` against. A workflow job with no `timeout-minutes` gets GitHub's
360 minutes rather than §9's 30. A step with `continue-on-error: true` that fails lets the job
carry on: its `outcome` is `failure`, its `conclusion` `success`, and `failure()` in a later
step stays false, as on GitHub. `continue-on-error` on a job, and `if:` on a job, remain refused
here: both are about the job's place in a workflow run, which arrives with workflow runs
(they are N2's business, not this amendment's).

**`runs-on`.** A label passes through `[label_aliases]` before it is matched, each alias
replaced by the labels it names. GitHub's hosted labels map by default — `ubuntu-latest` and
`ubuntu-<version>` to `linux`, `macos-latest` and `macos-<version>` to `macos` — and a
`[label_aliases]` entry overrides or adds to that, which is where a vendor's labels such as
`blacksmith-4vcpu-ubuntu-2404` go. An alias may not name another alias. A `windows-*` label is
refused by name, since no runner can carry it (A47).

**Secrets and variables.** `${{ secrets.X }}` compiles into a late binding to the *name* X and
adds X to the job's secrets, so the value is resolved by §15's chain and registered with the
redactor before the first step, exactly as for a jobs.yaml job, and the compiled registry
holds the name and never the value — which is what A42's refusal protected. The binding is
evaluated at the step, so a value reaches a step only as an environment variable (A42's rule)
and is never written into `run`. A secret that resolves nowhere evaluates to the empty string
and the run log names it, which is GitHub's behaviour and what a workflow testing
`secrets.X != ''` relies on; §15's refusal of an unresolvable name still applies to jobs.yaml.
Resolution is scoped: a job naming an `environment` looks for `<repo>__<environment>__X`, then
`<repo>__X`, then `X`; any other job for `<repo>__X`, then `X` — so two repositories on one
machine can each have their own `CLOUDFLARE_API_TOKEN`. Two underscores, not a slash, because
the scoped name has to work as an environment variable and a `secrets.env` key as well as a
Keychain account; a character a name cannot hold becomes an underscore. A workflow job's
secrets are not put in the run's environment the way a jobs.yaml job's are: each reaches only
the step whose expression names it, which is GitHub's behaviour and keeps a credential away
from steps — and third-party actions — that did not ask for it. `${{ vars.X }}` reads `[repos.<key>.vars]`,
overridden by `[repos.<key>.environments.<environment>.vars]`; variables are not secrets, are
answered at admission, and may appear in the compiled registry. *A96: with `[secrets] openvault =
true`, OpenVault's variable entries come first in each scope.* `GITHUB_TOKEN` is neither: it
arrives with workflow runs and the GitHub App, and until then `secrets.GITHUB_TOKEN` resolves
like any other name.

**What still is not GitHub's.** `permissions:` and `concurrency:` are parsed and not acted on;
the run log now says so for each rather than dropping them silently. An event payload and
`GITHUB_EVENT_PATH` (a made-up payload would mislead the actions that read it), `GITHUB_TOKEN`,
`needs`, matrices and reusable workflows wait for workflow runs.

### Amendment from running JavaScript actions

| # | Section | Change | Why |
|---|---|---|---|
| A51 | §9, §13, §14, A42, A48 | **A `runs.using: node*` action runs. Its `main`, and its `pre` and `post` when it has them, compile into ordinary steps whose `run` latem writes and whose inputs, paths and state arrive as environment variables; a persistent tool cache is the executor's, exported as `RUNNER_TOOL_CACHE`** | `oven-sh/setup-bun` is in 164 of the surveyed fleet's 237 jobs, and with `setup-node`, `wrangler-action` and `paths-filter` it is most of why A50's workflows still could not run unedited. A42 put JavaScript actions in phase 5, which shipped composite actions, the gate and the fetch without them; the remaining question was the runtime, and the answer is that there is nothing to build — the action is a file and `node` is a program, and both are already reachable from a step |

**One step per entry point.** `main` becomes a step that keeps the `uses:` step's id, name and
condition, so `steps.<id>.outputs` reads what the action wrote to `$GITHUB_OUTPUT` with nothing
declared — as on GitHub, where a JavaScript action's outputs need no `value:`. Its `run` is
latem's and constant, `exec node "$GHA_ACTION_DIR/$GHA_ACTION_ENTRY"`; the action's directory
and entry file are environment values, so INV-3 is untouched by what an action's metadata
says. The directory is a fetched action's late `latem.action_dir` path (A42 phase 5) or a
local action's path in the workspace, and `GITHUB_ACTION_PATH`, `GITHUB_ACTION_REPOSITORY` and
`GITHUB_ACTION_REF` are set beside it. `node` is the one on the step's PATH: the image's in a
container, the service's natively. The runtime's major version is not enforced; an action
built for node20 runs on a newer one, as GitHub itself now runs them.

**Inputs.** Each declared input, and each `with:` key, reaches the step as `INPUT_<NAME>` —
upper-cased with spaces made underscores and hyphens kept, which is GitHub's spelling and what
`@actions/core` reads. That is the one environment key a step may carry that is not an
identifier; the registry accepts `INPUT_` followed by letters, digits, `_`, `.` and `-`. A
default is an expression like any other value, so a secret or a step output in one is late
(A50). An undeclared `with:` key is passed and noted, as GitHub warns and passes it.

**`pre` and `post`.** `pre` runs at the start of the job, in the order of the steps that
declared it, under `pre-if` (default `always()`) and the step's own condition. `post` runs at
the end, in reverse order, under `post-if` (default `always()`) and only if the main step ran —
its outcome is not `skipped` — which is when GitHub registers a post step at all. State is
GitHub's: a step writes `name=value` to `$GITHUB_STATE`, a fifth file beside the four, and every
later step of the same use of the action receives it as `STATE_name`.

**The tool cache.** `setup-node`, `setup-python` and their kind install into `$RUNNER_TOOL_CACHE`
and expect to find the result there next time. It is a directory per runner that outlives
runs: on the native executor a directory under the agent's own state, in a container a named
volume `latem-toolcache-<runner>` mounted at `/opt/hostedtoolcache`, GitHub's path (since A109,
one such volume per image, filled by latem; since A130, one for each group of jobs that share
their caches, so `latem-toolcache.branches-<runner>-<digest>-<image>`). Two runs on
one runner writing the same tool rely on the toolkit's own extract-then-mark-complete; a runner
at concurrency 1, which is every native runner, never has two. `AGENT_TOOLSDIRECTORY` names
the same directory, for the actions that read that instead.

**Policy is unchanged and now matters.** An action is fetched only when `[actions] allowed`
names it. A tag is accepted only with `require_pinned = false`, and the commit it resolved to
is written to the run log, so a moved tag is visible after the fact. A job that runs one needs
an isolating runner unless `allow_unisolated = true` — which a Mac running native Apple builds
will set, deciding that the owners in `allowed` are trusted with the agent's user.

### Amendment from running workflow runs

| # | Section | Change | Why |
|---|---|---|---|
| A52 | §1 N2, §5 INV-2 and G5, §7, §11, §12, A42 | **A GitHub event becomes a workflow run: the machine plans it from its own disk, the control plane schedules the plan's jobs across machines, and each job is one run on one machine, as before. The inbound command set grows to `plan`, `run` and `cancel`; `run` gains the event, its job's needs, and a GitHub installation token minted by the control plane. Protocol 2.0** | A42 made a workflow a registry and ran one of its jobs at a time, chosen by name. In the fleet this is for, 130 of 237 jobs use `needs:`, 87 an `if:` on the job, 25 files gate merges on pull-request checks, 20 use `GITHUB_TOKEN`, and every template repository has a job named `web` in three files — so "a job, by name" is ambiguous before it is anything else. N2's "fan-out is a v2 concern" is that concern arriving |

**The model.** An event (push, pull request, release, repository dispatch, or a dispatch or
schedule the control plane makes) produces zero or more workflow runs — one per workflow whose
`on:` it matches — and each workflow run is a graph of jobs. Every job is still exactly one
run on exactly one machine (N2 holds per job); a workflow run spans as many machines as its
jobs land on. A machine never coordinates with another: everything between jobs goes through
the control plane, outbound, as everything already does (INV-1).

**Planning is the machine's (INV-5).** The control plane holds no workflow definitions and does
not parse workflow files. It sends a `plan` command to one machine that has the repository;
that machine fetches, checks the event's commit out of its own mirror, reads
`.github/workflows` there, and answers with a plan: for each workflow the event triggers, its
file, name, evaluated `run-name`, evaluated `concurrency`, and its jobs — each a key, a display
name, `needs`, `runs-on` after aliases (A50), environment, `permissions`, job-level
`concurrency`, `continue-on-error` and `timeout-minutes`. Structure and names, never steps.
Triggering is evaluated as GitHub evaluates it: the event's name and, for pull requests,
`types` (default opened, synchronize, reopened); `branches`/`branches-ignore`, `tags`/
`tags-ignore`; `paths`/`paths-ignore` against the event's diff, computed in the mirror — a push's `before`
against its commit, or the commit against its first parent for a new branch, and a pull
request's merge commit against its first parent, which is the base branch's tip;
`workflow_dispatch` inputs validated against their declarations. A workflow that cannot be
parsed is in the plan as an error, so it becomes a failed check rather than a silent absence.
One parser, Go's, serves planning and execution, so the plan and the job that runs cannot
disagree about what the file says.

**Scheduling is the control plane's.** It keeps the workflow run and dispatches a job when every
job it needs has finished, to a machine that is online, has the repository, and advertises a
runner whose labels cover the job's. A job no online machine can take stays queued and says
which labels it is waiting for. Workflow- and job-level `concurrency` is enforced here, with
`cancel-in-progress` cancelling the older run, because no single machine sees both. Machines
advertise their repositories in their heartbeat — each one's config key beside its `owner/name`
(A50's `github`) — which is how an installation's repository finds its machines, and which key
to name it by in `plan` and `run`.

**`run` in 2.0.** Beside `id`, `repo`, `job`, `ref`, `inputs` and `origin`, a run of a workflow job
carries: `workflow`, the file, constrained to `.github/workflows/<name>.y(a)ml`; `sha`, the
commit to build, which must be reachable from `ref` — the run builds what the event named, not
whatever the branch says by the time the job starts; `event`, the event's name, action, refs,
pull-request number and payload (capped, and data: it reaches a step only as an environment
value or through `GITHUB_EVENT_PATH`, A42's rule); `needs`, each needed job's result and outputs;
`workflow_run_id`, `run_number` and `run_attempt`, the workflow run's, shared by its jobs, which
`github.run_id`, `github.run_number` and `GITHUB_RUN_NUMBER` now read ($LATEM_BUILD_NUMBER keeps
the machine's own, A36); and `token`. These fields are all set or all absent.
Still no field can express a command, an image, an executor, a timeout or a label: the job is
compiled from the agent's disk at `sha`, as every job is.

**A job's place in the run.** The job's `if:` is evaluated on the machine as the run starts, with
`needs` and the event in scope; false ends the run in a new terminal state, `skipped`, which
is neither success nor failure, as on GitHub. The job's `outputs:` are evaluated as it ends and
reported in its final update; an output containing a value the redactor holds is dropped and
named in the log, as GitHub drops one carrying a secret. `continue-on-error` on a job is the
control plane's to honour, in the workflow run's conclusion. A job whose needs did not all
succeed is skipped by the control plane without asking a machine — GitHub's implicit
`success()` — unless its `if:` calls a status function (`always()`, `failure()`,
`cancelled()`, `success()`), which the plan reports per job; then the machine evaluates it.
A plan's own expressions — `run-name`, `concurrency`, a job's `name` and `environment` — read
`github`, `inputs` and `vars` only; `github.run_id`, `run_number` and `job` are not known yet
and are refused by name rather than read as empty, since a concurrency group that silently
lost its run id would put every run in one group. GitHub stops matching `paths` after 300
changed files; the planner does not.

**Checks.** The control plane creates a check run per job when the plan arrives — queued — and
moves it with the job: in progress, then completed as success, failure, cancelled, timed out
or skipped. Its name is the job's display name, which is what branch protection already
requires, so cutting a repository over changes which app reports the check and not what it is
called. Its details link to the run on app.latem.dev.

**`GITHUB_TOKEN`, and the narrowing of G5 and §12.** The GitHub App's key is the control plane's
(the operator's decision for this fleet). It mints an installation token per job, scoped to
the repository and to the job's `permissions` (the workflow's when the job has none, GitHub's
restricted default when neither does), and sends it in `run.token`. §12 said the agent never
receives a credential and G5 that it is safe to point at an untrusted control plane; both are
narrowed, deliberately and only this far: the agent may receive one short-lived token for one
job. It is held in memory only — stripped from the run request before the request is made
durable, registered with the redactor before the first step — and offered to the job as
`secrets.GITHUB_TOKEN` and `github.token`, and to the checkout as its credential. A control
plane that turns hostile can mint tokens with the app's permissions, which it can do with or
without latem; it still cannot make a machine run anything not in the repository at the
commit, nor read a secret the machine holds (INV-4 is unchanged). A token is valid for an hour;
a job that outlives it is on its own until refresh exists. An event whose sender is the app
itself is ignored on arrival, which is GitHub's rule that a push made with `GITHUB_TOKEN`
triggers nothing, and what the fleet's version-stamp jobs rely on.

**INV-2 in 2.0.** The inbound set is `plan`, `run`, `cancel`, and no more. `plan` carries an id, a
repository key, the commit and the event: names and data. Nothing inbound can name a path
other than a workflow file, and that only by pattern.

**What 2.0 costs.** Strict decoding at both ends (PROTOCOL.md §2.3) means a 1.0 agent refuses a
2.0 frame, loudly; the control plane speaks the version the agent sends at the handshake, so a
machine is upgraded before it is pointed at workflow runs, and a 1.0 agent keeps working for
the hooks it has.

**Not in this amendment.** Matrices, reusable workflows and `schedule` (the planner reports them
as unsupported in the plan, by name); artifacts across machines; reviewer approval on an
environment. Each has a place in this model — a matrix leg is a job key, a called workflow's
jobs are planned into the caller's graph, a schedule is a cron the plan of the default branch
reports — and each arrives as its own amendment.

### Amendment from deploying with a workflow

| # | Section | Change | Why |
|---|---|---|---|
| A53 | §5 INV-5, §9, §12, §13, A48, A52 | **`uses: actions/checkout` is a step the agent performs. `ref:` moves the job's working tree — never its definition — to another commit of the same repository, resolved as the step runs against a freshly fetched mirror, and only to a commit the repository's policy already admits. `fetch-depth` and `fetch-tags` are satisfied by §12's clone, which was always complete. The job's token is the checkout's credential for the rest of the job, kept outside the workspace, unless `persist-credentials: false`. `executor.Env` gains `PutTemp`** | The fleet's deploy workflows stamp a version in one job — `checkout` with `token:`, `git commit`, `git push` — and deploy it in the next, which checks out `ref: main` to get the commit the first one pushed. Production rolls back with `ref: ${{ inputs.ref \|\| 'main' }}`. A48 refused all three, so no deploy workflow ran unedited. Its reason for refusing `fetch-depth: 0`, "the workspace has one commit", was never true: `git clone --local` hard-links the mirror's whole object store and copies every branch and tag |

**What still comes from the pinned commit.** Everything gate 11 compiles: the job, its steps,
its expressions, its local actions' metadata. `github.sha`, `GITHUB_SHA` and `LATEM_SHA` stay
the run's commit, which is also what GitHub does. A checkout changes only what is on disk, so
two things now differ from the commit the run names, and both are stated rather than left to be
discovered: a `run: ./script` reads the checked-out tree, and so do a local action's files,
whose metadata was compiled from the run's commit.

**Which commits a checkout may reach.** The pinned commit, or a commit reachable from the tip of
a ref the repository's `allowed_refs` admits, in the mirror as just fetched. Reachability rather
than a name match is what lets the deploy workflows through — `needs.bump.outputs.sha` is a
commit on `main`, and a rollback tag is a tag whose commit is on `main` — and it is what keeps
INV-5's meaning: a checkout target's code runs with the job's secrets (`bun install`,
`convex deploy`), so it may only be code the policy already trusts. Anything else fails the step
with `E_STEP`. It does not park: there is no `running → awaiting_approval` edge, and an approval
names only the run's own commit. `repository:` is accepted when it is the run's own repository;
any other is refused.

**Resolved as the step runs.** `ref:` is evaluated in the step's scope, so admission-time values
(`inputs`, `needs`, `github`) and late ones (`steps.*`) both work. The mirror is fetched first,
because `ref: main` exists to see a commit an earlier job of the same run pushed. A full hex
value is a commit; anything else is normalized as gate 7 normalizes a run's ref, ambiguity
included. A branch is checked out as a local branch at that commit with `origin/<branch>` and
an upstream set, so a bare `git push` works, as after GitHub's checkout; a tag or a commit
detaches. Gate 10's own checkout is unchanged: a job without a checkout step still starts
detached at the pinned commit.

**What is recorded.** The run log names the ref as written, the ref it normalized to, the commit
checked out, the run's commit beside it, and the policy ref whose history admitted it. A run is
reproducible from its commit and the commits its log names.

**Where it runs.** The agent runs git only in the mirror, which it owns: the ref's resolution,
the reachability question, and the pack below. Everything that touches the workspace's `.git`
runs in the job's environment as the step's own process — fixed text, `sh -e`, handed the commit,
the branch, and the paths of the pack and the credential file through its environment (INV-3).
Every earlier step can rewrite the workspace's `.git`, through docker's bind mount as much as
natively, and a git the agent ran there on the host would execute what it found: a hook, an
fsmonitor, a filter driver, a `url.insteadOf` that turns the mirror's path into an ssh command.
That is a container step running code as the agent. Run as the step, the same git is the job
acting on itself, which it always could. The environment therefore needs git, as GitHub's
checkout needs it in a container job.

**History.** Nothing is built. The workspace already holds every object, branch and tag the
mirror had when gate 10 cloned it. For a commit the mirror has fetched since — the one an
earlier job pushed — the agent packs, in the mirror, the objects that commit's history holds and
the run's commit's does not, hands the pack over through `PutTemp`, and the switch indexes it
before it checks out: no credential, no network, and refused past 256 MB, because a checkout is
not a second clone. `fetch-depth` of any value and `fetch-tags` are accepted and answered by
that. A tool that runs `git fetch --unshallow` fails, as it does on GitHub with
`fetch-depth: 0`.

**The credential.** A52 offered the job's token "to the checkout as its credential"; this is
where it is taken. Unless `persist-credentials: false`, the token — the job's, or `token:`'s
value, which must be an expression; a literal token in a workflow is refused — is written as
an `http.https://github.com/.extraheader` into a file in the job's temp directory through
`executor.Env.PutTemp`, and the workspace's `.git/config` only includes that file. So the token
is never in the workspace (an upload of `.` cannot carry it), never in a step's environment
(A50's rule), and never in a git argv (`ps`, and `gitError`, which quotes argv); it is gone when
the environment is closed or reaped. The token and its base64 form are registered with the
redactor before the file is written. This narrows §12's "the agent never receives, stores, or
forwards git credentials" by exactly this much: a job token, for one job, used by that job's
own git. Any later step of the job can use it, third-party actions included — GitHub's exposure,
taken on purpose so the fleet's workflows run unedited.

**The push goes out as the App.** latem-cloud ignores an event whose sender is the App itself
(A52), which is what keeps a version-stamp push from triggering the workflow that made it. On
the native executor the operator's `~/.gitconfig` could route a push elsewhere — an SSH
`insteadOf`, a keychain credential helper — and send it as a person, which would re-trigger the
workflow on every push. So `origin` and `remote.origin.pushurl` are set to
`https://github.com/<repository>.git`, a self-mapping `url.<that>.insteadOf` outranks the
operator's prefix, the credential helpers are emptied for the workspace, and the step fails —
taking the credential's include back out — if `git remote get-url --push origin` then answers
anything else. An operator rule for the very same URL, read first, wins a tie, which is why the
check is there.

**Still refused, by name.** Another repository; `submodules` and `lfs` other than false (§12
already handles both for the run's own commit); `sparse-checkout`, `filter`, and the `ssh-*`
inputs. A48's other answers stand.

*A83 supersedes this paragraph's `sparse-checkout` answer: a checkout takes it, and
`sparse-checkout-cone-mode`.*

### Amendment from planning a matrix

| # | Section | Change | Why |
|---|---|---|---|
| A55 | §5 INV-2 and INV-5, A42, A52 | **`strategy.matrix` is planned. The machine expands a matrix into legs, by GitHub's rules, and each leg is a planned job: the job's key, its own name, labels, environment and concurrency, and its matrix values. The control plane schedules legs as jobs, and a job that needs a matrix waits for every leg. `run` gains `matrix`, which the machine accepts only if it is one of the legs it expands from the pinned commit. `runs-on` may be an expression the plan answers. Protocol 2.1** | A52 left matrices out, and the planner has reported them as unsupported since. Nine jobs in the fleet are matrices — latem's own `check` among them, one job on Linux and macOS through `runs-on: ${{ matrix.os }}` — and a matrix job cannot be run at all, because its name, its runs-on and its environment all read the matrix: there is no un-expanded version of it to run |

**Expansion.** GitHub's, in its order. The matrix's keys, as written, are the dimensions; their
cross product, first key outermost, is the base. `exclude` is applied first: an entry removes
every combination whose values match all of the entry's keys. `include` is applied next, in
order: an entry extends each combination whose original values it matches — adding its other
keys, which may overwrite a value an earlier `include` added and never an original one — and an
entry that matches no combination is a combination of its own. A value may be an expression,
and so may the whole matrix, `include` or `exclude`, if the plan's scope answers it (`github`,
`inputs`, `vars`); one that reads `needs` — a matrix computed by an earlier job — is not planned
yet, and says so. A dimension with no values, a matrix with no combinations, and more than 256
legs are the workflow's errors, as on GitHub. Equality is a value's: `14` is not `"14"`.

**Key order is the file's.** The parser reads YAML into maps, which forgets order, and a leg's
name and position depend on it: `{os: [a], node: [1]}` is `build (a, 1)` on GitHub, and branch
protection names checks by that string. So the order of a matrix's keys, and of each `include`
entry's, is read from the file itself.

**A leg.** The job's key; its name — the job's `name:` evaluated with the leg's matrix, or the
key, followed by ` (v1, v2, …)`, the leg's values in key order, unless the name reads `matrix`;
and its labels, environment, concurrency, `continue-on-error` and `timeout-minutes`, each
evaluated with the leg's matrix. `runs-on` may therefore be an expression, here and in a job
without a matrix, if the plan's scope answers it; a label it yields is checked as a written one
is. A leg carries its values as `matrix`, and `strategy`: its index, the number of legs,
`fail-fast` (default true) and `max-parallel` (default unbounded). The job's `if:` cannot read
`matrix`, as on GitHub: it is answered once, for every leg.

**Scheduling is the control plane's.** Legs are jobs. A job that needs a matrix waits for every
leg; `needs.<key>.result` is `failure` if a leg failed, else `cancelled` if one was cancelled,
else `skipped` if every leg was skipped, else `success`; `needs.<key>.outputs` are the legs'
outputs merged in the order the legs ended, last writer winning, as GitHub documents.
`fail-fast` cancels a failed leg's queued and running siblings, unless the failed leg continues
on error. `max-parallel` caps how many legs run at once.

**A leg is the file's, not the control plane's.** `run.matrix` is data, as every inbound field is
(INV-2): it reaches a step only through an expression, which A42 binds to an environment
variable. And the machine does not take a leg on trust. Compiling a matrix job, it expands the
matrix itself, from the pinned commit (INV-5), and requires the run's values to be exactly one
of the legs — so a control plane cannot invent a leg the file does not declare, and cannot use
one to reach a runner the file does not name. That expansion is also where `strategy.job-index`
and `strategy.job-total` come from. A matrix job run without a leg, or a leg sent for a job with
no matrix, is `E_BAD_REGISTRY`.

**Protocol 2.1.** `run.matrix` and the plan's `jobs[].matrix` and `jobs[].strategy` are
additive, and §2.3's strictness makes every additive change a refusal at the other end: a 2.0
agent refuses a run carrying `matrix`, and a control plane that does not know the plan's new
fields refuses the plan. So the control plane is upgraded first, and sends a leg only to a
machine whose frames say 2.1 or later.

### Amendment from making a machine easy to adopt

| # | Section | Change | Why |
|---|---|---|---|
| A54 | §8, §15, §19, §23 | **Onboarding is commands, not hand-written TOML. `latem service reload` and a wired SIGHUP make a config edit take effect without a restart, and the list of what reloads is narrowed to what the agent actually re-reads** | Bringing the first real machine onto Path B took a hand-written `config.toml` (repo URLs, `refs/pull/*/merge`, `[label_aliases]` for Blacksmith labels, an `[actions]` allowlist), a machine token pasted into `register`, and a restart after every edit, because SIGHUP was documented and nothing handled it. Go's default action for an unhandled SIGHUP is to exit, so the documented way to reload was a way to stop the machine |

**Reload.** `latem agent` handles SIGHUP. The agent re-reads `config.toml` through
`config.Reloader`; a file that does not load is refused and the agent keeps the config it had,
because an operator mid-edit is not a reason to kill builds in flight. What a reload applies is
what the agent reads afresh: the repo allowlist with each repo's refs, vars and environments,
`[label_aliases]`, `[actions]`, and `log_retention`. It reaches the next admission, the next
plan, and the next heartbeat's advertised repositories; a run already admitted keeps what it was
admitted under. Everything consumed once at startup is restart-only and reported as such:
`[[runner]]`, `[machine] id`, `agent.work_dir`, `metrics_addr`, `[broker.local]`, and — new in
this amendment, because no reload ever reached them and §8 said they reloaded — `[broker.remote]`,
`[secrets]`, `queue_ttl`, `remote_logs`, `shutdown_grace` and `auto_update`. Rotating the machine
token's contents still needs nothing: the remote broker re-reads its file on every dial.

`latem service reload` checks the file first and sends nothing if it does not load. It signals
only the process holding the config directory's flock — the kernel's word that it is the agent,
which a pid file alone cannot give — and only when that process has written
`~/.latem/agent.reload` naming itself. The agent writes that file when it has started and after
every reload, with the reload count, the error if it refused one, and the changes it deferred;
the command waits for the count to move and prints the outcome. An agent built before this
amendment writes no such file, and is not signalled: SIGHUP would stop it.

**No repos is a legal config.** It is the state `latem setup` leaves a machine in — registered,
serving, and rejecting every run — until `latem repo add` gives it one; the loader used to
refuse it, which meant the agent could not start until a repo was written by hand. `latem
doctor` warns about it and names the fix.

**`latem repo add <owner/name>`** writes `[repos.<key>]` — the key is the repository's name,
lowercased into §8's key characters, or `--key` — with `url = "https://github.com/<owner>/<name>.git"`
and `allowed_refs` set to the repository's default branch (as `git ls-remote --symref` names it),
`refs/pull/*/merge` and, since A129, `refs/pull/*/head`. It first runs that `ls-remote` in the agent's git environment: prompting
off, the git state variables dropped as `internal/source` drops them, and no `SSH_AUTH_SOCK`,
since a service does not inherit one. A repository that answers only with the operator's ssh
agent is refused with that diagnosis, as `doctor`'s repo check gives it; `--no-verify` skips the
probe. `repo remove` deletes the table and its `vars` and `environments` subtables. Both edit the
file as text — the table found by its header, everything else byte for byte — and refuse an edit
whose result would not load when the original did, then ask the running agent to reload.

**`latem secrets set|list|rm [--repo R] [--env E] NAME`** stores a value under
`secrets.ScopedName(NAME, R[, E])` — exactly the name a workflow job's lookup tries first for that
scope, so the command cannot file a value under a name no run reads. The value comes from stdin
(a one-line value loses the one trailing newline `echo` adds; a multi-line value is kept as it is)
or from a prompt with echo off, and the command takes no argument that could carry it. On macOS it
goes to the Keychain through `security -i`, which reads `add-generic-password -U -s latem -a <name>
-X <hex>` from stdin: the value is never in a process's argv, and hex carries a PEM's newlines
without quoting. `security -i` runs at most 4095 bytes of a line and the rest as a command of its
own — a truncated value written over the good one, and the remainder echoed as an unknown command
— so a value whose line would pass 4000 bytes (about 1,950 bytes of value) is refused with
`--store file` named, and a run of hex in anything security prints is elided before it is shown.
The prompt reads with canonical mode off as well as echo, because the terminal's line discipline
holds 1,024 bytes of a line on macOS and drops the rest. Two `[repos.*]` keys that fold to the same
scoped prefix — `my-app` and `my_app` are both `my_app__` — would each read the other's secrets, so
the config that has both does not load. Elsewhere, and with `--store file`, it is a line of `secrets.env` in the double
quoting the file provider reads back exactly, every other line kept, written through a 0600
temporary and a rename; a file that does not parse is refused rather than rewritten. `list` reads
names only — the Keychain's from `security dump-keychain` without `-d`, the file's from its keys,
and `[secrets.commands]` from config — and decodes each back into its scope. `set` warns when
`secrets.env` holds the same name, because the file is read before the Keychain.

**`latem vars set|list|rm --repo R [--env E] NAME [VALUE]`** edits `[repos.R.vars]` or
`[repos.R.environments.E.vars]` as text, creating the table beside its repository, and reloads.

**`latem workflows check [path]`** runs `workflow.PlanEvent` over `os.DirFS`-style access to a
local checkout — through an `os.Root`, as the agent reads a workspace — for a push to the
default branch (the repo's first plain `allowed_refs` entry, or `--branch`), a pull request into
it, and a `workflow_dispatch` of every file declaring one, with each required input that has no
default given its first option, `false`, `0` or a placeholder. A paths filter is matched against
every file in the checkout. Each planned job is then compiled with `CompileWith` as a workflow
run's job, its `if:` blanked — the question is whether this machine could run it, not whether
this event would — with every need succeeded and the machine's `[label_aliases]` and vars. Remote
actions are compiled against a permissive policy and an offline fetcher that records each
reference and answers with a placeholder JavaScript action; the machine's own `[actions]` policy
is applied to that record afterwards, so one refused action neither stops the compile nor hides
the next. Nothing is fetched and nothing runs. Per job it reports: the runner gate 13 would pick
(labels, a docker runner for container steps, an isolating runner for remote actions unless
`allow_unisolated`); a `runs-on` label no runner carries, with a `[label_aliases]` line mapping it
to `linux` or `macos` when its name says which; an action outside the allowlist or not pinned;
secrets the compiled job declares (less `GITHUB_TOKEN`, which the control plane mints) that no
store holds under any scope the run looks in, from names alone; and the compiler's own refusals.
A matrix job (A55) is compiled once per leg the plan made, with that leg as `Options.Matrix` —
exactly the `run.matrix` a run of it would carry — and reported per leg, because `runs-on` may
read the matrix. Alias suggestions therefore come from the compiled labels: one the compiler
produced itself (`linux`, `macos`, `arm64`, or an existing alias's target) is a platform this
machine lacks; any other is a vendor's label as written, and an alias is the fix.
Vars referenced in the file with no value are a warning, as they read as empty. `--fix` writes
the alias and allowlist entries, through the same text edit and load gate as the other commands,
and reloads; it never changes `require_pinned` or stores a secret. An alias it writes only on a
person's yes at a terminal (*A100*). The checkout is matched to a
`[repos.*]` entry by its `origin` remote or `--repo`.

**`latem register` with no token** runs RFC 8628's device flow against the control plane behind
`--url`, which now defaults to the hosted one, `wss://gw.latem.dev/agent`: `POST <base>/claim` with
the machine's name, OS, architecture, labels and version, then `POST <base>/claim/token` every
`interval` seconds — slower by 5 s after each `slow_down` — until the person who opened the
printed link approves it, declines it, or it expires. The contract is PROTOCOL.md §1's. What
follows is unchanged and is the point: the claimed token goes through `remote.Verify` before
`remote.WriteToken` and `writeRegistration`, so a token that came from a browser is held to the
same rule as one pasted in — proven, then written, and nothing written on any failure. No token
is ever printed, and the device code is not either.

**`latem setup`** is the guided path for a fresh machine, and each step skips what is already
done, so running it again is safe. (1) With no `config.toml` it writes `init`'s template with no
repositories: a native `macos` runner on darwin, plus a `linux` docker runner when a Docker
daemon answers a ping — on Linux, always — whose `default_image` is `--image` or the template's
placeholder until the published `latem-ubuntu` digest replaces it. A config that exists is left
alone; one that does not load stops setup, because the agent would not start on it. (2) Unless
the machine already has `[broker.remote]` and a readable token, or `--no-register`, it runs
`latem register`'s device flow. (3) It installs the user service (§23), or restarts it when steps 1
or 2 changed anything or it is installed and not running. Registration comes before the service
rather than after because `[broker.remote]` is restart-only: the other order starts the agent
twice. (4) It runs doctor, and exits with doctor's verdict. `install.sh` now ends by naming it.

### Amendment from updating by hand

| # | Section | Change | Why |
|---|---|---|---|
| A56 | §19, §20, A41, A54 | **`latem update` installs the latest release, verified exactly as §20's self-update verifies one, and SIGUSR2 moves the running agent onto it at its next idle moment, in place. Every other command says once a day, on a terminal, when a newer release exists. A version `git describe` stamped — a build from commits after a tag — compares as newer than that tag** | A machine moved onto a new latem only by someone building it and restarting its service: `auto_update` is off by default, daily, and silent. And the comparison §20 rests on was wrong for every build from source. The Makefile stamps `git describe --tags --dirty`, so a machine built 69 commits after v0.1.2 is `v0.1.2-69-gbf886f2`, which semver reads as a prerelease of v0.1.2 and sorts before it — so the self-update offered that machine v0.1.2, the downgrade item 2 refuses, arriving through the parser |

**The command.** `latem update [--check]`. It is A41's chain, unchanged: the feed supplies a
version and nothing else, the signed manifest binds every archive to its version's name, the
release must be strictly newer than this binary, and the downloaded binary is asked its version
before it replaces anything. What it replaces is the file the command is running from, symlinks
resolved, staged beside it and renamed over it. It refuses a `dev` build, which has no version to
compare, and a build that trusts no key, which can verify nothing. `--check` reports and changes
nothing. Up to date, it still asks the running agent to move onto this binary, which is how an
agent left on an older file — replaced by hand, or restarted before a move it was waiting on —
catches up.

**Moving the agent: SIGUSR2.** The signal names no file and no version. The agent asks the binary
at its own path what it is (`version --short`), and if that is what it runs, the answer is
`current` and nothing pauses. Otherwise it does what §20 item 5 does: stop claiming, wait for the
runs in flight, re-exec in place. The pid survives the exec, so launchd and systemd see a service
that never stopped, and an agent run in a terminal moves too. Two choices differ from the daily
self-update, both because a person asked for this one. The wait is `shutdown_grace`, the time this
operator has already said runs may need to finish, not ten minutes. And running out of it is not
"tomorrow": the agent takes work again and moves at the first moment nothing is running, checked
every 30 seconds. It never cancels a run to move. While a move is pending the daily self-update
skips its check, so the two never pause and resume claims over each other.

**Who may be signalled.** As A54 decided for SIGHUP: only the process holding the config
directory's flock, and only when its status file says it handles the signal. Go's default action
for an unhandled SIGUSR2 is to exit, so signalling an older agent would stop a build machine to
update it. A54's status file gains `version`, `binary` and `switch` (the answer to the last
SIGUSR2: `current`, `waiting` with the number of runs, `switching`, or `failed` with the reason).
An agent that writes a version handles SIGUSR2; one that writes none predates this amendment, and
the command says `latem service restart` instead. The command waits up to 30 seconds for the
answer: the new image's first status with the same pid, or `waiting`, `current` or `failed`.

**The notice.** After every command except `agent`, `update` and shell completion — and only when
stderr is a terminal, `CI` is unset and `LATEM_NO_UPDATE_NOTIFIER` is unset — the command prints
three lines to stderr when the feed's latest release is newer than it: the two versions, `To
upgrade, run: latem update`, and the release's page. The answer is remembered in
`<user cache dir>/latem/release.json` for 24 hours. A stale one is refreshed in the background
while the command runs, and a finished command waits at most one second more for it; an answer
that arrives later is still remembered for the next command. A failed check is remembered too, so
an offline machine, or one reading a feed that is not public, asks once a day and prints nothing.
The read needs no key, because nothing it returns reaches disk. It never fails a command. One
request a day per user is far inside api.github.com's 60 an hour per address.

**Versions past a tag.** A version ending in what `git describe --tags --dirty` appends —
`-<commits>-g<abbreviated commit>`, `-dirty`, or both — is past that tag. It is newer than the tag
and than the tag's prereleases, and older than anything newer than the tag. Two builds past the
same tag compare as the same, so neither is offered the other. Release tags never have this
shape.

### Amendment from reading a repository without a checkout

| # | Section | Change | Why |
|---|---|---|---|
| A57 | §12, §19, A52, A54 | **A command reads a repository's files without a checkout: the agent's mirror, read and never written, or a temporary blobless clone of the default branch. `latem workflows check --repo R` with no path checks a repository that way, `.latem/jobs.yaml` included, and `latem setup` gains a repositories step that adds one, checks it, and offers what its workflows need** | Onboarding asked for a checkout before it could say anything about a repository — `latem workflows check <checkout>` — on a build machine, which is the one place a checkout is not lying around. And everything the guided-setup work wants to know next (what kinds of builds a machine will run, what it is missing for them) starts from reading the repositories' workflows on the machine, from the command line, beside a running agent |

**Reading.** `source.NewReader` is a manager that only reads: it makes no directory, checks no
filesystem, and refuses `Fetch` and `Checkout`. `Manager.Open` finds the agent's mirror of a
repository without fetching, or says there is none yet (the agent makes one on its first plan
or run). `NewSnapshot` makes a bare, one-commit, blobless clone (`--depth=1 --filter=blob:none
--single-branch`) in a directory the caller owns and removes. `Mirror.Tree` reads a commit's
regular files as an `fs.FS`: the listing at once — without `ls-tree -l`, because in a blobless
clone a blob's size is a fetch — and each file when it is opened, under a cap. A symlink or a
submodule is not there at all, as A52's `ReadDir` leaves them out.

**A command never writes a mirror.** Fetches into one bare repository race, and the lock that
serialises them (§12) lives inside the agent's process, so a command typed beside a running agent
reads, by object id, from objects that are immutable, and fetches nothing into it. A repository
the agent has no mirror of is read from its own remote instead, into a directory of the command's.

**`workflows check --repo R` with no path** reads R's default branch from its remote, through the
blobless clone — only the files the check reads are downloaded — or with `--offline` from the
agent's mirror. `hashFiles` in a repository read this way resolves against an empty directory:
a check needs the job to compile, not the hash. `.latem/jobs.yaml`, when the repository has one,
is checked beside the workflows; its `runs_on` labels are matched as written, since
`[label_aliases]` maps a workflow's `runs-on` and not these. `--json` prints the report for a
script, with the same exit code.

**`latem setup`'s repositories step**, second of five. It adds the repositories `--repo` names, or —
on a terminal, with none configured — asks which, one at a time. Each is added as `latem repo add`
adds it, then read without a checkout (the mirror if there is one, else the remote) and checked:
how many jobs this machine can run, why not the rest, and the `[label_aliases]` and `[actions]
allowed` entries that would let more run. On a terminal it asks before writing them; with `--repo`
it says how to (`latem workflows check --repo R --fix`). A repository that cannot be read is
reported and does not stop setup. Off a terminal with no `--repo`, the step asks nothing.

**Found while building it.** The cap on git's output that A52's `ReadDir` and A53's checkout pack
rely on (`cappedBuffer`) was never consulted: it embedded `bytes.Buffer`, whose promoted `ReadFrom`
`io.Copy` prefers to `Write`, so a blob or a pack of any size was read whole. `ReadDir` hid it by
checking sizes from `ls-tree -l` first; A53's 256 MB limit on a checkout's pack did not hold. The
buffer is now a field, and a test copies past the cap.

### Amendment from running latem's own CI on latem

| # | Section | Change | Why |
|---|---|---|---|
| A58 | §13.0, A42, A47 | **A `uses:` step whose `if:` reads only `runner.os` and the matrix leg, through functions that depend on their arguments alone, and is false on the platform the job's labels settle, is decided at compile: its action is never fetched and asks for no isolation. The step stays, with its id, name and `if:`, and is skipped when reached** | latem's own `check` job runs `actions/setup-go` on Linux only (`if: runner.os == 'Linux'`) and its matrix runs the job on macOS too. On a native macOS runner the job was refused for using a remote action (A47) — an action that step would never have run there. A workflow written for both platforms should run on both, without its author choosing between isolation and a second job |

**When it is decided.** The platform is `runner.os` as the job's labels settle it: `macos` alone means
`macOS`, `linux` alone means `Linux` — labels the compiler produces itself for GitHub's hosted
labels and that an executor carries only on its own platform — and anything else, including both,
settles nothing. A step is decided only when its condition reads no context but `runner` (and of
it only `os`) and `matrix`, and calls no function but `contains`, `startsWith`, `endsWith`,
`format`, `join`, `toJSON` and `fromJSON`. A status function, `hashFiles`, `env`, `steps`, `needs`
or anything else leaves it to the run. Only a job's own steps are decided, not a composite
action's.

**Why the answer is the run's.** GitHub evaluates the condition when the step is reached. It cannot
answer differently: a job's runner — and with it `runner.os` — does not change during the job, and
a condition with no status function is `success() && it`, which a false `it` makes false. The step
is kept as a no-op with its `if:`, so it is reported skipped, its `steps.<id>` reads as a skipped
step's does, and a log reads as GitHub's would.

### Amendment from working out what a machine will build

| # | Section | Change | Why |
|---|---|---|---|
| A59 | §5 INV-5, §19, A57 | **What a job needs of a machine — Xcode and its version, an iOS SDK or simulator, a macOS app's signing and notarization, a JDK and an Android SDK, a Docker daemon, the language runtimes — is read from the job as written, and `latem workflows check` says it for every job, with the evidence on `-v`** | Onboarding never learned what a machine would build. A config is written by operating system, doctor checks every mobile toolchain on every machine as a warning because it "cannot know what jobs a repo declares", and the answer was in the repositories all along. Since A57 a command can read a repository's files without a checkout |

**What is read, and what is not.** A workflow job's leg — its steps, with `uses:` and `with:` as
written, the labels the plan resolved for it and its matrix values — or a `.latem/jobs.yaml` job;
the scripts its steps run, followed to a depth of two, 32 files and 64 KiB each; `package.json`
scripts a step runs through `bun run`, `npm run` or `pnpm`; and a few repository facts:
`.xcode-version`, the Android SDK and JDK an `app/build.gradle(.kts)` names, and whether a
Worker's wrangler config declares `containers`. Never a compiled job: compiling refuses
`services:`, `container:` and reusable workflows — the jobs most worth explaining — and rewrites
`run:` text and `with:`. Nothing is run and nothing is fetched.

**Commands, not words.** A hand-written reader finds the words in command position: comments,
heredoc bodies and quoted strings are not commands, `$(…)` and backticks are commands of their
own, and `sudo`, `env`, `bundle exec`, `bunx` and their like are seen past. That is what keeps
"ios" in an echo, "codesign" in a comment and `eas build` — which builds on Expo's machines —
from reading as needs; `eas build --local` does build here. A step whose `if:` is false on the
leg's platform, decided as A58 decides it, is not read.

**Evidence and strength.** Every requirement carries where it was read from and how directly:
**declared** (a version pinned: `DEVELOPER_DIR`, an `xcode-select -s` path, a `setup-*` action's
version input, `.xcode-version`, `compileSdk`), **invoked** (a step runs the command), or
**inferred** (a convention: `find-xcode.sh 27`). A version's strength is kept apart from the need's:
an `xcodebuild` invokes Xcode, and `find-xcode.sh 27` beside it only infers which. An action
that installs a tool — `setup-node`, `setup-java`, `setup-bun` — provides it, and a requirement
it provides asks nothing of the machine but what the action itself needs. What cannot be read —
a remote action's contents, a script not in the repository, an `eval`, a reusable workflow — is
reported as not read, never guessed at.

**Kinds.** Each job gets one, from its platform and the most specific thing it needs: iOS, a macOS
app, Xcode, Android, Linux with a Docker daemon, Linux, macOS, or not known. The platform is
read from labels that name one, vendors' included (`blacksmith-…-ubuntu-2404`): looser than A58's,
because this explains and does not decide. `workflows check` prints each job's kind and
requirements, counts the kinds at the end — "kinds of build: 7 Linux, 2 iOS — Xcode 27" — and
`latem setup` prints the same count for each repository it adds. A checkout with only
`.latem/jobs.yaml` is checked too.

**What it is not.** It decides nothing: a job's needs never route it, never refuse it, and never
reach admission (INV-5 is unchanged). A control plane may be told a job's kind and requirement
keys and versions — a closed vocabulary, never steps or evidence — and that is a later protocol
change.

**What the machine has.** `system.Toolchains` probes it as a step would find it: every
`Xcode*.app` under `/Applications` and `~/Applications` with the version its `Info.plist` names (read
with `plutil`, not by running each Xcode), the iOS simulator runtimes, the JDKs (`java_home -V`,
Homebrew's `openjdk@N`, `/usr/lib/jvm`), the Android SDK where a build would find it and its
platforms and emulator, the tools a job's needs ask about on the PATH a step gets — the
service's, not a shell's, plus the per-user directories bun, cargo and pipx install into — and
whether `sudo -n true` succeeds. It reports and judges nothing.

**Gaps.** `needs.Gaps` compares one job's needs with that, for the executor of the runner that
would take it. A native runner's needs are the host's. A docker runner's are its image's, which
this does not open, except what no image can give: a Docker daemon (the docker runner gives a
step none) and `services:`/`container:` (A44 refuses them). A tart runner's are in its VM and
not known here. Something an action provides (`setup-node`), or that runs through `bundle exec`,
`bunx` or `npx`, asks the machine for nothing. Each gap names the fix: a command (`brew install
xcodegen`, `xcodebuild -downloadPlatform iOS`, `sdkmanager "platforms;android-36"`) or a step for
a person (install Xcode 27 beside the one there; a step selects it with `DEVELOPER_DIR`).

**`latem doctor`** gains a section, "What jobs need". It reads each configured repository from the
agent's mirror — never fetching: the agent owns its mirrors — plans and classifies its workflows
as `workflows check` does, and for every job a runner here would take, reports the gaps, with
their fixes; a repository with no mirror yet is skipped until the agent has one. These are
warnings: doctor's exit code is a CI gate, and a reading of a workflow is not yet trusted to fail
one. The toolchain checks that existed before (`ruby.*`, `java.version`, `android.sdk`,
`xcode.simruntime`) are now decided by need: skipped when every repository was read and no job
here needs them, and naming the jobs that do when they run. Until every repository has been
read, all of them run, as before.

**Labels that promise a toolchain.** A native runner labelled `xcode`, `ios` or `android` is
where a job asking for that label goes, and `latem init` writes `xcode` on every Mac. Doctor
warns, under Executors, when a step on that runner would find no Xcode, no iOS simulator
runtime, or no Android SDK: the job would fail at its first build step.

**A run's note.** The agent probes its toolchains in the background when it starts, and again
every fifteen minutes, after a config reload, and on a SIGUSR2 that finds the binary on disk
already running (A56): Xcode changes under a running agent — the App Store replaces it, an operator
installs another — and a probe that ran only at start went on describing the Xcode the machine
used to have. A run whose job needs what its runner lacks says so in its log before the first
step — "this job needs Xcode 27; this runner has Xcode 26.0.1" — and runs exactly as it would have.
A run before the first probe lands, or on an agent given none, writes no note.

### Amendment from installing what a machine is missing

| # | Section | Change | Why |
|---|---|---|---|
| A60 | §8, §13.3, §19, A57, A59 | **`latem setup` gains a toolchains step: what the jobs this machine takes need that it lacks — or, with no repository, what it says it will build — and, on a terminal, each install a command can do, offered one at a time and run as an argv. A native runner gains `[runner.native] env` and `path_prepend`, which setup writes for a keg-only install** | A59 made doctor say what is missing and how to get it, and left every install to the operator, one copied command at a time. And what doctor said to install, a step could not always find: `brew install openjdk@17` is keg-only, so the JDK lands on no PATH launchd gives the agent, and a build finds it only through `JAVA_HOME` |

**What it offers.** Every gap A59 names, for each job a runner here takes, read from the agent's
mirror or else a temporary clone (A57); and each docker runner's image, when Docker does not have
it yet, so a first job does not wait on the pull. A job a native runner refuses only because its
remote actions want isolation counts as that runner's: `[actions] allow_unisolated` is a setting
away, and what the job needs is the same either way. A repository none of whose jobs comes here is
said, not passed over. A gap's fix is now an argv —
`["brew", "install", "xcodegen"]`, never a line for a shell — and doctor prints it as a line to
type. A fix whose program is not installed (no Homebrew) is said and not offered — looked for on the
shell's PATH and then the agent's, which an account made for the agent may have and its login
shell not — and so is a
Homebrew install where this account cannot write the Cellar: one Homebrew serves a Mac, owned by
the user who installed it, and an account made for the agent can run what it holds and install
nothing into it. Setup names the owner. A tool whose only installer is a pipe into a shell
(`curl … | bash`) is a step for a person.

**How it runs one.** Asked, `[y/N]`, one at a time, and only on a terminal: off one, setup prints
the fixes and installs nothing. Each runs with stdin closed and in a session of its own, so
nothing it starts can open the terminal to ask for a password — `sudo` fails instead of
prompting. latem never runs `sudo`, accepts a licence (`xcodebuild -license`, `sdkmanager
--licenses`) or installs Xcode: those are said, for a person. Homebrew runs with
`HOMEBREW_NO_AUTO_UPDATE` and `HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK`, so installing one tool
does not upgrade what depends on it. It can still upgrade what it depends on (A124). After an install the machine is probed
again, so a gap the install closed is not offered twice.

**Runner env.** A native runner's `env` is set for every step beneath the job's own env — a job
or step that sets a name wins — and its `path_prepend` goes in front of the PATH a step inherits
from the agent. Names a run sets for itself (`GITHUB_*`, `RUNNER_*`, `LATEM_*`) are refused, as is
a directory that is not absolute or holds a `:`. It is for where a toolchain lives, never for a
secret, which §15 keeps out of config. After a keg-only install, setup writes what a step needs:
`openjdk@N`'s `bin` on `path_prepend` and its home as `JAVA_HOME`; Ruby's `bin`;
`android-commandlinetools`' root as `ANDROID_HOME`. A name the runner's env already sets is left
as it is, and said. Doctor's probe and the agent's (A59) look on the same PATH a step gets, the
runner's `path_prepend` included.

**Checked again.** The repositories step adds the `[label_aliases]` and `[actions] allowed`
entries a repository's workflows need (A57) and then checks it again, at most three times: a job
refused for its labels is checked for nothing else until a runner carries them, so the reason it
fails next is only known after. What still stops a job is said, and so are the settings that would
let it run which setup never writes for you — `allow_unisolated`, `require_pinned = false`, an
alias for a label no runner here carries.

**With no repository.** Setup asks what the machine will build — iOS apps, macOS apps, Android
apps, Linux builds — and checks what each needs of the runner here that would take it: Xcode and a
simulator runtime for iOS, Xcode for a macOS app, JDK 17 and an Android SDK for Android.

### Amendment from telling the control plane what jobs need

| # | Section | Change | Why |
|---|---|---|---|
| A61 | §5 INV-5, §7, §20, A52, A59, A60 | **Protocol 2.2. A planned job carries `requires` — what it needs of a machine that nothing in it provides, as closed keys and versions — and a heartbeat carries `toolchains` — what the machine has, as versions and names. Both are sent only to a control plane whose hello says 2.2, and both only explain** | A59 put what a job needs in a run's log and doctor's report, on the machine. The person looking at a queued or failing job is looking at the control plane's page, which knew neither what the job needed nor what the machine had, and said "waiting for an online machine with R and a runner labelled L" whatever the cause |

**What is sent.** `requires` is each requirement of the job that no action provides, as A59
reads it — the scripts its steps run included, through the mirror's tree at the planned commit —
with a version only when it is digits and dots: `[{"key":"xcode","version":"27"},
{"key":"ios-simulator"}]`. At most 32. Never the evidence, a path or a step: the control plane
gets a closed vocabulary, which is what INV-5's "the job definition comes from the pinned commit"
leaves it able to hold. `toolchains` is the agent's probe (A59, with A60's `path_prepend`):
Xcode versions, an iOS simulator runtime, JDK majors, the Android SDK and its platforms and
emulator, the probed commands a step's PATH finds, and passwordless sudo. Never a path.

**To whom.** The agent records the protocol version of the control plane's last hello. It
computes `requires` only for a control plane that said 2.2 or later, and the remote broker strips
both fields from what it sends to one that did not, as a second guard: a 2.1 control plane
decodes a plan strictly and would refuse the whole of it over one job's field. So the control
plane is upgraded first, as for 2.1, and an agent on 2.2 talks to a 2.1 control plane exactly as
a 2.1 agent does.

**What it is for.** The control plane shows what a job needs, and — once the job is on a machine
whose runners covering it are native — what that machine likely lacks: "likely to fail on mac
mini, which lacks Xcode 27". For a docker runner it says only what no image gives: a Docker
daemon, `services:`, `container:`. It never routes a job, never holds one back, and admission
never reads either field: INV-5 is unchanged, and the machine decides what it runs from its
own config and the pinned commit, as before.

### Amendment from running a recorder's tests on the Mac mini

| # | Section | Change | Why |
|---|---|---|---|
| A62 | §23, §19 | **The LaunchAgent's `ProcessType` is `Interactive`, as GitHub's own runner has it, not `Standard`. Every unit and plist latem writes carries a revision; `latem setup` rewrites an installed definition of an older revision, and `latem doctor` names one, with `latem service install` as the fix** | take-one's recorder tests write frames in real time. In the agent they wrote 11 to 14 frames a second where 30 were due, and a recording cap stopped 100 ms late. The same two tests passed over ssh on the same Mac, under the same load, and on Blacksmith. launchd.plist(5) gives a `Standard` job, like one with no `ProcessType`, "light resource limits" on CPU and disk I/O. The plist's own comment said `Standard` was the unthrottled choice |

**Revisions.** Nothing rewrote an installed definition. `latem setup` restarts a service it finds
installed, and a restart keeps the plist launchd already holds, so a template fix reached only a
machine set up after it. A unit or plist now says which revision it is, in a comment
(`latem service definition, revision 2`); one with no such line is revision 1. Setup rewrites an
older one, which restarts the agent. Doctor names it as a warning, because the agent still works,
and the fix restarts the agent, so doctor says to run it while nothing is building. A definition
that cannot be read is not called old.

**Reinstalling a running agent.** `launchctl bootout` returns before the job has gone: the agent
takes SIGTERM and exits, and until launchd has reaped it, a `bootstrap` of the same label fails
with "Bootstrap failed: 5: Input/output error". The first rollout of revision 2 hit this, and left
the Mac mini and the MacBook with no agent until each was loaded by hand. `service install` now
waits, up to two minutes, for `launchctl print` to stop finding the old job before it loads the new
one. An agent finishing a run takes longer than that, and the install then says so rather than
loading over it.

### Amendment from sizing runners to the machine

| # | Section | Change | Why |
|---|---|---|---|
| A63 | §8, §13, §20, A59, A61 | **latem measures the machine and recommends each runner's `concurrency`. Setup writes the recommendation for the docker runner it adds, doctor warns about a runner set above it, and the heartbeat carries it (protocol 2.3) for the control plane to show. A machine has at most one native runner. An install that runs lifecycle scripts needs Node** | Setup wrote `concurrency = 2` for every docker runner, whatever the machine. On an 8 GB Mac mini, Docker Desktop's VM holds one CI-sized job. Nothing said so until jobs failed under load in ways that read as flaky tests. A second native `[[runner]]` block ran two builds on one host, which §13.3's concurrency of 1 exists to stop. take-one's `bun install` ran a workspace's `wxt prepare` on a Mac whose only Node was too old for it, and no needs said Node |

**The recommendation.** A job is sized at 2 CPUs and 4 GB, what GitHub's own Linux runners give a
job at the low end and what the fleet's bun, Go and Convex builds peak at.
- **Native:** 1, always (§13.3).
- **Docker:** the smaller of CPUs ÷ 2 and GB ÷ 4, never below 1. It is counted from what the
  daemon says it has (Docker Desktop's VM on a Mac), or else the host. Docker runners on one
  machine share it.
- **Tart:** as many macOS VMs as fit after the host keeps 8 GB, at 8 GB each, at least 1 and at
  most Apple's 2. Below 16 GB, the one VM is said to swap.

Each recommendation carries a sentence naming the numbers it came from, so a person can check it.
It never changes a config. A runner set above it runs what it is given, and doctor warns,
because the failures it invites never name the machine.

**Where it shows.**
- `latem setup` writes the docker runner's `concurrency` from it, and says so.
- `latem doctor` has a Capacity section: a pass at or under the recommendation, saying the room;
  a warning above it, with the line to change.
- The agent measures the machine beside its toolchains (A59), at start and every fifteen
  minutes, and sends `capacity` in its heartbeat to a control plane that said 2.3 (PROTOCOL.md
  §4.5).

**One native runner.** The config check refuses a second `executor = "native"` block. Native jobs
share the host, so a machine has one native runner, and it takes one job at a time.

**Installs.** `bun install`, `npm install`, `npm ci`, `pnpm install` and `yarn install` run each
package's `preinstall`, `install`, `postinstall` and `prepare` scripts, the root's and its
workspaces'. The CLIs those scripts name start with `#!/usr/bin/env node`. A job whose install
finds any such script needs Node, inferred, with the package and the script as its evidence.


### Amendment from living with automatic updates

| # | Section | Change | Why |
|---|---|---|---|
| A64 | §10, §13.3, §20, A52, A59 | **A native runner on a Mac is unavailable while the Xcode its steps use is missing or half-installed, wants its licence accepted, or wants its first launch, and the reason names the command that clears it. The agent fingerprints the machine's Xcodes every 30 seconds and checks its runners at once when the fingerprint moves. A job whose machine's Xcode changed while it ran says so in its log. A workflow run's job whose pull request ref is gone builds the commit its event named, fetched by its name when no ref here reaches it** | Macs update Xcode from the App Store, and macOS, by themselves, and latem should not ask anyone to turn that off. An update replaces Xcode in place: for minutes every tool behind /usr/bin's shims fails, and afterwards a licence or a first launch can stand between the machine and any build. Jobs failed one after another meanwhile, naming a framework or a licence prompt on stderr. Separately, GitHub's Re-run on a merged pull request's check sent a machine to refs/pull/16/merge, which GitHub had deleted, and the job was refused with E_INVALID_REF |

**What makes the runner unavailable.** On a Mac, a native runner's preflight finds the developer
directory a step would use: the runner's `DEVELOPER_DIR` from `[runner.native] env`, else
`xcode-select -p`. When that is inside an Xcode.app it checks, in order:
- the bundle's Info.plist and its `xcodebuild` exist, or Xcode is mid-update;
- `xcodebuild -license check`, or `sudo xcodebuild -license accept` is the fix;
- `xcodebuild -checkFirstLaunchStatus`, or `sudo xcodebuild -runFirstLaunch` is.

An `xcodebuild` probe that does not answer in time is no verdict, and the check moves on (A67).

The Command Line Tools, or no developer directory, is doctor's to report, not preflight's. latem
runs neither fix: both need an administrator, and a licence is the operator's (A60). The runner
takes work again on the first preflight that passes.

**Noticing.** `HostFingerprint` is a few stats: every Xcode*.app's Info.plist in /Applications and
~/Applications, where /var/db/xcode_select_link points, and
/Library/Preferences/com.apple.dt.Xcode.plist, which records accepted licences. When it moves the
agent runs preflight and the toolchain probe (A59) at once and rings, so a runner goes dark within
half a minute of an update and comes back as soon as Xcode is whole, rather than up to five
minutes either side (§20).

**The note.** A job on a native runner records the machine's Xcodes as it starts. As it ends, if
the toolchain probe now says otherwise, its log says "this machine's Xcode changed while the job
ran (27.2 → 27.3)". An update in a job's last half minute can go unsaid.

**Re-runs.** A52's pin accepts a pull request's merge commit without asking that the ref reach it.
When the ref itself is gone, because the pull request merged or closed, gate 7 no longer refuses a
workflow run's job that names a commit: there is no tip to resolve, and pin goes by the commit
alone. When the mirror lacks that commit, it is fetched by its name, as actions/checkout fetches
it; GitHub serves a commit no ref reaches until its own gc. A branch's commit is never fetched by
name, because one the branch's fetch did not bring is not on the branch.


### Amendment from moving an app off EAS

| # | Section | Change | Why |
|---|---|---|---|
| A65 | §19, A35, A50, A57 | **`latem store check` says whether a preview would reach testers from this machine: the secrets by name, the signing store, the App Store Connect key, the app record, the App Store profile and its certificate, the upload key, the Play service account, and the last upload on each store. It only reads. Nothing it does can create or change anything at Apple, at Google or in the signing store, and it never opens a Play edit** | Moving one Expo app off EAS meant nine secrets set by hand, and each mistake surfaced as a failed upload after a build of six to eleven minutes. `doctor --secrets` asks whether a name resolves and whether Apple takes the key (A35); it does not know which app a machine is for, so it could not say whether that app has a record, a profile, or a certificate about to expire. Everything that decides those can be read in a few seconds |

**What it reads.** An Expo project's `app.json`, found below the path when a monorepo keeps it in a
package, for the bundle ID and the package, and `fastlane/Matchfile` for the signing store and its
branch. A `Matchfile` is read for its strings and not run, and an `app.config.ts` is not run at all:
it is code, and a check does not execute a project to read a value out of it, so `--bundle-id` and
`--package` stand in. With `--repo` and no path the tree is read as in A57, and the agent's mirror
is never written. A project with both flags need not be an Expo project.

Secrets are looked up as a run looks them up (A50). A value is resolved only to be used or measured,
and zeroed after. Reports carry names, ids, dates and Apple's and Google's own messages, never a
value (INV-4); an alias and keytool's output count as values, and neither reaches a report.

**What it cannot do.** Every request to App Store Connect is a GET, through one function that takes
no method. Reads that would return a profile's or a certificate's contents do not ask for them. The
one POST anywhere is the assertion traded for an access token at
`https://oauth2.googleapis.com/token`, which is the only address it goes to: a key file's
`token_uri` is not read. Play is read through `applications.tracks.releases.list`, which has no edit
in its path, because a new edit invalidates the same user's open one and a timed check could
otherwise kill a running `fastlane supply`. The signing store is asked `git ls-remote`, for a
reachable branch, and is not cloned. keytool reads a keystore only from a file, so the keystore is on
disk for as long as keytool runs, at mode 0600 in a directory of its own, as a build's script has it;
the password reaches keytool through the environment, and the alias is matched here rather than
passed.

A `Matchfile`'s URL is passed to git only if it is https or ssh. It is a file in a repository, and
INV-3's reasoning applies to what a repository can make a machine run.

An https remote that finds no credential in a Mac session with no GUI is a warning with no fix, here
and in `doctor`. ssh cannot open the login keychain, so git's words there do not mean the machine has
no login, and `gh auth login` from that session may write the token to a plain file. The first run
against a real app, from the Mac that uploads it, failed on exactly this.

**Levels.** As `doctor`'s, and for what actually breaks. A date warns inside 30 days and fails inside
7: an expired certificate stops new uploads and leaves live apps alone, and a TestFlight build stops
opening after 90 days. Missing secrets, keys a store refuses, a profile that is not `ACTIVE` and a
rejected upload fail. An app with nothing uploaded yet warns, because a new app has no reason to
have a build. `IOS_DISTRIBUTION` and `DISTRIBUTION` both pass, and the report shows which one this
is: EAS's certificate carries the older type and the older name, and both sign for the App Store.

An agreement that has lapsed shows only as Apple's refusal of a read, because Apple's API cannot list
them. The check says so and names the Account Holder, who alone can accept one. latem never does
(A60). Every fix a check names for signing says to run it at a terminal: a runner consumes signing
material and never creates it (§18.1, `docs/ios.md`).

**What it leaves out.** Anything that writes, any change to the protocol, and anything in a control
plane. Whether a workflow is switched on, and whether a push reaches a machine, are the control
plane's to know. `MATCH_PASSWORD` and `ANDROID_KEY_PASSWORD` are checked by name: proving either
would mean decrypting the signing store or exporting a key.

| # | Section | Change | Why |
|---|---|---|---|
| A66 | §19, §23, A63 | **On Linux, doctor asks whether the running agent can reach Docker, not only whether doctor's own shell can: it reads the agent's credentials from /proc and compares them with the socket's owner, group and mode. When they do not let it in, doctor fails with the fix, which is a reboot** | A machine set up by installing Docker, adding its account to the group, enabling linger, logging out and back in, and running `latem setup` had a docker runner that was unavailable from its first heartbeat, with every doctor check green. The new login had the group. The agent did not: it is a child of the user manager, which had started before the group was added and which linger keeps through a logout. `newgrp` and `latem service restart` do not reach it either, and doctor's own fix said to log out and back in |

**What it can't see.** The check goes by mode bits, so it would say no to a socket that lets the agent in
through an ACL, which is not how Docker sets one up. It looks only at the default socket, because that
is where the agent looks: the unit sets no DOCKER_HOST. A Docker the shell reaches some other way, such
as rootless Docker with DOCKER_HOST in a profile, gives no verdict rather than a false one, and the
runner's own unavailable reason remains the answer there.

### Amendment from a test that timed out on a busy Mac

| # | Section | Change | Why |
|---|---|---|---|
| A67 | §13.3, §20, A64 | **An `xcodebuild` probe in native preflight that does not answer in time says nothing about Xcode, so the runner stays available** | A64 refused such a runner as possibly mid-update. A cold `xcodebuild` on a loaded 8 GB Mac took longer than `ProbeTimeout`, so a machine with a whole Xcode went dark until the next preflight, five minutes off, for being busy. A latem test failed this way on 2026-10-31 |

**What still makes the runner unavailable.** Everything in A64 that is an answer: missing files, or
`xcodebuild` refusing for a licence or a first launch. Being half-installed is what the file checks
find, and they need no process to answer.

**What this gives up.** An Xcode that hangs rather than refuses keeps its runner, and its jobs fail
on their own with what they saw. That is rarer than a busy Mac, and costs one job rather than five
minutes of every job.

### Amendment from a third machine joining a repository

| # | Section | Change | Why |
|---|---|---|---|
| A68 | §5 INV-5, §7, §20, A47, A50, A52, A61 | **Protocol 2.4. A machine joining a repository does not change where another machine's jobs go or whether they run, unless it can take them and agrees with the fleet about them. A plan says each job's `runs_on` before any machine's aliases, and which variables decide its place. A heartbeat says the machine's aliases and a digest of each variable. The control plane reads a job's labels on each machine with that machine's aliases, asks the machine that stands for a repository to plan it, and keeps a job off a machine that would answer its variables differently from that one, saying so from that machine's first heartbeat** | A plan was one machine's reading, and every other machine lived with it. `requestPlan` asked the online machine whose id sorted first, and a job's `labels` carried that machine's `[label_aliases]`. On 2026-10-31 the Linux desktop joined Tsedal, its id sorted first, and it had no Blacksmith alias, so PR #5's `web` job kept the raw label `blacksmith-4vcpu-ubuntu-2404` and waited, though the mini's own alias maps it to `linux`. Reading the code found a quieter case. A job's `if:` is answered not by the plan but by the machine that takes the job, from its own `[repos.<key>.vars]`, so `if: vars.LATEM == 'true'` on a machine without the variable skips the job with no error |

**Labels are read on each machine.** `runs_on` is each label as written, lowercased, without
`self-hosted`, with `hosted`: what it stands for on a machine with no alias for it. For each
machine the control plane takes that machine's alias for the label, else `hosted`, else the label.
That is `compileLabels`' own order, so placement now asks what the machine will ask when it
compiles the job (A50), and a job cannot reach a machine that would refuse it because the planner's
alias covered it. A plan's `labels` stays, for an older control plane or machine, and for `requires`,
which is read from it and only explains (A61).

**Who stands for a repository.** Its default machine, then the machine that has advertised it
longest, and never the machine id. `repos[].since` is stamped by the control plane the first time a
machine advertises a repository and kept while it stays advertised; a row from before it exists
reads as the machine's age. A machine that joins comes last, so it plans nothing while another
machine can. Planning is not held for the one that stands: a laptop with its lid shut must not stop
a repository's events, so the next machine in that order plans.

**Variables.** `reads_vars` names what decides whether a job runs, where, and as what: its `if:`,
`runs-on`, `environment`, `strategy`, `name`, `concurrency` and `continue-on-error`, and its
workflow's `concurrency`. A step's reads are not there, because they change what a job does on a
machine and not whether it does it, and a value that differs per machine for a step is fair use of a
machine's config. The names are read from the file, so they are the commit's and no machine's;
`"*"` says the job reads `vars` in a way no list can describe, and every variable is compared.

Among the machines with a runner for the job, online or not, the one that stands gives the answer,
and a machine that differs from it on a name the job reads is not given the job. An unset variable
is an answer. A machine that has not reported its variables is not compared. With the machine that
stands offline, and the others differing from it, the job waits and names the variable and both
machines rather than run on another answer.

This does not decide which value is right. There is no authority to ask: GitHub holds no latem
variables, and Tsedal's `LATEM` is set only in latem on purpose. It keeps the answer the repository
was already getting, which is what makes joining safe, and tells a person where the machines
differ. A heartbeat carries the first 8 bytes of each value's SHA-256 and not the value: comparing
needs no more, and a machine's config stays on the machine.

**What the app says.** Each plan records, per workflow, what its variable-reading jobs ask of a
machine. Overview's Needs you names each machine that differs from the one that stands, with the
jobs and the variables, from the first heartbeat that says so and before any event. A job held by a
difference shows as unplaceable, with the variable in its reason.

**What a machine joining can still change.** A machine that can take a job and agrees about it
shares it: that is what adding one is for, and a repository's default machine still pins its jobs.
A machine that joins can plan an event nothing else can, which would otherwise have waited, and then
what only a plan answers is its answer. Whatever it differs on is already named in Needs you, except
`run-name`, which only labels a run and is not compared. A `windows-*` label is refused by the
planner unless the planner has an alias for it, as A47 had it: an alias on another machine does not
rescue the job, and it fails with that error. Until a workflow has been planned once, nothing is
known of its jobs, and a difference first shows on the job.

**To whom.** All four fields go only to a control plane whose hello says 2.4, and the remote broker
strips them otherwise, because a 2.3 control plane decodes plans and heartbeats strictly. So the
control plane is upgraded first: Convex, then the gateway, then agents. A job with no `runs_on` is
placed by `labels`, and a machine that speaks less than 2.4 reports no aliases and is placed by
`labels` too, so an agent already running behaves exactly as it did.

**INV-5** is unchanged. Labels and variable names are the pinned commit's, read by the agent, and the
control plane holds them to place a job as it already held `labels`. No step reaches it, and the
machine that takes a job still compiles it from the commit and its own config, and refuses what it
would have refused.

**What was not done.** Preferring a planner whose config covers a repository's workflows would leave
one machine's config deciding, and only move which. Sending variable values through the control
plane so that every machine answers alike would need a place where the true value lives, and there
is none. Holding a job whenever machines differ would let a newcomer stop jobs that ran yesterday.

### Amendment from a Linux desktop that should build Android

| # | Section | Change | Why |
|---|---|---|---|
| A69 | §3, §8, §19, A59, A60 | **`latem setup`'s toolchains step becomes a screen: every kind of build in the machine's repositories, whichever machine their jobs ask for today, whether this operating system could do it, and what is in the way. It finds what is installed, says each distribution's commands, sets what a step needs, and turns a kind on with a label once a check of it passes. `internal/readiness` is the one answer behind the screen, `--json` and a log. `latem setup android-sdk` installs Google's command-line tools for one user** | A desktop got JDK 27 and nothing said what to do next. The step only looked at jobs whose labels already reached a runner here, so a machine could not be told what it might take: Android asked for `[macos, xcode]`, so to Linux it did not exist. Every fix was Homebrew's. A JDK was looked for only in `/usr/lib/jvm`, and any folder there counted, JRE or not. Nothing set `JAVA_HOME` unless Homebrew had installed the JDK, and on Linux a second JDK is reached no other way |

**One answer.** `readiness.Build` takes the machine and returns a plan, and does nothing else. Each
kind is ready, missing something, off, or impossible here, with its runner, the label that switches
it, and what is in the way. An item says what closes it: commands latem runs once asked (A60),
commands that are a person's to type, changes to `config.toml`, or words. The classifier's reading
is its input, so what it gets wrong the plan gets wrong: building this found a Gradle build behind
`env "ORG_GRADLE_PROJECT_android.injected.…=…"`, a name with dots in it, read as a command of that
name, and a script named from where a sourced script had `cd`'d to. Both are fixed.

**Needs still do not route.** The screen reads every job in the repositories, whatever its labels,
but a kind goes on only as a label on a runner, in `config.toml`, which a person confirms. A job
comes here when its `runs-on` asks for that label, and the screen says when a workflow asks for
something else: that is a change to the repository. INV-5 is unchanged, and so is placement.

**Off a terminal** nothing changes in what setup does: it says the fixes, prints the plan and goes
on to the next step, so `install.sh` and a provisioning script still run to the end. `--plain` asks
one question at a time on a terminal, as A60 did. `--json` is the plan, and writes nothing.

**Found before installed.** A JDK is a folder with `bin/javac`, in `/usr/lib/jvm`, `/usr/java`,
`/opt`, SDKMAN's, mise's, asdf's, IntelliJ's and Gradle's folders, or Android Studio's runtime. Its
version is the `release` file's, because a folder's name is not always a version:
`temurin-17-jdk-amd64` and `zulu17-ca-amd64` are 17 too. A JDK on the machine and not what a step
finds is a setting, not an install: `JAVA_HOME` on the runner. That is an item only where it can
matter: where jobs already run here it is shown and not counted, because their scripts found the
JDK themselves. An Android job that names no JDK wants 17, AGP 9's minimum and default. What turns
a newer JDK away is the project's Gradle, not AGP: Java 27 needs Gradle 9.8.0 (corrected in A74).

**What a machine is told to do.** `/etc/os-release` gives the Linux family: Arch, Debian or Fedora,
through `ID_LIKE` for a derivative. Each has its own package names, and each line wants `sudo`, so
it is a person's to type (A60). The screen opens their own shell with the line above the prompt, and
looks again when they leave. It does not type for them: a command that latem starts cannot be told
from one latem ran. Doctor says the same lines. Homebrew stays the Mac's.

**The Android SDK** is built up a step at a time, each needing the last: the command-line tools,
the licence, platform-tools, then a platform. `sdkmanager` is on no PATH, and runs on a JDK.
`latem setup android-sdk` puts the tools in `$ANDROID_HOME` or `~/Android/Sdk`: no package gives
these on every distribution, and those that do install where only root can add to them. It reads
Google's manifest rather than pinning a version, which would go stale, downloads what that names
over HTTPS, checks the size and the SHA-1 the manifest publishes, and unpacks as the user, refusing
a path outside itself and anything that is not a file or a folder. Nothing lands at `latest` until
all of it has. The licence stays the person's: `sdkmanager --licenses`, in the shell the screen
opens.

**Settings.** The screen offers what setup left to a person until now: `allow_unisolated`,
`require_pinned = false` and an `[actions] allowed` entry, and a native runner on a machine that
has none. It says what the first two give up before asking, and the answer defaults to no. Asked
one at a time by name, on a terminal, this is the operator's decision being made by the operator,
which A60 kept it. Off a terminal they are said and never written.

**Switching a kind on.** Android is the label `android`, and a Linux job that talks to a Docker
daemon is `docker-host`. A kind goes on only with nothing in the way, and after its proof: its tools
run in a step's environment, which is the service's PATH and the runner's env and nothing from the
shell setup was started in. A proof is a check that the tools run, not a build: a real one takes
minutes, and the first job is that. Switching off takes the label away, with a yes.

**The screen** is `stty(1)` and escape codes, like `readHidden`: no dependency joins §3's list. A
read comes back within a tenth of a second with or without a key, so nothing is left blocked in a
read to steal a key from a shell the terminal has been handed to. All of it but that loop is a
model tested without a terminal: a key changes a cursor or calls a hook, and a view is drawn from
what is true now.

**What was not done.** The app did not show this: a heartbeat carried what a machine has, not what
its repositories ask of it. A70 adds that. A step's `ANDROID_HOME` from a runner's env is read by doctor and
setup and not by the agent's probe, which looks where an SDK usually is: a machine whose SDK lives
elsewhere reports none in the app, and builds.

| A70 | §7, §20, INV-2, INV-5, A61, A63, A69 | **Protocol 2.5. A heartbeat says what `latem setup` says of the machine, so the app can show what each machine can build and what is in the way. It can act on one part of it: where the machine's owner has set `install_tools`, it can send the names of tools on latem's own list (A124).** |

**What is sent.** `readiness.Advert` copies a plan field by field into a heartbeat's `readiness`:
each kind, where it stands, its runner, its repositories' keys, how many jobs it has and how many
of those ask for another machine's labels, and the short names of what is in the way, with what the
machine has instead. It is a copy and not a filter because most of a plan belongs to the machine:
an item's commands and config edits, a JDK's home, an SDK's root.

**What is not, and why each.** Commands and config edits, so the far side holds nothing it could
ask for but a listed tool's name (A124): everything else that closes an item is `latem setup` on the
machine (A69), and latem works with no account. Paths, as `toolchains` has none (A61). Which actions a job uses and what its
image is, because the control plane is never told a job's steps (INV-5): an action not allowed is
counted, and tag-named actions are said without their names. Secrets' names, which INV-2 would
allow and a page has no use for: the item says how many are not set. A job's name is a count too.

**The last check.** An item's words are fixed phrases and a version, which a workflow can write any
way it likes, so a word with `/` or `\` in it, or over 120 characters, or not on one line, is
counted in `more` and not sent. The control plane refuses the same on decoding, and the whole of
`readiness` with it; the rest of the beat is written, as for `capacity`.

**When.** Beside the toolchain probe, every 15 minutes and whenever that probe is asked for: a
reload, SIGUSR2 and an Xcode that changed. It probes again and reads every repository, which no
heartbeat should. It has two minutes, so a Docker daemon that does not answer costs the next probe
no more than that. A look that fails, or panics on a repository's files, is logged and keeps the
last answer: this only explains, and nothing it does may stop a build.

**From where.** Only the agent's own mirrors, `HEAD`, never fetched and never cloned. A repository
with no mirror yet is `unread`, and a mirror is as new as its last plan or run, so the page can be
behind a push by as long as the machine has been idle.

**To whom.** Only a control plane whose hello says 2.5. A 2.4 one decodes a heartbeat strictly and
would refuse the beat, so the control plane is upgraded first. It explains: nothing routes on it,
and the agent's silence means an agent that has not looked or predates this.

| A71 | A59, A69, A70 | **A kind of build is read job by job, on the runner each job goes to, and leaves out what a machine's variables stop.** |

The desktop's card said Linux with Docker wanted a Docker daemon while `integration-host` passed on
its native runner. A kind was read on one runner, the first job's, and that job was `integration`,
which goes to the docker runner and which `if: vars.LATEM != 'true'` skips there every time.

**A kind's runner** is one of its jobs' that suits it: native for what runs on the host, docker for
what runs in a container. With none, it is the first of its jobs', and with no jobs what could take
it, as before.

**Each job is read on its own runner.** One that a label sends elsewhere is compared with that
runner, and an item it raises says which: `a Docker daemon`, on the linux runner. That is true of
`images.yml`, whose jobs a machine's aliases can send to a container.

**A job this machine's variables stop is not counted**, in the plan or in doctor: its `if:` reads
`vars` and is false on every event the file was planned for. An `if:` that reads no variable may be
true on an event no check tries, so it counts. So does one that reads a variable and is false only
for that reason: a line too many costs less than the job a person would miss.

**An item says how many jobs it holds up** when it is some of a kind's and not all, in the words a
heartbeat already carries: `3 not set, 1 of 17 jobs`. A kind is flagged over one job, and a page
should say so. No field is added, so the protocol stays 2.5.

### Amendment from a desktop that rebooted before anyone logged in

| # | Section | Change | Why |
|---|---|---|---|
| A72 | §5 G5, §12, §19, A52 | **A plan and a job bring a read-only token, and the agent's own fetches use it, so a machine needs no GitHub login to build its repositories. Protocol 2.6.** | The Arch desktop's agent starts at boot, as §23 asks, and its login was in a keyring that opens at login. Two jobs reached it 44 seconds after boot and failed in 650ms with `could not read Username`, and the guide's own `gh auth login` had put it there. The alternative is a whole-account token in a plain file that every native job can read |

**The token.** Minted by the control plane when it sends a `plan` or a `run`, in `fetch_token`, for
one repository with `contents: read`, and gone after that frame, as a job's token is. Not the job's
own: that is cut down to the job's `permissions`, which may not include reading the code, and a plan
has no job.

**How it is used.** An http header for the remote's host, in the environment of one git process: not
on a command line, which any process can read, and not in a file. The mirror's config never holds it.
Gate 6, a checkout's second fetch, a plan's fetch, a commit fetched by name and `git lfs fetch` use
it. It reaches no step and is registered with the redactor, and a run holds it as it holds its job
token, so a restart loses it.

**Only to GitHub.** It goes only to a repository whose configured URL is on github.com. A `github =`
key that names a repository on GitHub does not send it to a URL somewhere else, and an ssh remote
takes no header.

**The machine's credential stays the fallback.** With no token, or a token that fails, git runs as it
always has, so a token that expires under a long job, a control plane with no GitHub App and a
repository elsewhere all behave as before. When both fail, the token's error is the one reported.
The agent's log says which it used, and warns of a token that failed, because a working login would
otherwise hide a broken token until the next reboot.

**G5 is narrowed once more, and not far.** §12 already let the agent receive a token for a job. A
hostile control plane gains nothing here: the URL comes from config, the commit is still checked, and
the token is one it could have sent in `run.token`.

**What still needs a login.** A token covers one repository. Private submodules, private actions from
another repository and `latem run` use the machine's credential, so doctor keeps asking about it: a
repository it cannot reach is a warning when jobs bring their own way in, and a failure otherwise.

### Amendment from a deploy that moved to a second machine

| # | Section | Change | Why |
|---|---|---|---|
| A73 | §15, §17, A54, A70 | **Secrets across machines. A value with a control character is refused; a name secrets.env defines twice refuses that name and not the file; `latem secrets copy` moves a value to another machine on ssh's stdin; and a heartbeat names the secrets a machine is missing.** | tsedal's staging deploy moved to a second machine and failed twice. The Cloudflare token had an arrow key's escape in it, typed at a prompt that does not echo, and Cloudflare refused it a run later with nothing to say why. The values had to be typed again on each machine because nothing could move one. And the app could say "2 not set" but not which two, so the only way to learn was a shell on the machine |

**Control characters.** `secrets set` and `vars set` refuse a value with a byte below 0x20 or 0x7f in
it, other than tab, carriage return and newline, which a PEM has. The error names the character and
its position and never the value. A binary file is stored base64-encoded, which is also the only way
GitHub takes one.

**A name defined twice.** Last-wins stays refused, for §15's reason. What changes is how much it
refuses: the name has no value, its lookup fails without falling through to the Keychain, and the
error names every line it is on. Before this, the whole file failed to parse and every job on the
machine lost every secret.

**Copying.** The value is read from the two places `secrets set` writes, never from a
`LATEM_SECRET_*` in the shell or a `[secrets.commands]` entry, which are not values stored here. It
goes to `ssh HOST -- 'PATH="$HOME/.local/bin:$PATH" latem secrets set ...'` on stdin, so it is in no
argv on either machine. The remote command is built from validated names and the repository's
`owner/name`, quoted, since the other machine may know it by another key. The first name that does
not copy stops the rest.

**Names leave the machine.** A70 counted a machine's missing secrets because "a page has no use for"
their names. Copying is the use. A secrets item's `have` now names them, with the environment of a
job that runs in one: `CLOUDFLARE_API_TOKEN (staging) not set`, cut to fit `have`'s 120 characters
with "and N more". INV-2 is about values and is unchanged. No protocol change: `have` is free text
within the same bounds. The command a person is shown sets the environment's value when the job has
an environment, which is the one its run reads first.

### Amendment from a setup screen that turned Android on and sent it nothing

| # | Section | Change | Why |
|---|---|---|---|
| A74 | §8, §20, A54, A56, A60, A69 | **What `latem setup` writes reaches the running agent while setup is still up. SIGUSR2 restarts an agent in place, at its next idle moment, when its last reload read changes only a restart applies. Platform-tools comes before the Android licence.** | On the desktop the setup screen wrote `android` into a runner's labels, said so, and the agent kept the labels it had: nothing told it, and §8 reads a runner's labels once, at start. `latem service reload` was what moved it, and only because it was asked for by hand. The same screen then could not finish Android on a fresh SDK: it asked for `sdkmanager --licenses`, which today's sdkmanager answers with "no longer needed" and writes nothing, and it held platform-tools behind that |

**Telling the agent.** After the screen writes config.toml it reloads the agent, as `vars`, `repo`
and `workflows check --fix` already did. What setup writes is mostly a runner's labels or env, which
a reload reads and leaves for a restart, so when the reload says so, setup sends SIGUSR2. The
screen's status line says, in one line, what came of it: the agent has it, restarted with it, will
once N runs finish, or the command that applies it.

**A restart that waits.** A56's SIGUSR2 moved an agent onto a different binary and answered
`current` for the same one. Now the same binary is moved onto too when the last reload deferred
something: the agent stops taking work, waits for runs as a move does, and re-executes in place,
which reads config.toml afresh. It never cancels a run. Just before re-executing it reloads once
more: a file that no longer loads is `failed` with the reason and the agent keeps running, since a
service manager would otherwise be left starting an agent that exits; a file whose restart-only
change was undone is `current`. `SignalSwitch` asks an agent already running the wanted version
when its status lists deferred changes, so `latem update` applies them too.

**Licences after platform-tools.** sdkmanager is now a wrapper over Google's Android CLI, and its
first install writes `licenses/android-sdk-license` itself. So a fresh SDK is asked for
platform-tools first, as a command for the person to type while no licence is on file (an older
sdkmanager asks them to accept one, and latem never answers that for them), and as one latem runs
once a licence is there. The licence is asked for only of an SDK that has platform-tools from
somewhere else, because Gradle still reads it before it downloads a platform.

**The JDK.** A69 said an Android job with no JDK named wants 17 "which is what AGP 9 takes". 17 is
AGP 9's minimum and default, not a maximum; what turns a newer JDK away is the project's Gradle,
each release running on the Javas it lists. Java 27 needs Gradle 9.8.0, and Expo's generated
`android/` has 9.4.1. The default stays 17.

**Versions.** The Makefile's `git describe` matches `v*` tags only: `desktop-preview` is a tag, and
a build that called itself `desktop-preview-35-g8c6c3eb` had no version A56 could compare with a
release.

### Amendment from a job queued across a reboot

| # | Section | Change | Why |
|---|---|---|---|
| A75 | §6, §7.4, A52, A72 | **A workflow job that came through an agent restart asks for its tokens again, in its `resume` entry, and waits up to 90 seconds for them before it runs. Protocol 2.7.** | A52 and A72 keep a job's GitHub token and its fetch token in memory, never in the database, so a job queued across a restart ran with neither: GITHUB_TOKEN became the machine's own secret of that name, if it had one, and the job fetched with the machine's credential. On the desktop, which reboots to its login screen and keeps its GitHub login in a keyring that opens at login, that is a fetch that fails in under a second with `could not read Username` |

**Asking.** `resume.runs[].needs_tokens` is true for a run that is a workflow job from a control
plane (not `latem run`), `queued` or `claimed`, and holds neither token. It goes to any control
plane: `resume` is sent before `hello` says what the other side speaks, and the control plane's
decoder of `resume` reads the fields it knows. No token is written down to make this work; A52's
reason stands.

**Answering.** The control plane replays the job's `run` command, through the same delivery as
every replay, and that delivery mints both tokens as it does for any `run`. It does so only for a
run that is non-terminal on its side. A replayed `run` for a run the agent has already claimed hands
over the tokens and leaves the run where it is: queued again, it would be a claimed run in the
queue.

**Waiting.** A run created before this process started, from a control plane, with no tokens,
waits up to 90 seconds before it begins, and says in its log what came of it: the tokens came after
N seconds, or none came and it fetches with the machine's credential. That is the behaviour it had
before, reached a minute and a half later. A job this process received never waits, nor does one
that still holds a token.

### Amendment from changing a workflow without pushing it

| # | Section | Change | Why |
|---|---|---|---|
| A76 | §5 INV-5, §7.3, §7.4, §12, §19, A50, A52, A57 | **`latem try <job>` runs one workflow job on this machine from a working tree, uncommitted and untracked changes included, with no push and no control plane. The tree becomes a commit on no ref; the command adds its objects to the agent's mirror and queues a workflow run's job pinned to it, approved for that commit as `latem approve` would approve it. No new command kind and no new `RunRequest` field: the run is a row the command writes, as `latem run` writes one with no agent (§7.3)** | Changing CI was push, wait, read. Every repository being migrated runs GitHub workflows, and a workflow job reaches a machine only from a control plane after a push (A52), so a one-line change to a workflow cost a commit, a push, a plan, a queue and a clone before it said anything; `latem run` runs a jobs.yaml job at a remote ref and nothing else. `act` replays a workflow in a container that is not the machine that will run it. This is that machine, with its runners, labels, toolchains, secrets and caches |

**The commit.** `git stash create` was the first idea and is wrong: it records tracked changes only,
so a new workflow file — the commonest change to CI — is not in it. Measured on git 2.54: a stash
of a tree with a new `.github/workflows/new.yml` lists one file, the modified tracked one. latem try
copies the checkout's index to a temporary file, runs `git add -A` against the copy, `write-tree`,
and `commit-tree -p HEAD --no-gpg-sign`. That is the commit `git add -A && git commit` would make,
with `.gitignore` honoured, while the person's index, working tree, refs and stash are untouched. A
tree equal to HEAD's is HEAD itself, and no commit is made. The commit's author is the person's own
git identity, and its message says latem try made it. The command prints the paths that differ
from HEAD, so nobody is surprised by what was included. A submodule's recorded commit is included,
and its dirty tree is not.

**Into the mirror.** The commit's objects are fetched into the agent's mirror from the checkout, by
the commit's name: `fetch --no-tags --no-write-fetch-head --no-auto-maintenance --no-write-commit-graph`,
with no refspec destination, so no ref is written. Protocol v2 is pinned for that one fetch, because
v0 refuses a commit no ref advertises ("not allow request for unadvertised object"), and git strips
config from the environment of a local transport, so the server side cannot be told otherwise.
This is the one write a command makes beside a running agent, and A57's rule ("a command never
writes a mirror") is narrowed to say so. A57's reason was that fetches into one bare repository race
on refs, `packed-refs` and `FETCH_HEAD`, under a lock only the agent's process holds; this fetch
writes none of those. It writes objects, which git writes under their content's name by rename, so
a concurrent writer of the same object writes the same bytes. The command runs it, not the agent,
because the command runs as the person at the terminal: macOS keeps a LaunchAgent out of
`~/Documents` and `~/Desktop` until the person grants it access, and the terminal already has it.
A repository the agent has never fetched gets its mirror first, cloned as gate 6 clones it. Two
processes making one mirror at once is now harmless both ways: whichever loses the rename into
place keeps the other's.

**In the queue.** latem try writes the run's row itself, as `latem run` does with no agent (§7.3),
then rings the agent's socket with an ordinary `run` command for the same id, which re-queues a row
that is already queued and changes nothing else. The row is a workflow run's job (A52): its file,
its job, the commit, an event, its `needs`, and a workflow run id that is its own run id, with no
token. It carries two things no broker can write, because no `RunRequest` field expresses either
and a broker's run is a row made from a request:

- `approved_at` and `approved_sha`, set to the commit. Running latem try *is* the local approval
  INV-5 asks for of a ref outside policy, and it is bound to one commit, as every approval is.
- `local` in `workflow_json`, which tells the gates that the ref is a name and not a thing to look up.

**At the gates.** A local run skips gate 6's fetch: its commit is already in the mirror, and nothing
on the remote can change what it builds. A try works with no network until a step needs one. It
skips gate 7's normalization, because its ref is the branch the tree was on, which need not exist
on any remote. Gate 9 asks whether the commit is in the mirror. Gate 8 admits it by its approval,
whatever `allowed_refs` says. A local run that is not approved for exactly its commit is rejected
with `E_INVALID_REF`, never parked: nothing a broker sent can be one, and a row that claims to be one
without the approval is not to be trusted with a person's attention. Gates 10 to 19 are unchanged.
A checkout step with no `ref:` gets the run's commit. One with a `ref:` goes through A53, against a
freshly fetched mirror, as before.

**INV-5 holds.** The invariant has two halves: a job's definition comes from the pinned commit, and an
approval binds a commit. A local run keeps both. The job is compiled at gate 11 from a workspace
cloned out of the mirror at the commit, never from the working tree. So a file edited after latem
try returns is not in the run, and the run's log names the commit. The commit is a git commit like
any other, so `git show <sha>` in the checkout or the mirror shows exactly what ran. The mirror
keeps an unreachable object for the thirty days of §14.4's gc, and the checkout keeps it for its own
gc's two weeks, so a try worth keeping is one `git branch` away.

**What the job sees.** `github.event_name` is `push`, or `workflow_dispatch` with `--event
workflow_dispatch` and its `--input`s, validated against the file's `workflow_dispatch` declaration,
as the planner validates a dispatch. `github.ref` is `refs/heads/<branch>` for the branch the tree
is on, or `--ref`. A detached HEAD runs as a push to the repository's default branch (the first
literal `allowed_refs` entry, else `main`), and the command says so. `github.sha` is the commit. The
event payload holds what latem knows and nothing it would have to invent:

- `ref`, and the repository's `full_name`, `name` and `owner.login` when it is a GitHub repository;
- for a push, `after`, and `before` set to HEAD (the try is one commit pushed onto it), with `before`
  absent for a clean tree;
- no `head_commit`, `commits` or `pusher`.

`github.actor` is the person's login on this machine. `github.run_id` is the run id, `run_number` the
machine's run counter, as `$LATEM_BUILD_NUMBER` (A36), and `run_attempt` 1. A control plane always
numbers a workflow run from 1, so a run number of 0 now means "not numbered" and reads the machine's
own.

**What a try does not ask.** `on:` is not evaluated, and neither is the job's own `if:`. Both answer
whether this event would have run this job in a workflow run, and the person has just named the job
they want run. The log says, for each, that it was not evaluated. A job's `needs` are taken as
succeeded, with no outputs, and the log says so too. A step that reads a needed job's output reads
"", as it would if that job had set nothing. A matrix job names its leg with `--matrix key=value`
for each value that tells legs apart. A job with several legs and no `--matrix` is refused with the
list of legs and the flags that pick each. The command plans the file through a variant of A52's
planner that plans one named file whatever its `on:` says (`workflow.PlanFile`).

**`GITHUB_TOKEN`.** No control plane minted one, and latem does not borrow the person's. `gh auth
token` is their identity with every scope they hold, and handing it to a job, and to every
third-party action in it, is the opposite of GitHub's token, which covers one repository and one
job's permissions for an hour. So `secrets.GITHUB_TOKEN` and `github.token` resolve the way A50
resolved them before A52, from this machine's own secrets (`<repo>__GITHUB_TOKEN`, then
`GITHUB_TOKEN`). An operator who wants tries to have a token stores a narrow one with `latem secrets
set --repo R GITHUB_TOKEN`. Without one it reads as empty, and the log says why. A checkout step gets
no credential, which the run's own commit, already in the workspace, does not need.

**Nothing leaves the machine.** A control plane has never heard of a local run and answers each
report about one "unknown run": a mutation per transition and per log batch, for nothing. So the
remote transport carries none of it. Its `Report` records a local run's state as delivered without
sending it, so `store.Unreported` does not hand the run back at every reconnect. Its `Logs` returns
a sink that discards, and the resume frame leaves it out. The local transport, the log file and
`latem logs` see everything, as for any run.

**Before it queues anything** latem try plans the file and checks the chosen job the way `latem
workflows check` checks it, through the same planner and compiler. A job no runner here can take,
an action `[actions]` refuses, or a job the compiler refuses is reported with the same findings and
fixes, exit 1, and nothing is queued. A typo in `runs-on` costs a second rather than a clone.

**The command.** `latem try [-C dir] [--workflow file] [--event push|workflow_dispatch] [--input k=v]
[--ref R] [--matrix k=v] [--repo R] [--detach] <job>`.

- **The checkout** is `-C`, default the current directory, matched to a `[repos.*]` entry by its
  origin remote or by `--repo`, as `workflows check` matches one.
- **The file** is the one workflow under `.github/workflows` that has a job with that id, or
  `--workflow` (a name or a path) when more than one does. An unknown job is refused with the jobs
  each file has.
- **Following.** It follows the run's log to stdout and exits with its result (0 succeeded, 1
  otherwise), like `latem run --follow`. With no agent listening that is exit 3, and nothing is
  queued. Ctrl-C cancels the run.
- **`--detach`** queues it, prints the run id, and exits 0, with or without an agent, as `latem run`
  does.

**Costs.** Nothing here reaches latem-cloud: the command talks to the local socket and sqlite, and
the agent's remote transport drops local runs before any frame is built. On the machine a try costs
one `git add -A` into a temporary index (its time is the checkout's untracked files, which a commit
would hash too), one object-only local fetch of the changed objects, and one sqlite row. That is the
same as a `latem run`, less gate 6's network fetch.

**Not in this amendment.** Pull request events, whose merge commit and base are a GitHub
computation. Running a job's `needs` before it, or several jobs at once. A try on another machine,
which would be a push by another name.

### Amendment from moving the release workflows

| # | Section | Change | Why |
|---|---|---|---|
| A77 | §17, A49, A50, A52 | **An `upload-artifact` or `download-artifact` step's name and paths may read what is only known as it runs — a step's outputs, `runner.temp` — and are resolved then. A path may be in `runner.temp` as well as the workspace. upload-artifact v7's `archive: false` uploads one file, named after itself. An artifact's files are stored relative to the root upload-artifact gives them. A download that only another job's upload could satisfy is refused when the job is compiled** | `workflows check` refused nine release and deploy jobs in take-one and wake-cloud, each naming one of three forms: a name built from `steps.version.outputs.version`, a download into `${{ runner.temp }}/dmg`, and `archive: false`. The first refusal hid a second, because the shim stopped at the first input it could not take: the same steps' paths are `${{ runner.temp }}/export/*.ipa` and `${{ steps.dmg.outputs.path }}`. And the two Mac `publish` jobs, once their path was accepted, would have been admitted only to fail at the step, because what they download another job uploaded, on another machine |

**At the step.** A name or path that reads `steps`, `runner` or `job` compiles into a late value,
which the run loop resolves as the step is about to run, as it does an env value (A42). Once one
`path:` line is late, every line is, so that the run loop places them together. A value that reads
a secret or `github.token` is refused at compile time: names and paths are listed with the run's
artifacts and reported to the control plane (§17). `archive:` decides what the step is, so it has
to be known at admission. The outputs `artifact-id`, `artifact-url`, `artifact-digest` and
`download-path` are folded at compile time when everything they depend on is known then, as A49
had them, and are set by the run loop otherwise.

**Where a path is.** A late path is the path as the step that wrote it sees it. A relative one is
in the workspace. An absolute one is placed by prefix in the workspace or the run's temporary
directory, spelled as the executor spells them (`Env.WorkspaceDir`, `Env.TempDir`) or as the host
does, with or without its symlinks resolved; the longest match wins. Any other path, and `~`,
fails the step with `E_ARTIFACT` and names the path. All of one upload's paths are in the same one
of the two places. The agent reaches `runner.temp` only where it is a host directory
(`executor.HostTemp`), which is native. Docker's is in the run's volume, inside Docker's VM on a
Mac, so on docker such a step fails and says why. Reaching it through the archive API is possible
later; no job that motivated this needs it. A path known at admission is still refused outside the
workspace, as A49 had it, and the hidden-file default applies in either place.

**`archive: false`.** One file, kept as it is. The artifact is named after the file, whatever
`name:` says, and its digest is the file's. More than one match fails the step, as upload-artifact
fails it. The file's name has to be a plain one, like every artifact name (§17).

**The root.** A49 stored each file at its workspace path, so `path: dist` put dist/app.js at
`<name>/dist/app.js`, and a download in the same job restored it to `<dest>/dist/app.js`. GitHub
restores it to `<dest>/app.js`. Files are now stored relative to upload-artifact's root: the
literal prefix of the one pattern, the deepest directory several patterns share, or a lone file's
own directory. `latem artifacts` lists what GitHub's zip would hold. Artifacts stored before this
change keep the layout they were stored with.

**Across jobs.** A52 left artifacts across machines out, and a run is one job, so a download finds
only what an earlier step of its own job uploaded. The compiler refuses a download that nothing
earlier in the job could satisfy: no upload before it, or none under the name it asks for when
both names are known at admission. The refusal names A52, so `workflows check` says it before a
build instead of the step failing after one. On 2026-11-07 every `download-artifact` in the
Abyssinia-Labs workflows was of this kind: take-one's and wake-cloud's Mac `publish`, antescript's
`indexnow` and sokie's `publish`. They wait on artifacts crossing jobs, which means moving bytes
between machines and is its own amendment.

### Amendment from Homebrew

| # | Section | Change | Why |
|---|---|---|---|
| A78 | §19, §20, §23, A41, A56, A74 | **A latem in a Homebrew keg is Homebrew's to update. Its service starts Homebrew's opt link rather than the keg, `latem update` and `auto_update` write nothing into the keg, and the agent moves onto whatever the link leads to after `brew upgrade`, at the first moment no run is in flight.** | latem is to install with `brew install abyssinia-labs/tap/latem`. Three things resolve the running binary through symlinks. That is right for `~/.local/bin`, which is sometimes a link into a versioned directory, and wrong for a keg. A service pointing at `Cellar/latem/0.3.1/bin/latem` starts nothing once `brew upgrade` deletes that keg, which it does by default. A release renamed into the keg is a version Homebrew reports as another and then deletes. And SIGUSR2's "the binary at the agent's own path" is the keg the agent already runs |

**Recognising one.** A binary is Homebrew's when its path, resolved, is
`<prefix>/Cellar/latem/<version>/bin/latem` and `<prefix>/opt/latem/bin/latem` leads to a file. An
unresolvable path is read as written, because Linux names a deleted executable by the path it had:
an agent whose keg was just deleted still comes from that keg. A keg-shaped path with no opt link
is not Homebrew's, since nothing would keep a service's path working.

**The service.** `latem service install` and `latem setup` write the opt link as the binary to
start. `--exec` still wins. Linking the opt path rather than resolving it is exactly what the rule
in `serviceSpec` exists to prevent elsewhere, a service pointing at a link someone later moves, and
it is right here because the agent follows the link.

**Updating.** `latem update` refuses and names `brew upgrade latem`. `--check` changes nothing
anywhere, so it still answers, and names the same command. So does the once-a-day notice. The
loader still accepts `auto_update = true`: config.toml does not say how its binary was installed,
and a machine moved from install.sh to Homebrew must still start. On a Homebrew binary the setting
does nothing; the agent says so once at start, and `latem doctor` warns, because a setting that
promises what the machine will not do is A27's control that reads as one.

**Following an upgrade.** An agent in a keg reads the opt link once a minute and acts only when it
leads somewhere new. It asks that binary its version, as SIGUSR2 does (A56), and moves onto a
different one at the first moment no run is in flight. Unlike SIGUSR2, it never stops claiming to
make that moment. `brew upgrade` is something the operator did to the machine, not a request to
give up builds for it, so a machine that is never idle stays on the old version and says it is
waiting. A keg of the same version (`brew reinstall`) is nothing to move for. A link that leads
to a binary that will not say its version is logged once, and asked again only when the link moves
again. SIGUSR2 sent to such an agent also asks the link rather than the keg. On an install that is
not Homebrew's, nothing is watched.

**Not `brew services`.** The formula has no `service` block. `latem service install` writes the
service (§23), and a second LaunchAgent for the same config directory would contend for its lock
(§6).

**Trust.** Homebrew checks the sha256 each formula carries. The tap takes those from the release's
checksums manifest only after verifying its minisign signature against a pinned copy of
`internal/selfupdate/trusted.pub`. So a Homebrew install rests on the same signature as install.sh's,
verified once by the tap rather than on each machine. A key rotation (docs/release.md §2) updates
the tap's copy in the same release.

### Amendment from a short name

| # | Section | Change | Why |
|---|---|---|---|
| A79 | §19, §23, A56, A78 | **`ltm` is latem's short name: a link to the binary, beside it, that install.sh, `latem update` and the Homebrew formula put there. Run by that name the root command calls itself `ltm`, so its usage and its completion script are for the name typed.** | Five letters typed hundreds of times a day, by the person who owns the machine. An alias in a shell profile reaches one shell. A link beside the binary reaches every shell, ssh, scripts and the service's own PATH, and moves with the binary when it moves |

**A link, not a second file.** The link is relative (`ltm -> latem`), so the pair moves together,
and every path that resolves the running binary resolves through it: `latem update` replaces
`latem`, the service starts `latem` (or Homebrew's opt link, A78), and SIGUSR2 asks `latem` its
version. Nothing in the release changes. The archive still holds one binary at its root (§20,
A41), and the link is made where the binary is installed.

**Somebody else's `ltm` stays.** install.sh and `latem update` make the link only where nothing
called `ltm` exists, and leave anything else alone. install.sh says it did; `latem update` says
nothing, because it runs on every update and the answer does not change. A machine installed before
the short name existed gets it from the first `latem update` that is itself v0.4.0 or later. The run
that installs v0.4.0 is the older binary's code and adds nothing, so from v0.3.x it takes two.
Homebrew's formula links it into the keg, and a formula conflict over the name is Homebrew's to
report.

**The name it was run by.** The root command's `Use` is `ltm` when `argv[0]`'s base name is `ltm`,
and `latem` for any other name, a renamed file included, so a binary called `latem-dev` does not
start answering to that. Messages that name a command to run still say `latem`, which works
everywhere the short name does, and some places it does not, such as an ssh session on a machine
that has not updated yet. The one exception is the usage hint after a usage error, which repeats
the name typed.

### Amendment from an in-place switch

| # | Section | Change | Why |
|---|---|---|---|
| A80 | §19, A54, A56 | **The agent's status file says when it read `config.toml` as it started (`loaded`), and `latem doctor` compares an edit with that, not with the process's start time** | `doctor` warned on all three machines that the agent ran an old config, right after `latem update` had moved each one onto v0.4.0 and it had read the file afresh. An in-place switch re-executes the same pid (A56), and the kernel dates a pid from its first start, which on the MacBook was nine days earlier. So the warning was false after every switch, and its fix, a restart, was a restart nobody needed |

**Before the read, not at ready.** `latem agent` takes the time just before it loads the file, and
the agent writes it into every status after that. The status's `started` was not usable instead: it
is when the agent became ready, after a startup that can take minutes, and an edit made during it is
in no config the agent has. A reload's time (`at`, A54) is still the later read when there has been
one. The pass says which it was: the agent started after the last change, or re-read it.

**An older agent writes no `loaded`.** `doctor` then falls back to the process's start time as
before, so the false warning goes only once the agent itself runs a release with this amendment.
A status naming another pid still vouches for nothing.

### Amendment from a run that said "queued"

| # | Section | Change | Why |
|---|---|---|---|
| A81 | §7.3, §19, §21 | **A bare `latem run` whose stdout is a terminal follows the run, as `--follow` does, and exits with its result. With stdout a pipe or a file it queues the run, prints its id and exits 0, as before, and `--detach` does that at a terminal** | `latem run myapp test` at a prompt printed a run id and exited 0, which at a terminal reads as a build that passed, and 0 meant only that the run was queued. Learning how it went took `latem logs -f` with the id pasted in. `latem try` (A76) already follows by default and has `--detach` |

**Who is watching.** The test is stdout alone: `id=$(latem run …)`, a pipe and a redirect to a file
are a script's, whatever stdin is, and get what they always got. A person piping through `tee` gets
the script's answer too, and `--follow` is there for them. `--detach` with `--wait` or `--follow`
is a usage error, exit 2.

**The exit codes are `--follow`'s**, including the one that changes most at a terminal: with no agent
listening, a bare `latem run` there was queued and exit 0 and is now `E_AGENT_DOWN`, exit 3, with
nothing queued (§7.3). The message adds the way to queue it anyway, `--detach`.

**Ctrl-C** ends the following and leaves the run going, as before, since the run belongs to the
agent and may be shown by a broker. The message says so and names `latem logs -f` and
`latem cancel`, rather than `context canceled`, which read as though the run was. Exit 1, as
before. `latem try` still cancels its run on Ctrl-C (A76): that run is a working tree nobody else
can see.

**Costs.** None: the follow is the same local sqlite point query and log file read `--follow` makes,
every 250 ms, and nothing new reaches a control plane.

### Amendment from calling a workflow

| # | Section | Change | Why |
|---|---|---|---|
| A82 | §5 INV-2 and INV-5, §7, A52, A55, A61, A68, A76 | **A job that calls a workflow of its own repository, `uses: ./.github/workflows/x.yml`, is planned as the called workflow's jobs, into the caller's workflow run. Each is keyed by a job path, the caller's id and its own joined by `/`, and named as GitHub names it, `caller / job`. It is compiled when it runs, from the run's commit, through the same calls. `with:` is typed against `on.workflow_call.inputs`; `secrets:` passes a secret by name, or `inherit`; a job that needs the caller reads the called workflow's `outputs`. Calls go three deep. A workflow of another repository is refused by name. `run.job` and `run.needs` may hold a job path. Protocol 2.8** | sokie, about half the organisation's Actions runs, calls `cli-package.yml` from its checks and `release-cli.yml` from both deploys, and `release-cli` calls `cli-package`: two calls deep. A52 refused every caller, so the migration's last wave could not start, and `workflows check` stopped at the caller, which hid what the called jobs would need |

**The caller is not a job.** It has no steps and no runner, so no machine runs it. A52 said where
its work goes: "a called workflow's jobs are planned into the caller's graph". Each is a planned
job like any other. Its key is a job path, `release/package/pack`. GitHub's ids cannot hold a `/`, so
a path never collides with a job's own id, and the machine splits one without guessing. The
control plane does not need to know which part is which. A job of the call needs the caller's needs
and its own, each under the call's prefix. A job that needs the caller needs every job of the call,
so it waits for the whole call, as on GitHub. Every job of a call carries the caller's needs, though
it waits for them anyway. The caller's `if:` and `with:` read them, and a run brings only the needs
its job was planned with. Its check run is named by its name, `release / pack`, as GitHub names it.
A call that cannot be planned is one job under the caller's own key. It carries why, fails alone,
and the jobs that need it are skipped, as after any failure.

**Who decides what.** The control plane schedules, skips, mints tokens and names checks as it does
for every job. The only new thing it sees is a `/` in a key. The machine answers the rest when it
runs a job of the call:

- each caller's `if:`, against that caller's own needs. GitHub answers it once, before the called
  workflow starts. Here no machine runs the caller, so every job of the call answers it, from the
  same results, the same way.
- each caller's `with:`, into the called workflow's inputs.
- `needs.<caller>`, for a job that needs a call.

Implicit `success()` holds at each level over that level's needs. A planned job is marked
`if_checks_status` when an `if:` on the way down calls a status function, so the machine decides
after a need that did not succeed. It is also marked when it needs a call of more than one job.
On GitHub a call in which one job skipped and the rest succeeded has succeeded. The control plane,
which skips after any need that did not, would skip what GitHub runs.

**Inputs.** Each declared input has a type, `string`, `boolean` or `number`, as GitHub requires.
Some `with:` values are refused: a name the called workflow does not declare, and a required one
left out. An input not given takes its default, or its type's zero value (`false`, `0`, `""`). A
literal must be of the input's type. An expression's value is converted to it, because
`needs.<id>.outputs` are strings: `"true"` is a boolean and `"2"` a number, and anything else is
refused. `with:` reads `github`, `needs`, `strategy`, `matrix`, `inputs` and `vars`, as on GitHub. A
secret goes in `secrets:`.

The plan answers what it can. A value that reads `needs`, or a caller's input that itself reads
`needs`, is answered by the run. A field the plan fills — a called job's name, `runs-on`,
`environment`, matrix or concurrency — that reads such an input is refused by name. It is not read
as empty. A deploy whose environment silently became `""` would deploy without that environment's
secrets or its protection rules.

**Secrets.** `secrets: inherit` passes the caller's secrets on as they are. A map passes one each,
written `${{ secrets.NAME }}`. No `secrets:` passes none. A literal is refused, because it would
put a secret's value in the compiled job, which is stored. A computed value is refused too: it would
be answered from secrets the job is not given. A name the called workflow does not declare is
refused, and so is a required one left out. Names beginning `GITHUB_` cannot be declared, since
GitHub keeps them. The compiled job carries, for each secret it reads, the name its callers pass it
as from the top of the chain, never a value. A secret no caller passed reads as empty, and the log
says so. A called job in an environment reads that environment's secrets as its own first, which is
GitHub's rule: an environment cannot be passed to a call, so its secrets are the job's.
`GITHUB_TOKEN` is never passed. Every job has its own (A52).

**Permissions.** The caller's `permissions:`, else its workflow's, is the grant. A job of the call
asks for its own, else its workflow's, else the grant. A job that asks for more than the grant is
refused, as GitHub refuses it: a called workflow's token can only be narrower than its caller's. A
nested caller's grant is held to the one above it.

**Outputs.** A called workflow's `on.workflow_call.outputs` may read `jobs.<id>.outputs` and
`jobs.<id>.result` of its own jobs, and nothing else. They are answered on the machine that runs a
job needing the call, from the results that job carries. A nested call's outputs are answered first.
`needs.<caller>.result` follows A55's rule for a matrix's legs: `failure` if a job of the call
failed, else `cancelled` if one was, else `skipped` if every one was, else `success`.

**Three calls deep.** A job path has at most four ids (`protocol.MaxCallDepth`, 3). A fourth call
is refused by name, and so is a workflow that calls itself through any chain. GitHub allows deeper
nesting. sokie needs two. Going deeper changes a constant at both ends, because the protocol's
pattern bounds the segments.

**INV-5.** The called file comes from the caller's `uses:` at the pinned commit, read from the
mirror's tree when planning and from the run's workspace when running. No inbound field names it,
and nothing is read from another commit. A remote `owner/repo/.github/workflows/x.yml@ref` would
bring a definition from a repository and ref the run is not pinned to. It is refused by name, as an
action from outside the policy is. A local call with an `@ref` is refused too: GitHub reads a local
workflow at the caller's commit, and so does latem.

**INV-2 in 2.8.** `run.job` is still a name. It is a job's id, or a job path of at most four ids,
each matching GitHub's pattern. The agent finds each id in a file it reads at the pinned commit,
through the `uses:` of the one above. Nothing builds a filesystem path from a job's name, and a path
is matched as nothing more: a name a step can read as `$LATEM_JOB`, and a container label.
`github.job` and `$GITHUB_JOB` are the called job's own id, `pack`, as on GitHub.

**Protocol 2.8.** The control plane is upgraded first. It accepts a `/` in a plan's keys and needs,
and in `run.job` and `run.needs`, from an agent that says 2.8. It sends a job whose key holds a `/`
only to an agent that says 2.8, as it sends a matrix leg only to one that says 2.1. Until a control
plane says 2.8, the agent plans a call as one job that fails and names 2.8. A 2.7 control plane would
refuse a plan with a `/` in a key, and the whole plan with it. A 2.7 agent sent such a run refuses
the frame, loudly.

**`workflows check` and `latem try`.** Both plan calls whatever the control plane speaks. A called
job is checked and tried by its job path, `latem try release/pack`. Trying the caller names the
jobs of its call. A try takes each need as succeeded with no outputs, as A76 does, and answers no
`if:` on the way down.

**What it costs.** On the agent, a plan reads each called file once per call, from the tree it
already read, capped at 1 MB as any workflow file is. A run of a called job reads its chain's files
from its own workspace. No new frame, and no new command. On the control plane, a call is as many
planned jobs as the called workflow has, instead of one refused job. sokie's deploys go from one job
to three, which is the number of check runs GitHub shows for them. A job that needs a call carries
each of the call's jobs' outputs in `run.needs`, rather than the call's.

**Not in this amendment.** A workflow of another repository. A call with `strategy:` or
`concurrency:`. `concurrency:` on a called workflow. Outputs that read anything but jobs. Behind the
refusal this lifts, sokie's `release-cli` has two more. `plan`'s checkout asks for
`sparse-checkout`, which A53's checkout does not take. `publish` downloads what `pack` uploaded on
another machine, which is artifacts across jobs (A77).

### Amendment from a checkout of one file

| # | Section | Change | Why |
|---|---|---|---|
| A83 | §5 INV-3 and INV-5, §12, A48, A53 | **A checkout step takes `sparse-checkout` and `sparse-checkout-cone-mode`. The patterns narrow the job's working tree to what they match, as `git sparse-checkout set` does, run as the step in the job's environment. Cone mode is on unless the step turns it off. A later checkout with no patterns brings the whole tree back. Both inputs must be known when the job is compiled. Every input A53 evaluates at compile now refuses a late context by name** | sokie's `release-cli` reads one file in its `plan` job: `sparse-checkout: packages/cli/package.json`, with cone mode off. A53 refused both inputs by name. Once A82 let the call be planned, that refusal was one of the two still stopping the CLI's release from running on latem |

**What GitHub's checkout does.** v6 reads `sparse-checkout` as a multi-line input. Each line is
one pattern, trimmed, and blank lines are dropped. Cone mode is `true` unless the input says
otherwise. In cone mode it runs `git sparse-checkout set` with the patterns. Out of cone mode it
turns on `core.sparseCheckout` and writes the patterns to `info/sparse-checkout`. Then it checks
out the commit. A checkout without patterns runs `git sparse-checkout disable` and unsets the
`extensions.worktreeConfig` that leaves behind. It also fetches with `--filter=blob:none`, so the
objects of the paths left out are never downloaded.

**What latem does.** The same, in the same order, in `source.SwitchScript`. The patterns are set
before the commit is checked out, so the checkout writes only what they match. `set` reads them on
stdin, so no pattern can be read as an option. It is told `--cone` or `--no-cone`, so the result
does not depend on git's default, which became cone mode in 2.37. Those flags need git 2.35 in the
job's environment; GitHub's checkout needs 2.28. A checkout with no patterns turns a sparse checkout
off only if one is on, so a job that never asks for one runs no new git command. The log names the
patterns and the mode.

There is no partial clone. The workspace hard-links the mirror's whole object store (§12), so the
patterns decide which paths are written, not which objects are local.

**INV-5 and A53.** Only the working tree changes, and there is less of it. The commit is the one
A53 admits: the run's own, or one reachable from a ref the policy admits. The definition is still
compiled from the run's commit at gate 11. The objects still come from the agent's mirror. The
patterns reach the step through its environment, one a line, and are expanded only inside double
quotes (INV-3). A pattern holding a NUL is refused when the job is compiled, and the switch refuses
an empty pattern or one of two lines.

**Known when the job is compiled.** Both inputs may be expressions over what a compile can answer:
`inputs`, `github`, `matrix`, and `needs` for a workflow run's job. One that reads `steps`, `job`,
`runner` or `secrets` is refused by name, because a late context evaluates to empty at compile
rather than failing. A late `sparse-checkout:` would have compiled as the whole tree. The same hole
was open for every other input A53 evaluates at compile: `clean: ${{ steps.x.outputs.clean }}`
compiled as `clean: true`. All of them now refuse a late context. `ref:` and `token:` are
unchanged: A53 lets both be late.

**Where latem is stricter.** GitHub reads any cone-mode value other than `true` as `false`. latem
refuses one that is neither `true` nor `false`, as it does for A53's other booleans. A line of only
spaces in the middle of the patterns is dropped. GitHub keeps it as an empty pattern.

**`workflows check`.** On sokie at 43a95cb, `cli/plan` goes from refused to `ok` in both deploys'
plans. Nothing else changes. `cli/publish` is still refused, for artifacts across jobs (A77).

**What it costs.** The change is agent-side only, and costs nothing in a run that does not ask for
it. A sparse checkout runs one more git command in the job's environment, and its environment
carries two more variables. A checkout with no patterns reads one config key. There is no new frame,
no protocol change and no change to latem-cloud.

**Not in this amendment.** `filter`, which is still refused by name. Patterns known only as the job
runs. A sparse checkout of a submodule or of LFS objects, since `submodules` and `lfs` are still
refused unless false.

### Amendment from a release whose publish job ran somewhere else

| # | Section | Change | Why |
|---|---|---|---|
| A84 | §5 INV-2 and INV-5, §7, §17, A49, A52, A77, A82 | **A `download-artifact` reads what an earlier step of its own job uploaded, and what a job it needs, directly or further up, uploaded. A planned job carries `artifacts_from`, the keys of those jobs, and the control plane runs it on the machine that ran them. No artifact leaves the machine that made it. The machine works the list out again from the pinned commit and reads only its own runs of those jobs in the same workflow run. Docker's `runner.temp` is copied out of and into the container. Protocol 2.9** | A77 refused every cross-job download at compile time, and on 2026-11-08 that was every `download-artifact` in the organisation: take-one's and wake-cloud's Mac `publish` (a DMG `build` made on a Mac), antescript's `indexnow` (the sitemap `sitemap-before` fetched, four needs up), and sokie's `cli/publish` in both deploys (the tarball `cli/package/pack` packed, which the call in A82 made reachable). Until they can download, those release jobs cannot leave Blacksmith |

**Placement, not transfer.** [`artifacts-across-jobs.md`](artifacts-across-jobs.md) weighs three ways
to move an artifact. A relay through latem-cloud's object storage breaks §17's rule that content
never crosses the boundary. It also breaks the threat model: the downloader would run bytes the
control plane served, checked against a digest that came through the same control plane, and the
machines share no key to do better. A connection from one machine to another breaks INV-1. Placing
the job where the artifact is moves no byte, and every job above can do it. Both Macs carry a
native macOS runner and a Docker Linux one, and the Linux pairs run anywhere Linux does. At the
organisation's 11.7 MB a day, and at 100 times that, nothing is stored off a machine and nothing
egresses.

**The plan.** A job's own `upload-artifact` and `download-artifact` steps are read as the plan reads
names: evaluated against the plan's scope where it can, and otherwise unknown, as a name built from
a step's outputs, `needs` or `github.run_number` is. An `archive: false` upload is unknown, since its
file names it. A download an earlier step of the same job could satisfy, by A77's rule, reads no
other job. Any other download is matched against the uploads of every job the downloading job needs,
directly or further up, as planned keys, job paths included. Two names match when both are known and
equal, or when either is unknown. A download with no name is every artifact, and matches every
upload. The jobs matched are `artifacts_from`, sorted, one list for the job. A job none of whose
downloads matches is left for the compiler, which refuses it as A77 did, with the jobs it needs
added to the reason. In a job where one download matched, another that matches nothing is answered
at its step, which fails naming where it looked. An upload inside a composite action is not seen,
because a plan does not expand actions.

**Who decides what.** The control plane places: such a job goes only to the machine that ran those
jobs. While that machine is offline the job waits, and once it is lost, by the control plane's
partition limit, the job fails and says why. That limit is the deadline a wait needs. A job whose
sources ran on two machines fails, naming both. So does one whose machine has no runner for its
labels. A busy runner is waited for, not routed around. The machine decides everything else, from
the commit it pinned (INV-5). Compiling the job, it plans the workflow file again from its own
workspace and takes the job's `artifacts_from` from that plan, never from the control plane. The
download step looks first in its own run, then in the runs this machine recorded of those jobs in
the same workflow run. Those must have the same workflow file, commit and run number, be finished,
and be `latem try`'s or not as this run is, newest first, and at most 64 of them. The first run with
the artifact wins. A download of every artifact takes each name from the first run that has it, each
under `<path>/<name>`, as GitHub lays them out. The log says which job's run the files came from.

**INV-2 and the threat model.** No `run` field is added. The control plane names a workflow run, as
it did since A52, and that id selects only among runs this machine already made, of the jobs the
commit names. The most a lying control plane can do is point a job at another build, on this
machine, of the same commit and file: the bytes are this machine's own work, never the control
plane's.

**`runner.temp` on docker.** A77 left it unreachable, because it is in the run's volume, and every
release job above uses it. sokie's `pack` uploads `${{ runner.temp }}/pack/<tarball>`, and every
`publish` downloads into `${{ runner.temp }}/…`. An executor's environment may now be an
`executor.TempCopier`, and docker's is. An upload copies each pattern's literal prefix out of the
container through `CopyFromContainer` into a staging directory beside the workspace, and collects
from there. A download restores into staging and copies in through `CopyToContainer`, which A53's
`PutTemp` already writes through. The archive from a container is read as hostile. Each entry is
placed through an `os.Root`, an entry that climbs out fails the step, only regular files and
directories are written, and an upload stops at 10 GB. Files copied in belong to the step's user
when it is a uid, and are anyone's otherwise, as `PutTemp`'s are. Staging is removed when the step
ends, and a restart's emptying of the work directory removes any left after a crash. Tart's
`runner.temp`, inside its VM, is still refused at the step.

**The store.** A downloading run finds its sources by the workflow run's id, in `workflow_json`.
Migration 0006 indexes `(repo, json_extract(workflow_json, '$.workflow_run_id'), created_at)` over the
rows that have one, so the lookup reads the few jobs of one workflow run, never every run kept. A
test asserts SQLite's plan uses the index.

**Protocol 2.9.** The control plane is upgraded first. It decodes `artifacts_from` from a 2.9 plan,
keeps it on the job's row, places the job by it, and sends it only to an agent that says 2.9. A 2.8
agent would run the job and find nothing to download. Until a control plane says 2.9, the agent
plans such a job with an error that names its sources and 2.9, as A82 did calls before 2.8. A 2.8
control plane would place it on any machine.

**`workflows check` and `latem try`.** Check plans `artifacts_from` whatever the control plane
speaks, and prints it under the job: `artifacts from build: runs on the machine that ran them`. Try
warns that a try runs one job, so its download finds only what the job uploads itself.

**Retention.** Unchanged. The sources' files stay under `artifacts/<run-id>/` until `retention-days`
or the 50 GB budget removes them in the daily sweep. The budget evicts the oldest runs first, and a
downloading job follows its upload by minutes. A download that finds the files gone fails with
`E_ARTIFACT`, naming the runs it read.

**What it costs.** On the agent: a plan reads what it already read. A downloading job's compile plans
its own workflow file once more from its workspace, capped as every workflow file is, and its
download makes one indexed query bounded at 64 rows. On docker, an artifact in `runner.temp` is copied
once more on the same disk and removed when the step ends: 48 MB for Wake's DMG. On the control
plane: one list of one to three keys on each downloading job's row, read with the rows the scheduler
already loads for the run, whose `machineId` a finished job keeps. Nothing new is read or written per
tick.

**Not in this amendment.** Artifacts of another workflow run (`run-id:`). `pattern:` and
`merge-multiple:`, which select across a matrix's legs. Those legs may have run on several machines,
and so may jobs whose downloads read from more than one job. A relay for those, which needs a
decision on paid storage. latem's own `release.yml` is such a case: its `smoke` legs run on macOS
and Linux and both read `build`'s artifact. It stays on GitHub's runners.

### Amendment from a pull request that could read every secret

| # | Section | Change | Why |
|---|---|---|---|
| A85 | §5 INV-5, §13.0, §15, A50, A52, A54 | **A pull request's job, one whose ref is under `refs/pull/`, waits in `awaiting_approval` for its commit to be approved on the machine when it asks for one of the machine's secrets or when its runner does not isolate it. Until then no store is asked for anything. `latem approve` gives it what it asks for, for that commit only. A pull request's job that asks for no secret and runs isolated builds as before** | `latem repo add` writes `refs/pull/*/merge` into `allowed_refs` so a pull request's checks run (A54), and gate 8 then admits them without approval. A pull request's job is compiled from its own commit (INV-5), and its secrets were resolved before the first step with no question about who wrote it. So anyone who could open a pull request could name any secret, and any `environment:`, in a workflow of their own, and send the value somewhere. Redaction stops it reaching the log, not the network. On a native runner they needed no secret at all: a step runs as the agent's user, beside secrets.env and the Keychain. §13.0 says approval is the only thing standing there, and for a pull request nothing stood |

**What counts as a pull request's.** The ref this machine normalized and builds, under
`refs/pull/`: `refs/pull/N/merge`, `refs/pull/N/head`, and a merged pull request's ref built by
the commit its event named (A64). The event's name, and its payload's word on whether the head is
a fork, are not asked. Both come from the control plane, and the control plane is outside the
trust boundary (INV-2). The ref settles it alone. A branch's or a tag's run builds only a commit
on that ref: a workflow run's job is pinned to a commit the branch reaches, and any other run to
the commit the ref resolves to. So a pull request's commit builds under a `refs/pull/` ref or not
at all. A fork and a branch of the repository are held alike, which is stricter than GitHub, which
gives a same-repository pull request its secrets. A rule that trusts a same-repository pull
request has to tell the two apart on the machine. One way: the head commit is on a branch of the
repository in the mirror, which only someone who can write to the repository can put there.
It would also trust everyone who can write, with production's secrets, through a pull request
nobody reviewed. That is a choice for the owner of the repository, and not part of this amendment.

**What it would reach.** Two things, and the hold covers both:

- A declared secret. A workflow job's own `GITHUB_TOKEN`, minted by the control plane for the job
  (A52), is not the machine's and does not count. Nor does a called workflow's secret that no
  caller passed (A82), which is looked up as nothing. Every other name would be looked up through
  every link of §15's chain, whichever would answer. The environment, the Keychain, secrets.env,
  pass and commands are all behind the same line, and so is any store added later.
- A runner that does not isolate the job (`native`). Its steps run as the agent's user. There,
  withholding the declared secrets withholds nothing: `cat ~/.latem/secrets.env`, `security
  find-generic-password` and a local socket are a step away. Such a job is held whether it
  declares anything or not. Docker isolates it. It mounts the workspace, the job's caches and the
  actions it uses, and none of the agent's environment, so no store and no `LATEM_SECRET_*`
  reaches the container.

**Where.** Between gate 13, which chooses the runner, and gate 15, which resolves the values:
the first moment both are known, and before any store is asked anything. Gate 15 checks the same
rule again where it reads the values. If anything ever reaches it unapproved, it fails with
`E_SECRET_BACKEND` rather than resolve. A held run moves `preparing → awaiting_approval`, A17's
edge, and its workspace is removed.

**The allowed path is INV-5's approval, unchanged.** `latem approve <run-id>` on the machine
records the commit the run was held at. The next attempt builds it with what it asked for. The
held run's log says which secrets, which environment, and that the runner is native, so the
approver knows what they are giving and to which commit. Nothing the pull request contains can
give it: not its job, its environment, a label, an `if:`, or its payload. Nothing a broker sends
can either, since no inbound command kind can express an approval (INV-2). A push to the pull
request is a new event with a new commit, so a new run, held again. The approval does not
outlive the commit. An unapproved run expires after `approval_ttl` with `E_APPROVAL_EXPIRED`, as
any held run does.

**What it costs.** Nothing per run that is not held: one prefix comparison, after the registry is
read. A held run has already fetched, checked out and read its job, which a run gate 8 holds has
not. Only the job says what it asks for, and the log has to say it. Approving it costs a second
checkout. A
pull request's checks that need a secret now wait for a person, on every push. That is the price
of the rule, and it is why a same-repository rule is named above.

**Not in this amendment.** The permissions of the `GITHUB_TOKEN` the control plane mints for a
fork's pull request. On GitHub it is read-only, and that is the control plane's to decide, in
latem-cloud. `pull_request_target`, which the planner treats like `pull_request`. A run of it
under a `refs/pull/` ref is held like any other. GitHub plans it from the base branch, with
secrets, and which ref latem-cloud sends for it was not checked. Caches a pull request's job writes
and a branch's job later reads. Approval from
anywhere but the machine.

### Amendment from a vault on every machine

| # | Section | Change | Why |
|---|---|---|---|
| A86 | §15, A50, A54, A73 | **OpenVault is a link in §15's chain, after the environment and before secrets.env, when `[secrets] openvault = true`. A workflow job's secret of repo `R` is read from collection `R`: entry `E/NAME` for its environment `E`, then entry `NAME`. A machine-wide name is in no collection. The value is read when the job starts, from the OpenVault service's local socket. A service that does not answer is `E_SECRET_BACKEND`. `latem secrets list`, `workflows check` and the heartbeat's missing secrets count OpenVault's names, and doctor names each repository this machine has no collection for** | The Android build was to move to the desktop, and the desktop had none of its secrets. They had to be typed again on each machine, or copied with `latem secrets copy`. OpenVault now syncs them between the user's machines on the LAN, and latem could take them only by starting the agent under `openvault run --prefix LATEM_SECRET_`. That read every value once, when the agent started, so a value changed afterwards reached no job until a restart. And it kept every value of every repository in the agent's environment, where a native job's step running as the same user can read `/proc/<pid>/environ` on Linux |

**The mapping.** OpenVault keeps one collection per repository, and names an entry by environment.
§15's lookup (A50) already reads a workflow job's name under its repository and its environment,
most specific first, so each of its three names has a place:

| Lookup | OpenVault |
|---|---|
| `R__E__NAME` | collection `R`, entry `E/NAME` |
| `R__NAME` | collection `R`, entry `NAME` |
| `NAME` | none |

The collection is the `[repos.<key>]` key as written. `ScopedName` flattens `latem-cloud` to
`latem_cloud`, and that would name no collection. So a lookup now carries its scope as parts
(`secrets.Lookup`), and the chain gives OpenVault the parts and every other store the flat name. A
key OpenVault cannot hold as a collection name is a miss, and so is an environment that cannot be
a folder (empty, `.`, `..`, or with a `/`). A machine-wide name has no repository, so it has no
collection, and OpenVault is not asked for it. A jobs.yaml job reads only machine-wide names (§15),
so it never reads OpenVault. Giving it a repository scope would change what every jobs.yaml job
looks up, and is not part of this amendment.

**Its place in the chain.** The environment stays first, as the override. OpenVault comes next,
before secrets.env and the Keychain. The vault is the one copy the machines share. A value in a
machine's own store is a copy someone made, and copies are what go stale. After them, a token
rotated in the vault would lose to the old one left in secrets.env, and nothing would say so. The
cost is that a value both hold is the vault's. `latem secrets list` shows `openvault` answering,
and `latem secrets set` warns when it stores a value OpenVault would answer before. Only names
are compared.

**How it reads.** It speaks the service's local API (OpenVault `service.md`). It sends one request
per connection, `get` with the collection and the entry name, and gets one answer. It never runs
the `openvault` command. Without the service, the command opens the vault itself, and on a machine
whose key opens with a passphrase it asks for one on `/dev/tty`: a job would wait for someone who is
not there. The answer says whether the entry exists, so a missing entry is a miss without parsing
stderr. Nothing needs `openvault` on the service manager's PATH (A33), and no process starts per
lookup. A socket that is not a socket, or that another user owns, is refused. The service checks
its peer's user. This is the other direction, for an `OPENVAULT_HOME` somewhere shared. The value is
copied out of the response and the response is zeroed, as every value is (§15).

**When it does not answer.** A service that is not running is `E_SECRET_BACKEND`, retryable. It is
not a miss. The operator said this machine's secrets are in OpenVault. A miss would give a workflow
job an empty secret, which reads as unset (A50), so a deploy would run without its token. This is
A16's rule for a locked Keychain. The service also answers `get` with an error when the machine
holds no such collection: it was never created, or this machine was never scoped to it. latem then
asks for the machine's collections. If the collection is not among them, that is a miss, and the
stores after OpenVault answer. Any other refusal is `E_SECRET_BACKEND`. The service's own message
stays local, in doctor, the way a program's stderr does (`CommandError`). It is another program's
text, and an error string can reach a broker. A service that accepts and never answers times out
after the chain's command timeout, 30 seconds.

**Off unless asked.** A machine reads OpenVault because its config says `[secrets] openvault =
true`, never because a vault happens to be there. A vault whose service is not running would
otherwise fail every job on that machine that reads a secret its other stores lack. That includes
optional secrets, which until then read as unset. Like every `[secrets]` change, it takes effect
when the agent restarts.

**Pull requests.** A pull request's job is held before any store is asked anything (A85), so
OpenVault is asked nothing for it until its commit is approved. The socket answers any process of
its user, and a step on a native runner is one. A85 holds a pull request's job on a native runner
whether it declares a secret or not, and that is what keeps such a step away from the socket.

**What reports it.** Names only, never values (INV-2, INV-4). OpenVault lists a collection from its
index without decrypting it. `latem secrets list` shows OpenVault's names in each configured
repository's collection, and names each repository with no collection here. The vault's other
collections are not listed. `workflows check`, `latem setup` and the heartbeat's missing secrets
(A73) read the same inventory. A name OpenVault holds is not "not set", so the control plane never
shows a machine missing a secret that OpenVault holds for it. `latem doctor` has an OpenVault
section: whether the service answers, the collections it holds for configured repositories, and a
warning naming each repository it holds none for, with `openvault scope` as the fix. A stopped
service fails that check. The heartbeat does not name collections yet. "Machine X lacks collection
Y" in the app is protocol work, and comes after this.

**What it costs.** Per job, one socket round trip for each repository-scoped name a store before
OpenVault does not hold: at most two per declared secret, and one more for each the service
refuses. A
round trip is a local SQLite read in the service. No network, no egress, no polling. A listing
(`secrets list`, doctor, and each readiness beat) is one `collections` request, plus one `list` for
each configured repository the machine holds. A listing reads only the index, so its cost grows
with the number of entries and not with their size.

**Not in this amendment.** Files: a signing keystore or `google-services.json` from OpenVault, at a
temporary path for the job. OpenVault calls that M4. Variables (`vars.*`) from OpenVault, which
would end A68's per-machine mismatches (*A96 reads them*). A machine-wide collection. Writing to OpenVault from
`latem secrets set`.

### Amendment from an agent on another machine

| # | Section | Change | Why |
|---|---|---|---|
| A87 | §19, §22, INV-1, INV-2, INV-5 | **`latem mcp` serves this machine's builds over the Model Context Protocol, on stdin and stdout, to an agent that starts it over ssh. Its tools are `latem list` (and by commit), one run, its log, a wait for it to settle, `latem run`, `latem cancel`, and `latem workflows check --repo`. It never approves: neither `latem approve` nor `latem try` is a tool, nor are secrets, vars, repositories, the service, setup or update. The runs table gains `runs_commit_idx`, on a run's commit as its row has it, or before its ref resolves as its workflow job does** | An agent working in another project, on a laptop, builds on these machines and needs to know exactly when a build has finished and how. latem-cloud's MCP server answers that through the control plane. A machine without one had only ssh and the commands, which an agent drives by parsing columns laid out for a person. And "what did this machine build of the commit I pushed" had no answer but a scan of every run kept |

**How it is reached.** `claude mcp add --scope user mini -- ssh mini .local/bin/latem mcp`. The
agent's client starts ssh, ssh starts `latem mcp`, and the two speak newline-delimited JSON-RPC 2.0,
MCP's stdio transport, until the client closes stdin. latem is named by its path because ssh runs a
command with a short `PATH` (on macOS `/usr/bin:/bin:/usr/sbin:/sbin`), which has neither
`~/.local/bin`, where `install.sh` puts it, nor Homebrew's bin. `latem mcp --help` prints the line
with the running binary's path, chosen as `latem service install` chooses it: Homebrew's link at
the installed version (A78), or else the binary resolved through symlinks. It listens on nothing,
so INV-1 is untouched: the machine is reached as its operator reaches it, by the ssh login they
already allow, and no port opens. It runs as that login's user and reads and writes what that
user's `latem` commands would. Nothing but the protocol is written to stdout.

**What it does.** Each tool is a command and goes through the command's code. The reads are from
state.db and the log files. `startRun` and `cancelRun` go over the agent's socket, and queue or
cancel in sqlite when no agent is up (§7.3). `checkWorkflows` is `workflows check --repo --json`,
without `--fix`. `startRun` names a repository, a job, a ref and inputs, as `latem run` does. The job
is read from `.latem/jobs.yaml` at the resolved commit, so INV-2 holds as it does for the command,
and a ref outside the repository's allowed refs parks the run for approval as it would. Its origin
is `cli`, and its actor is the user's name followed by `via latem mcp`.

**What it does not do.** Approval stays a person's (INV-5). `latem approve` and `latem try` are not
tools, and a held run says in its `waiting` that a person at the machine releases it. That is this
server's choice and not a wall: it runs as a user who could type `latem approve` over the same ssh,
and so could an agent given a shell. What the amendment adds is that latem never offers an agent
the approval as a tool. Nor does it offer secrets, vars, `repo`, `service`, `setup` or `update`,
which change what this machine builds and with what.

*A89: `latem approve` now refuses without a terminal, so an agent with a shell and none, `latem
mcp`'s own ssh among them, is refused too. One that makes a terminal for itself is not.*

**Bounds.** A list is at most 100 runs, and 20 unless asked. A log is read through once per call,
line by line, and at most 1,000 lines come back, each cut at 4,000 bytes. A wait reads one row every
500 ms, for a minute unless asked for up to ten, and answers at once when waiting cannot help: a run
held for approval, or one queued with no agent to start it. Each call opens state as a command does
and closes it, so a configuration reloaded while the session is open is what the next call sees.

**The commit index.** A run's `sha` is NULL until gate 9 resolves its ref, but a workflow job's
commit is in `workflow_json` from the moment it is queued. Migration 0007 indexes
`coalesce(sha, json_extract(workflow_json, '$.sha'))` with `created_at`, and `store.Filter.SHA`
spells the same expression, so the lookup reads the few runs of that commit, whatever their state.

**Not in this amendment.** Re-running a workflow run, which is the control plane's, and which
latem-cloud's MCP server offers. Letting an agent approve under a grant, as latem-cloud lets a
person allow it per environment: a run held here is held by this machine's own policy, and there
is no grant here to give. Following a log as it streams: an agent reads on with `after`.

### Amendment from a keystore in the vault

| # | Section | Change | Why |
|---|---|---|---|
| A88 | §15, A53, A86, INV-4 | **An OpenVault file entry is a secret a workflow job reads as a path. A name that is no secret or variable in a scope is looked up there as a file: one whose last name part, upper-cased with every character but `A`–`Z` and `0`–`9` turned into `_`, is the name, which is OpenVault's rule for `openvault run`. For environment `E` that is a file anywhere in folder `E`; for the repository, one at the top of collection `R`. Its bytes are read as the job starts, a file in chunks having any not on the machine fetched first, and are held in the run's secret set and zeroed with it. Before the first step they are written with `PutTemp` into the job's temporary directory as `latem-secret-<its file name>`, and `${{ secrets.NAME }}` reads as that path. Only a native runner gets one: on any other the job fails before its environment starts, with `E_MISSING_SECRET`, since docker's temporary files are readable by every user in its container. A text file's bytes are registered with the redactor; a binary file's are not, since they reach no environment and no log. A file over 16 MiB, or two files that would set one name, are refused. Listings read a file's size and missing chunks (OpenVault 0.4), and `latem secrets list` shows a file by the name it is read as** | The Android keystore travelled as `ANDROID_KEYSTORE_B64`, in base64 because the chain carries strings, and each job's script decoded it into a temporary directory. The Play service account's JSON and the App Store Connect `.p8` were pasted in as values, and the scripts wrote them back into files. OpenVault 0.4 keeps files, encrypted in chunks and synced like any entry, so the keystore can be the file itself. Since 0.4, too, a listing carries two more fields after a file's kind, so a collection with one file in it failed `latem secrets list`, `workflows check` and the heartbeat's missing secrets with "a listing that does not parse" |

**Why a path, not the bytes.** A keystore is binary, and an environment variable cannot hold a NUL.
A path is also what the tools take: Gradle's `signing.store.file`, fastlane's `json_key`. The copy is
written by `PutTemp` (A53), into the directory only the job's user can open, and goes when the
environment does; nothing else on the machine holds the plaintext.

**Why that name.** `openvault run --env E` already sets each of folder `E`'s files' paths in a
variable named this way, so a build script reads `$UPLOAD_JKS` the same under `openvault run` and
under latem. A secret or variable of the same name in the same scope comes first.

**Not in this amendment.** `latem store check` and `latem doctor` still read the keystore, the
Play service account and the `.p8` as values, by their names in §18; a repository that moves them to
files keeps those values until they learn files too. A docker executor whose temporary files are
private to the step's user. Files for jobs.yaml jobs, which read no OpenVault entries at all.

### Amendment from an agent that could approve over ssh

| # | Section | Change | Why |
|---|---|---|---|
| A89 | §5 INV-5, §19, §21, A27, A85, A87 | **`latem approve` asks for a person at a terminal. When stdin or stdout is not a terminal it refuses with exit 4, before it reads the config or the run. At a terminal it shows the run's commit and why the run is held, which for a pull request's job is what it asks for (A85). It discards what was typed ahead and asks for the commit's short sha, and approves only if what is typed is the start of the commit, 7 characters or more. The store then pins that commit or nothing. No flag skips the question** | A85 holds a pull request's job until `latem approve` lets it reach the machine's secrets, and A87's `latem mcp` never offers an agent the approval. But `latem mcp` is reached as `ssh mini .local/bin/latem mcp`, and an agent holding that ssh can run `ssh mini .local/bin/latem approve <id>` just as easily. Nothing asked who was there. A87 said so, and so did the pull request that added it |

**What counts as a terminal.** The question isatty(3) asks: the terminal driver answers for the
file with its settings (`TIOCGETA` on darwin, `TCGETS` on Linux). A character device is not enough.
`/dev/null` and `/dev/zero` are character devices, and nobody types into either. Both files are
asked: stdin, where the answer comes from, and stdout, where the commit is shown. The check comes
first, so a caller without a terminal learns that it cannot approve and nothing else: not whether
the run exists, and not whether there is a config.

**What it stops.** An agent running commands as an agent ordinarily does, without a terminal:
Claude Code's shell, ssh with a command and no `-t` (which is how `latem mcp` is reached), a
script, a pipe. Each gets exit 4 and a message telling it to ask the person who runs the machine.
Exit 4 is a number of its own so that an agent or a script stops there. It should neither retry
nor read the refusal as a failed approval.

**What it does not stop.** An agent that makes a terminal for itself, with `ssh -tt`, script(1)
or a pseudo-terminal of its own, and types a sha it read from `latem list`. Because type-ahead is
discarded, it has to wait for the question first, and an expect script does. So this is a guard
that keeps an agent from approving in the course of its work. It is not a boundary against
someone who holds the account and means to approve: a user who can run `latem approve` can also
edit `allowed_refs` in `config.toml`, write `state.db`, or read `secrets.env`. INV-5's boundary is
unchanged: no broker can approve, and no inbound command kind can express an approval (INV-2).
This amendment makes the local approval a person's.

**The commit typed is the commit pinned.** A27 pinned whatever commit the row held, in one
transaction, so the commit could not change between the read and the pin. Showing the commit
first opens a window between the screen and the answer. In it, another approval, a build and a
moved ref could hold the run again at a new commit. `store.ApproveCommit` takes the commit that
was shown and pins it or nothing, in the same transaction. A run held at another commit is
`ErrCommitChanged` and stays held, and `latem approve` says to run it again to see the new one.
`agent.Approve`, which `latem approve` calls, now takes the commit.

**Why the short sha.** It is what a person compares by eye with the pull request's page or
`git log --oneline`. Those show 7 characters and latem shows 12. Any prefix of 7 or more, in either
case, names the commit. Typing the run id would not do, since the agent has it already, and
neither would `y`. Typing the commit means the person read the line the approval rests on.

**Platforms.** macOS, and Linux on amd64 and arm64, which is what a release is built for. The
ioctls are made through `syscall`, with no new dependency (§3). On any other platform nothing is a
terminal to `latem approve`, and it always refuses.

**Unchanged.** `latem try` (A76) creates its run already approved for the commit it has just made,
in the row, and asks nothing: the operator runs it at their own working tree. latem-cloud lets an
agent approve only environments a person granted, and never a run held on its machine, which only
`latem approve` releases. `latem mcp` still offers no approval.

**Not in this amendment.** Reading the answer from `/dev/tty`, as sudo does. It refuses the same
callers and adds nothing against `ssh -tt`. Looking at the parent process or the session, such as
`SSH_TTY` or a login shell: what an agent can set is no evidence, and a person in tmux has neither.
A second factor or a signed approval, which would make this a boundary. The case here is an agent
being helpful, not someone holding the account who means harm.

### Amendment from a check that has to answer in a minute

| # | Section | Change | Why |
|---|---|---|---|
| A90 | §9, §12, §14.4, §13.1, §13.3, A53 | **A jobs.yaml job that says `workspace: warm` builds in a directory this machine keeps for it, one per repository, runner and job, instead of a new clone. Each run gives that directory a new `.git`, cloned from the mirror, and brings every tracked file to the run's commit by comparing content, so only files that differ are written. What the repository ignores is left as the last run left it, and what is neither tracked nor ignored is removed. Runs of one job on one runner take turns. A warm workspace unused for `agent.warm_retention`, 7 days unless set, is removed** | ANVerS checks each change an agent makes before it lands, and its second tier has a minute to answer (ANVerS spec §11, LAT-4). §12 gives every run a new clone at a new path. That is why a run is reproducible, and it is also why every run compiles from nothing: a build's incremental state sits beside its sources, in `target/`, `node_modules/`, `.next/`, and a new clone has none of it. A mounted cache (§14) keeps a package store warm and cannot keep that, because a cache may not be mounted inside the workspace and a path that changes every run invalidates what a compiler keyed by path |

**What is kept.** Exactly what the repository ignores. After the checkout, `git status` in a warm
workspace is clean: every tracked file is the commit's, and nothing untracked is there unless
`.gitignore` names it. So a warm workspace differs from a fresh one only under ignored paths, which
is where build tools put what they build. The rule needs no list of directories from the job, and a
repository already maintains it. An ignored file a step wrote is kept like any other, a `.env`
included: the next run of the same job reads it, and that is the meaning of warm.

**By content, not by timestamp.** The new `.git` has an index that holds the commit's tree and no
record of the files on disk (`read-tree`). Refreshing it (`update-index --refresh`) therefore reads
every tracked file and compares what it holds. A file that matches is marked clean and is not
written, so its modification time is what the last build saw, which is what `make`, `cargo` and
`tsc --incremental` decide by. A file that differs, because the commit changed it or because a step
edited it, is written by `checkout --force`. A step that edits a tracked file and restores its size
and timestamps has hidden nothing. The cost is one read of the tracked tree per run, which is the
price of not trusting a timestamp a step could set.

**The `.git` is never kept.** A53 has the reason: every step can write the workspace's `.git`,
through the bind mount on docker and as the same user on native, and a host git reading a `.git` a
step wrote would run its hooks, its fsmonitor and its filter drivers as the agent. A fresh clone
never had the problem, because its `.git` was made after the last step that could have touched it.
A kept directory would have it on every run after the first. So each run clones a new `.git` beside
the tree (`clone --local --no-checkout`, hard links, as §12's) and moves it in, and the old one is
removed without being read, whatever it has become. The agent runs git only in a `.git` no step has
seen.

**Which directory.** `warm/<repo>/<runner>/<job>/tree`, beside `mirrors/` so the clone hard-links.
Since A130 it is `warm/.changes/<repo>/…` for a changes run. On a Docker runner it is
`warm/.branches/<repo>/…` for a branch or a tag and `warm/.pulls/<repo>/…` for a pull request.
The runner is in the path because two runners are two toolchains. The job is in it because two
jobs' outputs are not each other's. The path is the same every run, so what a tool wrote with an
absolute path in it still names the right place. Beside the tree, and outside what a step is given,
are a record of the commit and run it was last used for and the lock.

**Turns.** One run holds a warm workspace at a time. Another run of the same job on the same runner
waits for it, for as long as its own job's `timeout` allows, since the job's wall clock starts when
the run does (§9). A run that waits it out fails with `E_SOURCE` and says what it waited for. The
hold is a gate inside the agent and a `flock` beside the tree, which is what `latem cache prune`,
another process, meets.

**Where the question is asked.** Whether a job is warm is in the registry, and gate 11 reads the
registry from the workspace gate 10 makes. So gate 10 first reads `.latem/jobs.yaml` from the
mirror at the same commit, by object id. Nothing is decided from that reading but which directory
the checkout uses. Gate 11 still reads the job from the workspace, and gates 12 to 15 admit it from
there, so INV-5 is where it was.

**When it cannot be warm.** The log says why, and the job builds in a fresh clone:

- a repository with submodules or git-lfs. Both keep their objects under the superproject's `.git`,
  which a warm workspace replaces each run, so both would be fetched again every time;
- a workflow's job. A workflow file has no key for it, and adding one would stop the file being a
  GitHub workflow;
- a workspace git cannot bring to the commit: a directory a step left unwritable, say. It is
  removed and made again from nothing, once, and that run is a cold one.

**What it does not promise.** Isolation between runs of one job. Whatever an earlier run left under
an ignored path, a later one builds with, so a warm job's runs trust each other as far as their
build tools trust their own caches. That is the same trust a mounted cache already asks (§14), and
it is why warm is asked for job by job and is never the default.

**Disk.** A warm workspace is a build's whole output and grows with it. The daily pass removes one
no run has used for `agent.warm_retention`, and every one not in use when a runner is below its
disk floor (§14.4). `latem cache ls` lists each with its size, and `latem cache prune` removes the
unused ones by hand, `--aggressive` all that nothing holds. A job that loses its warm workspace
only starts cold.

**What it costs.** Per run of a warm job: one hard-linked clone of the mirror without a checkout,
one read of the tracked tree, and a write of the files that differ. No network. A fresh clone's
checkout writes every file, so a warm run writes less than a fresh one from its second run on. Per
run of any other job: nothing. On disk: one build tree per warm job per runner, bounded by the
retention above.

**Measured**, on 2026-11-12, on the MacBook's native runner, with the ANVerS repository's Rust
workspace (cargo 1.99.1) and a build of this amendment's code as a second agent beside the
installed one:

| Job | First run, nothing kept | Same commit again | One file changed |
|---|---|---|---|
| `cargo test -p anvers-gate` (12 tests) | 9.0 s | 1.5 s | 1.7 to 2.2 s |
| `cargo test --workspace --no-run` (ten crates) | 12.6 s | | 3.9 s |

The first column is also what every run cost before, since a fresh clone is a first run every time.
In the second, cargo found nothing to do: no file had been written, so no timestamp had moved. In
the third, the changed file was in `anvers-oplog`, at the bottom of the workspace, and cargo
compiled it and the six crates above it and none of their dependencies. The times are whole runs,
from the command to the run's last state, and the changes in the third column were sent as A91's
changed files. On the same Mac's docker runner a run of a small repository's warm job took 0.4 s.
The two workspaces were 0.7 and 2.9 GiB.

That docker run also found a hole in the first version of the cleanup. A commit that removed
`.gitignore` left the old file behind, untracked, and `git clean` obeyed it once more before
removing it, so a directory this commit did not ignore survived a run. The clean now repeats until
a pass removes nothing.

**Not in this amendment.** Workflow jobs. A warm workspace shared between jobs, or between runners.
Several warm workspaces for one job, so that runs need not take turns. Submodules and git-lfs.

### Amendment from a change that was never pushed

| # | Section | Change | Why |
|---|---|---|---|
| A91 | §5 INV-2 and INV-5, §7.3, §8, §12, §19, A57, A76, A87, A89 | **A changes run builds a commit this machine already has with a set of files changed on top of it. The caller sends the base commit, each changed file whole and the paths removed, as JSON. The command makes them a commit on no ref in the agent's mirror, a child of the base, and queues a run pinned to it and approved for it, as `latem try` does for a working tree. `latem run --changes FILE` takes them from a person. `latem mcp`'s `startRun` takes them from an agent, only for a repository whose config says `agent_changes = true`, only on a base in the history of a ref its `allowed_refs` admit, and only as a job the base's `.latem/jobs.yaml` declares, which the changes may not touch. The job reads the base as `$LATEM_BASE_SHA` and the changed paths from the file `$LATEM_CHANGED_FILES` names** | ANVerS checks an agent's change before it lands, so before any push (LAT-5). `latem run` builds a ref a remote has. `latem try` builds a working tree, and wants a checkout on the build machine and a person at it, and A87 kept it from agents for that reason. An ANVerS daemon has neither a checkout there nor a push: it has the base it started from and the files it changed. Sending a whole tree for every check is what makes a check slow. With A90 the build machine already holds the base, built |

**The changes.** One JSON document, the same from a person's file and in an agent's tool call:

```json
{"base": "0f3c…40 hex characters",
 "files": [{"path": "src/lib.rs", "text": "…"},
           {"path": "assets/logo.png", "base64": "…"},
           {"path": "ci/test.sh", "text": "…", "mode": "755"}],
 "remove": ["src/old.rs"]}
```

A file is sent whole, as text or, for bytes that are not UTF-8, as standard base64. Whole files
and not a diff, because a caller that has no checkout has no diff tool either, and a patch that
does not apply is one more way to fail. A file keeps the mode the base has it at unless `mode` says
`644` or `755`, and a new file is `644`. `remove` lists paths the base has and the result does
not. At most 5,000 paths and 16 MiB of files: it is for what one change touches, and the base it
is relative to is what keeps it small. Bytes are stored as sent, with no filter and no line-ending
conversion.

**What is refused, before anything is written.** `update-index --index-info` takes any record it
is given, so every rule a working tree would have enforced is enforced by latem: a path that is
empty, absolute, not clean, has a `..` part, a backslash or a control character; a path under a
`.git` by any spelling a filesystem here folds to it (`.GIT`, `.git.`, `git~1`); a path written
twice, or written and removed; a remove of a path the base does not have as a file; a write where
the base has a directory, a symbolic link or a submodule; a file under a path that is a file,
unless the same changes remove that file. Each refusal names the path. The first test of the
commit builder found the first two the hard way: git wrote a tree with `.git/config` in it, and one
holding both `dir` and `dir/inner.txt`.

**The commit.** `read-tree` of the base into a temporary index, `hash-object -w --no-filters` of
each file, `update-index --index-info`, `write-tree`, `commit-tree -p <base>`. A tree equal to the
base's is the base, and no commit is made. The author, committer and dates are fixed (`latem`, the
base's own commit date), so the commit is a function of the base and the changes: the same changes
on the same base are the same commit, and a caller that asks twice finds one run by one name
(`listRuns` by `sha`). The message says how many paths changed and on which commit.

**Into the mirror, as A76 wrote into it.** The command writes objects and nothing else. The index
is a temporary file; no ref, `FETCH_HEAD` or pack is touched, so nothing the agent's own fetches
lock is written, and A57's rule stands as A76 narrowed it. A base the mirror does not have yet is
fetched by its name from the repository's remote, with this machine's own credential, under no
ref. A machine with no mirror of the repository gets one first, as gate 6 makes it.

**In the queue and at the gates.** The command writes the run's row itself, as latem try does, for
the same two reasons: it is approved for exactly its commit, and it is marked local, with the base
beside the mark. No `RunRequest` field carries either, so no broker can make one (INV-2). A local
run skips gate 6's fetch and gate 7's normalization, is admitted at gate 8 by its approval, and is
refused, never parked, if the approval is not for its own commit. From gate 10 on it is a run: its
job is read from the commit (INV-5), in a fresh clone or its warm workspace (A90). It is not a
workflow run's job. It has no event, no needs and no token, and it runs whatever `latem run` would
have run under that name. Nothing about it reaches a control plane, as for a try.

**What the job is told.** `LATEM_SHA` is the commit that was made and `LATEM_BASE_SHA` the commit
the files were changed from. `LATEM_CHANGED_FILES` names a file in the job's temporary directory
with the changed paths, one to a line, as `git diff --name-only` lists them, removed paths
included. A job that tests only what a change touches reads it. One that wants the diff has both
commits in its workspace. The log names the first twenty paths and counts the rest.

**Who approves.** Whoever runs `latem run --changes` is the approval, as with `latem try`: they
have a shell on the machine as its user, and the files are theirs to send. It asks for no terminal,
as A89 left `latem try` asking for none. A89's question is for a run somebody else's event made and
this machine held; a command that builds its caller's own files has nobody else to ask about. An
agent reaching the machine through `latem mcp` is a different caller. A87 gave it no approval at
all, and A89 closed the way round that. This amendment gives it one, of a narrow kind, and says who
gives it:

- **A person, at the machine, beforehand.** `agent_changes = true` under `[repos.<key>]`. Off
  unless written. Without it `startRun` refuses and names the line. It is read from config.toml on
  each call, so a reload is not even needed to take it away.
- **On a base the repository already admits.** The ref, `main` unless given, has to match
  `allowed_refs`, and the base has to be in its history: as the mirror has the ref, or, when the
  mirror is behind, as the remote has it now, read with `ls-remote` and fetched by name under no
  ref. So an agent cannot build on a pull request's head, or on a commit only an approval let
  through.
- **As a job the base declares.** The job has to be in `.latem/jobs.yaml` at the base, and the
  changes may not write or remove that file, in any capitals: a Mac's disk opens `.LATEM/Jobs.yaml`
  as the same file, and a checkout holding both would leave whichever was written last. The
  commands that check a change are then not the change's own to write. A change to the registry is
  pushed and reviewed like any other.

That is a rule about the registry and not a sandbox. A job's steps run the repository's own
scripts and build its own code, and the changes can change both. On a native runner they run as
the agent's user (§13.0). The line in config.toml is the operator saying this agent's code may run
here, for this repository, with what that repository's jobs can reach. It is the same decision
`allowed_refs` records for a branch, made for an agent's working copy.

**What it costs.** No network when the mirror has the base. One temporary index of the base's
tree, one blob per changed file, one tree and one commit in the mirror, left unreachable and
collected by §14.4's gc after thirty days. One sqlite row. On an agent's run, one `merge-base`, one
blob read of the registry, and, only when the mirror's ref does not hold the base, one `ls-remote`
and one fetch. Nothing per tick, and nothing on a control plane.

**Not in this amendment.** A diff or a patch as the changes. Symbolic links and submodules in
them. Changes on top of changes, except by sending the union against the base. A workflow's job
for an agent, which would need the workflow file held as the registry is. An agent's changes on a
machine reached through latem-cloud, which would carry code through the control plane (§17).

### Amendment from a caller that is a program

| # | Section | Change | Why |
|---|---|---|---|
| A92 | §16, §19, §22, A42, A87, INV-4 | **Every run leaves a result beside its log: each step and how it ended, and the problems the steps' output named, each with its severity, file, line, column, message, the tool's code for it and the tool's own suggested fix when it gave one. It is read off the log's frames, after the redactor, by readers that each know one tool's format: rustc and clippy, `cargo test`, the go compiler, vet and the linters built on them, `go test`, tsc, `bun test`, vitest, biome, pytest, and anything that prints `file:line:col: error:` as cc, clang, swiftc and xcodebuild do. A step names a problem itself with `::error file=…,line=…::`. `latem result <run-id>` prints it, `--json` for a program. `latem mcp`'s `waitForRun` and `getRun` return it with the run, and `waitForRun` tells a client that sent a progress token each state and each step as it ends** | ANVerS records each check as evidence: a status, and structured errors, each with what broke, where, and a likely fix (ANVerS spec §4, LAT-7). A run gave it a state and a log. Its own runner kept the last forty lines of output and called that the summary, and an agent handed forty lines of a test runner's epilogue has to go and find the compiler error above them. A87's `waitForRun` already waited in one call, for up to ten minutes; what it returned was a state |

**What a problem is.** A line, or a few, in a step's output that a tool wrote to say something is
wrong at a place:

```json
{"severity": "error", "file": "crates/anvers-gate/tests/gate.rs", "line": 458, "column": 5,
 "test": "latem_e2e_fails", "tool": "cargo-test", "step": "test",
 "message": "assertion `left == right` failed: the change broke arithmetic\n  left: 2\n right: 3"}
```

`code` is the tool's name for the kind of problem (`E0308`, `TS2322`, `clippy::ptr_arg`,
`lint/style/useConst`), and `test` the failing test's name. `help` is the fix the tool suggested: a
compiler's `help:`, with the corrected line when it printed one, or a linter's safe fix. latem
never writes one of its own. A caller that wants a likely fix where the tool gave none has the
message and the place, which is what a person would have. A path a tool wrote absolute, because it
was given the workspace that way, is made relative to the workspace.

**The readers do not guess.** Each was written against what its tool prints, kept in
`internal/result/testdata` as the tool printed it on this project's machines, with the versions in
the test. A line is a problem only when it names a place the way a tool that found something does.
`error: could not compile`, a script's `error: something went wrong` and a timestamped log line
that says `error:` are not problems. Neither is `main.go:12: starting`, which is what
`log.Lshortfile` prints: the go reader wants a column, as the compiler gives one. What the readers
miss is still in the log, and `getRunLogs` is still there. A format nobody has written a reader for
yields a result with its steps and no problems, never a wrong one.

**A step that passed has no errors.** The readers recognise shapes, and a step that exits 0 while
printing the shape of an error was showing one: a compile-fail test's expected diagnostics, a tool
listing what it fixed. So a successful step keeps the warnings found in it and loses the errors.
What a step wrote itself with `::error` is its own statement and stays.

**Where it comes from.** The collector is one more sink of §16's pipeline, beside the file, the
ring and each broker's. It receives the frames the file sink writes, so every line it reads is
redacted, and a problem's message holds nothing the log does not (INV-4). The run tells it where
each step begins and ends; only a step's stdout and stderr are read, never the agent's own lines.
Workflow commands never reach a sink as written, since the emitter renders them (A42), so the
emitter hands an `::error`, `::warning` or `::notice` on with its parameters, redacted the same
way.

**The document.** `<logs>/<run-id>.result.json`, written by rename when each step ends and when the
run does, so a reader mid-run sees whole steps and never part of a file. It carries the run (repo,
job, ref, commit, a changes run's base, inputs, runner, whether the workspace was warm), its state
and whether that is settled, its error code and message, its steps (name, outcome, exit code,
duration, counts) and its problems, errors first, each kind in the order it was printed. At most
100 errors and 50 warnings are kept, a message is cut at 2,000 bytes and a suggestion at 1,000,
and `dropped` counts the rest: a build that prints ten thousand errors has one problem, and it is
in the first hundred. A problem printed twice in a step, as cargo prints a library's warnings again
for its tests, is one. Lists are `[]` when empty, never `null`. `inputs` is how a caller tells its
own runs apart, a tier or an attempt, without latem knowing what those are.

**Reading it.** `latem result <run-id>` is for a person: the run's ending, a table of steps, then
each problem with its place, message and suggestion. `--json` is the document. Both exit 0 whatever
the run's state, as `latem logs` does. A run with no stored result, because it never started a step
or its log's retention removed it, answers from its row and says that is all there is. A run its
agent did not see end takes its ending from the row, and says so.

**Through MCP, with nothing to poll.** `waitForRun` returns the settled run with its result, so one
call starts a run and one more has its evidence. `getRun` returns it too, for a run still going
with the steps so far. A listing does not carry results. A client that sends `_meta.progressToken`
with `waitForRun` receives a `notifications/progress` for each state the run enters and for each
step as it ends, with its outcome, time and error count, before the call's answer: results as they
arrive, on the one connection, for a client that wants them. The wait itself is unchanged from
A87: it reads one sqlite row every 500 ms on the machine, and now one `stat` of the result file
beside it for a client that asked for progress.

**Retention and cost.** The result is swept with its log, after `agent.log_retention`, never
compressed, since it is read by name, and never under a live run. Per line of output, a handful of
anchored regular expressions on a line the pipeline has already split and redacted. Per step, one
file write of a few kilobytes, bounded at well under a megabyte by the caps above. Nothing is
added to a run's row, which the queue and every listing read, and nothing is sent to a control
plane.

**Measured**, in A90's setup, through `latem mcp` over stdio: a change to one test file of
`anvers-gate`, sent as changed files, was built, run and answered in 2.2 s, as one `startRun` and
one `waitForRun`. The failing test came back with its file, line 458, column 5, its name and the
assertion's two values. A change that did not compile came back in 1.7 s as `E0308` at
`crates/anvers-gate/src/lib.rs:22:5`.

**Not in this amendment.** Sending results to a control plane, which is protocol work and belongs
with latem-cloud's own MCP server. Problem matchers a repository declares for a tool of its own;
until then `::error file=…::` is how a script says it. Kotlin and Gradle, jest, and xcodebuild's
test failures, which need their own readers. Coverage, and which tests ran: ANVerS's risk score
asks for both (ADR-0009), and neither is in a log in a form worth trusting.


### Amendment from the first build v0.9.0 read

| # | Section | Change | Why |
|---|---|---|---|
| A93 | A92 | **The biome reader takes every diagnostic biome prints, not only the linter's: a syntax error (`a.ts:2:10 parse`), imports out of order (`assist/source/organizeImports`), and a file the formatter would change, whose header has a file and no line (`data.json format`), so its problem has none. A terminal hyperlink is dropped before a line is read, as a colour is; `biome ci` writes one around each rule's name, into a pipe too. And a problem a step names with a workflow command, which a reader also finds in the step's output, is one problem: the reader's** | The first build a machine took on v0.9.0 failed on `biome check`, over one JSON file that was not formatted, and its result said the step failed with 0 errors. A92's reader wanted `file:line:col` and a category of two words or more. Biome's formatter prints a file and one word, and its parser a place and one word, so neither was read. Capturing every form to fix that showed two more gaps. `biome ci` colours its output unasked, and the link's escape sat inside the header. And where `GITHUB_ACTIONS` is set, which is every workflow job, it writes `::error` commands and then its own report, so reading the report as well would have counted each problem twice |

**A problem can have a file and no line.** `line` and `column` were optional in the document from
the start, and until now every reader set them. A file that is not formatted is wrong as a whole,
and biome says so: `data.json format ━━━`. Its problem is `{"severity": "error", "file":
"data.json", "code": "format", "tool": "biome", "message": "Formatter would have printed the
following content:"}`, in biome's words, which differ between `biome check` and `biome ci`. A
caller that maps problems to places must take a file alone. The line a biome run ends with,
`check ━━━` and then "Some errors were emitted", names no file and is not a problem.

**One problem said twice is one.** A step's own `::error` and a reader's problem are the same when
they have the same file and severity, the same line where both give one, and either the same
message or the same code. The reader's is kept, because it has the tool's name and its fix. The
step's own is kept whenever no reader's matches it: the step passed, so the readers' errors were
dropped (A92), or nothing reads that tool. Biome's command puts a formatter's problem on line 1
and its report gives it none, which is why a line on one side only is no difference. On four files
with seven errors and one warning, `biome ci` wrote seven commands and a report of eight
diagnostics, since the formatting a syntax error stopped has no command, and the result has seven
errors and one warning, each once.

**Measured.** The log of the build that showed this, read again by the new reader: one error,
`format`, at the JSON file. The captures are biome 2.5.11's, in `internal/result/testdata` as
`biome-check.txt`, `biome-ci.txt` and `biome-ci-github.txt`.

**Not in this amendment.** A path in a workflow command is still as the step wrote it, not made
relative to the workspace as a reader's is. A tool that says a problem twice in different words
and under no code is still two.


### Amendment from a plan an agent could read and not act on

| # | Section | Change | Why |
|---|---|---|---|
| A94 | §19, §21, A60, A69, A74, A89 | **`latem setup apply <item-id>... [--kind K] [--json]` closes an item of `latem setup --json`'s plan as the setup screen would, without the screen. It runs an item's commands under A60's rules, writes its config.toml changes through the same edit and load gate, and then moves the running agent onto them as A74 does. `--kind K` is every item of K and then K itself, whose label goes on only once its proof passes in a step's environment. An item that is only a person's commands or words is refused with exit 4, and so are `allow_unisolated` and `require_pinned = false` when stdin or stdout is not a terminal. `--json` prints the plan afterwards** | `latem setup --json` (A69) tells an agent everything in the way of each kind of build, and how each thing closes. Nothing but the screen closed one, and the screen wants a person at a terminal. An agent setting a machine up could read the plan and act on it only by editing config.toml by hand, which A54 moved away from. On a MacBook, Android was off with two settings in its way, `JAVA_HOME` and `ANDROID_HOME` on the macos runner, and no command wrote them |

**One code path.** Each id is looked up in a plan built afresh, as `setup --json` builds it. An item
closes as the screen's Enter would close it, in the screen's order: its commands if it has any, a
person's commands if it has those, its config changes, or words. Commands go through `runItem`, the
screen's own. Each argv runs with stdin closed and in a session of its own, so nothing it starts can
ask for a password. Homebrew runs with `HOMEBREW_NO_AUTO_UPDATE` and
`HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK`, and a keg-only install's `path_prepend` and env are written
for the runner. A program that is not installed is said and not run, and so is a Homebrew this
account cannot write. Config changes go through `applyChanges`, one `editConfig` at a time, which
refuses an edit whose result would not load. After each item the machine is looked at again, and the
item is closed when the new plan no longer has it. A command that succeeds and leaves the item in
the way is a failure, and says what the machine has instead.

**The switch.** `--kind K` takes every item of K, in the plan's order as apply starts, and then K
itself, as the screen's space bar does. An item that appears only once another closes, as Android
platform-tools does once there is an SDK, is for the next run. K itself is its label on its runner,
written only with nothing in the way and after `proveKind` passes. That is the proof run with the
service's PATH and the runner's env and nothing from the shell apply was started in. A proof that
fails exits 1 with what its probe printed, and no label is written. Ids with `--kind` are looked
up in K alone, because one id can be in several kinds (a repository's secrets are an item of each
kind its jobs are), and K is not switched on: an agent closing one item of several is not told the
kind failed because the rest are still there. `--kind K` alone switches it. A kind with no label, such as iOS, comes with a runner's `xcode` and `macos`
labels, and which labels a runner carries is the person's to say, so apply says so and exits 4. One
that needs another operating system exits 1. Apply never takes a label away.

**A person's.** Exit 4, A89's number for "stop and ask the person who runs this machine". An item
whose only fix is commands for a person, such as a JDK from a Linux distribution's package manager
(sudo) or a secret's value, is refused at a terminal or not, and its commands are printed for the
person to type. latem does not type them. An item that is only words, such as Xcode, is the same.
`allow_unisolated = true` and `require_pinned = false` each give something up, and each is written
only for a person at a terminal: stdin and stdout both, by A89's isatty(3) check. There it shows what
the setting gives up, discards what was typed ahead, and asks `[y/N]`, which defaults to no, as the
screen asks. A no exits 1, as `latem approve` does for Enter. Off a terminal the refusal prints the
line the person types at one: `latem setup apply unisolated`.

**The agent.** Once, after everything, when config.toml changed: a reload, and where the reload left
something for a restart, such as a new runner or a runner's labels, SIGUSR2, so the agent restarts at
its next idle moment (A74). Apply names what the reload deferred and what came of the restart. With
no agent running it says so, and with no service installed it says that too, and goes on: the next
agent to start reads the file.

**What it says.** A line per item on stderr: what ran, what was written, what is left. Then each kind
an item was in, where it stands, and each thing still in its way with how it closes. With `--json`,
stdout is the plan afterwards, the bytes `setup --json` would print. Exit 0 when every item named was
closed. Exit 1 when one was not: a command failed, a proof failed, or a person said no. What came
after it is not tried, because the plan puts a JDK before what runs on it. Exit 2 for an id or a kind
the plan does not have, before anything is done, listing the ids there are. Exit 4 when one is a
person's, and when both happened, 1.

**Measured.** On the MacBook's own config, copied to a scratch directory with its control plane off:
`setup apply java-home android-home` wrote both settings and Android was off with nothing in the way.
`setup apply --kind android` ran `javac -version` and `adb version` in a step's environment and added
the label `android` to the macos runner, and Android was ready.

**What it does not do.** It never runs sudo, accepts a licence or installs Xcode: those items are a
person's commands or words, and are refused. It never writes `allow_unisolated` or
`require_pinned = false` off a terminal. Nor does it set a secret: `latem secrets set` reads a value
only a person has, and `latem secrets copy` (A73) moves one from another machine. It is not a tool on
`latem mcp`, which A87 keeps to builds: applying stays a command in a shell on the machine, where an
agent's harness shows the person each one before it runs. `readiness.Build` reads what it read.

**Not a boundary.** The terminal check stops an agent that runs commands as agents ordinarily do,
with no terminal. One that makes a terminal for itself, with `ssh -tt` or script(1), is asked the
question and can answer it. As with A89, this keeps an agent from giving up isolation in the course
of its work. It is no wall against whoever holds the account, who could edit config.toml.


### Amendment from an agent that could see the runs and not the machine

| # | Section | Change | Why |
|---|---|---|---|
| A95 | §19, A69, A70, A87 | **`latem mcp` gains `getReadiness`, a read-only tool that returns the plan `latem setup --json` prints, as structured content, through the same code. With `repo`, a `[repos.*]` key, it keeps only the kinds with a job from that repository. It has the two minutes the agent's own look has (A70). No tool applies the plan** | An agent reaching a machine through `latem mcp` over ssh (A87) saw its runs and not what the machine can build or what stands in the way. That answer is `latem setup --json`, a read like `workflows check --repo`, which A87 already offers as `checkWorkflows`. Without it, an agent setting a machine up, or asking why a job never comes here, needed a shell on the machine to read it |

**What it returns.** `runSetupPlan` writes the plan into a buffer, as `checkWorkflows` runs `workflows
check --json`, and the tool reads it back into `readiness.Plan` and returns that. The answer is the
document `setup --json` prints: every kind, its state, runner and label, its items with their ids,
`run`, `yours`, `config` and `manual`, its notes and its proof. It reads every repository from this
machine's mirror, or else GitHub through a temporary clone, never writing a mirror, and probes the
toolchains.

**Narrowed to a repository.** `repo` keeps the kinds whose `repos` name it, each whole, with the jobs
it could not classify and the repositories it could not read that are its own. A key that is not
under `[repos]` is refused, with the keys there are, as `startRun` refuses one. An argument the tool
does not take is refused, as every tool here refuses one.

**What its description says.** What each state means, and how each item closes: `run` and `config`
with `latem setup apply <id>` in a shell on the machine (A94), or `--kind <name>` for a kind's items
and then the kind itself; `yours` and `manual` by the person, whom the agent asks; an item with a
`warning` only by the person, at a terminal. And that this server applies nothing. The server's
instructions at initialize say the same in a sentence, and `latem mcp --help` names the tool.

**Bounded.** The look gets two minutes, `readinessTimeout` for the heartbeat's look (A70), so a
Docker daemon that does not answer holds a call up by no more than that. A look that runs past it is
refused with the bound and the command that reads with none, `latem setup --json` on the machine. So
is one the client cancelled, or stopped by closing stdin while it ran. A look stopped part way still
produces a plan: a repository it did not finish reading is `unread`, and a probe cut short finds no
Xcode. That plan would be taken for the machine, so it is never returned. Each call opens what it
reads and closes it, as A87's tools do, so a repository added mid-session is in the next answer.

**What it does not do.** Apply anything. There is no tool for `setup apply`, `setup`, the service,
secrets or `approve`, and A87's line stands: what changes what this machine builds, or with what, is
a command in a shell on the machine, where an agent's harness shows the person each one first. It
does not read state.db or the agent, and it touches no file but a temporary one of its own.


### Amendment from variables that stayed on each machine

| # | Section | Change | Why |
|---|---|---|---|
| A96 | §15, §19, A50, A68, A86 | **With `[secrets] openvault = true`, a workflow job's `vars.NAME` of repo `R` in environment `E` is read from OpenVault too: collection `R`, entry `E/NAME`, then `NAME`. Only an entry of kind variable answers, never a secret or a file. In each scope the vault comes before config.toml, and the environment's scope before the repository's. A run, a plan, the heartbeat's digests, `latem vars list` and `latem workflows check` read through one lookup. The vault is asked only when an expression reads `vars`. A service that does not answer then fails the job with `E_SECRET_BACKEND`, retryable, and refuses the plan with it. While it does not answer, the heartbeat says the digests it read last, kept on disk. The wire is unchanged** | The user keeps every secret in OpenVault, and workflow variables stayed in each machine's `config.toml`. A machine new to a repository had none of them, and A68 keeps a job off a machine whose variables differ from those of the machine that stands for the repository. So a new machine took no job that reads a variable until someone copied each value into its config by hand, and each copy is one more that goes stale. Reading the code for this found that a stopped service failed a secret's job with `E_MISSING_SECRET`, rejected and not retryable, which A86 said it would not |

**The lookup.** §15's rule for secrets, which A86 follows: the most specific scope first, and
in each scope the vault before the machine's own copy.

| A job of repo `R` in environment `E` reads `NAME` from, first that holds it | |
|---|---|
| OpenVault, collection `R`, entry `E/NAME` | the environment's, shared |
| config.toml, `[repos.R.environments.E.vars]` | the environment's, this machine's |
| OpenVault, collection `R`, entry `NAME` | the repository's, shared |
| config.toml, `[repos.R.vars]` | the repository's, this machine's |

A job in no environment reads the last two. The vault comes first because it is the copy every
machine shares, and a machine's own copy is the one that goes stale. An environment's value in
config.toml still beats a repository's value in the vault, as A50 has the environment over the
repository. `repovars.Set` is this lookup, and every reader uses it.

**Variables only.** A secret is masked in a log and a variable is not, so no secret may reach the
`vars` context. The listing gives each entry's kind, and only variable entries are read. Each read
checks the kind again, since an entry can change between the two requests. A secret entry named
like a variable is still a secret, and a file is never a variable. The other direction stands: a
variable entry answers `secrets.NAME` (A86), where it is only masked. An entry deeper than one
folder is left out. So is a name outside GitHub's rule for a variable, or one starting `GITHUB_`.

**Off unless asked.** Only a machine whose config says `[secrets] openvault = true` asks the vault
for a variable, as for a secret (A86), and the setting takes effect when the agent restarts.
Without it nothing changes.

**When it is read.** The `vars` context is now worked out when an expression first reads it
(`expr.Deferred`), not when the scope is made. A run reads the vault once for its job: one listing
of collection `R`, and one read of each variable entry in it, every environment's, since the job's
environment is known only as it compiles. A job none of whose expressions names `vars` asks nothing,
so it runs while the service is down. A plan reads the repository's own variables once, when one of
its expressions reads `vars`. `latem workflows check` and `latem setup` read each repository once per
look, and `latem vars list` once per repository.

**When the service does not answer.** A job that reads `vars` fails before its environment is
prepared, with `E_SECRET_BACKEND`, retryable, and the message names the service and the command
that starts it. If the failure also made the compile fail, the compile's error is not what it says.
The job never runs with the variable empty, nor with config.toml's copy alone, which is the stale
answer this order exists to avoid. A plan that reads a variable is refused whole with
`E_SECRET_BACKEND`, since one made with the variable empty would place or skip jobs on a value the
repository never gave. An expression that reads `vars` together with a step's output is answered as
that step starts. If it is the job's first read and the service does not answer then, that step
fails. `latem workflows check` says where a workflow reads `vars` that the service did not answer,
with `openvault service install`, and counts config.toml's. `latem vars list` says so and lists
config.toml's.

A stopped service failing a secret's job also becomes `E_SECRET_BACKEND`, retryable, as A86 said.
`secretOutcome` had not learned OpenVault's error, and gave `E_MISSING_SECRET`, rejected.

**The heartbeat.** A68's digests are of what a job reads: the repository's own variables, the
vault's over config.toml's, and no environment's. They are not read per beat. Every minute, and at
once after a reload, the agent reads each configured repository's own variables from the vault, and
the heartbeat reads that copy. A run reads the vault afresh, so only placement can lag a change in
the vault, and by about a minute.

A service that does not answer changes nothing the heartbeat says: it keeps the digests read last.
Meanwhile a job that reads a variable fails and is retried, and once the service answers the answer
is the vault's again. Saying config.toml's alone would set this machine apart from its peers, and
put a difference in Needs you, over a service that restarts. The wire cannot say "unknown" for one
repository: a 2.4 control plane reads an absent `vars` as a repository with no variables. So the
digests are kept in `~/.latem/openvault-vars.json`, mode `0600`, written only when one changes. It
holds digests, which the heartbeat sends anyway, and never a value. An agent that starts before its
service answers, as at login, says what the last one read. Only a machine that has never read the
vault says config.toml's alone until it does.

**What it costs.** All of it is local socket calls to the service, which reads its index or a
SQLite row: no network and no egress. A job that reads `vars`: one listing and one read per variable
entry of its collection. A job that reads none: nothing. A plan that reads `vars`: one listing and
one read per repository-level variable. The agent, per minute and per configured repository: one
listing and one read per repository-level variable, or for a collection this machine does not hold,
one refused listing and one `collections`. A service that does not answer stops that minute's reads
at the first repository. Nothing per beat, and the file is written only on a change.

**The wire.** Unchanged: protocol 2.4's digest map per repository. latem-cloud needs no change.
Values never leave the machine (INV-2).

**Pull requests.** A pull request's job reads its variables as it reads config.toml's, before any
approval. A variable is not a secret, and A85 holds back secrets and native runners. The read is
the agent's, over its own socket, never a step's.

**Moving them.** `openvault set R/NAME --var` or `R/E/NAME --var` on a device that may write `R`,
the value on stdin, or `openvault import-env --collection R --env E --var NAME FILE` for an
environment's from a file. `latem vars list` shows each variable's source and
which answers, and `latem vars set` warns when the vault holds the name it sets. latem never writes
to the vault. A value can stay in config.toml for as long as the vault does not hold it, so the
move can be one variable at a time.

**Not in this amendment.** What `latem setup` says of a vault: the setting that turns it on, a
service down, a collection or a name missing. That follows (*A97*). A machine-wide variable, which has no
collection. Writing to the vault.


### Amendment from a plan that said `latem secrets set` to a machine with a vault

| # | Section | Change | Why |
|---|---|---|---|
| A97 | §15, §19, A69, A73, A86, A94, A96 | **`latem setup` reads OpenVault before it names a fix for a secret or a variable that no store here holds, and names the step that closes the gap. A vault on this device that answers and holds one of the machine's repositories, which the config does not read yet, is counted as though it were read, and turning it on is a config item, `openvault-on`. A service that does not answer is `openvault-service`, latem's to run. No vault on this device is `openvault-join`, the person's. No collection for a repository is `openvault-collection-R`, the person's on an admin device, naming this device as OpenVault does. A name the collection lacks is `openvault set R/E/NAME --secret` or `--var`, the person's. A variable a job reads that no store holds is an item of its own, `vars-R`. Without OpenVault, `latem secrets set` stays the fix. The person's exit 4 under `setup apply`, and `latem mcp`'s `getReadiness` returns the same plan** | `latem setup --json` on a machine new to a repository told it to `latem secrets set` every secret. When the config did not read OpenVault, which is every new machine, the plan never mentioned it. When the config did read it, the inventory counted the vault's names but dropped what doctor already knew: a service that does not answer, and a repository with no collection on the machine. Both read as every secret missing, with the same fix. A name the collection lacked was also told `latem secrets set`. The user keeps every secret in OpenVault, and every variable since A96 |

**The vault first.** Setup works out what this machine has of OpenVault before it reads any
repository: whether `openvault` is on this shell's PATH or the agent's, whether this device has a vault (a
`vault.db` in OpenVault's directory, which `openvault join` or `init` makes, read without opening
it), and, when either is true or the config reads OpenVault, whether the service answers, which
configured repositories it holds a collection for, and this device's name. The last three come from
the listing the inventory already made, through `onceOpenVault`, and from one `devices` request.
Nothing reads a key or a value.

**Counted as though read.** A vault that answers and holds a collection for one of the machine's
repositories is counted as though `[secrets] openvault = true`, even where the config does not say
so yet. Each job's names are then missing or held as they would be once it does. Turning it on is the
item that makes that true. It blocks when a job reads a name only the vault holds, or a name the vault
should hold. When nothing a job reads depends on it, there is no item.

**One failure, one item, its owner.**

| Item | When | Closes it | Whose |
|---|---|---|---|
| `openvault-on` | the vault answers, holds one of the machine's repositories, and is not read | `[secrets] openvault = true`, and the agent restarts for it, as for every `[secrets]` change | latem's: `setup apply` writes it |
| `openvault-service` | the config reads OpenVault, this device has a vault, and the service does not answer | `openvault service install`, which needs no sudo (OpenVault 0.2.2 and later) | latem's: `setup apply` runs it. A key with a passphrase is the person's, and the item says how |
| `openvault-join` | the config reads OpenVault and this device has no vault | `openvault join` here, then `openvault approve` on a device already in the vault | the person's |
| `openvault-collection-R` | the vault answers and holds no collection `R` | `openvault scope <this device> R read`, on an admin device | the person's |
| `secrets-R`, `vars-R` | the collection lacks a name a job reads | `openvault set R/E/NAME --secret`, or `--var`, on a device that may write `R` | the person's |
| `secrets-R`, `vars-R` | no OpenVault here | `latem secrets set`, or `latem vars set`, with a line pointing to `docs/secrets.md`, "From OpenVault" | the person's |

While the service does not answer, or this device has no vault, the names it might hold cannot be
said. Then the service or the join is the one item, carrying the jobs it holds up, and the next plan
says what is left. On a machine that does not read the vault, joining it or starting its service is
shown beside `latem secrets set`, soft: either closes the gap, and neither is required.

**This device's name.** `openvault scope` takes a device's name, or the start of its id. The
service's `devices` answer flags this device. Its name is used unless another device of the vault,
a revoked one included, has the same name, or its name could not be read. Then the item uses the
first 8 hex characters of its id.

**Variables.** A variable a job reads that no store here holds now gets an item, `vars-R`, like a
secret's. The names are the job's own: every expression in its declaration, its conditions and
steps, and its workflow's env, defaults, concurrency and run-name (`workflow.JobVarReads`), for the
job's environment. For a called job they are the called job's and its outermost caller job's. A
composite action's own file is not read. `latem workflows check` still warns per workflow from the
file's text, as it did. A heartbeat names a variable as it names a secret (A73), and never its
value.

**Exit 4.** Every item that is only the person's commands or words is refused by `setup apply`
with exit 4, A94's number, and prints what to type. The line no longer says "on this machine" for
`openvault scope` or `openvault set`, which are typed on another device, and the item's words say
which. `openvault-on` and `openvault-service` are latem's, and `setup apply` closes them.
`getReadiness` (A95) reads the same plan, and its description names the new fields.

**What it costs.** On a machine with neither the `openvault` command nor a vault, and a config that
does not read it, nothing is asked. Otherwise each look adds one `devices` request to the listing
the inventory already makes, and where the vault is counted as read, the variable reads A96 counts.
The agent's readiness beat looks every 15 minutes (A70), and a person's `setup` once.

**Not in this amendment.** Making a collection, or adding this device to one: those are an admin
device's, with Touch ID or the recovery phrase, and latem never runs them. Telling a key with a
passphrase from one without, which would mean reading the key file.


### Amendment from a socket that took heartbeats after its far end had gone

| # | Section | Change | Why |
|---|---|---|---|
| A98 | §7.4, §20 | **The remote broker pings the control plane every 15s, §20's heartbeat interval, and gives a connection up once nothing has arrived on it for 30s: no frame of any kind and no pong. That is a read deadline that every frame and every pong extends. Every frame it writes has a 30s write deadline, and missing it ends the connection too. Either way the agent says why, once, at warn, and dials again with §7.4's backoff from its first step. Neither interval is configuration. The wire is unchanged: a ping is a WebSocket control frame, which every endpoint must answer (RFC 6455 §5.5.2)** | On 2026-11-13 the desktop's agent kept a WebSocket to `wss://gw.latem.dev/agent` whose far end had gone: ESTAB, 47 KB in Send-Q, the kernel retransmitting into nothing. A write returns once its bytes are in the send buffer, so every heartbeat succeeded, and no read had a deadline. latem-cloud marked the machine offline and held a production deploy with `no_machine` until someone ran `latem service restart`. Left alone, TCP gives up after about 15 minutes (`tcp_retries2`). The desktop is the only `[linux, amd64]` machine, so a gateway redeploy or a dropped IPv6 path stranded every deploy |

**Why pings, and not the heartbeat.** A heartbeat carries no id and nothing answers it (PROTOCOL.md
§4.5). A healthy control plane says nothing to an idle machine for hours, so silence alone proves
nothing, and having the control plane answer every beat would be a protocol change. A ping is
answered below the protocol, by the far side's WebSocket layer, and needs nothing from the control
plane's code.

**Any frame, not only a pong.** Every frame from the control plane extends the deadline, as a pong
does. A reconnect's log flush can put megabytes ahead of a ping in the send buffer, while the
control plane's acknowledgements of the batches arrive steadily. A link that is catching up must not
be ended because its own ping is queued behind its output.

**The numbers.** A ping every 15s. The connection is given up after 30s with nothing heard, and a
frame that takes longer than 30s to write ends it too. Thirty seconds is two intervals: one late pong
does not end a link, and a dead one is replaced before the control plane's three missed beats (45s)
mark the machine offline. From the moment a link dies, the agent gives it up within 30s, waits the
backoff's first step (1s ± 20%), and dials. Before, each write was bounded only by the 30s request
timeout, and nothing said that a write's timeout had ended a connection.

**What each catches.** The read deadline catches a black hole, where nothing comes back, not even a
reset: no pong arrives. It also catches a link that carries the agent's frames and drops the
control plane's. A far side that still sends but no longer reads is kept while its frames arrive,
since it is plainly there. Once the agent has more to say than the socket's buffers hold, a write
blocks, and the write deadline ends the connection. A reset or a close frame ends the read at once,
as before.

**What the log says.** `no frame from the control plane in 30s, reconnecting`, or `could not write a
frame to the control plane in 30s, reconnecting`, with the URL, and not again as `control plane
connection lost`. The dial that follows is logged as every dial is.

**The control plane.** latem-cloud needs no change. Its gateways answer pings without code of their
own. The Workers runtime answers for a hibernating Durable Object without waking it, and `ws`, which
the Node gateway is built on, answers by default. Both were checked with the agent's own WebSocket
library: wrangler 4.86's workerd, with the gateway's compatibility date, accepting the socket as
`AgentSession` does; and `ws` 8.21.3, set up as `server.ts` sets it up. A ping is not a beat: the
control plane judges a machine by its heartbeats, as before. It need not ping the agent, which answers
a ping while it reads.

**What it costs.** One ping and one pong every 15s for each connected machine, a few dozen bytes each
way: about 2 MB a day per machine with every TCP and TLS header counted. The heartbeat already goes at
the same interval and is larger. A ping makes no Convex call, writes no row, and on the Worker wakes
no Durable Object. A dead link now costs one reconnect, where it used to cost up to 15 minutes
offline.

**Not in this amendment.** A setting for either interval: like the heartbeat's, a longer one would
let a machine keep a dead link. Pings from the control plane to the agent. `remote.Verify`, which
`latem register` runs once and which has its own 15s bound.

### Amendment from deploys that ran after the tests failed

| # | Section | Change | Why |
|---|---|---|---|
| A99 | §9, A42, A50, A58 | **A workflow step's `if:` that calls no status function (`success()`, `failure()`, `cancelled()`, `always()`) is `success() && (if)`, as on GitHub: once a step has failed, or the run is cancelled, it is skipped whatever it says. One answered at admission was already held to this: a true one leaves the step with no condition, and the run loop skips such a step after a failure. One left to the run, because it reads `steps`, `job`, `runner` or `secrets`, now carries the `success()` written into it. A condition that calls a status function is left as written, so `always()` and `failure()` still run after a failure, and a step forgiven by `continue-on-error` still leaves the job's status `success` (A50). A composite action's steps get the rule through the `uses:` step's condition, which they inherit. `.latem/jobs.yaml` is unchanged: its steps cannot carry a condition, and every one after a failure is skipped** | On 2026-11-16 latem-cloud's `App` workflow failed its test step and then deployed Convex, the gateway and the web app to production. The deploy steps' conditions read a step's output, `if: steps.changed.outputs.convex == 'true'`, so they were left to the run, and the run loop asked only the condition. GitHub would have skipped them. Only the one step whose condition began with an explicit `success() &&` was skipped. A job's own `if:` had the rule since A52; a step's did not |

**Where the rule lives.** The compiler adds it, not the run loop, because only the compiler knows
whether a condition calls a status function; the run loop sees a `registry.Condition` it can only
ask. A skipped step's log line quotes the condition as it was run: `skipped (if: success() &&
(steps.changed.outputs.convex == 'true'))`.

**Not in this amendment.** On GitHub, a status function inside a composite action answers for that
action's own steps; here it answers for the job, and an inner step's condition is joined to the
`uses:` step's with `&&`. So an inner `if: always()` under a `uses:` step whose condition calls no
status function runs after a failure before the action, which GitHub would not reach. Telling the two
apart needs the job's status at the moment the action began, which no condition can read yet.

### Amendment from a vault that is changing its name

| # | Section | Change | Why |
|---|---|---|---|
| A104 | §15, A86, A96, A97 | **latem reads the vault under either name, the new first. Its directory is `$LATEM_VAULT_HOME`, else `~/.latem-vault` when it exists, else `$OPENVAULT_HOME`, else `~/.openvault`; the socket is `service.sock` in it. Its command is `latem-vault`, else `openvault`, each looked for on `PATH`, then in cargo's bin (`$CARGO_HOME/bin` or `~/.cargo/bin`), then Homebrew's (`$HOMEBREW_PREFIX/bin` and the default prefixes). The config key is `[secrets] vault = true`; `openvault = true` still turns it on. The variables' digests are kept in `vault-vars.json`, and `openvault-vars.json` is read when that is missing. Readiness items `openvault-on`, `openvault-service`, `openvault-join` and `openvault-collection-R` are `vault-…`, with the config change `vault`; `setup apply` takes the old ids for one release. Doctor's checks `openvault.service`, `openvault.collections` and `openvault.collections.absent` are `vault.…`. The store is named `vault` in `latem secrets list`, `latem vars list` and a run's provenance. Every command latem tells a person to type names the vault's command as it was found, `latem-vault` when none was. The service's passphrase note is said only for a key that has a passphrase, or whose key file could not be read** | OpenVault is being renamed latem vault (decided 2026-11-17). latem reads the vault's socket, so a latem that knew only `~/.openvault` would lose every secret on the day a machine's vault moved to `~/.latem-vault`, and every machine's latem has to read both before any vault moves. Onboarding a Mac Studio the same day (LAT-29) found the rest: `cargo install` puts `openvault` in `~/.cargo/bin`, which is on no PATH an agent or an ssh command gets, so setup said the vault was not installed and could not run its service's install; and the service item told a machine whose key is in the Secure Enclave to remove a passphrase it did not have |

**Which name wins.** A variable is taken as set, as the vault takes it. The new default directory is
taken only once it exists: until a machine's vault is migrated it does not, and the old one is where
the vault is. Between two commands, `latem-vault` is preferred wherever it is, because a machine that
has both is part-way through the move and the new one is the one that stays.

**The passphrase.** The key file begins `openvault v1 keys\0` (or `latem-vault v1 keys\0`) and then
one byte for how the keys are kept: `0x01` a key file, `0x02` the Secure Enclave, `0x03` a key file
with a passphrase (OpenVault keystore.md). latem reads those bytes and nothing after them, so no key
is read. Only `0x03`, or a file it cannot read or a kind it does not know, keeps the note.

**What runs the install.** `setup apply vault-service` runs the item's command as `runItem` runs any
fix, and the command is found as above, so an `openvault` only in `~/.cargo/bin` is the one run.

**Names that leave the machine.** An error that can reach a broker names the command, never its
path, as before: a run's `E_SECRET_BACKEND` message says `latem-vault service install` or `openvault
service install`, never `/Users/…/.cargo/bin/openvault`.

**What it costs.** Finding the command is a few `stat` calls, made when setup or doctor builds its
view and when a secrets chain is built. The key file's first bytes are read once per setup plan or
doctor run. Nothing is added to a heartbeat, a run or the wire.

**Not in this amendment.** Moving a vault: that is the vault's own migration. Dropping the old names:
a later release, once every machine has moved; the old readiness ids go first, after one release.

### Amendment from an engine whose start returned before the container could run a shell

| # | Section | Change | Why |
|---|---|---|---|
| A105 | §13.1, §21 | **After the run container's start returns, the Docker executor waits until it is running with a pid, by inspect, and then until it takes one exec of `/bin/sh -c true` as the run user in `/workspace`. Only that exec is tried again, and only while the engine answers `stat /bin/sh: no such file or directory`: after 10 ms, doubling to at most 500 ms between tries, for 30 s in all. A container that exits before its first step, an exec that fails any other way, and an engine that has not readied the container in 30 s fail the run with `E_EXECUTOR`, retryable, saying what the engine answered. A step's own exit 127 is the step's, as before, and is never tried again** | On Kiri 0.2.1 (LAT-23), the MacBook's `linux` runner failed about one job in ten at its first step, in 0 s: `kiri: cannot start container: exec: "/bin/sh": stat /bin/sh: no such file or directory`, exit 127, reported as `E_STEP`. Docker's API promises that a started container takes an exec, and Docker Desktop kept the promise for thousands of runs. Kiri, it appears, returns from the start while it is still filling the container's new volumes from the image. A run that had failed in no time read as the job's fault, and latem-cloud's flaky detection would have marked the job flaky |

**What was measured.** A one-step job (`uname -m`, `cat /etc/os-release`) in `latem-ubuntu:local`, by
`latem try` against a second agent on the MacBook. With v0.11.0: the first run on a new runner failed,
then 40 runs, 20 back to back and 20 three seconds apart, all passed; 10 runs each on a new tool-cache
volume all failed; 10 runs 30 s apart failed twice. The trigger is a new volume. `latem-ubuntu:local`
holds 1.1 GB under `/opt/hostedtoolcache`, which a new tool-cache volume is filled from, and an exec
finds no `/bin/sh` until Kiri has done so. The run's own volume is new every run as well, and
small. With the wait, counted from `docker events`: of 100 containers with the tool-cache volume already
there, 21 needed a second exec, 12 to 25 ms after the start, and none needed a third. On a new
tool-cache volume every container needed several, and was ready after 0.64 to 7.3 s (25 runs). The
same 60 runs as above then all passed: 40 mixed, 10 on a new volume, 10 thirty seconds apart.

**Why 30 s.** The ticket's first guess was 2 s, ten times the window first seen. It failed one run in
ten on a new volume. Thirty seconds is four times the slowest seen. An engine that never readies its
container still fails the run in half a minute, retryably, which costs one exec and one inspect per
try and nothing else.

**Why one exec, and not every step.** Retrying a step on exit 127 would retry a job's own `command not
found`, and a step is not always safe to run twice. The readiness exec is the executor's, does
nothing, and is the only one that can be told apart from a step by its argv.

**Not in this amendment.** Reporting the behaviour to Kiri, which waits for the operator. Probe
containers (`doctor`'s image checks, the GPU and KVM preflights, a tilde cache target's home probe),
which run one command as the container's own process and never exec into it. A container step's own
container (A44), which runs its command as its process too.


### Amendment from a Mac that moved from Docker Desktop to Kiri

| # | Section | Change | Why |
|---|---|---|---|
| A106 | §19, A69, A70 | **`latem setup` asks the daemon the agent's docker runners use, `DOCKER_HOST` or else the system socket, as the Docker SDK's `FromEnv` resolves it, and never the `docker` command's context. When it does not answer, the Linux kind gets a blocking item, `docker-agent`, that names the fix for the engine the command's context reaches: Kiri's `kiri setup --docker-socket`, after removing another engine's link; OrbStack's and Rancher Desktop's admin setting; Docker Desktop's default-socket setting; a link by hand for Colima or an engine latem does not know; or `DOCKER_HOST` in the agent's service. On a Mac where Docker Desktop's `com.docker.socket` helper is installed and not disabled, and the context is another engine's, the item names the helper as the cause and disables it first. The Linux kind's proof runs `docker info` with `DOCKER_HOST` set to the agent's address. doctor's `docker.daemon` names the same fix** | The MacBook moved from Docker Desktop to Kiri (LAT-22). Its agent's Linux runner went unavailable at once: the LaunchAgent sets no `DOCKER_HOST`, and `/var/run/docker.sock` was Docker Desktop's dead link. Readiness said nothing, because its proof ran the `docker` command, which follows the context, and the context was Kiri's. Fixing the link by hand lasted until the next boot, when Docker Desktop's privileged helper pointed it back. doctor said `open -a Docker` |

**What is asked.** Only when a docker runner is configured. One ping to the agent's address, with a
5s bound. Only when it does not answer: where the system socket links, the endpoint of the command's
current context (asked without `DOCKER_HOST`, which it would echo), and on a Mac whether
`/Library/LaunchDaemons/com.docker.socket.plist` exists and `launchctl print-disabled system` lists it
disabled. None of these needs sudo.

**Which engine.** By the context's socket path: `~/.kiri/` is Kiri, `~/.orbstack/` OrbStack,
`~/.colima/` Colima, `~/.rd/` Rancher Desktop, `~/.docker/run/` Docker Desktop. The commands in the item
are the person's (A89): each touches the system socket or launchd's system domain. `setup apply`
exits 4 on it.

**What it costs.** The agent's readiness beat looks every 15 minutes (A70), so one local ping per
quarter hour when Docker answers, and three short local commands more when it does not. A person's
`setup`, `setup --json`, `setup apply` and `getReadiness` ask once per plan. No network, no control
plane call. The heartbeat's readiness digest changes only when the item comes or goes.

**Not in this amendment.** A config key for the agent's Docker host, written into its LaunchAgent or
systemd unit, which would not depend on who owns the system socket at boot. It touches the service
definition's revision and how a reload treats a changed key, and is left open on LAT-22. Comparing the
agent's daemon with the command's when both answer stays doctor's `docker.context` warning.


### Amendment from a kind that stayed off with nothing to accept

| # | Section | Change | Why |
|---|---|---|---|
| A107 | §19, A50, A69, A89, A94 | **A kind with no label of its own (iOS, macOS apps, Xcode builds, macOS) that is off, while a native runner here could take it, gets an item, `runs-on-labels`: the labels its jobs' runs-on names, aliases applied, that the runner lacks. Its config is one `runs-on-label` change per label, which adds it to that runner, and its warning says the runner's labels line as it would then read. Like `allow_unisolated` and `require_pinned = false`, only a person at a terminal may write it: `setup apply` asks there, and off a terminal exits 4 with the command to type; the screen asks before it writes. `setup apply --kind` and the screen's space bar now say what is in the way of such a kind before saying it has no label** | Onboarding a Mac Studio on 2026-11-17 (LAT-27): `latem setup apply --kind macos-app` exited 4 with "macOS apps comes with the macos runner's labels, and which labels a runner carries is said in config.toml", and named no line. `latem setup` at a terminal showed "macOS apps off, 2 to do" with nothing to accept. take-one's macOS release asks for `blacksmith-6vcpu-macos-26`, which no runner there carried |

**Why a person's.** A label on a runner sends this machine every job of its repositories that asks for it,
which is a wider change than switching on a kind whose label latem chose. A job's runs-on is the
repository's word, and the label it names may be another vendor's.

**With LAT-26's item.** An alias in `[label_aliases]` closes the same gap for a label no runner carries.
Either one, once written, brings the jobs here, and the plan made next shows neither.

**What it costs.** Nothing is probed: the item is read from the jobs and the runners setup already has.


### Amendment from a machine that started without what its siblings had

| # | Section | Change | Why |
|---|---|---|---|
| A102 | §5 INV-2, §8, §19, A57, A68, A73, A89, A94, A100 | **`latem setup --like <machine>` makes a new machine's config like another's in four things: `[actions] allowed`, `[label_aliases]`, `allow_unisolated` and `require_pinned`. `<machine>` is a host ssh reaches, an alias from `~/.ssh/config` included, whose config.toml is read with `cat` and no latem; or, when it has a slash or ends in `.toml`, that file on this machine. It is read before setup writes anything, and one it cannot read stops setup with nothing written. The allowlist entries this machine lacks are written. The aliases for labels this machine does not alias, and each of the two settings where the other machine gives up what this one does not, are written only for a person at a terminal: shown as they will be written, asked `[y/N]` once for the aliases and once for each setting, with what was typed before the question thrown away. Off a terminal they are left, named, and the line to type at one is said, at the end too. Nothing else is copied** | On 2026-11-17 a Mac Studio set up with the same nine repositories as the mini could run 0 of their 141 jobs. Its `[actions] allowed` was empty, it had no `[label_aliases]`, and `require_pinned` and `allow_unisolated` were at their defaults. The mini and the MacBook had all of it, and each new machine had it typed in again by hand |

**Where the other machine's config comes from.** Three places were weighed. latem-cloud knows a
machine's aliases, since A68's heartbeat carries them, but not its allowlist or the two settings.
Copying from it would put those in the heartbeat and add a way for the control plane to hand them
to a machine. That machine would then run what the control plane said to allow, which is the
definition INV-2 keeps the broker from supplying, and it could do so only after step 4, once it was
registered. ssh reaches the other machine with the person's own keys, as `latem secrets copy` does
(A73) and as an agent reaches `latem mcp` (A87). It needs no protocol and no change on the other
machine: `cat` reads its config.toml from `${LATEM_CONFIG_DIR:-$HOME/.latem}`, so a mini on any
latem works. A file is for a machine with no ssh between the two: the other machine's config.toml,
copied however the person likes.

**Only four things.** Only the parts it copies are decoded. The other machine's runners, paths,
repositories, machine id and control plane are its own: a native runner's `path_prepend` names
that machine's toolchains, and its token file is not here. The repositories come from `--repo` or
step 2's questions, as before. An alias for a label this machine already aliases differently is
kept, and the difference is said.

**What needs a yes.** An action on the allowlist is refused unless a job of an allowed repository
names it, and it is the same code on both machines, so it is written with no question, as
`workflows check --fix` writes it (A100). An alias sends this machine every job of its repositories
that asks for the label, and the control plane reads it (A68). So aliases are asked about as A100
asks, all of them in one question, since they come as one machine's set. `allow_unisolated = true`
and `require_pinned = false` each give something up, and each is asked about on its own, with what
it gives up, as `setup apply` asks (A94). A setting this machine already has, or one the other
machine keeps at its safe default, is not asked about. `--like` never turns a setting back to its
default. The terminal check is A89's: stdin and stdout both, and like A94's, it keeps an agent from
giving up isolation in the course of its work. It is no wall against whoever holds the account.

**Off a terminal.** The allowlist is written. The aliases and settings are listed under "left for a
person at a terminal", with the reason, and the line `latem setup --like <machine>` is said there
and again under "next". Run again at a terminal, setup writes nothing twice and asks only what is
left. The exit code is setup's own: the rest of setup is still worth doing, and nothing failed.

**Where in setup.** After step 1 has a config and before step 2, so that each repository is
checked against what the machine now allows. A change counts as a change to config.toml, so step 5
restarts a running agent onto it. `--json` changes nothing, and `--like` with it is a usage error.

**Measured.** In a scratch config directory, a fresh setup `--like` a config.toml shaped like the
mini's, with a repository whose job needs the alias `blacksmith-4vcpu-ubuntu-2404`, the action
`oven-sh/setup-bun` and a tag, went from 0 of 1 jobs to 1 of 1 once the person said yes to the
aliases and to `require_pinned = false`. The person's no to `allow_unisolated` was left out.


### Amendment from a Mac Studio whose Xcode was installed and not selected

| # | Section | Change | Why |
|---|---|---|---|
| A108 | §19, A59, A69 | **On a Mac with an Xcode installed, the toolchain probe also reads `xcode-select -p`, and a runner's own `DEVELOPER_DIR` stands in for it. A job, or a kind, that needs Xcode has a gap, `Xcode selected`, while that directory is not inside an `Xcode*.app`: the Command Line Tools. Its fix is the person's, `sudo xcode-select -s <the Xcode>/Contents/Developer`, naming the newest installed Xcode of the major the job asks for, or of any. Until it is closed nothing asks for a simulator runtime, which can be neither listed nor downloaded with the Command Line Tools selected. doctor's `macos.xcode` says "installed but not selected" and names the app it found, and with no Xcode installed says to install one instead of selecting a path that is not there** | Onboarding a Mac Studio on 2026-11-17 (LAT-28): Xcode 27.2 was at `/Applications/Xcode.app`, and `xcode-select -p` returned `/Library/Developer/CommandLineTools`. The plan had no item for it. It offered `xcodebuild -downloadPlatform iOS`, which fails with the Command Line Tools selected. doctor's line named `/Applications/Xcode.app` whether or not anything was there |

**What it costs.** One `xcode-select -p` per toolchain probe on a Mac that has an Xcode: the agent's
beat every 15 minutes (A70), a re-probe when the Xcode fingerprint moves (A64), and a person's setup
once. A local command, no network.

**Not in this amendment.** A run is not refused for it: a run's note (A59) says the job needs Xcode
selected, as for any gap.

### Amendment from an alias written with nobody asked

| # | Section | Change | Why |
|---|---|---|---|
| A100 | §19, A54, A57, A68, A89, A94 | **A `[label_aliases]` entry is the person's to agree to, at a terminal, as `allow_unisolated` and `require_pinned = false` are under `setup apply` (A94). `latem workflows check --fix` shows each alias exactly as it will be written, says what an alias does, and asks `Write this to config.toml? [y/N]`, with no as the default and what was typed before the question thrown away. With stdin or stdout not a terminal it writes nothing of the aliases, names each line it would have written and the command a person types at a terminal to write it, and exits 4. The `[actions] allowed` entries it suggests are not the person's to agree to, and are written either way. `--json` says what it left, as `held`** | On 2026-11-17 an agent onboarding a Mac Studio ran `latem workflows check --repo thinking-map --fix` from a shell with no terminal, and it wrote `[label_aliases] blacksmith-6vcpu-macos-26 = ["macos"]` with nobody asked. The setup guide had said that an alias is a line the person agrees to in `latem setup` at a terminal, and setup's repositories step asks before it adds one. `--fix` was a second way to write the same line, and it asked nothing |

**Why an alias is a person's.** An alias is not a fix to one job. It says that every job of this
machine's repositories that asks for the label is this machine's to run, today's workflows and any
written later. Since A68 a heartbeat carries the aliases, and the control plane routes by them, so
an alias also moves jobs that another machine of the fleet was taking. `blacksmith-6vcpu-macos-26 =
["macos"]` sends a native macOS runner every job that asks for that label. That is the same kind of
decision as running remote actions unisolated: what may run here, and as whom. Michael decided it on
2026-11-17: aliases need a person's yes at a terminal.

**What counts as a terminal.** The question `latem approve` asks (A89): stdin and stdout both
terminals, as isatty(3) answers. It keeps an agent from writing an alias in the course of its work,
from Claude Code's shell, `latem mcp`'s ssh, a script or a pipe. It does not stop one that makes a
terminal for itself, and is not meant to: it is a guard, not a boundary against the account's owner.

**What the refusal says.**

```
the [label_aliases] entries were not written: an alias is agreed to by a person at a terminal, and neither stdin nor stdout is one (A100). It would write:
  [label_aliases] blacksmith-6vcpu-macos-26 = ["macos"]

The person who runs this machine types, at a terminal on it:
  latem workflows check --repo thinking-map --fix
```

Exit 4 is A89's number for a decision that has to go to a person. The report above it is printed as
before, and so is what `--fix` did write.

**What else writes an alias.** `latem setup`'s repositories step (A57), which asks only on a terminal
and only with a person's answer, and since A101 the setup screen and `setup apply`, under the same
rule. `latem mcp`'s `checkWorkflows` runs the check without `--fix` (A87).

**Not in this amendment.** Asking about each alias apart: `--fix` asks once for all the lines it
shows, as setup's repositories step does. An alias to a runner whose labels no name implies, which
`--fix` never suggests and a person writes by hand.

### Amendment from a machine that looked ready and was sent nothing

| # | Section | Change | Why |
|---|---|---|---|
| A101 | §19, A57, A69, A94, A95, A100 | **A job whose `runs-on` names a label no runner here carries, where the label's name says which runner should take it, is an item of the job's kind in `latem setup --json`, `getReadiness` and the setup screen: `label-alias-<label>`, a config item that writes `[label_aliases] "<label>" = [<runner label>]`, the alias `workflows check --fix` suggests. It counts against the kind, so the kind is not ready while the item is open. It gives something up (A100), so it carries a warning, the setup screen asks, and `setup apply` writes it only on a person's yes at a terminal and otherwise exits 4 naming the command** | On 2026-11-17 a Mac Studio was set up with `latem setup apply --kind ios` and then `latem setup` at a terminal, which said iOS had two things to do, both take-one's secrets. thinking-map's `apple` job asks for `blacksmith-6vcpu-macos-26`, which no runner on the machine carried, and setup never said so: only `latem workflows check --repo thinking-map` did. Someone who followed setup alone would have had a machine that looked ready for iOS and was never sent thinking-map's job |

**What it reads.** The labels the compiler produced for the job, after the machine's aliases, as
`workflows check` reads them (A55, A57). A label is this item's when no runner here carries it,
the compiler did not produce it, and its name says which runner it means: an `ubuntu` or `linux`
label is the `linux` runner's, a `macos` one the `macos` runner's. That is the same rule by which
`workflows check` suggests an alias. A label whose name says nothing is not an item: which runner
it means is the person's call, and the job may be meant for another machine. A label the compiler
produced (`linux`, `macos`, `arm64`, or an alias's target) is a platform this machine lacks, and no
alias supplies it.

**Beside A107.** A107's `runs-on-labels` puts a label on a runner, for a label-less kind that is off.
A label this item covers is left out of it: one fix per label, and for a vendor's label that names
a platform, the alias is the right one. It maps the label once, on every runner that carries the
target, and the heartbeat says it (A68), where a label added to one runner is that runner's alone.
take-one's macOS release on the Mac Studio, which A107 cites, asks for `blacksmith-6vcpu-macos-26`,
and is this item's. A label whose name names no runner stays A107's.

**One item per label.** Several jobs asking for one label share an item, which lists them. An
alias is for a label, not a job.

**Its kind.** The job's kind, read from its steps (A59), as for every other item. A kind whose only
jobs are such jobs is off, since no runner here takes it. Either way it is not ready.

**Closing it.** `latem setup apply label-alias-<label>` at a terminal shows the warning and the
line, and asks `Write this to config.toml? [y/N]`, as it asks about `unisolated` (A94). Off a
terminal it writes nothing and exits 4 with `latem setup apply label-alias-<label>` for a person
to type. `--kind K` asks about each such item of K in turn. The screen asks as it asks about any
config item, with the warning above the line. The heartbeat's readiness (A70) says the item by its
title; the alias stays on the machine.

**Not in this amendment.** A label whose name implies no runner. It is a note at most: which
runner it means, or whether it is another machine's, is the person's to say, and a guess would
send jobs here that were meant elsewhere.


### Amendment from a tool cache that hid the image's node

| # | Section | Change | Why |
|---|---|---|---|
| A109 | §13.1, §14, §19, A51, A105 | **A docker runner's tool cache is one volume per image, `latem-toolcache-<runner>-<first 12 hex digits of the image id>`, labelled with the runner's name for it and the image's id. latem fills it before the run's container is made, not the engine: a probe from the run's image, as root, mounts the volume at `/latem-toolcache` and, unless the file `.latem-toolcache` there already names the image, empties it, copies the image's `/opt/hostedtoolcache` into it with `cp -a`, and writes that file last. The run's container and its container steps mount it with `NoCopy`. A fill that fails fails the run with `E_CACHE` before its container exists. What was seen filled is remembered by the agent, per volume, by the creation time the engine reports, so a warm runner probes once per volume and not once per run. A volume whose image the engine no longer has, or has left with neither tag nor digest, as a rebuild leaves the image it replaced, is removed after the next fill of that runner and at the agent's reap, unless a container holds it. So is A51's single volume. doctor's `toolcache.<runner>` says whether the volume the next run mounts was filled to the end, and names the volumes no run mounts again** | On 2026-11-17 every take-one Linux job with a JavaScript action failed on the MacBook at its first step with exit 127, runs 671 to 677: `NodeRun`'s "there is no node on this step's PATH". `latem-ubuntu:local` had been rebuilt the evening before, and the engine had moved to Kiri. Docker fills an empty named volume from the image the first time a container mounts it, and never again. The MacBook's first fill, of a new `latem-toolcache-linux`, was cut short, probably by the start-before-ready race of A105, and left 184 KB: one Python's `lib`. The volume then hid the image's 1.1 GB `/opt/hostedtoolcache`, where `/usr/local/node` links to. A rebuild with a new default Node does the same to a volume filled whole. A fresh volume over the same image had all of it. `workflows check` and `doctor` said all clear |

**Why per image, and not one volume refilled.** One volume that is emptied and filled when the image
changes would be emptied under a run still on the old image, and two images on one runner (a job's
own `container:` image) would take turns emptying it. A volume per image has neither: a volume is
only ever filled before any run mounts it, and the old one goes when nothing holds it and no tag
names its image.

**Why latem fills it, and not the engine.** The engine's fill cannot be seen to finish. latem's writes
its marker after two `sync`s, so a volume with the marker was filled to the end, and one without is
started over: emptied, so a cut-short fill's files do not stay, then filled. What setup-* actions
install into a filled volume stays, which is what the tool cache is for. `NoCopy` keeps an engine
from starting a fill of its own over latem's.

**What was measured.** On the MacBook with Kiri and `latem-ubuntu:local`: a fill of the 1.1 GB took
1.9 s, and the probe over a filled volume 0.01 s. `TestIntegration_ToolCacheFollowsTheImage` builds
an image shaped like `latem-ubuntu` (a node under `/opt/hostedtoolcache`, reached through
`/usr/local/node` on PATH), cuts a fill short as the MacBook's was, and rebuilds the image with
another node: the step runs the image's node both times, and the old image's volume is gone after
the rebuild. The unit tests run the fill script itself on directories.

**What it costs.** A run on a warm runner: one image inspect more than before, against the local
engine. After an agent start, a volume made again, or a new image: one probe container, and on a
new image the copy, about 2 s per gigabyte here. The reap (at start and daily): one volume list,
and one image inspect per tool cache volume. On disk, one volume per image a runner uses, where
before there was one per runner. A rebuild's old volume is removed at the first fill on the new
image when no run still holds it, else at the next reap.

**Upgrading.** The first run after the upgrade fills a new volume and removes `latem-toolcache-<runner>`,
A51's, when no run holds it. Nothing is to be done by hand. The MacBook's half-filled volume is that
volume. (Since A130, `latem cache rm --old` is what removes it.)

**Not in this amendment.** A volume that has its marker and was damaged after, which a person
removes (`docker volume rm`); the next run fills it again. Two agents on one engine filling the same
volume at once, which the agent's lock does not cover: `latem try`'s second agent, with the same
runner name, at the same moment as a new image. A run of an image named only by its id, which has
neither tag nor digest, whose volume a reap can take between its fill and its container. Ownership of the tool cache's contents for a uid that
is not the image's: unchanged from A51, the mount point is the step user's and what the image put
there keeps the image's owners.



### Amendment from the vault becoming a program of its own

| # | Section | Change | Why |
|---|---|---|---|
| A110 | §15, §19, A69, A97, A104 | **`latem vault <args>…` runs the vault's command with the same arguments, every flag included, as `git foo` runs `git-foo`. The command is the one A104 finds: `latem-vault`, else `openvault`, on `PATH`, then in cargo's bin, then in Homebrew's. On macOS and Linux latem execs it, so its stdin, stdout, stderr, signals and exit status are the vault's own and latem prints nothing. With neither name found it exits 1 and says, in one sentence, ``latem vault is not installed here; install it with `brew trust --formula abyssinia-labs/tap/latem-vault`, then `brew install abyssinia-labs/tap/latem-vault`.`` A machine whose `config.toml` reads the vault and that has no vault command gets a blocking item, `vault-install`, before `vault-join`: with Homebrew here it is latem's, and runs `brew trust --formula abyssinia-labs/tap/latem-vault`, then `brew install abyssinia-labs/tap/latem-vault`; without it, it is the person's, and says Homebrew is not here and how to install it, or where the release is** | Decision D2 (accepted 2026-11-17): the vault's binary is `latem-vault`, and `latem vault …` reaches it, so that a person learns one command. latem vault 0.6.0 was released on 2026-11-18 to the public tap `abyssinia-labs/tap`. Until then a machine set up by `latem setup --like` from one that reads the vault was told to `latem-vault join` with no `latem-vault` to run, and nothing said where to get it. Current Homebrew refuses a formula from a tap that is not its own until it is trusted, so the install is two commands, and the trust is the formula's alone, not the whole tap's |

**Why exec.** The vault asks for a passphrase at a terminal, prints tables a person reads and exits
with codes a script branches on. A child process in between would have to pass on each of those and
every signal; an exec has nothing in between. latem's own update notice is not said after
`latem vault`, which is the vault's output alone.

**Where it is looked for.** As A104 says, and no further: a vault in a directory not on that list
is run by its path.

**When it is offered.** Only to a machine that reads the vault (`[secrets] vault = true`, or
`openvault = true`) and has a job that reads a name no store here holds, the case in which setup
already said `vault-join` or `vault-service`. A machine that does not read the vault is not offered
it: its secrets are `latem secrets set`, and the vault is one way among several, said in the
secrets item. `brew` is looked for only then.

**Its id.** `vault-install`. After it, the plan has the vault's next step, `vault-join` on a device
new to the vault; the item closes when the command is found where A104 looks, which is where
Homebrew puts it.

**Not in this amendment.** doctor's `vault.service` still names `latem-vault service install` on a
machine with no vault command. Moving a machine's vault to `~/.latem-vault`, and dropping the old
names, are the vault's own tickets.


### Amendment from a Mac Studio whose Docker lived in its LaunchAgent

| # | Section | Change | Why |
|---|---|---|---|
| A111 | §8, §13.1, §13.3, §19, A63, A106 | **config.toml has a table `[docker]` with one key, `host`: the machine's Docker daemon, a Unix socket, stored as `unix://<absolute path>`. Every Docker client latem builds dials it first, then `DOCKER_HOST`, then the system socket, through one helper, `internal/dockerhost`: the docker executor's, the volume caches', doctor's, setup's and capacity's. A native step is given it as `DOCKER_HOST`, beneath the runner's `env` and the job's. The service definition carries nothing about Docker. `latem setup` finds an engine's socket where the agent does not look — the `docker` command's context, then `~/.colima/default/`, `~/.orbstack/run/`, `~/.kiri/run/`, `~/.rd/` and `~/.docker/run/` — and writes it as `[docker] host` with the linux docker runner into a new config.toml; on an existing one, `no-linux-runner` and `docker-agent` are latem's config items that write the same lines. A daemon the agent reaches through a `DOCKER_HOST` in its environment gets a soft item, `docker-host`, that writes it to config.toml, and `latem service install` carries a `DOCKER_HOST` it finds in the installed definition to `[docker] host` before it rewrites the definition without it. doctor's `docker.daemon` names `latem setup apply docker-agent`, and a `DOCKER_HOST` in the definition is `service.docker_host`'s warning** | On 2026-11-18 the Mac Studio was set up to take Linux jobs and Docker builds through Colima, whose socket is `~/.colima/default/docker.sock`. Nothing answered at `/var/run/docker.sock`, and the only way to reach Colima without sudo was `DOCKER_HOST` added by hand to `~/Library/LaunchAgents/com.latem.agent.plist`. take-one's production and staging deploys then ran there and passed. But `latem service install`, which doctor recommended to move that plist from revision 1 to 2, writes the definition whole from `PATH` and `LATEM_CONFIG_DIR`, and would have dropped the line, leaving the linux runner and take-one's `render` deploy job, a native macOS job that builds with buildx, with no Docker. `latem setup` said "start Docker, then add a docker runner to config.toml" and left both lines to a person |

**Why the machine's and not a runner's.** The agent holds one Docker connection for every docker runner's
containers and volumes, a native runner's steps reach the same engine, and doctor and setup ask one daemon.
`[runner.docker] host` would be repeated on every docker runner, could disagree between them, and has no
place on a native runner, whose steps need it most.

**Why a socket only.** A `tcp://` daemon without TLS is root on this machine for anyone who can reach the
port, and with TLS needs the certificate directory `DOCKER_CERT_PATH` names, which this key does not carry.
Every engine latem knows listens on a socket. `DOCKER_HOST`, with its TLS settings, still reaches anything
else.

**What is asked.** As A106, with two changes. The agent's address is `[docker] host`, else the
`DOCKER_HOST` the installed service definition sets, else this process's, else the system socket: a person's
shell does not have the agent's environment, and the definition says what the agent was given. And it is
asked whether or not a docker runner is configured, so that `no-linux-runner` can say whether a runner would
work. When the agent's daemon does not answer, each engine socket above that exists is pinged, the context's
first; none needs sudo. Docker Desktop's `com.docker.socket` helper is no longer read: it moves the system
socket, which a machine with `[docker] host` does not use. doctor asks at the same address: run from a
shell, its own environment is not the agent's, and on the Mac Studio it said `open -a Docker` while the agent
reached Colima through its LaunchAgent.

**What `no-linux-runner` writes.** The runner, and `[docker] host` before it when the daemon that answers
is an engine's own socket, or a `DOCKER_HOST` the service carries: a runner whose daemon only the service
definition names loses it at the next install. Its concurrency is capacity's recommendation for that daemon
(A63), or the template's two when no daemon answers there to say how big it is: measured without one, the
recommendation is the whole Mac's, nine on the Mac Studio, where Colima's VM has 6 CPUs and 12 GB.

**Which fixes are gone.** A106's `sudo ln -sf`, `sudo rm` before `kiri setup --docker-socket`, the engines'
admin settings and `sudo launchctl disable system/com.docker.socket` all made the system socket point at the
running engine. Writing that engine's socket as `[docker] host` reaches it without moving anything owned by
root, and survives a reboot that Docker Desktop's helper would have undone. With no engine answering, the
item says to start the one the context or the link names, as before.

**The way off a definition edited by hand.** Either `latem setup apply docker-host`, or `latem service
install`, which writes the line to config.toml, says so, and then writes the new definition. With
`[docker] host` written the agent no longer reads the definition's `DOCKER_HOST`, so the install that drops it
changes nothing. An edit that would not load stops the install, since going on would lose the address.

**Reload.** A changed `[docker] host` is one the agent restarts for, and says so (A54): the docker runners and
the volume caches dial it once, at start.

**Not in this amendment.** Several daemons on one machine, one per docker runner. `latem service install
--print` prints what it printed before.


### Amendment from a checkout that read a pack a repack had deleted

| # | Section | Change | Why |
|---|---|---|---|
| A112 | §12, §14.4, F11, A76 | **Each mirror has a lock beside it, `mirrors/.<repo-key>.git.lock`, a flock(2): exclusive for anything that writes into the mirror — the agent's fetch, a fetch of one commit, `git lfs fetch`, `latem try`'s added commit, a changes run's base — and for the mirror gc of §14.4, from the agent or from `latem cache prune`; shared for `git clone --local` out of it, the fresh workspace's and the warm one's. The agent also keeps the per-repo mutex, now a read/write one, taken before the file. A clone holds the lock for the clone alone; the checkout after it reads the workspace's own links. gc that cannot have the lock skips that mirror, as it skips a busy one. Mirrors and workspaces get `maintenance.auto false` beside `gc.auto 0`, and the agent's fetches pass `--no-auto-maintenance`. A wait for the lock that the run's context ends is `E_SOURCE`, retryable as before** | On 2026-11-18 take-one's Checks and Deploy Staging put about ten jobs on the Mac Studio within three seconds. The `convex` job fetched, resolved `a5b9cf4`, cloned, and its `git checkout --detach` said `fatal: unable to read tree (2378a24…)`, E_SOURCE, while the `extension` job's fetch was running. Afterwards the tree was in the mirror and `git fsck` was clean. §12 said a clone is a read and needs no lock. It is not a read as git's commands read: `clone --local` lists `objects/` once and hard-links what it listed, so a pack or loose object removed between the two is missing from the workspace. Something did remove them. On the Mac Studio's git, 2.54, the automatic maintenance `git fetch` starts runs the geometric strategy, which `gc.auto 0` does not reach: `git repack -d --geometric=2 --write-midx`, and a cruft repack expiring unreachable objects after two weeks, detached, after the fetch returns. The mirror had a `multi-pack-index` written at 18:21, which only such a repack writes. The same gap was open to the gc `latem cache prune` runs from a shell, a process whose `MirrorBusy` is always false, and to the agent's own gc between `MirrorBusy` answering and the gc starting |

**Why a file and not only the mutex.** §12's mutex was sufficient for fetches because one agent owns a config directory. The writers that delete files are not all the agent: `latem cache prune` is a second process, and `latem try` (A76) writes objects from one. flock is held by an open file description, so it also orders the agent's own goroutines, and a crash drops it.

**Why shared for clones.** §12's property stands: runs of one repository clone in parallel. A clone waits for a write and a write waits for clones; a writer waiting is not passed by later clones, since the agent's mutex prefers writers.

**Why maintenance off as well as the lock.** Maintenance a fetch starts is detached and outlives the fetch, and so the lock. Nothing in the agent can hold a lock for it, so it must not run. The cruft repack would also have collected an unreachable commit after two weeks, under F11's thirty days.

**Not in this amendment.** Reads through git's own commands — `rev-parse`, `cat-file`, `ls-tree`, `pack-objects` — take no lock: git looks again for a pack that moved. The lock file is never removed.


### Amendment from the vault's final name

| # | Section | Change | Why |
|---|---|---|---|
| A113 | §15, §19, A104, A110 | **The vault is PinkVault, and latem reads it under any of its three names, the newest first. Its directory is `$PINKVAULT_HOME`, else `~/.pinkvault` when it exists, else A104's: `$LATEM_VAULT_HOME`, else `~/.latem-vault` when it exists, else `$OPENVAULT_HOME`, else `~/.openvault`. Its command is `pinkvault`, else `latem-vault`, else `openvault`, each looked for where A104 looks. `latem vault …` runs the command found so. A command a person is told to type is the one found, and `pinkvault` when none is. The `vault-install` item installs from `abyssinia-labs/tap/pinkvault` when Abyssinia Labs' tap is checked out beside the `brew` found and has that formula, and from `abyssinia-labs/tap/latem-vault` otherwise; `latem vault` with no vault names the same formula. The store id `vault`, `[secrets] vault = true` and the `vault-*` item ids do not change** | On 2026-11-18 Michael chose PinkVault as the vault's final name (plan "rename latem vault to PinkVault", P1–P8): binary `pinkvault`, short name `pink`, home `~/.pinkvault`, variable `PINKVAULT_HOME`. PinkVault 0.7.0 moves a machine's vault to `~/.pinkvault` on its first run, and latem reads the vault's socket, so latem has to know the new home before any machine's vault moves there. The ids stay: they are generic, and renaming them again would cost every machine a migration for no gain |
| A114 | §15, A86, A113 | **A long-running process that finds no socket where it found the vault looks for the vault again, once, from the environment it started with, and asks the socket found there when it differs and exists. The command its errors name is found again with it. A socket that is still where it was, or a vault whose new socket is not up yet, is a service that is not running, as before. The agent's secrets chain and its variables' reader do this; a command that runs once and exits finds the vault as it starts, as before** | On 2026-11-19 the Studio's and the desktop's vaults moved to `~/.pinkvault` (PinkVault 0.7.0, OV-13) while their agents ran. Each agent had found `~/.latem-vault/service.sock` when it started, so the next deploy on the Studio failed with E_SECRET_BACKEND, "the service is not running", until the agent was restarted, and the heartbeat's variable digests went stale on both. Looking again costs a few stats, and only when a request finds no socket, so a vault in place costs nothing. Restarting the agent from the vault's `service install` would also work, but would make the vault stop builds it knows nothing about |

**Which name wins.** As in A104, one step further. A variable is taken as set. A newer default
directory is taken only once it exists, because until a machine's vault is moved it does not. A
`pinkvault` anywhere on the list is preferred to an older name in an earlier directory: a machine
that has both is part-way through the move, and the new one is the one that stays. The short name
`pink` is a link to `pinkvault` and is not looked for.

**Which formula.** The `pinkvault` formula comes with PinkVault 0.7.0, and the tap keeps
`latem-vault` as its alias for one release, so `latem-vault` installs the vault before 0.7.0 and
after it. latem reads the tap's checkout, `<brew's repository>/Library/Taps/abyssinia-labs/homebrew-tap`,
for `Formula/pinkvault.rb` or `pinkvault.rb`, following `brew`'s link to the repository where the
prefix's `bin/brew` is one. It runs nothing: it neither taps nor updates. A machine that has not
tapped since 0.7.0 installs from `latem-vault`, which is the alias then.

**The key file.** Its header stays `openvault v1 keys\0`, a frozen label that the rename does not
touch, and `latem-vault v1 keys\0` is still read.

**What it costs.** Two more `stat` calls when the vault's directory is found, one more name looked
for in each directory, and two `stat` calls for the formula, made only when `vault-install` is
offered or `latem vault` finds no vault.

**Not in this amendment.** Dropping `latem-vault` and `openvault`, their variables and homes, and
the `latem-vault` formula: LAT-34, one release after PinkVault 0.7.0. doctor's `vault.service` on a
machine with no vault command, as A110 left it, now names `pinkvault service install`.


### Amendment from the vault's name Kist

| # | Section | Change | Why |
|---|---|---|---|
| A115 | §15, §19, A104, A110, A113, A114 | **The vault is Kist, and latem reads it under any of its four names, the newest first. Its directory is found as Kist finds it: `$KIST_HOME`, else `$PINKVAULT_HOME`, else `~/.kist` when anything is there, else `~/.pinkvault` when it is a directory; else A113's older names, as before: `$LATEM_VAULT_HOME`, else `~/.latem-vault` when it exists, else `$OPENVAULT_HOME`, else `~/.openvault`. Its command is `kist`, else `pinkvault`, else `latem-vault`, else `openvault`, each looked for where A104 looks. `latem vault …` runs the command found so. A command a person is told to type is the one found, and `kist` when none is. The `vault-install` item installs from `abyssinia-labs/tap/kist` when Abyssinia Labs' tap is checked out beside the `brew` found and has that formula, and from `abyssinia-labs/tap/pinkvault` otherwise; `latem vault` with no vault names the same formula. `abyssinia-labs/tap/latem-vault` is offered no longer. A vault that Kist moves while the agent runs is found again as A114 finds one. The store id `vault`, `[secrets] vault = true`, the `vault-*` item ids and the release link do not change** | PinkVault is renamed Kist (OV-18): command `kist`, with no short name, home `~/.kist`, variable `KIST_HOME`, formula `abyssinia-labs/tap/kist`, and the tap keeps `pinkvault` as its alias for one release. Kist 0.9.0 moves a machine's vault from `~/.pinkvault` to `~/.kist` on its first run, and latem reads the vault's socket, so latem has to know the new home first. Kist waits for it: it moves the vault only once the `latem` it finds is 0.15.0 or later, the release that carries this amendment |

**Which name wins.** Kist's own order, then A113's. Kist reads either of its variables as set,
then takes `~/.kist` when anything is there, a link included, and `~/.pinkvault` only while
`~/.kist` is not. latem does the same, so that it reads the vault where Kist keeps it. Kist no
longer reads `$LATEM_VAULT_HOME` or `$OPENVAULT_HOME`, so they come after `~/.kist` and
`~/.pinkvault` rather than before: a variable left set from latem vault's day does not take latem
off the vault Kist uses. A `kist` anywhere on the list is preferred to an older name in an earlier
directory, as in A113. Kist's formula links `pinkvault` and `pink` to `kist` for one release, so a
machine that installed Kist with Homebrew has both names, and `kist` is the one named.

**Which formula.** The `kist` formula comes with Kist 0.9.0, and the tap points `pinkvault` at it
for one release, so `pinkvault` installs the vault before 0.9.0 and after it. latem reads the tap's
checkout as A113 does, for `Formula/kist.rb` or `kist.rb`, and runs nothing. `latem-vault` is not
offered any more: the tap has had `pinkvault` since PinkVault 0.7.0, and `pinkvault` is what
installs the vault on every tap A113 would have sent to `latem-vault`, once `brew` has updated it.

**The key file and the socket.** Unchanged: the key file's header is still `openvault v1 keys\0`
and the socket is still `service.sock` in the vault's directory, labels Kist keeps frozen.

**What it costs.** One more variable read and one more `lstat` when the vault's directory is
found, one more name looked for in each directory, and the same two `stat` calls for the formula,
made only when `vault-install` is offered or `latem vault` finds no vault.

**Not in this amendment.** Dropping PinkVault's names (`pinkvault`, `$PINKVAULT_HOME`,
`~/.pinkvault` and the `pinkvault` formula), one release after Kist 0.9.0, and A113's older names,
which LAT-34 drops. The release link `https://github.com/Abyssinia-Labs/latem-vault/releases`
stays until that repository is renamed; GitHub redirects it then.

### Amendment from out-of-memory kills

| # | Section | Change | Why |
|---|---|---|---|
| A116 | §21, A63 | **A step that exits 137 is `E_OOM`, failed and retryable, when its executor has evidence the OOM killer did it. Docker: the run container cgroup's `oom_kill` count from `memory.events` (v2) or `memory.oom_control` (v1), read by an exec of `cat` as root after the step and compared with the count read after the last 137, else the daemon's `State.OOMKilled` when the count cannot be read; for a `uses: docker://` step, its own container's `State.OOMKilled`. Native: the `oom_kill` count of the agent's own cgroup v2, read before the step and after; none on macOS or without cgroup v2. The limit is the runner's `memory`, else the Docker VM's `MemTotal` from the daemon, else for native the tightest `memory.max` up the cgroup tree, else the host's `MemTotal`. The peak is the run container cgroup's `memory.peak` (v2) or `memory.max_usage_in_bytes` (v1), and unknown for a container step and for native. The run's error, the run log's last line and the step's last line say `out of memory on <machine> (<limit> limit, peak <peak>)`, then the step and its exit. The machine is `[machine] name`, else the host name, else the runner. Everything else about a 137 is `E_STEP`, as before. The wire is unchanged but for the new code** | On `Embr-Jobs/t4ndem`, jobs on the MacBook, whose Docker VM has 8 GB and takes two jobs, were killed for memory (LAT-39). Each was reported `E_STEP`, "step exited 137", not retryable, with a log that stopped mid-step, so they read as code bugs. Re-placing such a job on a machine with more memory, and marking the runner too small for it, are latem-cloud's to do with this code (LC-69) |

**Why evidence and not the exit.** 137 is 128 plus SIGKILL, and a SIGKILL has other senders: a
person, a timeout's escalation, a test harness. Calling each of them memory would send someone to
buy RAM for a job that was killed by hand, which is the same mistake as calling every OOM kill a
code bug. So the executor names the kill only when the kernel's counter or the daemon says so.

**What it cannot tell apart.** On docker, a step the OOM killer hit without killing it, followed
by a later step exiting 137 for another reason: the later step reads as memory, which on a
container that has already run out once is the likelier story. On native, a kill in a concurrent
job of the same agent, since both are in the agent's cgroup; and no peak, since that cgroup's
`memory.peak` is the agent's and every slot's together.

**Not in this amendment.** Retrying an `E_OOM` run on a machine with more memory, and flagging the
runner as too small for the job (LAT-39 parts 3 and 4, with latem-cloud's LC-69). The heartbeat
already carries what placement needs: `capacity.memory_gb`, the host's, and
`capacity.docker.memory_gb`, the Docker VM's `MemTotal` (A63).


### Amendment from a bun cache that let one job build at a time

| # | Section | Change | Why |
|---|---|---|---|
| A117 | §9, §14.3, §14.4, A49 | **A cache is held `exclusive`, the default and the behaviour before A117, or `shared`. A shared cache takes `flock(LOCK_SH)`, so any number of runs mount it at once; within one agent the per-cache gate is a reader/writer gate with the same 10-minute timeout, and an exclusive waiter holds new shared holders back. `jobs.yaml` sets it as `caches[].lock`. For `uses: actions/cache`, the `latem-lock` input sets it; without the input, a path ending in a known content-addressed store (`.bun/install/cache`, `.npm/_cacache`, `pnpm/store` or `.pnpm-store`, with or without pnpm's `/v<N>`, `go/pkg/mod`, `pip/http` or `pip/http-v2`) is shared and any other path is exclusive. `latem-lock: shared` is refused for a path through `.gradle` or `.cargo`. Prune takes `LOCK_EX` without waiting and holds it while it evicts; `latem cache rm` takes `LOCK_EX` waiting up to the lock timeout. A hold belongs to its run, so a release drops that run's hold only. A run locks a cache before it creates the cache's volume or directory** | A cache from `actions/cache` is named by its path alone, so every job on a runner that caches one store shares one volume and one lock. On 2026-12-10, after t4ndem added `actions/cache` on its bun cache, the desktop's `linux` runner (`concurrency = 12`) ran one bun job at a time across every repository: Deploy Staging's `convex` waited about 133 s for main's Checks, its `extension` job about 256 s, and pull requests' Checks queued behind each other (LAT-38). The stores in the list are built for several of the tool running at once on one machine; §14.3's corruption cases are stores that rewrite index files in place |

**Why npm's `_cacache` and not `~/.npm`.** `npx` installs packages into `~/.npm/_npx`, and two
installs into one directory at once are not safe. `_cacache` is the content-addressed part. A
workflow that caches `~/.npm` stays exclusive unless it says `latem-lock: shared`, and the
documentation suggests caching `~/.npm/_cacache` instead. pip's `wheels` directory is left out for
the same reason: only the http cache is in the list.

**Why a path the list does not know is exclusive.** A directory named after a store is not the
store: t4ndem's `~/.bun-cache` is bun's cache only because its workflow sets
`BUN_INSTALL_CACHE_DIR`. Guessing shared for a path that turns out to be a build directory is the
failure §14.3 exists to prevent, and it would look like a flaky build. Guessing exclusive costs
waiting, which the log explains. Such a workflow says `latem-lock: shared`.

**Why prune does not wait and `rm` does.** Prune runs from the agent's daily ticker. Waiting would
leave it queued behind a build, and with the writer-preferring gate every run asking for the cache
after it would queue too. A held cache is evicted on a later pass, as before. `latem cache rm` is a
person who would rather wait than be told to try again. Before A117 prune checked the lock and let
go of it before evicting, and `rm` took no lock at all, so a run could mount a cache while it was
being deleted. Both now hold `LOCK_EX` through the deletion. `rm` keeps a directory cache's lock
file: unlinking it while a run waits on it would give that run and the next one two different
files, and both of them the lock.

**Why the holder.** Before A117 a cache had at most one holder in an agent, so `Release(names)`
was idempotent by construction. With shared holds, a run's teardown releasing after a failed
`Acquire` would drop another run's hold, and prune would then evict a cache that run is reading.
`Acquire` and `Release` take the holder, the run's id.

**Why the lock comes before the volume.** A run used to create the cache's volume and then wait
for its lock. A prune holding the lock could remove the volume in between, and Docker would then
create an unlabelled volume of that name on mount, one `latem cache ls` and prune never see.

**Not in this amendment: releasing a lock before `collecting`.** LAT-38's comment proposed
releasing a cache when the last step that touches its path ends. That step is not knowable: any
`run:` step can write to any path, and a process a step leaves running, such as a Gradle daemon,
keeps using the mount until the environment is removed. The first point where no process can touch
the cache is when the environment closes, and teardown already releases the cache just after
that. Releasing between the last step and `collecting` would gain only §17's artifact collection.
A workflow job collects in upload steps, which need the container, so it would gain nothing.

**What it costs.** One more lock mode per cache, and one more field (`lock`) a `jobs.yaml` can
carry. A shared cache's lock stays held until `collecting`, as an exclusive one does, so prune
evicts it only when no run is using it.


### Amendment from joining with the web app's code

| # | Section | Change | Why |
|---|---|---|---|
| A118 | §19, A54, PROTOCOL.md §1 | **`latem setup --code XXXX-XXXX`, and `latem register --code`, send a code the web app minted with the claim, as `"code"`. When the control plane answers with that code as `user_code`, the machine is approved on the page the command was copied from, and no link is printed; when it answers with another, the code had expired and the new one is printed with its link. `install.sh --code X` runs `latem setup --code X` once latem is installed** | app.latem.dev's onboarding page mints a ten-minute code bound to the signed-in person and their workspace (latem-cloud's `claims.invite`) and offers the command with it. Without the flag the person copied a command, then had to follow a second link to a second page to approve the code the machine printed, on a page that did not know which workspace they meant |

**Reading the flag.** As latem-cloud's `normalizeUserCode` reads it: upper-cased, spaces and dashes
dropped, then exactly eight letters from `BCDFGHJKLMNPQRSTVWXZ`, sent as `XXXX-XXXX`. Anything else
is a usage error (exit 2) said before any request, and so is `--code` with `--no-register`,
`--json`, `--token` or `--token-file`. A machine already registered says `--code` was not needed.

**Telling the two answers apart.** The control plane ignores a code it cannot take — spent,
expired, never minted — and the claim is then exactly a claim without one, so the only signal is
`user_code`. The agent compares it, normalized, with what it sent. The message on a match names the
approval page's host and not its link: the person is on that page already. On a mismatch the
message says codes last ten minutes and prints the new code and `verification_uri_complete`,
opened in a browser on a terminal as A54 does. The poll is A54's either way.

**The installer.** `--code` is its only argument; anything else is warned about and ignored, as
every argument was before. The code is checked by the same rule before the download, so a typo
costs nothing. Setup's stdin is the terminal, or `/dev/null` with none: under `curl | sh` the
script's own stdin is the rest of the script. Without `--code` the installer is unchanged.

### Amendment from a run's end that the control plane never took

| # | Section | Change | Why |
|---|---|---|---|
| A119 | §7.4, A28, PROTOCOL.md §4.1, §4.2, §6 | **A transition the remote transport sent and the control plane did not answer stays owed. No answer means no ack: a timeout, a link that dropped, and a control plane that threw while handling the update and sent nothing back. An ack answers it, `ok: true` or `ok: false`, and an answer of either kind is recorded in `broker_state` under `broker = 'remote'`, so a refusal is no longer replayed on every reconnect. The resume frame lists, besides every non-terminal run, every run whose end is owed, in that terminal state. While a connection lasts, a run's end that is owed is sent again on §7.4's reconnect schedule (1 s, doubling, capped at 60 s, ±20%), from the transport's own copy of the update when it has one and from the run's row otherwise, until it is answered. Earlier states that are owed wait for the next connection's replay, as before** | On 2026-12-09 run `rc78wfd4dn3gbtjs5qemp4rwy` (latem-cloud's deploy job) finished `failed` at 21:24. latem-cloud's `agent.report` threw on every report of it (a job with two `flakyJobs` rows, fixed in latem-cloud #110), and its gateway answers a frame whose mutation throws with nothing. internal/run's five attempts timed out, and the transport remembered the update, but it sent it again only on a new connection. The two reconnects that followed, at 21:48 and 21:49, came while the server still threw. Their resume frames listed non-terminal runs only, so the run was missing, and the control plane, which still had it `collecting`, marked it unaccounted. After the fix nothing sent it again, and at 22:02 the control plane closed it `interrupted`. The agent's `result.json` said `"settled": true` throughout, which is right: `settled` says the run's state is its last, not that any transport delivered it |

**Why only a run's end is sent while connected.** internal/run delivers a run's states in order, one
goroutine per run and broker. A retry beside it could put an earlier state after a later one, and a
control plane shows `running` after `collecting` as a build going backwards. A terminal state is
safe to send at any point: it is the run's last, and the control plane keeps a terminal state
against any later update (PROTOCOL.md §4.2). An owed earlier state gets the replay that every new
connection runs, as before A119.

**Why a refusal settles it.** latem-cloud refuses a report for a run it does not know or that is
not this machine's, or one it cannot read. None of those changes on a second asking. Kept owed, a
refused end would be listed in every resume and retried every minute for the life of the machine.

**Why listing the end in resume is safe.** latem-cloud's `planResume` adopts the state the agent
lists for a run it still holds non-terminal, which takes the run out of the unaccounted sweep. A
run it has closed already, or never had, comes back as `unknown` and changes nothing. The full
update follows in the replay and is recorded in the run's history either way.

### Amendment from a file that could only be fetched with a shell

| # | Section | Change | Why |
|---|---|---|---|
| A120 | §5 INV-2, §7.1, §17, PROTOCOL.md §2.2, §2.4, §3.2, §4.9 | **A fourth inbound command, `fetch {id, run_id, path}`, asks for one artifact the agent reported. The agent matches `(run_id, path)` exactly in its own artifacts table, opens only a regular file under `artifacts/<run-id>/` whose size is the recorded one, and answers `E_ARTIFACT` for anything else: a path the run did not report, a file retention or the budget removed, one that changed. It sends the file on a second WebSocket it dials itself, at its broker URL with `/artifact/<id>` after the path, with its machine token: binary messages of at most 256 KiB, then one text message, `done` with the size and sha256 of what it sent, or `error`. The control plane acks each chunk it has passed on with the bytes received so far, and the agent keeps at most 4 MiB unacknowledged. The agent hashes as it sends and ends with an error instead of `done` when the file no longer matches its record. It serves at most two fetches at once and refuses a third. A control plane sends `fetch` only to an agent whose frames say 2.10** | On 2026-12-10 t4ndem's Deploy Production built the production Chrome extension, and the zip it uploaded was the point of the run. latem-cloud listed it with its digest, but nobody could get it without a shell on the desktop: `latem artifacts`, then `scp`. A person on a phone, or an agent with only the MCP connector, could not get it at all. Michael approved the amendment that day, for LC-72 |

**The threat model.** A `fetch` reads; it executes nothing, and what it can read is bounded by what
the agent itself wrote into its artifacts table, which comes from the job's own declarations at the
pinned commit (§17, INV-5). A control plane that sends a hostile path gets the same answer as one
that names a file retention removed: no match, `E_ARTIFACT`. The decoder refuses an absolute path, a
`.` or `..` segment, an empty segment, a backslash and a control character before the lookup sees
it. The lookup also refuses a recorded path that is not local, which the collector never writes.
The `id` becomes a URL path segment, so it is held to `ValidateID`'s class. The command carries no
address: the stream goes to the control plane the agent already dials, so a compromised control
plane can read back the artifacts it was already told about, and nothing else.

**What it does not change.** INV-4 holds. A secret never enters an artifact through latem, and the
redactor is not asked to read binary files. A job that writes a secret into a file it then declares
as an artifact has published that secret wherever the artifact goes, with or without `fetch`, just
as an `upload-artifact` to GitHub would have. The local broker refuses `fetch`. On one machine,
`latem artifacts` gives the path, and the file is already there.

**Why a second connection.** The command socket carries heartbeats, acks and log frames, and both
ends give it up after 30 s without traffic (A98). A 300 MB `.ipa` in 1 MiB frames would block that
socket for as long as a slow downloader takes, and a binary frame on it would break PROTOCOL.md
§1's text-only rule. A plain HTTPS upload was ruled out because Cloudflare caps request bodies at
100 MB on its Free and Pro plans, and a WebSocket's messages are not capped that way. The acks keep
a slow downloader from piling the file up in the control plane's memory.

### Amendment from deploying without a stored key

| # | Section | Change | Why |
|---|---|---|---|
| A121 | §5 INV-2, §21, PROTOCOL.md §2, §2.1, §2.2, §2.4, §3.3, §4.10 | **Protocol 2.11. A new agent-to-server frame, `id_token {run_id, audience}`, asks the control plane for an identity token for a job the agent is running: an OIDC token it signs, for exactly one audience. The control plane answers in the `ack` for that frame's `id`: `ok: true` with two new fields, `id_token`, one printable word of at most 8192 bytes, and `expires_at`, RFC 3339; or `ok: false` with one of twelve `E_ID_TOKEN_*` codes (§21). The two fields come together and only with `ok: true`, and the agent refuses an `ack` that breaks that as a malformed frame. `audience` is required, printable ASCII, at most 256 characters; the request has no other field, so a job chooses its audience and nothing else. The agent sends `id_token` only to a control plane whose `hello` said 2.11 or later, never replays it after a reconnect, and holds a token in memory only. The server's frames are still `hello`, `command` and `ack`, and the command set is unchanged** | LAT-42: deploying to Google Play from a Latem job meant a service account key in the job's secrets, which an organization policy (`iam.disableServiceAccountKeyCreation`) may forbid and which lives until somebody rotates it. GitHub-hosted jobs ask GitHub for an OIDC token and trade it at Google's STS through Workload Identity Federation; a Latem job had nothing to ask. latem-cloud already holds everything a verifier should trust about the job (the repository, ref, commit, workflow, job, environment and attempt it dispatched), so it is the issuer. This amendment is the wire; the agent's side (LAT-47) and the issuer's checks (LAT-46) build on it |

**The threat model (§5).** INV-2 bounds what a control plane can make an agent do, and this
amendment adds nothing to that. The server's vocabulary stays `hello`, `command` and `ack`, and the
inbound command set stays `run`, `cancel`, `plan` and `fetch`. An `ack` carrying a token answers a
request the agent itself made, for a job it is running; an `ack` whose `id` nobody is waiting on is
discarded, as any is. So a hostile control plane can do two things with this frame: refuse a token,
which costs the job its deploy, or hand the job a token that is not genuine, which the verifier the
job presents it to refuses, because the verifier checks the signature against the issuer's
published keys and not against anything the agent says. Neither starts, changes or names work.

What flows the other way is narrower still. The request carries a run id the control plane gave
the agent and an audience the job chose. It carries no claim: every claim in a token is read from
the control plane's own record of the run, never from what a machine reports, because a machine is
its owner's and is not trusted to describe its own work. Whoever controls a machine can obtain a
token for any job running on it, as with a GitHub self-hosted runner; trust policies therefore pin
the tenant, the repository's numeric id, the ref and the environment, and the control plane signs
only for a run that is `running` on that machine, with `id-token: write`, for an audience on the
repository's allowlist.

**INV-4.** A token is a credential. The agent keeps it in memory, registers it with the job's
redactor before the job sees it, and never writes it to a log, an artifact or `state.db`. Nothing
replays the request, so no copy waits in a buffer for a reconnect.

**Why the answer rides in an `ack`.** The alternatives were a fifth inbound command, which INV-2
exists to make expensive and which would let a control plane push a credential nobody asked for,
or a token minted ahead with the `run` command, which would fix the audience before the job could
name it and keep a credential alive for the whole of a long job. An answer to the agent's own
request is neither.

**Why it is never replayed.** A token lives five minutes. A request whose answer was lost to a
dropped link fails at once, and the job, which retries, asks again on the next connection. A
replayed request answered late would hand the job a token it may no longer be waiting for.

**Why 2.11 first at the control plane.** A 2.10 control plane decodes the envelope strictly and
would refuse the frame as an unknown field, and the job would wait for an answer that never comes.
So the control plane is upgraded first, as for 2.2's fields, and the agent asks only one whose
`hello` said 2.11 (`protocol.SupportsIDToken`).

### Amendment from verifying a release with no stored key

| # | Section | Change | Why |
|---|---|---|---|
| A122 | A65, A121, §16 | **`latem store check` reads the Play track with no service account key when the environment holds one of the credentials `google-github-actions/auth` leaves a job: `GOOGLE_APPLICATION_CREDENTIALS` naming an `external_account` file, whose identity token it asks for where the file says, on loopback only, and trades at Google's STS and IAM Credentials for the service account the file names, or `GOOGLE_OAUTH_ACCESS_TOKEN`, used as it is and preferred. Either one replaces `PLAY_SERVICE_ACCOUNT_JSON` among the secrets the check asks for. A key and a keyless credential together fail the check. The trade goes to Google's own endpoints, never to a `token_url` or impersonation host a file names, and nothing it reports quotes the file, its request secret or a token** | LAT-48: A121 lets a job deploy to Play through Workload Identity Federation with no key, and the example's `build.sh` uploads that way. A check that still needed the key would keep alive the one credential the keyless path exists to retire, and a release could not be verified from the job that made it |

**What it reads.** A `GOOGLE_APPLICATION_CREDENTIALS` that names no readable file, or a file of
another type (a gcloud login, a key), is not a keyless credential and changes nothing: the key the
check reads is still `PLAY_SERVICE_ACCOUNT_JSON`. An `external_account` file it cannot use fails,
naming the field, since whoever set it meant it. The file must name a service account to act as,
because Play Console grants access to an address, and a federated principal has none. Its
`credential_source` may be a file, or a URL on loopback, the agent's, over http or https; a URL on
any other host is refused before anything is sent. The request carries the file's headers, and
with them the job's request secret, so they never leave the machine. An `executable` source is
refused and never run. Like a key file's `token_uri`
(A65), the file's `token_url` and impersonation host are not followed; it decides only where the
identity token comes from, the provider, and the service account.

**What it sends.** One GET for the identity token, and two POSTs, to STS and to IAM Credentials'
`generateAccessToken`, that change nothing anywhere; then the same GET on the track as with a key.
It still never opens an edit. Each run of the check costs the job one of its 20 tokens: only the
GET for the identity token counts, and with `GOOGLE_OAUTH_ACCESS_TOKEN` none is spent.

**Why both fail.** With a key and a keyless credential in reach, a passing check would not say
which identity it proved, and the key would look retired while it was still live. `build.sh`
refuses the same pair for the same reason.

**Why failures name the link.** A keyless chain breaks in three places that look alike from the
outside: the agent refusing the identity token (an `E_ID_TOKEN_*` code, most often an audience not
on the repository's list), STS refusing it (the provider's issuer or attribute condition), and IAM
refusing to let the federated identity act as the service account (no
`roles/iam.workloadIdentityUser` binding). The check reports which, with the fix for that one.
`docs/oidc.md` has the setup.

### Amendment from letting latem.dev ask for a tool by name

> **Built.** LAT-54 built the command, the setting and the rules for an install that nobody at
> the machine asked for; "As built" below says what the design left open. LAT-58 built question 3's choice
> of a version from a job's commit, and A127 widens which names there are and what a commit can ask for.
> LAT-55 built question 5, a job's own install, and A128 says what that left open.
> Everything said here of Homebrew was read or run on 2026-12-29; "Sources" has the version.

| # | Section | Change | Why |
|---|---|---|---|
| A124 | §5 INV-2 and INV-5, §7.1, §8, §10, §19, §21, A60, A70, A85, A89, A94, A102, PROTOCOL.md §2.2, §2.4, §3.2, §4.2, §4.5 | **An inbound command, `setup {id, tools, repo, origin}`, asks a machine to install tools by name. The agent looks each name up in the list compiled into it (A125) and runs that list's own argv, or refuses the whole command. It obeys only while `[agent] install_tools = true`, which is off unless written, is written only by a person at the machine's terminal, and is read from config.toml again before every install. The same setting lets a job on an allowed branch or tag install a listed tool that its own commit needs, before its first step. A run whose ref is not under `refs/heads/` or `refs/tags/` never installs anything, approved or not. An install never changes the version of a tool the owner has, never writes config.toml, never gets a secret, and never runs sudo, accepts a licence or installs Xcode. At most one setup job runs at a time, and at most 20 installs start in 24 hours** | A70 lets latem.dev show what is in the way of a build "with no way to act on it", so a person who reads there that a Mac lacks Go has to find a terminal on that Mac. On 2026-12-29 Michael approved a design in which the machine's owner presses a button instead. That is a new inbound command, and INV-2 asks for a written threat model first. This is it, for LAT-52 |

**The answer in short.** It is safe enough to build with the conditions below. The command is worth
little to a thief, because it can only choose from a short list and cannot say how anything is
installed. Four things in the design as it stood were not safe enough, and are narrower here:

1. A60 says that installing one tool "cannot upgrade the JDK or Ruby a working build relies on". That
   is wrong. With the settings latem uses today, `brew install fastlane` on the MacBook would move Ruby
   from 4.0.10 to 4.1.0. An install that would do this is now refused.
2. `allowed_refs` does not keep a pull request out. `latem repo add` writes `refs/pull/*/merge` into it
   (A54). The machine has to look at the ref itself.
3. Today's `runInstall` hands an installer everything in latem's own environment. In the agent that can
   include `LATEM_SECRET_*` values. An install now gets an environment made for it.
4. The question in the first setup took Enter for yes. A setting that lets something off the machine
   start work on it has to be typed: `[y/N]`, as for every other setting of that kind.

**What the command carries.**

```go
// SetupRequest asks for tools by the names in the agent's own list (A124).
type SetupRequest struct {
    ID     string   `json:"id"`             // ValidateID: it becomes a run id
    Tools  []string `json:"tools"`          // 1 to 16, no name twice
    Repo   string   `json:"repo,omitempty"` // display only
    Origin Origin   `json:"origin"`         // display only
}
```

A name matches `^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*(-[0-9]{1,4}(\.[0-9]{1,4}){0,2})?$` and is at most 40
bytes. The class has no `/`, `@`, `:`, `+`, `=`, space or capital, and no name starts with `-`, so no
name can be an option, a path, a URL, a tap or a package specifier. The decoder refuses a name
outside it, an empty list, a 17th name and a repeated one. `repo` is `owner/name`, at most 140 bytes
of GitHub's own characters. It may name a repository this machine does not have, because the button
is there before `latem repo add` is. **It decides nothing**, and neither does `origin.actor`: both are
written in the job's log as "latem.dev says", and no check reads them. There is no field for a
command, a package, a version apart from the name, an option, or a runner.

**What the machine checks, in order.** The first that fails is the answer, and until the last has
passed nothing has been started, and nothing written but the refused run's row:

1. **Shape.** The decoder, as above. The local broker refuses `setup`, as it refuses `fetch`: at the
   machine there is `latem setup apply <tool>`.
2. **Seen before.** An `id` this machine has a run for is answered as a repeated `run` is
   (PROTOCOL.md §3.2). It never installs twice.
3. **Allowed.** `install_tools`, read from config.toml now and not from the config in memory. Off, not
   written, or a file that does not load: `E_SETUP_OFF`.
4. **Every name is on the list.** One that is not refuses the whole command with
   `E_SETUP_UNKNOWN_TOOL`, naming it. No part of it runs. This is a refusal and not a decoding error,
   because an older agent has a shorter list.
5. **A native runner.** The tools are for steps that run on the machine itself, so a machine without
   one refuses with `E_NO_RUNNER`.
6. **One at a time.** A setup job that is waiting or running: `E_SETUP_BUSY`. It is not queued.
7. **The limit.** 20 installs started in the last 24 hours: `E_SETUP_LIMIT`, saying when the next may
   start.

Then the run is written as `queued`, acknowledged, and takes its turn on the first native runner in
config.toml. For each tool, in the list's own order (A125), just before it starts, the agent checks
again: `install_tools` still on, the runner's `min_free_gb`, and the limit. Turning the setting off therefore
stops a setup job after the tool it is on. A tool that a step already finds is `present`, and nothing
is run for it. A tool whose next step is a person's is `yours`, with that step, and is not a failure of
the rest. After each install the machine is probed again as a step would see it, and a tool that is
not found then has failed, whatever its installer's exit code was. One failure stops only the tools
that need the one that failed (A125), unless the disk is full or the limit is reached.

**What is reported back.** The setup job is a run, with `update` and `logs` frames under its `id` and
the log through the redactor (INV-4). Its last `update` carries `tools`, one entry for each name asked
for: `{name, result, version}`, with `result` one of `installed`, `present`, `yours`, `failed` or
`not_tried`. Nothing else is structured, and no entry has a path or a command. The run is `succeeded`
when none has failed, else `failed` with `E_INSTALL`. A refusal is `rejected` with its code. The
heartbeat carries `install_tools`, true or false. There is no frame with which latem.dev can change it.

**The setting.** `[agent] install_tools`, a boolean, `false` by default. A machine that is already set
up stays off.

- **On** is a person's, at a terminal, as `allow_unisolated` is (A89, A94): stdin and stdout both, what
  was typed before the question thrown away, `[y/N]` with no as the default. Two places ask:
  `latem setup apply install-tools`, and the `latem setup` that first writes this machine's
  config.toml. Off a terminal the first exits 4 and prints the line for the person, and the second
  says the line and goes on. No flag answers the question.
- **Off** is `latem setup apply install-tools --off`. It needs no terminal, because taking a permission
  away is never what an agent has to be kept from.
- **Nothing else writes it.** Not `latem setup --like` (A102), which names it as left out when the
  other machine has it on. Not `--kind K`, `latem mcp`, a setup job or any frame.
- **It is about installs nobody at the machine asked for.** `latem setup apply go`, typed at the
  machine or by an agent with a shell there, works as A94 and A125 have it, whatever the setting says.

An agent from before this amendment refuses a config.toml with a key it does not know. Going back to
an older latem means turning the setting off first, and the release notes have to say so.

**The six questions.**

**1. What is it worth to someone who has taken latem.dev, or an owner's session?** The rule that only
the owner starts a setup job is latem.dev's to keep. The machine cannot check it: `origin` is what the
control plane says. So whoever controls latem.dev or the owner's session is, to the machine, the
owner. On a machine with the setting on they can:

- have tools from the list installed that the owner did not ask for, up to the limit, and read which
  tools the machine has, which the heartbeat already said;
- choose *when* a listed tool is installed. That is the most it is worth. If one of those packages has
  been compromised upstream, they can have it installed that day, and it then runs as the owner's user
  in the next job that uses it;
- use disk, bandwidth and a runner's slot.

They cannot name a package, a version outside the list's own grammar, a source or an option. They
cannot replace a version the owner has, make a job use what they installed (question 3), turn the
setting on, or add a repository, an action or a label. They can already do more with `run`: build any
job of any repository here at any ref it allows, a deploy included. A setup job differs in one way: it
leaves something behind on the machine.

A limit is needed, and on the machine, because a stolen control plane does not keep its own. Three
bounds do it: one setup job at a time, 16 names, and 20 installs started in 24 hours, counted in
`state.db` over setup jobs and jobs' own installs together. A name that is already there counts for
nothing. Exact versions are the only part of the list without an end, so a tool has at most 5 of them
on disk, a sixth is refused, and the daily pass removes one that no run has used for 30 days. One that
a `[repos.<key>] tools` line names (A125) was a person's choice, and the pass leaves it.

The way to make "only the owner" something the machine checks is a signature. A123, if it is adopted,
enrols the owner's phone at the machine's terminal, and the same key could sign a setup request. It
is not in this amendment, because the button is in the browser and what it protects is small. If the
list ever grows to something that is worth more, this is the change to make first.

**2. What stops an install from breaking or replacing the owner's own versions?** Too little, also
after A125. Its `HOMEBREW_NO_INSTALL_UPGRADE` stops `brew install X` from upgrading X itself. Homebrew
still upgrades a dependency that is installed and older than the one X's bottle was built with, and
has no setting against that.
`HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK`, which A60 relies on, is about the packages that depend on X
and not those X depends on. Dry runs on the MacBook, which install nothing, with the settings latem
had before A125:

| Asked for | Homebrew would also |
|---|---|
| `fastlane` | upgrade `ruby` 4.0.10 → 4.1.0 |
| `rust`, already there | upgrade it, 1.100.1 → 1.101.0, with `llvm` and `lz4`. A125's settings leave it alone |
| `openjdk@21` | upgrade `fontconfig`, `pcre2`, `glib`, `jpeg-turbo` and `lz4` |

With A125's settings the first row is the same. Before them, one install in 30 days also ran `brew
cleanup` over everything, which removes old versions and unused packages. So an install started by
latem.dev or by a job follows these rules:

- **A protected package is never moved.** Protected are the installed packages of every tool on the
  list, at any version, and every formula the owner installed by name (`installed_on_request` in
  Homebrew's own receipt). They are given to Homebrew as `HOMEBREW_FORBIDDEN_FORMULAE`, which it checks
  against the dependencies it is about to install or upgrade, and it then installs nothing. The tool
  is `failed`, and the log names the package, both versions and the line that a person can type to
  accept it. On the MacBook, `fastlane` is refused until somebody types `brew upgrade ruby`.
- **A library may move**, as in the third row, which is what happens when the owner types the same
  command. The log names each with both versions. The old version stays on disk, because cleanup is
  off. The strict rule, nothing moves at all, would have refused JDK 21 on this Mac, where 23 of 100
  packages are outdated.
- **It is looked at afterwards.** Each listed tool that a step found before has to be found at the same
  path and version, and still answer its version command. One that does not fails the setup job, and
  the log says which. latem does not try to put it back.
- **Its environment is built, not inherited:** `HOME`, `USER`, `PATH`, `LANG`, `TMPDIR`, the proxy
  variables, and what latem sets. No `LATEM_SECRET_*`, and no other variable of the agent's. For
  Homebrew it sets `NONINTERACTIVE`, `HOMEBREW_NO_AUTO_UPDATE`, `HOMEBREW_NO_INSTALL_UPGRADE`,
  `HOMEBREW_NO_INSTALLED_DEPENDENTS_CHECK`, `HOMEBREW_NO_INSTALL_CLEANUP`, `HOMEBREW_NO_AUTOREMOVE`,
  `HOMEBREW_NO_ENV_HINTS`, `HOMEBREW_NO_SUDO` and the protected list. `HOMEBREW_NO_SUDO` matters
  because a session with no terminal stops only a sudo that asks for a password, and some build
  machines have one that does not.
- **Homebrew's own files come after the environment.** `brew` reads `/etc/homebrew/brew.env`,
  `<prefix>/etc/homebrew/brew.env` and the user's `brew.env` and exports each line over what it was
  given. If one of them sets a variable from the list above to something else, latem does not install
  with Homebrew and says which file and line.
- **No tap but Homebrew's own.** Every formula or cask on the list is from `homebrew/core` or
  `homebrew/cask`, as they are since A125, which took Bun from `oven-sh/bun/bun` to Homebrew's own. A
  tap is Ruby that Homebrew runs, and off a terminal `brew install` of a full name trusts it for good
  without asking.

Homebrew checks a bottle's sha256 and, by default, an attestation that its own workflow built it (on an
Intel Mac it installs one that has none), and
runs a formula's post-install step in a sandbox that cannot read the home directory. That helps
against a swapped download. It does nothing against a bad release that Homebrew packaged in good
faith, and the sandbox ends when the install does: the tool itself runs in a job as the owner's user.

**3. Which exact versions, and who sees them?** One shape, A125's: three numbers after the tool's name,
`rust-1.100.1`. Not `latest`, `stable`, `nightly`, a range, a date, a pre-release or a host. `jdk-17` and
`android-sdk-36` take one number, since those live side by side on a machine. The list says for each
tool which form it takes, and a name in another form is not on the list: `node-24` is refused.
Homebrew publishes only the current release of a formula, so an exact version never comes from it. It
comes from its maker, as A125 has it: downloaded over HTTPS, checked against the SHA-256 that the maker
publishes, unpacked as this user without running anything of it, and renamed into place at
`~/.latem/tools/rust-1.100.1` once it is whole. `~/.latem/tools` is 0700 and on nobody's PATH. Rust comes
the same way and not through rustup, so the owner's `~/.rustup` is never opened.

**Installing puts a version on disk. Only a commit selects it.** When a job starts, the agent reads
what the job's pinned commit needs (A59), and puts the `bin` of exactly that version first on that run's
PATH. A job whose commit does not pin 1.100.1 gets what it got before. So `repo` in the command has
nothing to decide, and a thief who has an old version installed has given it to nobody.

**A setup job never writes config.toml.** A person's `latem setup apply` does (A125): `[repos.<key>] tools`
for an exact version, and `path_prepend`, `JAVA_HOME` or `ANDROID_HOME` for a tool that no step would find
otherwise, such as a keg-only JDK or Ruby. Those lines go on working. From a setup job they would have
reached every other project too, so for a tool that one installed the agent gives the same values to
the runs whose commit needs it and to no other: a run that asks for JDK 17 gets its `bin` and
`JAVA_HOME`, unless the runner's `env` already sets one. The look after an install uses them as well.

The checksum comes from the same maker as the archive, and no signature is checked. Whoever controls
the maker's server controls the tool, as for anyone who downloads it from there.

**4. Can an agent with a shell turn it on?** Not in the course of its work: it gets exit 4, and the line
for the person. An agent that makes itself a terminal can answer the question, and so can anything
that runs as this user, a native job included, by editing config.toml. As in A89 and A94 this is a
guard and not a wall. Whoever can do that can also run `brew install` themselves.

**5. How is a pull request kept out, on the machine itself?** Two ways in, and both are closed there.

A `setup` command comes from no event and no commit, and carries no ref. A pull request can change what
latem.dev *reads* about a repository, so LC-110 offers only what the default branch needs. If that
failed, the pull request would have added a listed name to a page that its owner reads before pressing.

A job is the real way in, since its workflow file is the input. The agent installs for a job only when
all of these hold, decided in one function that nothing else overrides:

1. `install_tools` is on, read as above.
2. The run is on a native runner. A docker job's tools are its image's.
3. The ref this machine normalized (INV-5) starts with `refs/heads/` or `refs/tags/`. This is a list of
   what is let in, and not `refs/pull/` kept out, so every other namespace is out, and so is a run
   whose ref could not be resolved.
4. That ref matches `allowed_refs` itself. A run that was let in by `latem approve` does not count:
   the approval is for building one commit, and says nothing about the machine.
5. The commit is on that ref, which `pin` has already checked against the mirror (A52). A control
   plane that sends `refs/heads/main` with a pull request's commit is refused there.
6. The run is not local: not `latem try` (A76) and not a changes run (A91). Both build files that
   nobody pushed.
7. The event's name does not start with `pull_request`. The name is the control plane's word, so it can
   only take the permission away. Rule 3 stands without it.

What is installed is read from the pinned commit's tree before the first step, never from the
workspace, so a job that checks out a pull request later adds nothing. The need has to be `invoked` or
`declared` (A59), not `inferred`. A version has to be written in the commit, as itself or in a static
matrix. One from an input, the event or another job's output is not used, and the tool is not
installed. The install comes after gate 17 and before the first step, with question 2's environment, so
it never sees the job's secrets. If a rule says no, nothing is installed, and the run says which tool
is missing and what a person can type. A pull request's job that is held (A85) is held as before.

Anyone who can push to an allowed branch can therefore have a listed tool installed. On a native
runner they can already run anything as this user. `latem repo add` allows the default branch, so
unless the owner has added more, that is the only branch.

**6. Cancelled, out of disk, or two at once.**

- **Cancelled.** Between two tools it stops there. During one, the installer's whole process group gets
  SIGTERM, then SIGKILL after 30 seconds, as a step does (§11). Today's `runInstall` would kill `brew`
  alone and at once, and leave its children running. An exact version is latem's own download, which
  stops and removes what it had. Homebrew undoes a step when it is interrupted. After a SIGKILL it may
  not, so the machine is always probed again before the result is sent: `failed` for the tool that was stopped, `not_tried` for the rest. An agent that dies is the
  same: the run is `interrupted` at the next start, what was being unpacked under `~/.latem/tools` is
  removed, and the next beat says what is there. One tool has 60 minutes.
- **A full disk.** Below the runner's `min_free_gb` (60 GB unless set) the next tool does not start and
  the job fails with `E_DISK`. An install that fills the disk fails, and what follows is `not_tried`.
  latem never makes room by removing something of Homebrew's.
- **Two at once.** One lock for the machine, `~/.latem/install.lock`, held for each install by a setup
  job, a job's own install and `latem setup apply` in a shell. A second `setup` is refused. A job
  waits up to 30 minutes, looks again when it has the lock, and installs only if the tool is still
  missing, so two jobs that need Go install it once. A tool that failed is not tried again for a job
  for 24 hours. A person or a setup job may try it at once. `brew` typed by the owner at the same
  moment is Homebrew's own lock to settle, and the loser fails and says so.

**What risk is left.**

- latem.dev, or whoever has taken it, can pose as the owner on every machine with the setting on.
- An installed tool is other people's code, and on a native runner it runs beside `secrets.env` and
  the Keychain. The machine trusts Homebrew, Google, Apple and the makers of the exact versions for it,
  as it does when the owner installs it. What is new is that nobody at the machine chose the moment.
- A library can move under the owner's other programs. The look afterwards covers the listed tools
  and nothing else.
- Homebrew's metadata is as old as the owner's last `brew update`, so an install can be of a version
  with a known hole. Updating first would move more, and is not done.
- That Homebrew refuses a protected dependency was only read in its source when this was written.
  LAT-54 has since seen it do so, and a test sees it again on every machine that has a Homebrew ("As
  built").

**If this is more than the owner wants,** the narrower version is the command alone, without question
5's installs for jobs: LAT-54 and LC-110 without LAT-55. It removes the only way in for a file in a
repository, and keeps the button.

**What it does not do.** INV-5 is unchanged. A setup job adds no repository, action, label or alias and
approves nothing, and which jobs come to a machine is decided as before. That a tool is missing never
makes `needs` a gate: A59's reading explains, and an `inferred` need stops no job.

**Tests it needs.** Without these it does not hold:

| Ticket | Test |
|---|---|
| LAT-54 | INV-2's fuzz covers every field of `setup`: names that are options, paths, URLs, taps, `$(id)`, homoglyphs, a trailing newline, 17 names, one name twice, an unknown field. No installer is started. A control first shows that the recorder sees a good one |
| LAT-54 | The decoder takes the kinds §5 names and no other. The local socket refuses `setup` |
| LAT-54 | Setting off, absent, or a config.toml that does not load: `E_SETUP_OFF`, and nothing runs. On in memory and off on disk is off. Turned off during a job, the next tool does not start |
| LAT-54 | One unknown name among good ones: none is installed |
| LAT-54 | No frame, and none of `--like`, `--kind`, `latem mcp` or a setup job, changes `install_tools` or any byte of config.toml |
| LAT-54 | `install-tools` with stdin or stdout not a terminal exits 4 and writes nothing. At one, Enter and what was typed ahead both leave it off. `--off` works with no terminal |
| LAT-54 | The installer's environment, from an agent that has `LATEM_SECRET_X` and another variable of its own, has neither, and has every variable question 2 lists |
| LAT-54 | A `brew.env` that sets one of them otherwise stops the install, for each of the three files |
| LAT-54 | Against a real Homebrew in a prefix made for the test: a protected dependency that is outdated makes the install fail and is unchanged after it; a library moves and is named. The first Homebrew that stops honouring the list fails this test |
| LAT-54 | Every entry of the list: a formula or cask with no `/`, no `sudo`, `curl`, shell or licence in an argv, and nothing from a request in one but a version that the entry's own rule took |
| LAT-54 | Cancelled in mid-install, no process of its group is left, and the result says `failed` and `not_tried`. The same `id` twice installs once. A second `setup` is `E_SETUP_BUSY`. The 21st install is `E_SETUP_LIMIT`, also after a restart |
| LAT-58 | A job whose commit pins 1.100.1 runs 1.100.1. The same machine's next job, which pins nothing, runs the owner's version. `~/.rustup` is not touched |
| LAT-55 | One commit that needs a missing tool, sent under `refs/heads/main`, installs it. Under `refs/pull/7/merge` and `refs/pull/7/head` it installs nothing: with `refs/pull/*/merge` in `allowed_refs`, with the event named `push`, and after `latem approve` |
| LAT-55 | A pull request's commit sent as `refs/heads/main` is refused before anything is installed |
| LAT-55 | Nothing is installed for a docker job, `latem try`, a changes run, a branch outside `allowed_refs`, an `inferred` need, or a version from an input, the event or another job's output |
| LAT-55 | Two jobs that need one tool start one installer. After a failure the next job starts none |
| LC-110 | The server refuses, each on its own: a teammate, an agent's token, a machine that is not the viewer's, one with the setting off, an offline one, an agent too old, a name not on the list. `/api/v1` and the MCP server have no route to it |
| LC-110 | One constructor names every field, with no spread. The schema test fails when a field is added. No mutation writes `install_tools` except from a heartbeat |
| LC-110 | What a pull request's branch asks for never reaches the page's names |

**As built** (LAT-54, protocol 2.14). What the design left open, or was found while building it:

- **The proof.** A Homebrew 7.0 of the test's own, copied from the machine's into a temporary prefix with
  tiny packages made for it, installs, refuses and upgrades for real. A protected package that is
  outdated, as somebody's dependency, makes the install fail with nothing changed; a library in the same
  place moves, its old version stays, and it is named; and without the list the protected one would have
  moved. `TestHomebrew_MovesNoVersionItsOwnerReliesOn` (`internal/install`), run on macOS; on Linux the
  same was seen with real packages in a container.
- **What is counted.** One tool whose first command or download starts is one of the 20. One that is
  here already, is a person's, or is refused before it starts is none.
- **Who is asked.** The first setup asks only on a machine that it gave a native runner. With docker
  runners alone, which is what it writes on Linux, every `setup` is refused with `E_NO_RUNNER`, so the
  yes would allow nothing: setup says that and does not ask. `latem setup apply install-tools` asks
  there too, and says first that nothing is installed until the machine has a native runner.
- **When the machine looks.** The setting before each tool and again, with the lock held, right before its
  first command, together with the disk and the limit. A no there ends the job: what is left is
  `not_tried`, and the run is `failed` with `E_INSTALL`, or `E_DISK`, and the reason.
- **A tool that needs another.** It is `yours` when the other one is, `not_tried` when the other failed in
  the same job, and `failed` when the other is not here and was not asked for. So a page that offers
  `android-sdk` to a machine with no JDK 17 sends `jdk-17` with it.
- **A tool for another system**, CocoaPods on Linux, is `E_SETUP_UNKNOWN_TOOL`, and the message says why.
- **An exact version, or a line** (A127, `node-22`). It is put on disk and written nowhere. Asked for a line,
  the machine always asks its maker what is newest: `present` when the line has that, and otherwise an
  install, which counts as one of the 20 and needs a place among the five. The daily pass goes by A127's
  stamp and removes through its lock, so it leaves a copy that a job has.
- **A JDK or Ruby that no step finds by itself** is installed, and its log has the line that puts it on every
  job's PATH. A job whose commit has a `.java-version` gets that JDK without it (A127).
- **Docker** whose engine answers somewhere other than config.toml says needs a line there, so it is
  `yours`.
- **Results.** `tools` is on the last update of a job that was accepted. A refused one and one that an
  agent died in have none. One cancelled while it waited has every tool `not_tried`.
- **The run** has the job name `setup`, no repository, ref or commit, and `latem list` and `latem logs`
  show it as any other.
- **`USER` is left out** when the account has no name to give: Homebrew's sandbox looks the name up, and
  fails on an empty one.
- **An agent that is killed outright** takes no installer with it. The installer is in a session of its
  own, so it goes on to its end, and the next look says what is there.

**What it changes in the body.** LAT-54 made these edits with the code, and LAT-55 made §10's.

- §5 INV-2, its first paragraph and a new one:

  > The inbound command set is **closed at five kinds**: `run`, `cancel`, `plan` (A52), `fetch` (A120)
  > and `setup` (A124) (§7). A sixth kind is a §5 change requiring a written threat model, not a
  > feature.
  >
  > A `setup` carries `{id, tools, repo, origin}` and asks for tools by the names in a list compiled
  > into the agent (A124). It MUST NOT carry a command, a package, a source, an option or a path. The
  > agent refuses the whole command if a name is not on its list, and refuses every one unless a person
  > at this machine's terminal has set `[agent] install_tools`, which no inbound command can change or
  > ask to change. `repo` and `origin` are display-only. What runs is the list's own argv.

  Its test fuzzes `setup`'s names as well. A123, not adopted as this is written, also calls its
  `approve` the fifth kind. Whichever is built second makes the set six, and its author rewrites both
  sentences.
- A70's row, "so the app can show what each machine can build and what is in the way, with no way to
  act on it", becomes: "so the app can show what each machine can build and what is in the way. It can
  act on one part of it: where the machine's owner has set `install_tools`, it can send the names of
  tools on latem's own list (A124)." And under "What is not, and why each": "Commands and config edits,
  so the far side holds nothing it could ask for but a listed tool's name (A124): everything else that
  closes an item is `latem setup` on the machine (A69)."
- A60's "so installing one tool cannot upgrade the JDK or Ruby a working build relies on" becomes: "so
  installing one tool does not upgrade what depends on it. It can still upgrade what it depends on
  (A124)." What a person starts with `latem setup` keeps A125's rules, because they typed it. Question
  2's are for an install that nobody at the machine asked for.
- §7.1: `CommandSetup` and `SetupRequest`. §8: `install_tools`. §10: gate 17a, a job's own install.
  §19: `install-tools`, `--off`.
- §21: `E_SETUP_OFF`, `E_SETUP_UNKNOWN_TOOL`, `E_SETUP_BUSY` and `E_SETUP_LIMIT`, all rejected and only
  the last two retryable, and `E_INSTALL`, failed and retryable.
- PROTOCOL.md: the command, `update.tools` and the heartbeat's `install_tools`, in the protocol version
  after the one `main` has when LAT-54 merges. A control plane sends `setup` only to an agent whose
  frames say that version and whose heartbeat says true. The control plane is upgraded first, because
  it decodes a heartbeat strictly.

**Sources.** Homebrew 7.0.23 (`c2f1faf317`), read in its source: `install.rb` (upgrading what is
named), `formula_installer.rb` (`expand_dependencies_for_formula_once`, `forbidden_formula_check`,
`post_install`), `cleanup/installation.rb`, `trust/taps.rb`, `sandbox/write_access.rb` and `bin/brew`
(the order of the `brew.env` files); its [manual](https://docs.brew.sh/Manpage),
[security page](https://docs.brew.sh/Homebrew-Security-and-Supply-Chain) and
[tap trust](https://docs.brew.sh/Tap-Trust). Here:
`cmd/latem/toolchains.go` (`runInstall`), `cmd/latem/repo.go` (`pullRequestRefs`),
`internal/needs/gaps.go`, `internal/run/pullrequest.go` and `internal/run/workflowrun.go` (`pin`).

### Amendment from naming the tools latem installs

| # | Section | Change | Why |
|---|---|---|---|
| A125 | §4, §8, §13.3, §19, §20, A60, A74, A94, PROTOCOL.md §2.2, §4.5 | **`latem setup apply go jdk-17` and `latem setup --tools go,jdk-17` install tools by name, and check that a job's step finds each. An exact version, `rust-1.100.1`, is only for the jobs of the repositories that pin it (`[repos.<key>] tools`). Protocol 2.12: a heartbeat says which of the listed tools a machine has. One list, `internal/tools`, names every tool latem installs, says which versions each takes, and says for each system which command latem runs and which step is a person's. The gaps of A60 read their commands from it. The names are a contract: `test/conformance/testdata/tools.json` is the list as latem.dev tests against it, and a name on it is never renamed or reused** | LAT-53: latem.dev is to write one command that sets a machine up with the tools its owner ticked, and to say in a build's failure which tool closes it. Both sides have to mean the same tool by the same word, and until now the tools were rows of a map inside the gap planner, named by whatever a job lacked: `python3`, `JDK 17`, `an Android SDK` |

**The names.** `node`, `bun`, `python`, `go`, `rust`, `ruby`, `jdk-17`, `android-sdk`,
`android-emulator`, `cocoapods`, `fastlane`, `xcodegen`, `ios-simulator`, `docker`. The order is
the order of installing: what one needs comes before it. CocoaPods, XcodeGen and the iOS simulator
are for a Mac only.

**A version follows the name after a hyphen, in one of two forms.**

- *One number*, for what lives side by side on a machine: `jdk-17`, which has no name without its
  number, and `android-sdk-36`, which is the SDK and that platform. It is the machine's, for every
  job.
- *Three numbers*, for the exact version a project pins: `node-24.9.0`, `bun-1.4.2`, `go-1.27.5`,
  `rust-1.100.1`. It is only for the jobs of the repositories that pin it, comes from its maker and
  not from Homebrew, and leaves the machine's own version as it is. The list says which files at a
  repository's root are its pin.

No leading zero, no `v`, no range, no `latest`: one version has one name. `node-24` is refused
rather than guessed at, because Homebrew's answer to it changes by the day and a project that means
Node 24 takes `node`. The other tools go by their name alone.

**What stays a person's.** A60's rules, now data: every step of the list says whose it is, and a
test holds that no step latem runs is sudo, a licence or Xcode, for any tool on any system. So on
Linux nearly every tool is a line for a person to type, in their distribution's own words. On a Mac
Docker is a person's, since every way to have it is an app with terms of its own to accept. The
Android SDK's tools are latem's to install, and the first package is a person's, because
`sdkmanager` asks them to accept the licence there. Homebrew and Xcode are not tools of the list
but what some of them need first, and both are a person's.

**What changed in the gaps.** `bun` comes from Homebrew's own formula, since Homebrew refuses a tap
nobody trusted. Debian's and Arch's `nodejs` has no `npm`, so the line now names both packages.
Docker's gap says all three steps a Linux package leaves, not only the first.

**The two commands.** `latem setup apply <name>...` installs tools whether or not a job here needs
them, in the list's order, each once. `latem setup --tools a,b` does the same in the first setup: the
order is then config, repositories, register, tools, service, doctor, so nothing is installed on a
machine whose person did not approve it in the browser, and no question is asked about toolchains.
Names are read before anything is done, and one that is not on the list refuses the whole command
with the list (exit 2). A tool that is here already is said, and is not an error. One that fails
stops only those that need it.

| | `setup apply` | `setup --tools` |
|---|---|---|
| here, or installed | 0 | 0 |
| the rest is a person's | 4, as for an item (A94) | 0, and listed under "yours to do" with the command that goes on from there |
| failed | 1 | 1, after the service and doctor steps have run |

**A name that is an item's id too is the tool.** `node`, `bun`, `go`, `ruby`, `fastlane` and `xcodegen`
are both, since a gap's id is what is missing (A94). The tool wins: the item is that tool missing, so
the same command closes it, and the tool's check says more. With `--kind`, every name is an item's,
as before. Every other id works as it did. An id that is neither is refused with both lists.

**What makes a tool a job's.** Installing is half of it: `openjdk@17` and `ruby` are keg-only, Bun's
and Rust's own installers use `~/.bun/bin` and `~/.cargo/bin`, and none of these is on the PATH the
agent has. So after each install, or for a tool found there already, the native runner gets the
`path_prepend`, `JAVA_HOME` or `ANDROID_HOME` that a step needs (A60). One that somebody set is
theirs and stays, and a second JDK is said with the `JAVA_HOME` a job would set for it. Then the check:
the tool is run in GitHub's shell with a step's environment and nothing else, the service's PATH and
the runner's `path_prepend` and `env`. A tool that only the person's own shell finds has failed. A
login shell (§9) is asked as well, and a different answer is a note, because what a profile puts
first is its owner's to say. macOS's own `/usr/bin/ruby` is not Ruby here, and its `/usr/bin/python3`
is not Python without a developer directory: it opens a window that offers one.

**What is here keeps its version.** `brew install` upgrades a formula that is installed and out of
date, and now and then removes old versions of all of them. Every install latem runs now has
`HOMEBREW_NO_INSTALL_UPGRADE` and `HOMEBREW_NO_INSTALL_CLEANUP`, beside A60's variables. What it asks for
can still need a newer version of something it depends on, and Homebrew then upgrades that:
`fastlane` can move `ruby`, so A60's sentence that one install "cannot upgrade the JDK or Ruby a
working build relies on" holds for what is named and not for what that needs. A `brew.env` file of the
owner's own is read after these variables and wins. Both are left as they are here because a person
typed the command, as they would have typed `brew`. An install nobody at the machine asked for needs
more than this, and nothing in this amendment starts one.

**Exact versions.** `rust-1.100.1` is for the repositories on this machine whose files pin that
version, or the one `--repo` names. No repository pinning it is a refusal that says what they do pin.
It is downloaded from its maker over HTTPS, checked against the SHA-256 the maker publishes, unpacked
as this user without running anything of it, and renamed into place at `~/.latem/tools/rust-1.100.1`
once it is whole. Rust comes with clippy, rustfmt and the targets its `rust-toolchain.toml` names. Then
it is written down, as text, and the agent reads it on reload:

```toml
[repos.kist]
tools = ["rust-1.100.1"]
```

A run of that repository on a native runner has the version's `bin` in front of its PATH, and no other
run does. `$GITHUB_PATH` additions still come first, and a job that sets `PATH` replaces all of it
(§13.3). A login shell needs one line more: `/etc/profile` on a Mac runs `path_helper`, which moves the
system's directories and Homebrew's in front of what it is given, so the step puts the version's
directory first again after the profile and before the script, on the script's own first line. The run's log
says which versions it has, and which are written down and not there: that is no failure, since the
job may install its own. One of each tool: a new one replaces the old in the list, and stays on disk.
On a docker runner a job has what its image has, and `tools` does nothing.

**The heartbeat, protocol 2.12.** `tools.have` is the listed tools this machine has, by the names
above: `jdk-17` and `jdk-21`, `android-sdk` and `android-sdk-36`, and an exact version with the keys of
its repositories. Names and never a path. It is the same notion as the commands': what a step's PATH
finds and not what is installed somewhere, so latem.dev never offers what `setup apply` would call
missing, except that it does not run the tool. `have` is `[]` on a machine that looked and has none, and
`tools` is absent until it has looked. It explains, as `toolchains` does (A61): nothing routes on it.
The agent sends it only to a control plane whose `hello` said 2.12. **Nothing in this amendment lets
latem.dev start an install.** Whether it may is A124's question.

**Older latem.** One from before this amendment refuses a config.toml with `tools` under a
repository, as it refuses any key it does not know (§8). Going back means taking those lines out
first. A machine that has no exact version has no such line.

### Amendment from giving each job the version its repository asks for

| # | Section | Change | Why |
|---|---|---|---|
| A127 | §4, §8, §13.3, §18, §19, §20, A59, A60, A124, A125, PROTOCOL.md §2.2, §4.2 | **When a job starts on a native runner, the agent reads which versions its pinned commit asks for, compares them with what the machine has at that moment, and puts the right one first on that job's PATH and no other's. A name for a line, `node-22`, joins the exact versions of A125: the machine looks up the newest exact version of that line at the tool's maker and installs that. "At least" a version is met by the machine's own when it is new enough, and otherwise by the line the minimum is in. The commit wins over `[repos.<key>] tools`. Where the right version is not there, the job runs with the machine's own and says so: a version never refuses a job. A run reports what each tool was, and which file asked** | LAT-58: Homebrew has one version of a tool and moves it for every project at once. A repository that pins Bun 1.3.3 was built with 1.4.5 without a word, and `brew upgrade` between two jobs changed what both were built with. A125 can keep an exact version, but only where a person wrote it into config.toml, and most files say `22` or `>=22.18` and not three numbers |

**What decides.** The first row that applies, for each tool on its own:

| The repository | The job gets |
|---|---|
| sets the tool up itself in the job (`setup-bun`, `setup-node`, …) | what that action puts there, as before |
| asks for an exact version, `1.3.3` | latem's copy of exactly that, or the machine's own if it is exactly that |
| asks for a line, `22` or `1.3` | the machine's own if it is in the line, otherwise latem's copy for the line |
| asks for at least a version, `>=22.18` or a `go` line | the machine's own if it is new enough, otherwise latem's copy for the minimum's line |
| asks for nothing, or for something latem cannot read | what `[repos.<key>] tools` names, otherwise the machine's own |

In the second to fourth rows, a version that `[repos.<key>] tools` names and that is itself what the commit
asks for goes first: a person chose it among those that will do.

Where the copy that a row wants is not there, the job gets what `[repos.<key>] tools` names, otherwise the
machine's own, and its log says `asked for Bun 1.3.3 (.bun-version), used 1.4.5`, with the command that
closes it. Nothing is installed by this amendment before a job: that is LAT-55's, under A124's rules, and it
asks the same function which name would close it.

**What a commit asks for.** Each tool has its files at the repository's root, in order, and the first that
names a version decides. A second file that names another one is said in the run, with both.

| Tool | Files, in order |
|---|---|
| Node | `.node-version`, `.nvmrc`, `.tool-versions`, then `package.json` (`volta.node`, `devEngines.runtime`, `engines.node`) |
| Bun | `package.json` (`packageManager`), `.bun-version`, `.tool-versions`, then `package.json` (`engines.bun`) |
| Go | `.go-version`, `go.mod` (its `toolchain` line, then its `go` line; both mean at least), `.tool-versions` |
| Rust | `rust-toolchain.toml`, `rust-toolchain`, `.tool-versions` |
| Python | `.python-version`, `.tool-versions` |
| Ruby | `.ruby-version`, `.tool-versions` |
| JDK | `.java-version`, `.tool-versions` |

That is the order the common setup actions use, with one difference: a range in `engines` says what a
project tolerates and not what it is built with, so it is asked after every file that pins. `setup-bun`
reads `package.json` and nothing else unless it is told, so a repository with 1.3.14 there and 1.3.3 in
`.bun-version` gets 1.3.14 here too, and the run names both.

The files are a stranger's. They are read from the pinned commit itself and not from a workspace, before the first step, as
regular files and never through a link, up to 1 MiB each, by parsers that run nothing. What comes out is
three things at most, each of them numbers and dots: the line, the least and the version it has to stay
below. Those are what everything after it sees. The file's text is in no command, path or address, and in no
log. `lts/*`, `latest`, `stable`, `nightly`, `system`, a pre-release, `<=`, an alternative (`||`) and
whatever else is not of this shape is not guessed at: the job gets what the last row says, and the log says that
the file names no version latem can read.

**A name for a line.** One or two numbers for Node (`node-22`, `node-22.18`), and two for Bun, Go and Rust
(`bun-1.3`, `go-1.27`, `rust-1.100`). Those three have been at 1 for years and change what builds at the second number, so
`bun-1` would be "the newest there is" under another name, and it is refused. So are `latest`, `lts`,
`24.x` and a range, as before. A line is a name wherever an exact version is one: in `latem setup apply`, in
`latem setup --tools`, and in A124's `setup`. `[repos.<key>] tools` keeps to exact versions. `python`, `ruby`
and `jdk-17` are as they were: the makers of the first two publish nothing latem could unpack without running
it, so a version of those is compared and said, and never fetched. For a JDK, the job whose repository asks
for 21 gets the machine's JDK 21, its `bin` and `JAVA_HOME`, where neither the job nor the runner set one.

Three things here are wider than A124 and A125 allow, and this is what each adds.

**1. The maker chooses the exact version.** For `node-22` the machine asks the maker's own list, at an
address compiled in: `nodejs.org/dist/index.json`, `go.dev/dl`, `static.rust-lang.org/dist/channel-rust-1.90.toml`
and the tags of `oven-sh/bun` at GitHub. It takes the newest entry that is a whole A125 version, is in the
line, is no pre-release and exists for this machine. The answer is bounded in size, goes through A125's
grammar before it is part of an address, and is then an exact version like any other: the same download, the
same checksum, the same place. The log names it: `node-22 is 22.21.0 today, says nodejs.org`.

- *What this adds.* With `node-24.9.0` a person or a commit had chosen the release. With `node-22` whoever
  controls the maker's list chooses it, on the day of the install, and a bad release that is an hour old
  is what a machine gets that asks in that hour. The checksum does not help: it is from the same maker.
  They could already have replaced the archive and the checksum of an exact version, so it is the same party that is
  trusted, for one thing more.
- *What it does not add.* latem.dev, a repository and a pull request choose the line and nothing in it. A
  list that is unreachable, too large or malformed, or that has nothing in the line, is a failed install with nothing
  changed. A list that names an older release than the copy that is there does not move it back.

**2. At least.** `>=22.18` is met by the machine's own Node 26, since that is what the words say. If the machine's own is
older, the version to have is the newest in the minimum's own line, `node-22`, and never the newest there
is: a project that wrote 22.18 was tried with 22. The copy has to reach the minimum too. An upper bound
(`<23`, `^22.18`, `~22.18.1`) is kept, for the machine's own as for the copy.

- *What this adds.* A124's question 3 let only an exact version or one number be a reason to install, and
  now a range is one. What it can ask for is still one of the lines above, at most one for each tool and
  commit, so a file cannot reach more of the list than by writing the line itself.

**3. A line's copy, the limit of five and the 30 days.** The copy for a line is an exact version like the
others, at `~/.latem/tools/node-22.21.0`, and a link beside it, `node-22`, says that it is the line's. Only
the version that link names serves a line or a minimum. A thief who has `node-22.3.0` installed has still given it to
nobody whose commit does not say 22.3.0, which is A124's rule that only a commit selects a version.
A link is used only if it is the name of an exact version of that tool, in that line, in that folder.

- *When it moves on.* Never by itself, and never because a newer one is out: two builds a week apart use
  the same Node. It moves when somebody asks for the name again (`latem setup apply node-22`), and when a
  minimum asks for more than it has. The new version is whole and in place before the link is replaced, in
  one rename. The log of the install says from what to what.
- *The five.* A line's copy is one of the five. A move needs a sixth place only for as long as the old
  copy stays, and with five there it is refused and says so: the line keeps the copy it had, and the jobs with it.
- *The 30 days.* A copy that a line has moved away from is an exact version that nobody asked for by name, and the daily
  pass removes it after 30 days without a job, like the rest. A line's own copy goes the same way when no job used it for 30 days,
  and its link with it. The next one that asks is told what to type, or installs what is newest then.
- *A job keeps what it started with.* A job works out the exact folder once, before its first step, and
  has that on its PATH and never the link, so a line that moves on meanwhile changes nothing for it. It
  holds a shared lock on the copy until its last step is over, and the lock's file has the time of the last use, which is
  what the 30 days count from. Whoever removes a copy takes that lock for itself first, and leaves the copy if it
  cannot. The lock is the kernel's, so an agent that dies holds nothing.
- *What this adds.* Bounded disk, as before: five for each tool, whatever they were asked for as. What is new is that a copy's age is
  no longer written in any file of the repository. It is in every run instead.

**The commit and config.toml.** The commit wins. `[repos.<key>] tools` was written for the version a file
pinned on the day somebody typed `setup apply`, and a commit that has moved on knows better, also on a branch that is behind. Where the
commit names no version, the line in config.toml decides, and where the commit's version is not on the
machine, it stands in before the machine's own does. So every config.toml that works today
goes on working, and gives another version than before only to a job whose own commit asks for that one and where the
machine has it. `latem setup apply rust-1.100.1` still writes the line, which is also what keeps the version from the
daily pass. A line's name writes nothing: which jobs get it is in their commits.

**Asked at every start.** The machine's own version is what the tool itself answers (`bun --version`), found as a step of that job would find
it, when the job is about to start, and never what a probe said earlier: a `brew upgrade` between two jobs
is seen by the second. A tool that does not answer in ten seconds has no version, and is used as it is.
Go is mostly left alone. Since 1.21 the `go` command reads `go.mod` and fetches a newer toolchain itself, so where the machine's
own is at least that and `GOTOOLCHAIN` is not turned to `local`, an older one than `go.mod` asks for is no
difference. rustup's `cargo` reads `rust-toolchain.toml` itself in the same way, and is left alone too.

**The actions of a job keep the machine's Node.** A JavaScript action runs with the `node` a step finds
(A51), and a repository that pins Node 16 says nothing about the actions it uses. So where a job has another
Node in front, actions are started with the one that was there before. What a `run:` step starts gets the repository's.

**What a run says.** One line in its log for each tool that the job uses, or that latem put in front for it. A file
that asks for a tool the job was read not to use is not worth one, and is said where something in the job could not be read: `Bun 1.3.3, latem's own copy, asked for by .bun-version`,
`Node 26.4.0, the machine's own`, `asked for Ruby 3.4.2 (.ruby-version), used 4.1.0`. The same goes to the control
plane in the `versions` of a `running` update, protocol 2.13, sent only to a control plane whose `hello` said it: the tool, what was asked and by which file, what was used, whose it was, and the
other file where two disagree. Names, numbers and one of the file names above, and never a path.
It explains and decides nothing. The gap check, `latem doctor` and `latem workflows check` say "has another version" in the same words, with
the command.

**What it does not do.** No run is refused, held or sent elsewhere for a version. A docker job has what its
image has, and nothing here reads or changes that. A job's own `PATH`, `$GITHUB_PATH` and setup actions
still come before all of it (§13.3). Nothing is installed, upgraded or removed by Homebrew for a version. INV-5 is unchanged: the files are
the pinned commit's, like the workflow is.

### Amendment from a job that installs what it needs

| # | Section | Change | Why |
|---|---|---|---|
| A128 | §8, §10 gate 17a, A59, A60, A92, A124 question 5, A127, PROTOCOL.md §4.2 | **Before its first step, a job on a native runner gets each tool of latem's list that its commit surely needs and that a step would not find, under A124's seven rules and through the same installer as a `setup`. A need counts only when the job cannot do without it: a line that may not run, may fail, or finds the tool for itself first is none. An install that is refused or fails never stops the job, whose error then names the tool, the reason and the command. After a failure no job tries that tool again for 24 hours. Protocol 2.15 adds `installs` to an update** | LAT-55. A124 said who may install and left open what "needs" and "lacks" mean closely enough to act on, what happens to the job, and how the control plane hears of it |

**Sure is narrower than `invoked`.** A59's strengths were made for a note in a log, where being wrong costs a
line. Here it costs an install, or a job that ran before and does not now. So a requirement also says how sure
it is that this job stops without the machine's own:

- *Called*: a line that is sure to run names the tool's own command. Only this gets a tool that is not here at all.
- *Used*: the job uses it through something else, as `pnpm` uses Node. This is enough for a version the commit
  asks for (A127), and not for a tool that is missing, because what is used through it may bring its own.
- *Perhaps*: anything else, and nothing is installed. A step with an `if:` that is not always true, or with
  `continue-on-error`; what is inside `if`, a loop, a function or a `||`; what follows `command -v`, or an exit that
  may have come first; a script or a shell latem does not read; a command by a path; and every use after something
  in the job that may have brought the tool: a setup action, a line that installs it, or one that writes
  `$GITHUB_PATH` or `PATH`.

`declared` needs go by the same three. What is missing is then asked of the machine at that moment, as a step of
the job would find it. A shell that does not answer, a function or an alias of that name, or a program that does
not say its version leaves the answer open, and nothing is installed. macOS's own Ruby counts as there; its
`python3` without the Command Line Tools does not. Of an Android SDK, only one that is missing altogether counts:
Gradle fetches a platform itself.

**Which version.** The one A127 would give the job if the machine had it. Without a file that asks, Homebrew's, and
for a JDK the number the build names, or 17. A version that an input, a variable, the event or another job's
output gives is not the commit's, also through a matrix or `GOTOOLCHAIN`, and then nothing is installed.
A JDK from Homebrew is on nobody's `PATH`. So a job that needs one, where a step finds none and
neither the job nor its runner sets `JAVA_HOME`, gets the machine's own as `JAVA_HOME` and on its `PATH`.

**What becomes of the job.** It runs. A job that passes without the tool passes, as today. One that fails at a step
keeps the step's code, and its message goes on with what was missing, why it was not installed and the line to
type. So a pull request's job, where no Go is on the machine, ends as it did before and says why. A version alone is
never in that message: the job had another to run with (A127). An install that leaves the disk below the runner's
floor ends the job with `E_DISK`, as gate 17 would have, and a cancel during one cancels it.

**One install for all.** The job asks once more with the lock held, and finds what the job before it installed, or
that it failed. The failure is a row in `state.db` for each tool, so a restart does not forget it. It ends after 24
hours, or as soon as a `setup` or a job has the tool: a setup may try at once, and a person who installs it leaves
nothing to try. A wait that ran out, a limit, a full disk, a cancel and a setting that is off are not failures of the
tool, and are not remembered.

**In the job's run, and not on its clock.** The run stays `preparing`, and has its place on the runner. Each install
is a step in its log, `install 1/2: Go` to `install 1/2: Go finished in 38s` or `failed after 38s`, and
in its result (A92), where a failed one is a forgiven failure. The time it takes is added to the job's
own. A job's GitHub token is an hour old after an hour all the same.

**What the control plane hears.** `installs` on the `running` update and the terminal one (PROTOCOL.md §4.2):
the name, what came of it, a reason from a fixed list, and the times. No text of the installer's is in it. It is not
kept with the run, so one that a restarted agent reports has none. A machine installs for jobs when its
frames say 2.15 or later and its last heartbeat said `install_tools: true`.

**Found on the way.** The agent wraps each runner's executor, and the wrapper did not pass on A127's question
of which tools a step finds. A job in a real agent therefore never had the machine's own versions, and its run
said none. It passes it on now.

**What it does not do.** It installs nothing for a job whose needs are only in what its scripts call and latem does not
read. It does not choose a machine: a job that needs Go still goes where its labels say. `.ruby-version` and
`.python-version` install nothing, as latem has no copies of either (A127).

### Amendment from a branch that an agent wrote

| # | Section | Change | Why |
|---|---|---|---|
| A129 | §5 INV-2 and INV-5, §7.1, §8, §10 gates 4, 8, 13, 15 and 18, §15, §19, §21, §22, A27, A53, A85, A89, A91, A123, A124, PROTOCOL.md §2.4, §3.2, §4.5 | **A second list for a repository, `release_refs`, empty unless written. A ref in it is never trusted as one in `allowed_refs` is, also when it is in both. Its jobs are held as a pull request's are (A85), and in two more cases, and they share no cache with any other job. The one exception is a job that arrives with the owner's own passkey signature over exactly that job. The machine checks the signature itself, against a public key that a person pinned at its terminal, and then runs that job once, on an isolated runner, with the secrets of the environment it names and no others. Protocol 2.16 adds `release` to a `run`: what was signed, and the signature. No inbound command is added. `latem repo add` admits a pull request's head beside its merge** | A fix ships from its own branch, which an agent wrote, its workflow files included. To deploy it, the machine has to admit the branch, and `allowed_refs` is the only way: from then on every job of the branch is trusted like `main`'s, on a native runner beside `secrets.env` and the Keychain, before the owner has seen anything. All three machines have a native runner, so none can be set up for this (LAT-63) |

**The answer in short.** Latem Cloud already holds such a deploy until the owner's passkey signed it (LC-115). What
is signed names the commit, the workflow file's digest, the job, the environment, the inputs and the machine. So the
machine can check all of it, and does not have to believe a mark. INV-5 says that a broker cannot grant an
approval, and with this it still cannot: it carries one.

**1. What a job on such a ref may do.** The ref is the one this machine normalized. "Isolated" is a docker
runner: a tart runner would be too, and nothing runs on one yet (WS-13), so none is counted.

| The job | Isolated runner | Native runner |
|---|---|---|
| asks for nothing | runs | held |
| asks for a secret of the machine's | held | held |
| names an environment, with or without a secret | held | held |
| asks for a GitHub token that can write, or for `id-token: write` | held | held |
| comes with a release that is good | runs, with that environment's secrets | refused |
| comes with a release that is not good | refused | refused |

"Held" is A85's: `awaiting_approval`, with the commit and what the job asks for in the message. Three things are
stricter than A85:

- *An environment.* Its variables are chosen by it, and nothing on a fix's branch has a reason to name one before
  the release.
- *A token that can write.* With `contents: write` a job could push to `main`, which is trusted here. The agent that
  wrote the branch may not. The machine reads the permissions from the job it compiled.
- *Caches.* No job on such a ref mounts a cache volume (§14) or the runner's tool cache (A51), or gets a warm workspace
  (A90), released or not. So a released job has only what its own run fetched. The price is a cold install for each job
  on such a ref. A `setup-*` action fails without a tool cache, so the job has an empty one of its own, which goes with
  the run. One exception: on a native runner, a job approved by hand for this commit takes the runner's package caches
  with their locks, as a pull request's does (A130). `~/.gradle` and the like are links to them in the user's home, and
  the job would use them without the lock otherwise.

Such a ref vouches for nothing else either. It lets no `checkout` of another ref through (A53), is no base for an
agent's changes (A91), and nothing is installed for its jobs (A124). One function answers "is this ref trusted",
`allowed_refs` and not `release_refs`, and every place asks it.

**2. How the machine knows that this job was released.** `run.release` has two fields:

| Field | What it is |
|---|---|
| `intent` | The text that was signed, byte for byte: LC-115's canonical JSON, at most 64 KiB |
| `assertion` | `authenticator_data`, `client_data` and `signature`, each base64url, 8 KiB together |

The machine looks at it on every ref (A132; before, only where the ref is in `release_refs`). All of these have to hold, in this order, and
the first that fails ends the run as `rejected` with `E_RELEASE` and the reason:

1. **The signature.** The client data says `webauthn.get`, the pinned origin and no other page around it. Its
   challenge is `SHA-256("latem.release.v1" || 0x00 || intent)`. The authenticator data has the hash of the origin's
   host and says that the user was present *and verified*. The signature over both is the pinned key's. The sign count
   is not looked at: a passkey that is kept in sync between devices always answers 0, and one that counts would only have
   this machine refuse a release because another machine had seen a later one. Check 7 is what stops a second use.
2. **What it is.** `v`, `aud` and `action` are the ones of a release. No object in it names a field twice. A field
   the machine does not know is ignored, so one that narrows what may run needs a new `v`.
3. **When.** This machine's clock is at least a minute before `expiresAt`, and `shownAt` is at least a minute after this
   agent started (A132, which took the hour past `expiresAt` away). The two times signed are at most an hour apart, and
   `shownAt` is at most five minutes ahead of this clock. Latem Cloud writes both, so without these two limits it could
   have one signed that is good for a year.
4. **Which job, as the run says it.** `machineId` is this machine. `repository`, `ref`, `sha`, `workflowPath`,
   `jobKey`, `event`, `attempt` and `inputs` equal the run's, the inputs all and no more. The commit is on the ref, as
   for any job (A52). `run.repo` is this machine's own key for the repository and is never what was signed, so
   `repository` is compared with the name on GitHub that this machine's config has, in any capitals: `github`, or the one
   in a github.com `url`. A name in the event is the control plane's word and is not asked. Without one in the config
   the release is refused, with the line to add.
5. **Which job, as the commit says it.** The SHA-256 of the workflow file about to be compiled is `workflowSha256`. The
   compiled job's environment is `environment`. The job has no matrix, calls no workflow and is in no called one,
   and downloads no other job's files. Each job it needs succeeded and gave no output.
6. **Where.** The runner isolates it. A released job is given the first runner with its labels that does, whichever the
   config names first, and is refused when none does. Without a release the choice is as ever, and the table above
   decides.
7. **Once.** `approvalId` is new here. It is written with the run's id before the first secret is read, and never
   removed. The write is on the disk when it returns, also when something else reads the database, and so it survives a
   power cut (§22). When it fails, no secret is read and the run is refused. A release stays used when its job is
   refused or fails after that, and the job's error says what the owner does then: start the job again, and release that
   one.

Sizes are checked before anything is decoded, and a release over them never becomes a run. Every encoding has one form:
base64url without padding or line breaks, five entries of the key's map in canonical CBOR, a point that is on P-256, whole
numbers in the JSON, and no name twice.

The job then gets secrets from one place: `R/E`, its repository's environment. `R/NAME` and the machine-wide `NAME` are
not asked, so a name that is only there reads as empty, and the log says so. `github.event` is written by the machine
from the signed ref, commit and inputs, and what came in `run.event` is dropped. A checkout step may only take the
run's own commit, not one that another ref vouches for: `main` may have moved since the owner looked.

What a released job can read, by who says it. A test reads this table: it runs such a job, and fails for a variable or a
context that is in no row, and for a value that another control plane could change and that is not in the last row.

| Who says it | What |
|---|---|
| **Signed**, or fixed by the file and the commit that were | `GITHUB_REPOSITORY`, `GITHUB_REPOSITORY_OWNER`, `GITHUB_SHA`, `GITHUB_REF`, `GITHUB_REF_NAME`, `GITHUB_REF_TYPE`, `GITHUB_EVENT_NAME`, `GITHUB_RUN_ATTEMPT`, `GITHUB_JOB`, `GITHUB_WORKFLOW`, `LATEM_SHA`, `LATEM_REF`, `LATEM_JOB`; `github.repository`, `github.repository_owner`, `github.sha`, `github.ref`, `github.ref_name`, `github.ref_type`, `github.event_name`, `github.event`, `github.run_attempt`, `github.job`; `inputs`, `needs`, `env`, `steps`, `job` |
| **This machine**: its config, its secrets and its own counting | `CI`, `GITHUB_ACTIONS`, `GITHUB_SERVER_URL`, `GITHUB_API_URL`, `GITHUB_GRAPHQL_URL`, `RUNNER_NAME`, `RUNNER_OS`, `RUNNER_ARCH`, `RUNNER_TEMP`, `RUNNER_TOOL_CACHE`, `AGENT_TOOLSDIRECTORY`, `GITHUB_WORKSPACE`, `GITHUB_EVENT_PATH`, `GITHUB_ENV`, `GITHUB_OUTPUT`, `GITHUB_STATE`, `GITHUB_PATH`, `GITHUB_STEP_SUMMARY`, `PATH`, `LATEM_ENV`, `LATEM_REPO`, `LATEM_BUILD_NUMBER`; `github.server_url`, `github.api_url`, `github.graphql_url`, `github.action_path`; `runner`, `vars`, `secrets` |
| **From outside, and nobody signed it** | `LATEM_RUN_ID`, `GITHUB_RUN_ID`, `GITHUB_RUN_NUMBER`; `github.run_id`, `github.run_number`, `github.workspace`; `github.token` and `secrets.GITHUB_TOKEN`, which are one |

Three notes on it. `github.actor`, `github.triggering_actor`, `github.base_ref` and `github.head_ref` are empty: they would
be from outside. `github.workspace` is a path with the run's id in it. `GITHUB_TOKEN` is the token that came with the run,
and only without one this machine's secret of that name for the environment. And an action that the signed file names by a
tag is whatever the tag's repository has there today, which is why a tag is refused unless a person wrote
`require_pinned = false`.

A second job of the same run gets nothing by it. It has another `jobKey`, and the `approvalId` is spent.

**3. What somebody who controls Latem Cloud could do.**

| | Today, with the branches in `allowed_refs` | With A129 | With an unsigned mark instead |
|---|---|---|---|
| Run a fix branch's jobs natively, with every secret in reach | yes | no | no |
| Deploy a commit of a fix branch that the owner did not sign | yes | no | **yes** |
| Deploy a signed one again, or another job with it | yes | no | yes |
| Change a signed job's inputs, event, machine or environment | yes | no | yes |
| Hold a signed one back, or send it up to two hours late | yes | yes | yes |
| Run a branch's isolated jobs that ask for nothing | yes | yes | yes |
| Start any job of `main`, at any of its commits, with any inputs | yes | **yes** | yes |

**The last row is the honest limit.** latem-ci, the GitHub App, may write contents, so whoever controls Latem Cloud
may be able to push to a `main` that GitHub does not protect, and `main` is trusted here. A129 closes no door
that is open today. It opens the new one no wider than the owner's signature. What would close the other is the same
check for an environment whatever the ref: "nothing gets `production`'s secrets here without a signature". It is a
small step from this one and not part of it.

*What the check costs.* About 650 lines, half of them comments, with the standard library alone: P-256, SHA-256, a strict
reader for JSON, and one for the CBOR map that a passkey's key is. A minute of the owner's at each machine that deploys, and again when the passkey is replaced.
On the far side, Latem Cloud has to keep the signature until the run has ended. One row and one sync to disk per
released run, about 4 ms on a Mac, and nothing per run that has no release.

*It should be in the first version.* Without it a release is one bit from outside, and that bit is all that stands
between an agent's code and production. A mistake in Latem Cloud would be enough, not only a break-in. And INV-5's
sentence would have to go. If it is left out all the same, the owner accepts the third column of the table, which is
that Latem Cloud can deploy any commit that an agent pushed to such a branch, and checks 4 to 7 are only as good as
its word.

*A123 turned passkeys down,* because a compromised control plane serves the page that asks for one. Here the page is
Gatherd's, on Gatherd's own origin, and Latem Cloud cannot sign there. So one of the two is not enough: Latem Cloud
alone has no signature, and Gatherd alone needs the owner's face on a screen that lies. That holds only while
**Gatherd works out the challenge from the intent it showed**, and signs none that Latem Cloud hands it ("Outside this
repository").

*What is left.* An agent with a shell on the machine can edit `config.toml`, as A89 says. So can a native job of
`main`. A released commit's own scripts have production's secrets: the owner released that commit. A step of an
unreleased job that breaks out of its container has everything, as a pull request's would. Somebody who deletes
`state.db` lets a release be used again until it is too late for it. That takes a restart, after which a release from before it is
void (A132).

**4. The cases.**

| Case | What happens |
|---|---|
| A ref in both lists | `release_refs` wins. The narrower one always does |
| A pattern that takes in `main` | `main` is then held too. Nothing is widened, but its deploys stop, so `latem repo release-refs` refuses a pattern that matches a plain name in `allowed_refs`, and `latem doctor` warns of one written by hand |
| `refs/pull/…` in `release_refs` | The config does not load. Only branches and tags can be in it; a pull request has A85 |
| A run started again | A new attempt, so the old release does not match it, and is spent. Latem Cloud holds it for a new signature |
| The same run sent again after a lost connection | The same run id is the same run, as today. It was kept with its release, which is no secret, so an agent that restarted while it was queued still has it |
| Back in the queue for its concurrency group or its runner | Its release is not used yet (A133). Once it is, the same run id may use its own `approvalId` again. No other can |
| The machine's clock is wrong | Behind by more than five minutes, or ahead by more than what is left of the hour: every release is refused, and the message has this machine's time beside the times that were signed, and says to set the clock if that is wrong. `latem doctor` compares the clock with the control plane's |
| The agent died after the release was spent | The run is `interrupted`. Nothing starts it again. The owner looks, and signs again |
| Pushed to since | The signed commit still builds if it is on the branch. After a force-push it is not, and the run is refused |
| A branch that is gone | Refused, as today. So a fix's branch stays until another version is live |
| A machine with an older latem | It has no `release_refs`, so nobody can have set one, and the ref is outside its policy as before. It would refuse a `run` with `release` as an unknown field: Latem Cloud sends none below 2.16. An older latem put back over a config that has the new keys does not start, and says which key: `latem release-key remove` and `latem repo release-refs <key> --off` first, for each repository. `--off` takes an empty list out too. Where a repository has `release_refs` alone, no ref of it could run without them, which no latem starts with. There `--off` writes nothing and says what comes first: `require_approval_otherwise = true`, or an `allowed_refs` of trusted branches |
| The running agent does not take a new key, a removed one or a changed list | The command says that the file is written and that this machine does not go by it yet, with what to type, and exits 1. Until then the agent goes by what it had: a removed key still releases. What it may say when the agent did not answer is A137's |
| A control plane that says less than 2.16 | It is sent none of the heartbeat's three new fields, which it would refuse the whole heartbeat for. Nothing else of the machine's changes |
| Latem Cloud does not send releases yet | The deploy is held, as any job that names an environment. Safe, and useless until it does |
| No key pinned | A release is refused, and the reason says what to type |
| A release for a ref in `allowed_refs` alone | It is checked like any other (A132) |
| `latem approve` for a held one | Unchanged. A person at the terminal who types the commit gives that run what it asks for, a native runner included, as for a pull request. It is wider than a release, and the message says so. A run refused with `E_RELEASE` cannot be approved |
| A released job on the same labels as a native and a docker runner | It runs on the docker one, in either order in the config (check 6) |
| A deploy that needs a Mac, a file from the vault (A88) or an identity token (A121) | Each needs a native runner today, so it cannot be released this way. It is approved at the terminal, or deployed from `main` |
| `latem run` and a `.latem/jobs.yaml` job on such a ref | The same table. No release can name one |
| Going back to an earlier version without a signature | To one that was released from `main`: as today. To one that was itself released from a `release_refs` ref: held, because the signature in hand is over another job. Latem Cloud must not promise it ("Outside this repository"). It is not in this version. `wayBack` in the intent signs enough to allow it later, and it is wanted: the release right after every fix is the one that has none |

**LAT-62 is not needed for this.** A release is checked against the digest of the file in the folder, the very bytes
that are compiled. A checkout that wrote others than the commit holds is refused. For a job without a release the machine
decides by the job that it compiled, which is the one that would run, so a file that differs can mislead Latem Cloud's
page but not this table. Reusable workflows are out by check 5. A local action's file still comes from the folder. It can
differ from the commit only by what that signed commit's own `.gitattributes`, or this machine's git, make of it.

**5. How the owner sets it.** Two things, both at the machine's terminal (A89: without one, exit 4), both off
unless written, and neither in reach of a frame, `--like`, `latem mcp` or `setup apply --kind`:

```toml
[release_key]
public_key = "pQECAyYgASFYIA…"      # the passkey's, as Gatherd shows it
origin     = "https://gatherd.dev"

[repos.gatherd]
allowed_refs = ["main", "refs/pull/*/merge", "refs/pull/*/head"]
release_refs = ["*-incident-fix-*"]
```

- `latem release-key set [--origin O]` asks for the key, which the owner copies **from Gatherd**, and shows its
  fingerprint as Gatherd and Latem's Settings show theirs (`2DA4-5F2C-D1F9-C8E6`). The owner compares and types the
  first four characters. The whole key is copied, and not fetched from Latem Cloud and compared by its fingerprint,
  because 8 bytes are enough to notice a mistake and too few against somebody who can choose the key. Only ES256
  is taken, which is what Apple's and Google's passkeys use. `show` prints it, and `remove` needs no terminal:
  taking trust away never does.
- `latem repo release-refs <key> <pattern>…` writes the list, and `--off` takes it out. `--off` asks as well: a ref that is
  in both lists would be trusted again. Both reload (A54), as `[release_key]` does. Afterwards it says what a release
  still needs here, as `doctor` does.
- `latem repo add` never writes it. It ends with one line that says a fix's branch belongs there and not in
  `--allowed-refs`. `repo list` has a column for it.
- `latem setup` and `doctor` say, for a repository that has the list: the refs, the key's fingerprint, and what is
  missing: a key, the repository's name on GitHub, a docker runner. Setup never asks about it, and never offers it.
- **The heartbeat** (2.16) has `repos[].release_refs`, the patterns; `release_key`, the fingerprint; and
  `release_origin`, the page. They explain and decide nothing here. With them Latem Cloud can say before the owner signs
  that this machine would refuse.

**The fix's checks run at `refs/pull/N/head`.** Gatherd starts them there and not on the branch (its ADR-0073), and A85
holds that ref exactly as it holds the merge: both are under `refs/pull/`, and no gate asks which of the two it is. A test
runs each case of A85 at both and compares. So `latem repo add` writes `refs/pull/*/head` beside `refs/pull/*/merge` for a
repository added from now on. What it adds is that the head of a pull request that is closed, or that conflicts with
its base, can be built as well. The secrets, the native runner and an install stay held as before. In a repository that is
there already, the owner adds `"refs/pull/*/head"` to `allowed_refs` under `[repos.X]` in `config.toml`, and types
`latem service reload`.

One thing to know about both of them: a ref under `refs/pull/` in `allowed_refs` vouches for a checkout of its commits
(A53) and can be the base of an agent's changes (A91), and a fix's commit is on its pull request's ref too. It was so
before A129, for every pull request. Neither gives a job a secret.

**A smaller way.** Three were looked at.

- *With what latem has:* leave the branches out of `allowed_refs` and set `require_approval_otherwise = true`. Every
  job of a fix then waits, and `latem approve` over ssh lets one go. It is safe today, with no code. It is also a
  second approval at a terminal for each fix, which is what the phone was to replace, and it gives the job every
  secret and the native runner.
- *Only the released job, everything else held.* It would drop the first row of the table. The fix's checks do not need
  the row, since they run at its pull request's head. But the row is A85's code as it is, so dropping it saves nothing,
  and with it a workflow that starts on every push goes on working on such a branch.
- *The mark without the signature.* It saves most of the lines that question 3 names, and costs what it says.

**Outside this repository.** Each is a small change after LC-115, not one to it, and none is made by this amendment.

Latem Cloud:

1. Keep the signed text, authenticator data, client data and signature with a release from `/confirm` until its run has
   ended. It keeps none of the last three today. They let nobody do anything a second time.
2. Send them as `run.release`, only for the job that was released, only to a machine whose frames say 2.16, and again
   when the run is told again.
3. Take the heartbeat's three fields, before any machine sends them, since it decodes one strictly. Show both, and refuse
   to snapshot a job whose machine is too old, has another key or origin, or has a native runner alone for it.
4. Read `E_RELEASE` as `failed`: the machine never started it, and nothing changed. The reason goes to the owner.
5. Offer no way back by itself to a release whose ref is one of its machine's `release_refs`: "you are asked".
6. The fix's checks, which run at `refs/pull/N/head`, must not be held, or `EVIDENCE_INVALID` follows: a held one is
   unfinished. A85 holds one that asks for a secret or has only a native runner. The page says which.
7. Sign a pairing as `SHA-256("latem.pairing.v1" || 0x00 || challenge)`. Today `/pairing` returns a challenge that the
   passkey signs as it is. Whoever controls Latem Cloud could send a release's there, and the owner would sign it by
   pairing.

Gatherd: show the passkey's public key to copy; work out the challenge from the intent and compare that intent with
the commit, repository and environment it asked for; the other half of 7. And the checks workflow asks for no secret
and no write scope, and for a docker runner's label.

**The tests that hold it up.** Each row of the first table, with the event named `push` and with one named as a pull
request's; a ref in both lists; LC-115's own test vector for the text and the challenge, and signatures by a key made in the
test; then one thing changed at a time, in the signature, the encodings and every signed field; the same release for a
second run, for another job and after a restart; a native and a docker runner on the same labels in both orders; a file
that git wrote other than the commit has it (LAT-62); no cache, tool cache or install; exit 4 without a terminal, and
neither setting in reach of a frame, `--like`, `latem mcp` or `setup apply`; and a control plane that says nothing, 2.12,
2.14 or 2.15, which is sent no new field; the table of who says what; and a running agent that does not take a changed
setting. The invariants' own suite has a control plane with a genuine release in hand,
against a real agent and a real repository.

**Not part of this.** The last row of question 3's table has a ticket of its own.

### Amendment from pull requests that shared their caches with everything

| # | Section | Change | Why |
|---|---|---|---|
| A130 | §13.1, §13.3, §14, §19, A51, A85, A90, A91, A109 | **Pull requests get caches of their own. On a Docker runner, what a job leaves for the next one, which is its package caches, its tool cache and its warm workspace, is shared inside one of three groups: the jobs of branches and tags, across repositories; one repository's pull requests; one repository's changes runs. A pull request's job approved on the machine shares with none, and neither does a job on any other ref. All three have new names, and nothing mounts the old ones. `latem cache rm --old` deletes those. On a native runner the caches stay where they are, and an approved pull request's job uses them as a branch's does: what protects there is the approval. It gets no warm workspace and a tool cache of its own, and a changes run has a warm workspace of its own** | LAT-64. All of a runner's jobs shared one of each, and jobs of different trust should not |

**Why.** What a job finds on the machine is part of what it builds, as its commit is, and nobody reads it. A cache
holds programs and packages that a later job runs, a tool cache is on its `PATH`, and a warm workspace keeps what a build
made in the paths a repository ignores. A pull request's job runs on a Docker runner before anybody has looked at its
commit (A85), and so does a changes run's (A91). A branch's job makes what is shipped, and may have secrets. So there,
what the first kind leaves is never where the second one starts. The container already keeps a job's files to itself while it
runs, and these groups keep them to its own sort afterwards. That a job asks for no secret is no reason to share: a
branch's build asks for none either, and a deploy ships what it made.

An approval is a person's word for one commit. It says nothing of what other pull requests left, so the approved job
starts without that, and leaves nothing behind either.

`test/integration` `TestIntegration_ABranchFindsNothingOfAPullRequests` holds it on a real daemon, for each of the
three, and `internal/run` `TestShares_WhoSharesWithWhom` for every sort of ref.

**Decided by the ref, on the machine.** A job on a ref in `release_refs` shares with none, whoever released or
approved it (A129): a fix's branch is not one of the branches below. Only on a native runner does an approved one use
the package caches, as a pull request's does there. For every other job the group follows from the ref this machine
normalized and from the run's own row, as A85's rule for pull requests does, and never from what the job asks for or
what the event says.

On a Docker runner:

| The run | Package caches and tool cache | Warm workspace |
|---|---|---|
| a branch or a tag, `latem try` | `branches`, shared by every repository on the runner | `.branches`, the job's own |
| a pull request, nobody approved it here | `pulls`, shared by that repository's pull requests | `.pulls`, the job's own |
| a pull request approved here for this commit (A85) | none; a workflow's job has an empty tool cache, gone with the run | none, a fresh clone |
| a changes run (A91), though it is under a branch's name | `changes`, shared by that repository's changes runs | `.changes`, the job's own |
| any other ref | none, as an approved pull request | none, a fresh clone |

On a native runner:

| The run | Package caches | Tool cache | Warm workspace |
|---|---|---|---|
| a pull request nobody approved here | the job is held, and takes none | none | none, a fresh clone |
| a pull request approved here for this commit (A85) | the runner's, with their locks, as before | a workflow's job has an empty one, gone with the run | none, a fresh clone |
| a changes run | the runner's, as before | the runner's, as before | `.changes`, the job's own |
| everything else | the runner's, as before | the runner's, as before | the job's own, where it was |

An approval is for one commit (A85), so on a Docker runner its job starts from that commit alone. It is a cold build,
and its log says that no cache was mounted and why. The setup actions refuse to run without a tool cache, so an
approved job gets an empty directory in the run's temporary one, on both kinds of runner, made before its first step.

**Why a native runner is not divided further.** On a native runner separate folders protect against leftovers and not
against a job that means harm. Its jobs run as the agent's own user and can write any folder of any group, so more
groups there would promise what they cannot keep. **What protects that machine is the approval, and an approved job
can reach everything that the agent's user can**: the caches, the warm workspaces, and whatever else is in that user's
home. So read the commit before `latem approve` releases it (A85). Changed files run there only where a person allowed
them (A91).

An approved pull request's job takes the runner's package caches at gate 18, after the gate that holds it, with the
locks a branch's job takes. Leaving them out would not keep it from them. A step's `~/.gradle` is a link to the
runner's cache and stays one between runs, so the job would use that cache anyway, without the lock and beside a
branch's build.

Two things do change, and both are about leftovers. A pull request's job has no warm workspace, because that is
checked out at gate 10, before the gate that holds the job, and it has a tool cache of its own. And what a changes run
leaves in the paths a repository ignores is not where a branch's next build starts.

**The names.** §14.1 has them. Every group on a Docker runner has a new name, the branches' too, so nothing an
earlier latem filled there is mounted by anyone. In a volume's name a dot follows `latem-cache` or `latem-toolcache`,
where an older name has a hyphen. The digest is over the parts and their lengths, so names that run together the same
way are still different volumes, and the lock is named for the volume. A warm workspace's
group starts with a dot, which no repository's name can. The package that makes the names refuses a caller that does
not say whose job it is.

**What a person sees.** `latem cache ls` has a column that says whose jobs share each cache, and a run's log says it
beside what was mounted. `latem cache rm <name>` deletes that name for every group on the runner. It deletes what the
listing found, where it found it, so it also reaches what a runner left that has another executor now or is gone from
the configuration. A cache that is a folder is emptied, and the folder stays. `latem_cache_size_bytes` is the sum of
a name's groups.

The listing says what it knows and no more. A folder or a warm workspace whose runner is gone from the configuration
is "no job: its runner is gone", because no runner here can use it again. Such a folder is left out once it is empty.
A volume of such a runner keeps the group that its labels say, because another agent may share the engine. A tool
cache's volume has no such labels, so its group is worked out from its name, and is "unknown" when no runner here gives
it. A machine without a Docker runner may have had one, so its engine is asked too, at the address of `docker.host` or
`DOCKER_HOST`. When none answers, the commands say that Docker volumes were not looked at, and do not say that there is
nothing old.

**Upgrading.** On a Docker runner the first run of each group is a cold one: once for each runner and cache, and once
for each warm workspace. A native runner's branches stay warm. The upgrade itself deletes nothing. The rules that
were there before go on applying to the old volumes and workspaces: the size limit on a cache, a warm workspace
unused for `agent.warm_retention`, a tool cache whose image was rebuilt. To get the space of the rest back, when no
build started by the earlier latem is still running:

```sh
latem cache rm --old
```

It deletes a Docker runner's old package caches, tool caches and warm workspaces, and says how much each held. It
also deletes the warm workspaces of a runner that is gone from the configuration. It leaves everything of a native
runner's, which is in use. A warm workspace that a run holds is left, and it says so. A volume that a container still
has is left, with an error.

It deletes no folder under `caches/`, whichever runner left it. That no job uses one doesn't mean that nobody does:
a native job makes `~/.gradle` and the like a link to its runner's folder, and the link outlives the runner. The
person's own Gradle goes on using it, and may keep credentials in its `gradle.properties`. The commands say how many
such folders there are, and that `latem cache rm <name> --runner <runner>` empties one.

An earlier latem put back finds its own caches under the old names, if they are still there, and does not see the new
ones.

**What it costs.** At run time nothing: the same mounts under other names. On a Docker runner's disk, up to twice as
much for a repository's caches when both its branches and its pull requests build there, each under the limit of
§14.4. Also one tool cache for each repository with pull requests, a copy of the image's own: 1.02 GB with
`latem-ubuntu` on the MacBook, and about 2 s to fill, once per image. An approved pull request's job downloads what it
needs each time on a Docker runner. On a native one its package caches stay warm, its clone is fresh, and a setup
action installs its tool again.

**What it does not change.** Two pull requests of one repository share on a Docker runner. `latem try` and a branch
that a person approved by hand count as branches, because a person at the machine chose them. The branches and tags of
all repositories on one runner share, as before.

### Amendment from stored names that could be read in two ways

| # | Section | Change | Why |
|---|---|---|---|
| A131 | §15, §19, §21, A50, A54, A73, A82, A86 | **A job reads a secret by its repository, its environment and its name, in every store. A store of flat names answers only when the stored name can be read as those parts and as no others. One that has two readings is given to no job: the run is `rejected`, `E_MISSING_SECRET`, with the command that renames it, `latem secrets rename`. `latem secrets set` files such a secret in an exact form. Environments that are stored alike, `prod-eu` and `prod_eu`, are one environment** | LAT-61. A name has one meaning in every store, as it has in the vault since A86 |

**What a flat store holds.** The Keychain, secrets.env, `pass`, `LATEM_SECRET_*` and `[secrets.commands]` keep a value
under one name. For a secret `NAME` of repository `R` in environment `E` it is `R__E__NAME`, with every character of
`R` and `E` outside `[A-Za-z0-9_]` written `_` (A50). That stays the stored name wherever it is **clear**: `__` is in
it once for each part before the name and nowhere else, where overlapping ones count each. So `KEY`, `app__KEY` and
`app__staging_samples__KEY` are as they were, and what is stored today for an ordinary secret is read as before.

The others are `MY__KEY` at any level, an environment such as `pro--duction`, a key that ends in `-` or `_`, and a name
that starts with `_` under any scope. Each is stored in the **exact form**: `latem___`, then the parts, written as
above and with each `_` in them as `_0`, with `__` between. `MY__KEY` of `app` is `latem___app__MY_0_0KEY`. No clear name
has three underscores in a row, so the two forms never meet, and no two secrets share a stored name in either.

**What a lookup does.** For each scope that A50 gives, most specific first, a flat store is asked for the stored name.
When that is the exact form and the store has nothing under it, the store is asked whether it has the name as it would
have been written before. If it does, the lookup stops there with an error that names the stored name, the store and the
command. It is not a miss: a secret that is not found reads as empty in a workflow, and a deploy would go on without
it. Nothing of the value is kept. The vault is asked by the parts, as before, and where it answers no flat store is asked.

A job in `.latem/jobs.yaml` declares names without a repository or an environment, so it reads the machine's own.

**One environment.** Two spellings that are stored alike are the same environment for secrets: `prod-eu`, `prod_eu` and
`prod.eu`. Capitals count here, as they are stored. A release (A129) is for the environment as it was signed, character
for character: a job whose file writes it in another way is refused, `E_RELEASE`.

**The vault** keeps the parts and is asked by them, spelled as the workflow spells them. An entry `prod-eu/KEY` answers a
job that writes `prod-eu` and none that writes `prod_eu`, and `latem secrets list` and `latem workflows check` say the same.

**One rule, asked by everybody.** What a job's name is looked up as is made in one place, from its repository, its
environment, what its caller passes it and whether it was released. The run asks the stores with it. `latem workflows
check`, `latem try` and what `latem setup` counts ask the same chain, in the same order, over the stores' listings. So a
check says that a job is refused when its run would be. Within one scope the stores are asked in turn, and each for both
forms: a store that is asked first and has only the old form stops the run, though a later one has the exact form. The
check doesn't see a `LATEM_SECRET_*` variable, which is in the agent's environment, nor read a value: a command that
prints nothing, or an item in the Keychain with an empty value, is there for it.

`latem doctor` and `latem secrets list` have the stored names and no job. They name what is unclear by itself.
`app__MY__KEY` is clear by itself, as `KEY` of the environment `MY`. When a workflow reads `MY__KEY`, `latem workflows
check` says both readings, and gives the `rename` only with its condition: it would take the value from the jobs of `MY`.

**Advice is what the lookup says.** `secrets set` and `secrets list` ask it which store a job reads a name from, a
vault's file after every value, and a warning names a store to clear only when a run reads that one. `latem setup` has
an item for a secret that a run is refused at, so the kind isn't ready, and asks for what `.latem/jobs.yaml` reads in the
machine's own stores, whatever the vault holds. Where the vault is read and doesn't answer, a job that reads any secret
of its repository isn't ready either.

**The commands.** `latem secrets rename --stored STORED [--repo R] [--env E] NAME` has the value that is stored as
`STORED` stored under the name for those parts, in each store of `secrets set` that has it. It is one step:

- `secrets set`, `rm` and `rename` hold one lock across processes, `secrets.lock` in the config directory, while they
  look at a store and change it.
- In secrets.env the name changes on its line, and the file is replaced once. In the Keychain an item is added, which
  fails if there is one, then read back, and only then the old one is deleted.
- The new name has to be free in every store that was chosen, and in `[secrets.commands]`. Every store that has the old
  one is then asked whether it can take the new one: a name that secrets.env has twice, a file that would be too large or
  can't be replaced, a value that can't be read or doesn't fit. Nothing changes until all of them can.
- When a write fails after that, the message says for each store which of the two names it has, and gives the commands that
  finish it, with `--store`. When something else stored a value under the new name meanwhile, it says that both are there
  and gives no command: which of the two is the right one is for a person to find out.
- No command writes a secrets.env over the 1 MiB that is read of one. The one that was there stays.

It prints names and never the value. A name whose exact form is over 128 bytes has none, and every message says that it
needs a shorter name, in the store and in the workflow. `latem secrets rm --stored NAME` removes one by its whole stored
name. `latem secrets list` shows a name that is no secret of the machine or of a repository in its config with the scope
`?`, `latem doctor` warns of it, and `latem workflows check` fails a job that a run would refuse.

**Every place that reads a value**, and the test that a job gets none there that is another repository's or
environment's. `run`, `secrets`, `agent`, `repovars` are packages under `internal/`.

| Read by | From | Test |
|---|---|---|
| A workflow job, `${{ secrets.NAME }}` | every store, by A50's scopes | `run` `TestSecretsAreReadByTheirPartsAndNeverAsAnothers`, `TestEveryStoreGivesAJobItsOwn`, `TestTheCheckSaysWhatARunDoes` |
| A job in `.latem/jobs.yaml`, `secrets:` | every flat store, the machine's own | `run` `TestAJobsYAMLJobReadsNoRepositorysOrEnvironmentsSecret`, `TestEveryStoreGivesAJobItsOwn` |
| A called workflow's job, `secrets: inherit` or a list (A82) | as its caller, and its own environment | `run` `TestACalledWorkflowsJobReadsWhatItIsPassedAndNoOthers` |
| A released job (A129) | its environment and nothing wider | `run` `TestRelease_AJobTheOwnerSignedRunsWithItsEnvironmentsSecretsAlone`, `secrets` `TestReaderLookups` |
| A pull request's job (A85) | nothing before its approval, then as a workflow job | `run` `TestPullRequest_AForksJobGetsNoSecretsUntilItsCommitIsApproved` |
| A step that reads a vault file (A88) | the vault, by the parts | `run` `TestEveryStoreGivesAJobItsOwn` |
| `GITHUB_TOKEN` | minted for the job; without one, as any other name | `run` `TestATokenOfTheMachineIsTheRepositorysOwn` |
| The fetch of a commit (A72) | the token that came with the job, and no store | `run` `TestExecute_FetchToken` |
| `${{ vars.NAME }}` (A96) | config.toml by its tables, the vault by the parts | `run` `TestAVariableIsTheRepositorysAndTheEnvironmentsOwn` |
| A native step's environment | the agent's own, without `LATEM_*` | `executor/native` `TestBuildEnviron_DropsTheAgentsLatemNamespace` |
| `latem workflows check`, `latem try` | the listings | `cmd/latem` `TestWorkflowsCheck_SaysWhatTheRunDoesForAnyStores` |
| `latem setup` and the heartbeat's readiness (A70) | the same, and what a run is refused at | `cmd/latem` `TestSetup_AJobThatARunRefusesIsNotReady`, `TestSetup_ARegistryJobsSecretIsSetOnTheMachine` |
| `latem secrets set` and `list`, on who answers | the listings, one scope | `cmd/latem` `TestSecretsSet_AVaultFileIsNotInTheWay` |
| `latem run NAME`, and the control plane's run of a job by its name | as the job of `.latem/jobs.yaml` that it is | `run` `TestAJobsYAMLJobReadsNoRepositorysOrEnvironmentsSecret` |
| `latem store check`, by a repository and `--env` | every store, by A50's scopes, files too | `cmd/latem` `TestStoreCheck_SecretsAreLookedUpAsARunLooksThemUp`, `TestStoreCheck_FindsAFileAndNamesARefusal` |
| `latem doctor --secrets` | each stored name as it is stored, to say whether it answers; no job gets one that way | `cmd/latem` `TestDoctorSecrets_AnUnclearNameIsNotSaidToResolve` |
| `latem doctor --secrets`, the App Store Connect key | every flat store, the machine's own. Where that is a part of the set, whether the jobs of one repository and one environment get all three, each with a value in it; one that comes back empty is named | `cmd/latem` `TestDoctorCredentials_ASetThatARepositoryCompletes`, `TestDoctorCredentials_ASetIsOneJobs`, `TestDoctorCredentials_AnEmptyValueIsNoPartOfASet` |
| A plan's `vars` (A52, A96) | as `${{ vars.NAME }}` | `agent` `TestAgent_PlansWithTheVaultsVariablesAndRefusesWhenItIsDown` |
| The heartbeat's `vars` (A68) | as `${{ vars.NAME }}`, sent as digests | `agent` `TestHeartbeatVars_AreTheVaultsOverConfigs` |
| `latem secrets copy` | secrets.env and the Keychain, exactly one scope | `cmd/latem` `TestSecretsCopy_StopsAtANameWithTwoReadings` |

The pull of an image, the install of a tool and an identity token read no value from a store.

**Upgrading.** `latem doctor` and then `latem workflows check` for each repository name what needs a rename, and can be
asked of the new latem before it is the one that runs. The renames come after the update: an earlier latem does not find a
value in the exact form, and would give a workflow an empty one. Put back, it needs the value again, from its own
`latem secrets set`. The exact one stays beside it and is read first after the next update, so it is removed before that
when the value has changed. `[secrets.commands]` and `LATEM_SECRET_*` are read as the agent starts: a rename there needs
a restart.

### Amendment from environments that only their owner deploys to

| # | Section | Change | Why |
|---|---|---|---|
| A132 | §5 INV-5, §8, §10 gates 8, 15 and 18, §11, §19, §20, §21, §22, A62, A89, A129, A131, PROTOCOL.md §2.2, §4.2, §4.5 | **A machine has, for a repository, a list of environments that no job deploys to without its owner's release: `release_environments`. It holds on every ref and for every sender, and only a person at the machine's terminal changes it. A release is checked wherever one comes, has no extra hour, and is void when it was shown before the agent started. What a run's last report proves about its release is on the disk before it matters** | LAT-71, LC-115. The control plane holds such a deploy for the owner. With the list the machine does too, by itself |

**What it says.** No job that names one of these environments runs here without its owner's passkey, given for exactly
that job, once. It says nothing of a job that does not name the environment: which secrets such a job reads is §15's.

**1. The list.** `[repos.X] release_environments`, the names as the workflow files write them. It is the repository's on
GitHub: every entry with that name is held to the lists of all of them. Two names are one environment when they read the
same once each character but `A-Z a-z 0-9 _` is a `_` and everything is lower case: `prod-eu` and `Prod EU` are one. The control
plane compares them the same way, over the same file of pairs: `internal/registry/testdata/environment-names.json`.

**2. Which jobs.**

| The job | Names a listed environment | Names none that is listed |
|---|---|---|
| has no release | refused, `E_RELEASE`. Not held: `latem approve` is no way past the list | as before |
| comes with a release | checked. Good: it runs. Not good: refused | checked, the same way |

The message says both ways out: release the job, or take the environment off the list at the machine's terminal. It says
as well when no passkey is pinned, for then every such job is refused. A ref outside `allowed_refs` is still held at
gate 8, before the file is read, and refused once it is approved and read. A release is never for a pull request.

A released job is on a runner that isolates it, shares no cache, gets the secrets of its environment and no wider
ones, and checks out no commit of the repository but the signed one, on every ref (A129).

**3. When it is looked at.** Three times: where the file is compiled; as the release is used, before the first secret;
and right before the first step of any kind, a checkout's too. The last two go by one snapshot of the config, in one step
with a reload. So once `latem service reload` has returned, no job begins by the list, the key or the repository's name
from before. What was let through before goes on, and the command names it.

**4. The time.** A release is good from the moment the owner was shown the job until the hour they signed, with a minute
off at both ends, since two clocks can be that far apart: it was shown at least a minute after this agent started, and
nothing begins in the last minute. The agent's start moves forward when the clock is set forward, and by the time that the
machine sleeps, which errs on the side of refusing. A restart voids what was shown before it, so a database that is put
back while the agent is stopped lets no release be used again.

A released run whose first step has not begun ends by itself at the signed end: `rejected`, or `failed` when it was
running already, with `E_RELEASE`. That is so in the queue, while it waits for a runner and while its image loads. Its
time limit goes by the clock on the wall, so time that the machine sleeps counts.

**5. What is on the disk first.** Two facts, each synced as a used release is (§22):

- *The release is used*, before the first secret is read.
- *The run began*: the last look was passed. It is written before the first step, with nothing in between. When it can't be
  written, no step starts. `false` proves that nothing of the job ran. `true` proves nothing.

A run's last report has both, `release_used` and `began`, also when it is made again after a restart. They are left out
for a run that a latem from before A132 took on: not known.

**6. What was there before.** The heartbeat says for each listed environment since when, and whether it is `ready`: whether
every run of the repository from before is over and left nothing. The time stays through a restart. There is a new
one when a config without the environment was loaded in between, or when a latem without this amendment has run a job
since, of any repository: whose it was isn't written down.

Whose a run is, is the repository that it was started for, by its name on GitHub. That is written down with the fact that
it began (`runs.github`), so a key that is given to another repository takes no run along. A run without it counts for
every repository until it is over, and so does what it may have left.

A run that may have left something running is written down: its environment could not be taken down, a step did not
end, or the agent died while it ran. It stays open until its runner says that nothing is left, which the agent asks for as
it starts and then every minute. An executor's `Reap` answers without an error only when that is so. A runner that is gone
from the config can't say it. Then a person looks, and closes it with `latem repo release-environments <repo> --close`.

An agent that can't write the list down does not go by the new config: a reload is refused, and a start fails.

**7. The command.** `latem repo release-environments <key|owner/name> <environment>…` adds, `--off` takes away. Both ask,
at a terminal (A89; without one, exit 4), and no frame, `setup apply` or `latem mcp` reaches them. It asks for the
repository's name on GitHub when the entry has none. It writes, reloads, and then names the runs that go on and the
clean-ups that are open. When the running agent does not take the change, it exits 1 and says what
is known of the list the machine goes by (A137). `--off` takes a line that would be empty out of the file.

What it writes is its own names, put on or taken off the list that is in the file at that moment: what another command
changed while it asked stays. An entry that has been removed or given to another repository meanwhile is refused, and
nothing is written. Every command that changes config.toml reads it, changes it and writes it under one lock across
processes, `config.lock` in the config directory, and goes by what it finds there: the lists, whether something is there
already, and which entry is the repository that was named. An entry is the same one while its name on GitHub is, or its URL
where it has none. Where a yes was about the whole of what was shown, in `latem repo release-refs` and
`latem release-key set`, it is refused when the file has something else. An editor takes no lock, so right before the file
is replaced it is compared with what was read. When it changed, nothing is written, and the command says to run it again.

`latem workflows check` asks of a job that names a listed environment what a run asks of a released one
(`release.JobFacts`). One that no release can cover, such as a leg of a matrix, fails the check with the reason. One that
a release can cover is checked as released, and the check says that it needs one.

| Case | What happens |
|---|---|
| No passkey pinned | Every job that names a listed environment is refused. `doctor`, `setup` and the command say what is missing |
| The same name in other capitals | Listed is by the rule in 1. What was signed is compared character for character (A131) |
| `latem run` of a `.latem/jobs.yaml` job | It has no environment, so no list holds it |
| Two entries for one repository | Both are held to both lists. `--off` takes the name out of each |
| An entry whose name on GitHub changes while a run is going | The run is held to the list by both names, and a release for the old one is void |
| A control plane that says less than 2.17 | It is sent none of the new fields. The machine refuses all the same |
| An older latem over a config with the key | It does not start, and names it. Let released jobs end first, then take every environment off with `--off` |

**The tests that hold it up.** `run` `TestReleaseEnvironments_…` and `TestRelease_…`: each kind of sender and ref, the three looks with
a reload between them, both ends of the hour, a clock that is set and one that slept, and a write that fails before the
first step. `store`: the facts and the list through restarts, older runs and renamed entries. `agent`: a crash, a runner that
does not answer, and one that is gone. `broker/remote`: the frames for a 2.17 peer and for an older one, which `test/conformance` has as they are sent. `cmd/latem`
`TestReleaseEnvironments_…`: the questions, the exits, what is named, and a file that changes during a question;
`TestWorkflowsCheck_AJobThatNoReleaseCovers`.

### Amendment from a job that failed for having waited

| # | Section | Change | Why |
|---|---|---|---|
| A133 | §6, §10 gates 15 and 16, §11, §14.3, §16, §20, A12, A14, A124, A129, A132 | **A run whose runner is full waits in the queue, as `queued`, and not in a worker. It is never failed for that wait, its time limit does not run, and it is not claimed again before the runner has a place. Runs for one runner start in the order they came. Gate 16 asks for the place and the concurrency group together, before the release is used and the first secret is read** | On a Mac with one macOS place and two Docker ones, three macOS jobs kept a Linux job waiting beside a free Docker runner. In 30 days that machine failed 11 jobs with `E_EXECUTOR`, `waited 10m0s for a slot`, for nothing but their place in line |

**What was wrong.** The pool has a worker for each place its runners have, and a worker learns which runner a run needs
only after claiming it (A12). It then waited for that runner's place, as a worker, in `preparing`. So the runs of a busy
runner took the workers of an idle one. After ten minutes the wait was a failure, although a native runner has one place
and a build there takes longer than that. The minutes were part of the job's own time limit, and were shown as build time.

**1. The turn.** Gate 16 takes the group and then the place, or gives back what it took. Nothing blocks. A run that can't
have both is torn down, workspace and all, and is `queued` again. It holds nothing while it waits: no worker, group, warm
workspace, cache or environment. So no two runs can wait for each other. With its turn it can still wait for a cache or
for its warm workspace, which only a run on the same runner has.

It is asked before the second half of gate 15. A run can come through the gates twice now, and a release is used once
(A129), so it is used by the attempt that has its turn. A missing secret is therefore found when the turn comes, and not
before. A warm job takes its place before it stands in line for its workspace. A run that installs tools (A124) takes its
turn the same way.

**2. Not looked at again for nothing.** The agent remembers for each run that it sent back which runner and which group it
waits for, and the claim leaves that run while the runner is full or dark, or the group is held. So there is one fetch and
one checkout to learn it, and one line in the log. It is remembered in memory and dropped when a config is applied: the
labels may lead to another runner by the new one. A run that nothing is remembered of is looked at once more, which costs a checkout
and can't be wrong. A place that is given back wakes the pool at once.

**3. The order.** A run goes back with the priority and the time that it was queued with. A run that is claimed again has
its place from the claim on, so one that arrives in the meantime comes after it. A run that is looked at for the first
time leaves a place for each older run that is known to wait for that runner. What is known of a run is known from its
first look: runs that are looked at in the same moment take places as they get there, so a run can be passed by as many as there are
other workers, and once.

**4. How long.** `queue_ttl`, from the time the run was first queued, and nothing else ends the wait. The sweep looks at
start and daily, as it did. A released run ends at its signed end (A132).

**5. What is seen.** The state is `queued`, the run's record names the runner, and the log says why:
`runner "macos" runs 1 at a time, and r_… has it; waiting in the queue`. Nothing changes on the wire. A control plane is
sent `queued` after `preparing`, as A14 has it, and `started_at` with every state after that, so the job's time is the
time it was built. A control plane that keeps the first of each state shows the run as `queued` until it is `running`.

| Case | What happens |
|---|---|
| Cancelled while it waits | `cancelled` at once, as any queued run. Also when the cancel comes in the moment that it goes back |
| The agent drains, stops or crashes | The run is in the queue, on the disk. The next agent looks at it once and has it in its place |
| Self-update waits until nothing runs (§20) | A run that waits is not running. The new latem finds it |
| The runner goes dark | The run waits until it is back. A run that gets its turn on a dark runner fails as before |
| The control plane is away meanwhile | The log's first part is kept, and both arrive as one, with one count |
| The wait is longer than a token lasts | A workflow job's GitHub token is good for an hour from when it was sent. The fetch then goes by the machine's own access. A step that uses the token gets GitHub's refusal |

**What was not done.** *More workers.* That moves the number of waiting runs at which it happens. *Workers per runner.*
The runner is not known before the claim (A12), and a control plane's word for it would be one that decides what a machine
does. *Remember the runner on the disk.* It would have to be made void with each config, and saves one checkout per run
and restart. *A longer limit.* There is no length of a wait in line at which a job has failed.

**The tests that hold it up.** `agent` `waiting_test.go`: three jobs for one runner and one for a free one, a wait past the job's own
time limit, the order, a cancel, a restart, a reload, a dark runner, and the limits under the race detector. `run`
`TestTurn_…`: the place in the queue, the deadline, what is reported, the release and the secrets, both moments of a
cancel, the group, a warm workspace and an install. `store` `TestRequeue_…` and `TestClaimNext_LeavesWhatWaits`.
`logstream` `TestFileSink_GoesOnAfterWhatTheLogHolds`, `broker/remote` `TestSink_ARunThatWaitedHasOneStream`.

### Amendment from a job size that was assumed

| # | Section | Change | Why |
|---|---|---|---|
| A134 | §4, §7.2, §13.1, §13.3, §19, A31, A63, A92, A119, A133, PROTOCOL.md §2.2, §4.2 | **The agent measures the CPU and memory that each job uses while its steps run. The figures are in the run's result, in `latem result`, and on its terminal update to a control plane that says 2.18. They say what was read and whether other jobs ran beside it. What can't be measured well is absent. Nothing is decided by them: which jobs run, where, when and how many is as it was** | A63 takes every job for 2 CPUs and 4 GB. On one day a 24-thread desktop was 98% busy with two jobs, a simulator test on a Mac held 7.3 GB, and the median Linux job was over in 13 seconds. To size work by its real size, there has to be one |

**What is measured.** From the first step to the last, so no wait for a place (A133), checkout, cache or tool is in it:

- *CPU time*, and from it the average number of cores. An average hides a peak, so also the 95th percentile of the cores
  busy in each second.
- *Memory held*: the peak and the 95th percentile.
- *Time waited for a CPU*, on Docker. A starved job and a light one use as little, and only one of them would use more.
- *How far to trust it*: what was read, for how long, how often, the cores and memory there were, how many other jobs of
  this agent ran steps meanwhile and for how long, and the simulators that were counted and left out.

**1. Docker: the daemon's stats, every second.** They have the CPU time and the whole of the cgroup's `memory.stat`. Memory is
`anon`, `shmem`, `kernel_stack`, `slab_unreclaimable` and `sock`: what the kernel can't take back. It is not `memory.peak`
or what the daemon calls usage, which count the page cache: a job that wrote a 200 MB file held 0.4 MB, and had 207 MB
there. Swap is in neither. A `uses: docker://` step's own container is counted beside the run's, but for what it does after the last
look at it.

`cpu.pressure` is not in those stats. One exec reads its total after the last step, from the run's container alone. In an
image without `cat`, or on a kernel without it, the figure is absent.

| Way to read a container, 200 to 400 times on Colima | The answer takes | CPU in Docker's VM | |
|---|---|---|---|
| The daemon's stats, one-shot | 1.1 ms | 1.5 ms | Taken. Any image, and no process in the job's container |
| An exec of `cat`, as LAT-39's probe | 21 ms | 24 ms | Part of it is the job's own CPU. Needs `cat` |
| The cgroup's files, from the host | - | - | Not on a Mac, where they are in Docker's VM. A second way to keep right, for 1.5 ms |

**2. Native macOS: the steps' processes and the simulators that booted meanwhile.** No simulator is below the step that
asked for it: launchd starts each one's `launchd_sim`. Of the 7.3 GB of that simulator test, 7.1 were two simulators. So
the agent counts the processes below each step, and below each `launchd_sim` that started since the run began. One that
was up before is left out, because it can be the owner's, and the figures say that it was. A process stays the run's when what started it
has ended, as a daemon's does. Memory is the physical footprint, which is Activity Monitor's figure. CPU time is right
however rarely it looks: a process that ends adds its own to the parent that waits for it, and a step's shell reports
the sum. One look at a Mac with 1,000 processes takes 0.6 ms, by the system call that libproc makes, without cgo.

What this does not see: what a service that ran before the job did for it, such as a Gradle daemon an earlier job left or
a simulator that was up; a container that a step started through Docker; a process that let go of its parent
within one second of its start. It takes a simulator that somebody at the Mac boots during a job for the job's.

*The whole machine against a baseline* was the other choice, and is not measured. A Mac runner can be its owner's desk.
What they open during a build would be the build's, and what they close would be taken off it, and no field could say so.

**3. Native Linux: CPU, and no memory.** The same way of following processes, by `/proc`. What processes share after a
fork is counted in full in each, so a sum can be many times what is held. The figure that divides it, `Pss`, holds up each
process while it is worked out. Nor is there a wait for a CPU: the agent's cgroup is every job's and its own. Tart has no
executor yet.

**4. Short jobs.** A job is looked at every 250 ms for its first five seconds. Each look counts for the time it stands for, so
these don't outweigh the later ones. With fewer than three looks, about half a second, there is CPU time and no more: one look at a job
that is over finds nothing held.

**5. It is never the job's trouble.** The looks are taken beside the steps, by a goroutine of their own. An error gives no
figure, and after five in a row it stops asking. The last look and the exec are taken while artifacts are collected,
and the run's end waits for them for 2 seconds at most.

In real runs beside the same agent without this, on a Mac: a job of one empty step took 0.92 seconds with either (the
median of eight). Over a minute's job on Docker the agent used 0.03 seconds more CPU, and the daemon about 0.1 for its
answers: 0.2% of one core together. A whole 40-second native job on a Mac cost the agent 0.12 seconds, all it does for a run included.

**6. What leaves the machine.** Numbers, and one of two words for what was read. No process, command line or path. The
rest of the result stays on the machine, as A92 has it.

| Case | What there is |
|---|---|
| A run sent back to the queue (A133), rejected, skipped, or stopped before its first step; a run that installs tools (A124) | Nothing |
| Failed, timed out or cancelled | What it used until then. Its state says that it is a part |
| The agent died, and the end is told after a restart (A119) | Nothing, as with `versions` (A127) |
| The run's container was killed with a step that did not stop (A45) | What was read before |

**What was not done.** *A figure for each step.* The question is how large a job is. *Changing A63's sizes.* That is a
decision of its own, on data that this collects. *Keeping every look.* A six-hour job has 21,600 of them, and
a control plane would have to store them to say little more.

### Amendment from a build that a stopping agent began

| # | Section | Change | Why |
|---|---|---|---|
| A135 | §6, §20 item 5, A56, A133 | **An agent that drains or pauses takes nothing on from that moment. No claim is under way once it has begun to, and a run that was claimed and has not had its turn goes back to the queue, in its place** | A test of A133 failed on a busy Mac: a run that waited began to build 77 ms after the agent had begun to drain |

**What was wrong.** A worker asked whether the pool takes work, and then claimed. An agent that began to stop between the
two claimed all the same. The claim looks at which runners have room (A133), so on a Mac with one macOS place it took the
place that the last run in flight gave back, and `shutdown_grace` could then cut that build short. A run that was claimed
before, and was still being fetched and checked out, did the same without any race.

It mattered more for a pause. The daily self-update measured idleness right after it had stopped the claims. A claim
under way was not active yet, so the agent could replace its own process with a run in hand, which §6 then calls
`interrupted`. SIGUSR2 and Homebrew's move waited a second for it, which was a guess at how long a claim takes.

**What it does.** Draining and pausing are set under the lock that a claim holds from its look at the runners until its run is
active. The claim asks under that lock too. After it, a claimed run counts as in flight, and nothing is
claimed. Gate 16 gives no turn while the agent drains or pauses, also not to a run whose place was kept from the claim on. Such
a run has used no release, read no secret and begun nothing, so it goes back as A133 has it, and its log says that latem
is stopping or about to restart. After a pause that ends without a restart it is claimed again, first. The second of
waiting is gone.

A run that has had its turn is in flight. A shutdown gives it `shutdown_grace`, and a pause waits for it, as before.

**The tests that hold it up.** `agent` `TestAWorkerThatWasAboutToClaimLeavesTheRun`,
`TestARunWithoutItsTurnGoesBackWhenTheAgentStops` and `TestARunThatHadItsTurnIsFinishedByAnAgentThatStops`, which take a
worker's steps one by one, `TestSelfUpdate_WaitsForAClaimUnderWay`, and
`TestARunThatWaitsForItsRunnerOutlivesTheAgent`, which found it.

### Amendment from a setting that could only be changed at the machine

| # | Section | Change | Why |
|---|---|---|---|
| A136 | §5 INV-2, §7.1, §8, §20, §21, A41, A54, A56, A78, A124, A132, A135, PROTOCOL.md §2.2, §2.4, §3.2, §3.3, §4.5, §4.11 | **An inbound command, `self_update {id, action, origin}`, turns the agent's own updates on or off, has it look for a release now, or ends an update that has not installed anything. It cannot say which release, or where from: the agent finds it in the feed compiled into it, and installs only a newer one that the key compiled into it signed. `[agent] web_updates = false` refuses every one. A heartbeat says the setting and where an update stands. Before a machine installs a release it found by itself it asks the control plane, which can only answer go ahead or not yet** | On 2026-12-31 three machines had `auto_update` off, and their owner did not know that it existed. Each had to be updated, and the setting turned on, at its own terminal. Michael approved a switch on each machine's page, and that one machine takes a release before the others. That is a new inbound command, and INV-2 asks for a written threat model first. This is it |

**What the command carries.** An `id` for the log and the ack, held to `ValidateID`. An `action`, one of four words. An
`origin`, for display. There is no field for a version, an address, a feed, a key, a checksum, a path, a time or an option,
and the decoder refuses a frame that has one. It isn't a run: it has no log, and the ack is its whole answer.

| Action | What the agent does |
|---|---|
| `on` | Writes `auto_update = true` into `[agent]` of config.toml, and looks for a release at once if it was off |
| `off` | Writes `auto_update = false`, and ends an update that began by itself and has not installed anything |
| `now` | Looks for a release now, and installs it as the daily check would |
| `stop` | Ends an update, whoever asked for it, that has not installed anything |

**What the agent checks**, in this order. Each refusal is an `ack` with its code:

1. config.toml loads as it is on disk now. `E_UPDATE_CONFIG`.
2. `web_updates` in it is not `false`. `E_UPDATE_OFF`.
3. The binary is the agent's to replace: not Homebrew's (A78), and not a build that trusts no key or has no version to
   compare. `E_UPDATE_UNAVAILABLE`.
4. For `on` and `off`, config.toml could be written, and reads back as it was written. `E_UPDATE_CONFIG`.

**The settings.** `auto_update` is as it was, and off by default. It is read from the file whenever it counts, so a change
needs no reload and no restart (A54 listed it among what does). `web_updates` is new, and on unless the file says `false`. A
latem from before this amendment refuses a config.toml with `web_updates` in it, and nothing but a person writes that line.

*Why on by default, when `install_tools` is off.* `install_tools` has something new happen on the machine that a far side chose
from a list. Here the far side chooses nothing: what gets installed is the release that `latem update` would install, or none. A
switch that first has to be allowed at each terminal would be the trip to each terminal it is there to save.

**One line of config.toml.** Until now no inbound command could change a byte of it (A124). `auto_update` is the exception, and the
only one. The writer is the agent's own, with the edit `latem` commands use: under the same lock, comments and everything else kept,
and a result that does not load is not written. The key and the two values are constants in the agent. Nothing from the frame gets into the file.

**What somebody can do who holds the control plane, or an account on it.**

| They | It comes to | What limits it |
|---|---|---|
| Turn updates on, or ask for one now | The machine takes the newest release latem signed | The key and the version check are in the binary (§20). To have it run anything else takes latem's signing key, and with that no command is needed |
| Turn updates off, or answer "not yet" for ever | The machine stays on an old version, with whatever was wrong with it | `latem update` at the machine asks nobody. The heartbeat says `held`, and every command still names a newer release once a day. For a machine whose owner wants no far side to decide it: `web_updates = false`, and updating it by hand |
| Ask for one over and over | While there is a newer release and a job that outlasts the wait, the machine takes no new jobs for ten minutes at a time, also none of its own | Once nothing runs, the release is installed and there is nothing newer. `web_updates = false` ends it at once |
| Say that an update ends | Nothing was installed yet, by what `stop` means | As for off |
| Put text into `origin` or `id` | A line in the machine's log | Display only, and no part of it reaches a shell, a path or the file |

None of these runs a command, reads a secret, or names a file. What is worse than before is the second row: a control plane can now keep a
machine from updating by itself, where it had no say. Against that stands the third part of this amendment, which is what the say is for.

**One machine goes first.** An owner's machines check a feed on the same day, and a release that stops one of them stops all.
So before the agent installs a release that it found by itself, it asks with a `self_update` frame that carries the version, and waits for the
`ack`:

- `ok: true`: it goes ahead.
- `E_UPDATE_HELD`: another machine goes first. It downloads nothing, says `held`, and asks again each hour.
- No answer, another refusal, or no connection: not a yes. It asks again in an hour. The answer that did not arrive can be that this release stopped the
  machine before it.
- A control plane that said less than 2.19, one that revoked this machine's token, or none configured: nobody to ask, and it goes ahead as before.

An answer can put an update off and do nothing else. It names no release, and the agent goes on with the one it found. Which
machine goes first, and when the others follow, is the control plane's to decide: latem.dev lets the others go once the first has
come back on that version and finished a job. **A release that a person asks for is not asked about**, at the machine or with `now`: they
looked at the page that says it. `web_updates = false` doesn't change that the agent asks. It says whose the setting is, and not that this machine should be the one that tries a release out.

**What a heartbeat says.** `self_update`, to a control plane that said 2.19: both settings as the file has them, who replaces the binary
(`latem`, `homebrew` or `hand`), when the feed last answered, and where the last update stands: `downloading`, `waiting` with how many runs,
`installing`, `held`, `late`, `failed` or `refused`, the release it is about, and since when. `failed` has one word for what it failed at. The
error itself stays in the machine's log, because it can name a path. `refused` is a release that isn't signed with the key: it is not a failure
to try again, and nobody should install it by hand.

**Three things that changed for every update**, with or without this command:

- The agent looks at config.toml once more before it replaces its binary. If it doesn't load, nothing is installed: the new latem would read it as it starts,
  and stop there, on a machine nobody is at.
- If `auto_update` was turned off while the update waited for a job, nothing is installed.
- The heartbeat that says `installing` is sent before the binary is replaced, so a machine that then does not come back was last heard of doing that.

**What was not done.** *A version in the command.* To say "go back to 0.21" would be a downgrade (§20 item 2), and "only 0.22" is what the newest release is anyway. *Any
other setting from the web.* Each would need an answer of its own to the table above. *The agents' API and the local socket.* Neither takes it. At the machine
there is `latem update`. *A time of day.* The agent already waits until nothing runs.

**The tests that hold it up.** `invariants` `TestINV2_ASelfUpdateIsFourWordsAndNothingElse` and `TestINV2_AMachineCanKeepItsUpdatesToItself`. `agent`
`TestUpdates_…`: held and asked again, no answer, each end and what it says, off and stop while it waits, each refusal with config.toml unchanged, and the
loop. `broker/remote` `TestMaySelfUpdate` and `TestSelfUpdate_…`, with an older control plane among them. `cmd/latem` `TestSetAutoUpdate_ChangesOneLine`. The conformance corpus has each state, and the
frames that must be refused.

### Amendment from two commands that belong together

| # | Section | Change | Why |
|---|---|---|---|
| A137 | §19, A54, A89, A129, A132 | **`latem release-setup <owner/name> <environment> --key K` pins the owner's passkey and lists an environment that needs it, with one comparison of the fingerprint and one write. It only adds: it replaces no key, takes nothing off a list and touches no other repository. Neither command that it stands for changes what it asks or writes. All of them say that the running agent goes by something else only when it said so itself: its status file has a digest of the release settings it goes by** | To protect an environment took two commands on each machine, with a key to paste between them. The owner approved a design with one on 2027-01-02. In its review, an agent that had reloaded and could not write its answer was reported as one that still had the old settings |

**What it carries.** The public key, the repository as GitHub names it, and the environment. The key is no secret. Nothing is
fetched, for A129's reason: the whole key is copied, and no service has to be believed about it. Who pins a key is still the
person at the terminal (A89; without one, exit 4). The command is a proposal, and what they compare and type is the answer.
There is no `--origin`: the key is one that signs on Gatherd's page, and for another page there are the two commands.

**What it shows before it asks.** All of it from this machine: its name, the repository and its entry in config.toml, the
environment, the fingerprint, and the page the key signs on. An environment that is compared under another name than it is
written (A132) is shown with both. Then **what else the key decides here**: every `release_refs` and `release_environments` of
the machine, also when no key is pinned yet, because they all go by the one that is about to be. Then the question of
`latem release-key set`, which takes no answer typed before it.

| Case | What happens |
|---|---|
| No key is pinned | Both are written |
| This key is pinned, and the environment isn't listed | The environment is added. It asks all the same |
| No key is pinned, and the environment is listed | The key is pinned |
| Both are there | Nothing is asked and nothing written. The agent is told to read the file, as it may have refused it before |
| Another key is pinned, or this one for another page | It stops before the question, and names `latem release-key set` and `show`. The whole key is compared, never the fingerprint |
| The repository has no entry here | It stops, and names `latem repo add`. An entry without a name on GitHub is not guessed at |
| config.toml changed while it asked | Nothing is written, whatever changed: what was shown came from the whole file |
| One of the two can't be written | Neither is. It is one edit of one text, which has to load before it replaces the file (A54) |
| The edited text says anything else than the file did with this one change | Nothing is written, and the command says to edit by hand. The editor works on lines, and a line can be part of a longer value |
| The running agent doesn't take it, or doesn't say | Exit 1, and below. The file keeps both settings |

**What it says of the running agent.** A reload that was refused, or whose answer didn't come, does not tell which settings the agent
goes by: it may have taken them and failed to write that down. So `agent.reload` (A54) has `release`, a digest of the pinned
key, every `release_refs` and every `release_environments` that the agent goes by as it writes the file. The command compares
it with the settings that it wrote, worked out under the lock (A132) from what was agreed to, and not with what the file has by then: another
command may have changed it again. It asks the agent once more when no answer came, or when one is of a reload from before the edit. Only an
answer to its own signal counts, as a file that could not be replaced is an old one. Then it is one of four:

- **It has them**: exit 0. Where it refused the last reload for another line, exit 1 as before this amendment, and the command says both.
  `latem release-setup` says that this machine goes by it now, and to check on Latem that the machine is ready. It claims neither: the
  agent's runners and its connection are from when it started, and can differ from what config.toml says.
- **It has others**, by its own word: exit 1, "does not go by it yet". When they are what the file has by now, the command says that
  the file was changed again, and lists them. So also where no agent runs and the next one would start with them.
- **Nobody knows**: exit 1, "not confirmed yet", and how to ask again. So also for an agent from before this amendment that refused,
  as it writes no digest, and for one without a status file, which may be old or only starting.
- **It reloaded, and is from before this amendment**: it has no digest, and the reload may be one that began before the edit. For
  `latem release-setup` that is exit 1, "written, and this agent is too old to confirm it". The older commands end with exit 0 as they
  did, and say that the agent can't tell what it goes by.

`latem release-key`, `latem repo release-refs` and `latem repo release-environments` edit, compare and say it the same way. In all of
them a name that could change what the screen shows, or pass for another or for two, is shown in quotes and escaped.

Afterwards it says which jobs began before the list applied, as `latem repo release-environments` does.

**`latem release-key remove` on a file that doesn't load** still takes the key out, as taking trust away should not wait for the
rest of the file. Where the text is TOML, what is left has to be the same without the key, or nothing is written. Where it isn't, the
table has to be one by its look, in a file without texts over several lines. When anything is left that could be a key, in whatever form, it ends with exit 1, says
that a passkey may still be pinned, and names the line. "No passkey was pinned" is said only of a file that has none.

**What was not done.** *Replacing a key.* It changes who releases for every repository here, so it stays a command of its own.
*Several environments.* One question about one name is easier to get right.

**The tests that hold it up.** `cmd/latem` `TestReleaseSetup_…`: each row above, what is on the screen before the question, each
answer that is not the fingerprint's beginning, and each way an agent can fail to take it or to say so.
`TestReleaseCommands_…` and `TestReleaseQuestions_…`: for each command, a file that changes after the edit, one the editor misreads, names that are escaped, and an agent that is too old to say what it goes by.
`TestReleaseKey_RemovingItFromAFileThatDoesNotLoad`: each form of a key that the editor leaves, and a text that looks like one.
`agent` `TestReloadStatus_SaysWhichReleaseSettingsTheAgentGoesBy`, with an answer that can't be written. `config` `TestReleaseSettings_…`.
`TestReleaseSettings_OnlyAPersonAtATerminalWritesThem` has it beside the others.
