# The Latem agent wire protocol

**Status: descriptive, not normative.** This document records the format as it
exists in `internal/broker/remote`, which is the implementation that ships.
Where this document and RUNNER_SPEC disagree, the Go side wins and the
disagreement is noted here. Where this document and the Go source disagree, the
Go source wins and this document is wrong.

## Why this file exists

`pkg/protocol` is the shared package and the only exported one. RUNNER_SPEC §4
and finding F8 put every type that crosses the wire in it, and it holds the
payloads — `Command`, `Update`, `LogFrame`, `MachineHealth`, `Resume`, `Ack` —
and **no envelope**. It has no way to say which payload a given message carries,
and no way to say which request a given `Ack` answers.

A Unix socket carrying one kind of message each way does not need an envelope,
which is why `internal/broker/local` never grew one. A WebSocket carrying eight
does. So `internal/broker/remote/wire.go` defines one, **unexported**, and its
own comment records that as a contract defect rather than smuggling it into
`protocol`:

> This is unexported, and that is a statement rather than a convenience […]
> `pkg/protocol` has no envelope: it has the payloads and no way to say which
> one a given message is.

The consequence is that the format has two implementations in two languages and
one written definition — the Go source — which the other implementation cannot
import. **That is the defect WS-14 reported and this document cannot fix.** The
fix is promoting the envelope into `pkg/protocol`, which is frozen. What this
document can do is make the drift visible, and it is written to be the evidence
for that promotion when it happens.

Alongside it, and doing more work than it does:

| Artifact | What it is |
|---|---|
| `fixtures/frames.jsonl` | 28 frames encoded by Go itself, from real values, round-tripped through the agent's own strict decoder before being written. Replayed against this server in `tests/conformance.test.ts`. |
| `fixtures/server-frames.jsonl` | Every frame this server can send, encoded by `convex/lib/wire.ts`. |
| `fixtures/server-frames.verdicts.jsonl` | What the Go decoder said about each of those lines. All 14 accepted. |
| `fixtures/server-frames.rejected.{jsonl,verdicts.jsonl}` | Six frames the Go decoder refused, and why. The negative control: without it, "Go accepted everything" is indistinguishable from "the checker accepts anything". |
| `fixtures/e2e/*.jsonl` | Transcripts from the real `latem agent` binary connected to this server over a real socket, including a real mid-build partition. |

---

## 1. Transport

- **WebSocket.** `wss://` in anything but a test; the agent's config loader
  refuses plain `ws://` to a non-loopback host, because the machine token rides
  in a header.
- **The agent dials. Always.** INV-1. The control plane never initiates a
  connection to a machine and stores no address that would let it.
- **Text messages only.** The wire is JSON by specification. `readLoop` ignores
  a binary message from a control plane; this server ignores one from an agent.
- **One frame per message.** No framing, no length prefix, no batching of frames
  into one message beyond what `logs` already does.
- **1 MiB per message, either direction.** `remote.MaxFrameBytes = 1 << 20`,
  applied with `Conn.SetReadLimit` so an oversized message fails the read rather
  than being assembled first. This server applies it as `ws`'s `maxPayload` and
  checks it again on encode.
- **Compression negotiation is left on** by the agent's dialler; a build's log
  volume is exactly what it pays off on.
- **The agent pings, and a control plane answers (A98).** A WebSocket ping
  every 15 s, §20's heartbeat interval. A connection on which nothing — no
  frame of any kind, no pong — has arrived for 30 s is given up and dialled
  again with the backoff below, and so is one on which a frame cannot be
  written in 30 s; the agent logs which, once, at warn. Pings are control
  frames, which RFC 6455 §5.5.2 requires every endpoint to answer, so no frame
  of this protocol changes. This server answers without code of its own: the
  Workers runtime does it for a hibernating Durable Object without waking it,
  and `ws` does it by default for the Node gateway. A ping is not a beat: a
  machine is judged by its heartbeats alone (§4.5). A control plane need not
  ping the agent, which answers one while it reads.

### Handshake

```
GET /agent HTTP/1.1
Upgrade: websocket
Authorization: Bearer <machine-token>
Latem-Protocol-Version: 2.6
```

`Latem-Protocol-Version` is set by `Broker.authHeader` and by `remote.Verify`.
It is **not** documented in RUNNER_SPEC §7.4, which mentions only the
`Authorization` header. This server reads it for diagnostics and does not
require it. Since 2.0 it is also how a control plane knows which frames a
machine can decode: `plan` commands and workflow-run fields go only to an agent
that said `2.0` here (A52).

**Status codes are load-bearing, and getting them wrong takes machines off the
network:**

| Status | What `internal/broker/remote` does |
|---|---|
| `101` | Session begins. |
| **`401` or `403`** | `ErrRevoked`. **The reconnect loop stops and stays stopped** until a new token is written and the agent restarts. It logs once, at error, naming the token file and the fix. It does **not** stop the agent: `latem run` and every configured runner keep working. |
| anything else | A partition. Retried with backoff 1s → 2s → 4s … capped at 60s, ±20% jitter, forever. |

So: answer `401` **only** for a credential that is genuinely bad or revoked.
Answer `503` when the database is unreachable, when a dependency times out, when
anything transient goes wrong. A `401` for a transient failure requires a human
to restart every affected agent by hand.

*(Verified: `tests/tokens.test.ts` covers the decision, and the gateway's
handshake was exercised by hand — no `Authorization` → 401, unreachable Convex →
503. See README.md.)*

### Registration: the claim endpoints (A54)

How a machine gets its token without anybody copying one: the device
authorization grant of RFC 8628, over two plain HTTPS endpoints beside the
WebSocket. Their base is the agent URL's HTTPS origin — `wss://gw.latem.dev/agent`
claims at `https://gw.latem.dev`; a trailing `/agent` is dropped and any path
before it kept. Plain `http` is used only for a loopback host. The agent does
not follow redirects on either.

```
POST <base>/claim
{"name":"mac-mini","os":"darwin","arch":"arm64","labels":["macos","arm64"],"agent_version":"v0.2.0"}

200 {"device_code":"…","user_code":"WDJB-MJHT",
     "verification_uri":"https://app.latem.dev/connect",
     "verification_uri_complete":"https://app.latem.dev/connect?code=WDJB-MJHT",
     "expires_in":600,"interval":5}
```

`labels` is always an array, `[]` when there are none; the agent sends its
runners' labels unless `--label` overrides them. `name`, `os`, `arch` and
`labels` are what the person approving sees, and display only.

`code` is sent only with `latem setup --code` (or `latem register --code`)
(A118): a code the web app minted for a signed-in person and their workspace,
as `XXXX-XXXX` over `BCDFGHJKLMNPQRSTVWXZ`. The agent reads the flag as
latem-cloud does — case, spaces and dashes ignored — and refuses anything else
before it sends a request.

```
POST <base>/claim
{"name":"mac-mini","os":"darwin","arch":"arm64","labels":["macos","arm64"],"agent_version":"v0.2.0","code":"BCDF-GHJK"}
```

When the code is live and has started no claim, the claim takes it as its
`user_code` and the person approves on the page that minted it. Otherwise
(spent, expired, not a code) latem-cloud ignores the field and the claim gets a
fresh code. The agent tells the two apart by whether `user_code` is the code it
sent: when it is, it prints `Connecting <name> to <host> for your workspace`,
with no link and no browser opened; when it is not, it says the code has
expired and prints the new code with `verification_uri_complete`, opening it as
below. It polls as usual either way.

```
POST <base>/claim/token
{"device_code":"…"}

200 {"machine_id":"mch_…","token":"…"}       exactly once; the claim is then spent
400 {"error":"authorization_pending"}       keep polling
400 {"error":"slow_down"}                   keep polling, 5 s slower from now on
400 {"error":"expired_token"}               stop: the code expired
400 {"error":"access_denied"}               stop: the person declined
```

The agent polls every `interval` seconds (5 when absent), adds 5 on every
`slow_down` and keeps the slower pace, and stops at `expires_in` (600 when
absent) without a further poll. A `503` (latem-cloud's
`temporarily_unavailable`, its database out of reach) or a `429` (which also
slows the poll by 5 s) is waited out like a dropped connection: up to five
polls in a row may fail before it gives up. Any other `400` error, or any
other status, ends the wait with the body's `error` printed. The token is then proven with the
handshake above, and only after that written to `agent.key` — the same order
as a token supplied by hand, so a claim that does not verify writes nothing.
`machine_id` is recorded when the `hello` carries none.

Outside the happy path, as latem-cloud answers (its `docs/protocol.md` §1
"Registering"):

| Answer | Where | What the agent does |
|---|---|---|
| `400 invalid_request` + `error_description` | `/claim` | Stops, printing both. The agent fits its claim to the limits first: `name` 1–64 bytes (`latem` when the hostname is not spellable), `os`, `arch`, `agent_version` ≤ 32, at most 32 labels of ≤ 64, no control characters |
| `429 slow_down` + `Retry-After: 600` | `/claim` | Stops and says when to try again: 20 claims from one network (IPv6 /64) in 10 minutes |
| `503 temporarily_unavailable` | either | Retried like a partition: up to 3 attempts at `/claim`, 5 polls in a row at `/claim/token` |
| `400 expired_token` | `/claim/token` | Stops. It also means a device code that is unknown or already spent |

The agent prints `user_code` and the link after removing control characters,
and opens `verification_uri_complete` (else `verification_uri`) in a browser
only when it is `https` (or loopback `http`) and stdout is a terminal.

### Where this endpoint lives

**Convex HTTP actions cannot accept a WebSocket upgrade.** They take a `Request`
and return a `Response` following the Fetch API; there is no upgrade primitive
and no way to hold a socket. `internal/broker/remote` speaks WebSocket and
nothing else.

So the endpoint is a small Node process, `gateway/`, that terminates the socket
and calls Convex functions. It holds no state that matters and can be restarted
at any moment — the agent's reconnect loop treats that as a partition, and
partitions end. Everything protocol-shaped lives in `convex/lib/`, shared by the
gateway and the Convex functions, so there is one implementation of the format
per language and not two.

---

## 2. The envelope

Mirrored from `internal/broker/remote/wire.go`'s unexported `frame`. Exactly one
payload field is populated, and it is the one matching `kind`.

| Field | JSON | Type | Direction | Required |
|---|---|---|---|---|
| Kind | `kind` | string, one of eleven below | both | **yes** |
| ID | `id` | string | both | when a reply is wanted — see §2.1 |
| Version | `protocol_version` | string | both | stamped on every frame by `encode`; see §2.2 |
| Hello | `hello` | object | server → agent | with `kind: "hello"` |
| Command | `command` | object | server → agent | with `kind: "command"` |
| Ack | `ack` | object | both | with `kind: "ack"` |
| Resume | `resume` | object | agent → server | with `kind: "resume"` |
| Update | `update` | object | agent → server | with `kind: "update"` |
| Logs | `logs` | array | agent → server | with `kind: "logs"` |
| Heartbeat | `heartbeat` | object | agent → server | with `kind: "heartbeat"` |
| Claim | `claim` | object | agent → server | with `kind: "claim"` |
| Plan | `plan` | object | agent → server | with `kind: "plan"` — 2.0, A52 |
| IDToken | `id_token` | object | agent → server | with `kind: "id_token"` — 2.11, A121 |
| SelfUpdate | `self_update` | object | agent → server | with `kind: "self_update"` — 2.19, A136 |

All payload fields are `omitempty`. Unset fields are **absent**, not `null` —
with the exceptions in §5.

### 2.1 `id` — correlation

The envelope carries the correlation identifier because `protocol.Ack` (added by
amendment A18) carries only `{ok, run_id, code, error}`, and since 2.11 a token
for an `id_token` request — enough to answer "did that work", not enough to answer "which of the three things outstanding for this
run does this refer to". A log batch and a state report for one run can be in
flight at once.

- The agent allocates ids as `strconv.FormatUint(n, 36)` — `"1"`, `"2"`, …,
  `"z"`, `"10"`. **Do not parse them.** They are opaque, per-session, and this
  server does not reuse the space; it uses Convex document ids for the commands
  it sends.
- A frame with no `id` gets **no answer**. `Broker.reply` refuses to send one and
  `resolve` discards one, because there is nothing to correlate it with.
- Which agent frames carry an `id`:

| Frame | `id`? | Because |
|---|---|---|
| `resume` | no | `sendResume` calls `send`, not `request`. No waiter is registered. **Do not ack it.** |
| `heartbeat` | no | Same. Fire and forget (§20). |
| `claim` | **yes** | `Claim` blocks on the answer. |
| `update` | **yes** | `Report` blocks on the answer. |
| `logs` | **yes** | The ack advances the sink's resume point. |
| `ack` | **yes** | Echoes the `id` of the `command` being answered. |
| `plan` | **yes** | `ReportPlan` blocks on the answer. Nothing replays it: the control plane, which is waiting for it, asks again. |
| `id_token` | **yes** | The answer is the token, or its denial (§4.10). Nothing replays it: an answer lost to a dropped link is an error to the job, which asks again. |
| `self_update` | **yes** | The answer is go ahead or not yet (§4.11). Nothing replays it: the agent asks again an hour later. |

### 2.2 `protocol_version`

`encode` sets `f.Version = protocol.Version` unconditionally, so **every frame
in both directions carries it**. The current value is `"2.19"`.

**2.0 (amendment A52)** added the `plan` command and the `plan` frame that
answers it, the workflow-run fields of `run` (§3.2), `update.outputs` (§4.2),
`heartbeat.repos` (§4.5) and the terminal state `skipped`. Every one of those is
a field or a value a 1.0 decoder refuses, which is what §2.3 means by "there is no
additive change": a 1.0 agent receiving a 2.0 `plan` command refuses it, loudly,
and keeps its session. A control plane sends 2.0 frames only to an agent whose
frames say `"2.0"`.

**2.1 (amendment A55)** added `run.matrix` (§3.2) and a planned job's `matrix` and
`strategy` (§4.8): a matrix job is planned as one job per leg. The same rule
applies in both directions. A 2.0 agent refuses a run carrying `matrix`, so a
control plane sends a leg only to an agent whose frames say 2.1 or later; and a
control plane that does not know the plan's new fields refuses a plan that has
them, so the control plane is upgraded before the agents. A plan with no matrix
job carries neither field, and is the same at 2.0 and 2.1.

**2.2 (amendment A61)** added a planned job's `requires` (§4.8) and a
heartbeat's `toolchains` (§4.5): what a job needs of a machine, and what the
machine has. Both explain, and neither routes a job. The rule runs the other
way here: the agent sends either only to a control plane whose `hello` said
2.2 or later, because a 2.1 control plane decodes a plan strictly and would
refuse all of it over one job's `requires`. A control plane answers a 2.2
agent's hello with 2.2.

**2.3 (amendment A63)** added a heartbeat's `capacity` (§4.5): the machine's
size and the concurrency latem recommends for each runner. It explains, like
`toolchains`; the config decides. The agent sends it only to a control plane
whose `hello` said 2.3 or later, because a 2.2 control plane decodes a
heartbeat strictly. A control plane answers a 2.3 agent's hello with 2.3.

**2.4 (amendment A68)** added a planned job's `runs_on` and `reads_vars` (§4.8),
and a heartbeat's `label_aliases` and each repository's `vars` (§4.5). These are
the first of the additive fields that route: a control plane places a job with
them. The agent sends them only to a control plane whose `hello` said 2.4 or
later, because a 2.3 one decodes plans and heartbeats strictly, so the control
plane is upgraded first. A job from an older planner, or a machine on an older
agent, is placed by `labels` as before. A control plane answers a 2.4 agent's
hello with 2.4.

**2.5 (amendment A70)** added a heartbeat's `readiness` (§4.5): what `latem setup`
says of the machine. It explains, as `toolchains` does, and nothing routes on it.
The agent sends it only to a control plane whose `hello` said 2.5 or later,
because a 2.4 one decodes a heartbeat strictly. A control plane answers a 2.5
agent's hello with 2.5.

**2.6 (amendment A72)** added `fetch_token` to `run` (§3.1) and `plan` (§3.2): a
read-only GitHub token for the agent's own fetches, so a machine needs no login of
its own to build its repositories. A control plane sends it only to an agent that
said 2.6 or later, because an older one decodes inbound commands strictly and would
refuse the frame. Nothing about it is required: without one the agent fetches with
the machine's credential, as before. A control plane answers a 2.6 agent's hello
with 2.6.

**2.7 (amendment A75)** added `resume.runs[].needs_tokens` (§4.1): a workflow job
that came through an agent restart, still `queued` or just `claimed`, holding
neither its job token nor its fetch token, which live in the agent's memory only.
The control plane answers by sending the job's `run` command again, which brings
fresh ones. The agent sends it to any control plane: `resume` goes before `hello`
says what one speaks, and a decoder of `resume` reads the fields it knows. A
control plane answers a 2.7 agent's hello with 2.7.

**2.8 (amendment A82)** lets a key be a **job path**: a job of a workflow that a
job calls (`uses: ./.github/workflows/x.yml`), planned into the caller's
workflow run as `<caller>/<job>`, at most four ids, `release/package/pack`. It
appears in a plan's `jobs[].key` and `jobs[].needs` (§4.8), and in `run.job` and
the keys of `run.needs` (§3.2). No field is added; what changes is that a `/`
may appear where only a job's id could. A 2.7 control plane refuses a plan with
one, and the whole plan with it, so the agent plans calls only for a control
plane whose `hello` said 2.8, and before that plans each call as one job with an
`error`. A 2.7 agent refuses a run whose `job` holds a `/`, so a control plane
sends one only to an agent whose frames say 2.8. A control plane answers a 2.8
agent's hello with 2.8.

**2.9 (amendment A84)** added a planned job's `artifacts_from` (§4.8): the keys
of the jobs of the workflow run whose uploads the job's `download-artifact`
reads. An artifact stays on the machine that made it, so **such a job goes to
the machine that ran those jobs, and to no other**. It waits while that machine
is offline. It fails, saying why, when that machine is lost, when those jobs ran
on more than one machine, or when that machine has no runner for the job's
labels. A job none of whose sources ran (all skipped) has nothing to read there
and is placed as any job. No `run` field is added: the agent works the list out
again from the commit and reads only its own runs of those jobs, so a 2.8 agent
sent such a job runs it and its download finds nothing. A control plane sends
one only to an agent whose frames say 2.9. Before a control plane says 2.9, the
agent plans such a job with an `error` naming 2.9, as it planned a call before
2.8. A control plane answers a 2.9 agent's hello with 2.9.

**2.10 (amendment A120)** added the inbound `fetch` command (§3.2) and the
artifact stream it is answered on (§4.9). A 2.9 agent refuses a `fetch` as an
unknown kind, so a control plane sends one only to an agent whose frames say
2.10. A control plane answers a 2.10 agent's hello with 2.10.

**2.11 (amendment A121)** added the agent's `id_token` frame (§4.10) and the two
`ack` fields that answer it, `id_token` and `expires_at` (§3.3), with the
`E_ID_TOKEN_*` codes that deny it. A job the agent is running asks for an
identity token for one audience; the control plane checks the run and signs,
and answers in the `ack`. The rule runs agent-first, as 2.2's did: **the agent
sends `id_token` only to a control plane whose `hello` said 2.11 or later**,
because an older one decodes the envelope strictly and would refuse the frame,
and the job would wait for an answer that never comes. Before then the agent
answers the job itself, without asking. A 2.10 agent refuses an `ack` carrying
either field, but no control plane sends one except in answer to an `id_token`,
which a 2.10 agent never sends. A control plane answers a 2.11 agent's hello
with 2.11.

**2.12 (amendment A125)** added a heartbeat's `tools` (§4.5): which tools of
latem's own list the machine has. It explains, as `toolchains` does, and nothing
routes on it. The agent sends it only to a control plane whose `hello` said 2.12
or later, because a 2.11 one decodes a heartbeat strictly. A control plane
answers a 2.12 agent's hello with 2.12.

**2.13 (amendment A127)** added `versions` to an `update` (§4.2): which version
of each tool a job got, and which file asked for one. It explains and decides
nothing. The agent sends it only to a control plane whose `hello` said 2.13 or
later, because an older one decodes an update strictly and would refuse the
transition with it. A control plane answers a 2.13 agent's hello with 2.13.

**2.14 (amendment A124)** added the inbound `setup` command (§3.2), `update.tools`
(§4.2) and a heartbeat's `install_tools` (§4.5), and the codes `E_SETUP_OFF`,
`E_SETUP_UNKNOWN_TOOL`, `E_SETUP_BUSY`, `E_SETUP_LIMIT` and `E_INSTALL`. **The
control plane is upgraded first**: it decodes an update and a heartbeat strictly,
so the agent sends either field only to one whose `hello` said 2.14 or later. A
control plane sends `setup` only to an agent whose frames say 2.14 or later and
whose last heartbeat said `install_tools: true`. An older agent refuses the frame as
an unknown command kind, answers nothing, and goes on; nothing is installed.

**2.15 (amendment A128)** added `installs` to an `update` (§4.2): the tools that a
job's commit needs and its machine lacks, with what came of each before the first
step. It explains and decides nothing. The agent sends it only to a control plane whose
`hello` said 2.15 or later, because an older one decodes an update strictly. A
machine installs for its jobs when its frames say 2.15 or later **and** its last
heartbeat said `install_tools: true`: a 2.14 agent has the setting and installs
only for a `setup`.

**2.16 (amendment A129)** added `release` to a `run` (§3.2): what the owner signed for
that one job, and the signature. It also added a heartbeat's `release_key`, `release_origin` and
`repos[].release_refs` (§4.5), and the code `E_RELEASE`. **The control plane is
upgraded first**: it decodes a heartbeat strictly, so the agent sends the three
fields only to one whose `hello` said 2.16 or later. A control plane sends `release`
only to an agent whose frames say 2.16 or later: an older one refuses the whole `run` as
malformed, and answers nothing. A 2.16 agent goes on as before with a control plane
that says less.

**2.17 (amendment A132)** added a heartbeat's `now` and `started_at`, and
`repos[].release_environments` (§4.5): the environments that this machine deploys to only
with a release. A run's terminal `update` got `release_used` and `began` (§4.2). **The control
plane is upgraded first**: it decodes both frames strictly, so the agent sends these only to one
whose `hello` said 2.17 or later. A machine whose frames say less has no such list and refuses
no job for it.

**2.18 (amendment A134)** added `usage` to a run's terminal `update` (§4.2): the CPU and
memory that the job used. It explains and decides nothing. **The control plane is upgraded
first**: it decodes an update strictly, so the agent sends the field only to one whose
`hello` said 2.18 or later. A control plane answers a 2.18 agent's hello with 2.18.

**2.19 (amendment A136)** added the inbound `self_update` command (§3.2), the agent's own
`self_update` frame (§4.11), a heartbeat's `self_update` (§4.5), and the codes `E_UPDATE_OFF`,
`E_UPDATE_UNAVAILABLE`, `E_UPDATE_CONFIG` and `E_UPDATE_HELD`. **The control plane is upgraded
first**: it decodes strictly, so the agent sends its frame and the heartbeat's field only to one
whose `hello` said 2.19 or later. A control plane sends the command only to an agent whose frames
say 2.19 or later and whose last heartbeat said `web: true` and `installer: "latem"`. An older agent
refuses it as an unknown command kind and answers nothing. An agent that hears less than 2.19 asks nobody before it updates itself, as before.

The agent's own test control plane fails a test if an inbound frame arrives
without it, so a server that omits it is non-conformant against the suite that
exists.

`hello` carries a **second, nested** `protocol_version` (§3.1). The agent reads
the nested one in `handleHello` and warns on a mismatch; it does not read the
envelope's own. Both are set to the same value by every implementation here.

This server refuses nothing over a version mismatch: it warns on a differing
major and continues. Refusing a session over a bump would make an additive
protocol change an outage rather than a log line.

### 2.3 Strictness

Both ends decode with `DisallowUnknownFields`, **at every level**, including
inside `protocol.Command`. An unknown field is a hard decode failure.

That costs forward compatibility, deliberately: `protocol.Command.UnmarshalJSON`
makes the same trade at the same boundary, because at a trust boundary a loud
refusal beats a quiet misinterpretation. Practically, for a control plane:

- **Adding a field to any frame breaks every older agent, loudly.** There is no
  additive change. A version bump is the only way.
- A malformed frame is **skipped**, not fatal. `readLoop` logs and continues,
  because WebSocket messages carry their own boundaries so the next one is still
  intelligible. This server does the same.

### 2.4 Frame kinds

```
server → agent:   hello   command   ack
agent → server:   resume  update    logs   heartbeat   claim   ack   plan   id_token   self_update
```

`frame.validate()` on the agent accepts **only** `hello`, `command`, and `ack`
from a control plane, and refuses everything else by name — "a control plane may
not send a %q frame". A server echoing back a heartbeat or a resume is "either
confused or probing, and neither deserves an answer". This server applies the
mirror image.

`id_token` (2.11, A121) is the agent's to send, like the others in the second
row. A control plane never asks for a token and never sends one unasked: it
answers the agent's request in an `ack`. The server's vocabulary is still
`hello`, `command` and `ack`, and the command set is unchanged (INV-2).

`self_update` (2.19, A136) is two things with one name. As a frame it is the agent's question, in the
second row, and a control plane that sends one is refused. As a command it is a control plane's, inside
`command`.

---

## 3. Server → agent

### 3.1 `hello`

The control plane's first message, and how a machine learns the identifier
assigned to it. `latem register` writes it into `[machine] id`.

```json
{
  "kind": "hello",
  "protocol_version": "2.6",
  "hello": {
    "machine_id": "mac-mini-01",
    "protocol_version": "2.6",
    "message": "connected as build-01"
  }
}
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `machine_id` | string | no | Empty or absent is ignored. A different value from the agent's current one is accepted, with a warning. |
| `protocol_version` | string | no | The **control plane's** version. `handleHello` warns on a mismatch. |
| `message` | string | no | Display text, printed verbatim by `latem register`. Never interpolated. |

`pkg/protocol` has no type for this frame. `MachineHealth` carries a `MachineID`
the agent already knows; nothing carries one the server chose.

**Silence is success.** `remote.Verify` — the `latem register` path — reads once
with a timeout and treats a timeout as a verified token. A hello is not
required. Sending one immediately is nonetheless the difference between
registration reporting the assigned machine id and waiting fifteen seconds to
report nothing.

### 3.2 `command`

```json
{
  "kind": "command",
  "id": "j57abc",
  "protocol_version": "2.6",
  "command": {
    "kind": "run",
    "run": {
      "id": "r7k9m2p4q6r8s0t2u4v6w8x0",
      "repo": "myapp",
      "job": "ios-beta",
      "ref": "main",
      "inputs": { "lane": "beta" },
      "origin": {
        "kind": "manual",
        "actor": "michael@example.com",
        "requested_at": "2026-08-08T09:15:00.000Z"
      }
    }
  }
}
```

**The inbound command set is closed at six kinds, `run`, `cancel`, `plan`,
`fetch`, `setup` and `self_update`** (INV-2; `plan` is 2.0's, A52, `fetch` 2.10's, A120,
`setup` 2.14's, A124, and `self_update` 2.19's, A136). A seventh is a
RUNNER_SPEC §5 change requiring a written threat model, not a feature; the
decoder rejects an unknown kind rather than zero-valuing it. Our negative
control confirms: `{"kind":"deploy"}` is refused with *"the inbound set is
closed to \"run\", \"cancel\", \"plan\", \"fetch\", \"setup\" and \"self_update\" (INV-2)"*.

#### `run` — `protocol.RunRequest`

| Field | JSON | Type | Required | Notes |
|---|---|---|---|---|
| ID | `id` | string | **yes** | Must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`. See below. |
| Repo | `repo` | string | **yes** | A key into the agent's local config. Not a URL, not a path. |
| Job | `job` | string | **yes** | A name in the registry the agent read from its own disk at the resolved commit. |
| Ref | `ref` | string | **yes** | Validated per INV-3 by the agent before use. |
| Inputs | `inputs` | object, string → string | no | Omitted when empty. Declared inputs only; coerced to the registry's declared types at gate 9. |
| Origin | `origin` | object | **yes** | `{kind, actor?, requested_at}`. Audit and display only. |

`origin.kind` is `"manual"`, `"webhook"`, `"schedule"`, or `"cli"`.
`origin.requested_at` is RFC 3339 and is **never trusted** — the agent stamps
its own times (§22).

**`id` is a security boundary, not a label** (amendment A6). The agent builds
`work/<id>`, `logs/<id>.log`, `artifacts/<id>/`, and the container and VM name
`latem-run-<id>` from it. `{"id": "../../../../tmp/x"}` writes wherever the
agent's user can write. The character class excludes every separator **and every
dot**. Our negative control confirms the frozen decoder refuses it — but a
control plane that relays an id from a webhook body has made itself the delivery
mechanism regardless, which is why ids here are minted, never accepted.

**There is no other field**, but for a workflow run's below. No command, script, image, environment, file path,
executor, cache configuration, timeout, or label override — the agent resolves
all of that from a registry on its own disk at the resolved commit (INV-5).
Adding a field is a security review. Our negative control confirms that a
smuggled `script` or `image` is a hard decode failure at the agent.

**A workflow run's job (2.0, A52)** adds the fields below, which are **all set or
all absent** — a run carrying any of them without `workflow` is refused. `job` is
then the job's id under `jobs:` in that file, which is what makes `web` in three
files three different jobs. Since 2.8 (A82) it may be a job path, `release/pack`:
the job `pack` of the workflow that the file's job `release` calls. The agent
finds each id in a file it reads at the pinned commit, through the `uses:` of
the one above, so no inbound field names the called file.

| Field | JSON | Type | Notes |
|---|---|---|---|
| Workflow | `workflow` | string | Must match `^\.github/workflows/[A-Za-z0-9_-][A-Za-z0-9._-]*\.ya?ml$` — the only path an inbound field may name. |
| SHA | `sha` | string | The commit to build, 40 or 64 hex. Must be reachable from `ref`: the job builds what the event named, not what the branch says by the time it starts. |
| Event | `event` | object | `protocol.Event`, §3.2's `plan` below. Data: the payload reaches a step only as `$GITHUB_EVENT_PATH` or an expression bound to an env var (A42). |
| Needs | `needs` | object, job id → `{result, outputs?}` | `result` is `success`, `failure`, `cancelled` or `skipped`. Outputs are strings. Keyed as the plan keyed the needs: since 2.8, a key may be a job path (§4.8). |
| WorkflowRunID | `workflow_run_id` | string | The workflow run's id, shared by its jobs: `github.run_id`. Same pattern as `id`. |
| RunNumber, RunAttempt | `run_number`, `run_attempt` | number | GitHub's per-workflow numbers. `$LATEM_BUILD_NUMBER` stays the machine's own (A36). |
| Token | `token` | string | A GitHub installation token for this job alone, scoped by its `permissions`. One printable word, at most 1024 bytes. **Held in memory only**: stripped before the run is made durable, registered with the redactor before the first step, dropped when the run is terminal. An agent that restarts with the job queued builds it without one. |
| FetchToken | `fetch_token` | string | 2.6, A72. A read-only GitHub token for this repository, for the agent's own fetches, and never given to a step. `token` is no use for that: it is cut down to the job's `permissions`, which may not include reading the code. One printable word, at most 1024 bytes. **Held in memory only**, as `token` is. Optional: without it the agent fetches with the machine's credential. |
| Matrix | `matrix` | object | 2.1, A55. A matrix leg's values, exactly as the plan's `jobs[].matrix` gave them; absent for a job without a matrix. At most 16 KB. The agent expands the job's matrix itself from the pinned commit and builds the leg **only if these values are exactly one of its legs** — `14` is not `"14"`, and a key too many is a different leg — else the run fails `E_BAD_REGISTRY`. A matrix job run without one fails the same way. |
| Release | `release` | object | 2.16, A129. `{intent, assertion}`. `intent` is the canonical JSON the owner's passkey signed, as a string and byte for byte, at most 64 KiB; `assertion` is `{authenticator_data, client_data, signature}`, each base64url without padding, 8 KiB together. The challenge in `client_data` is `SHA-256("latem.release.v1" \|\| 0x00 \|\| intent)`. Only with `workflow`, and only for the job that was released. The agent looks at it on every ref (since A132; a 2.16 agent only for one in the repository's `release_refs`), checks all of it against the job it is about to run and the passkey pinned on the machine, and uses it once: a release that does not hold ends the run as `rejected` with `E_RELEASE`, and the reason in `error_message`. One that is too large or not of this shape is a malformed frame. It is no secret, so it is kept with the run, and sent again when the run is. |

#### `plan` — `protocol.PlanRequest` (2.0, A52)

```json
{ "kind": "plan", "plan": { "id": "p7k9m2p4", "repo": "myapp", "event": {
    "name": "push", "ref": "refs/heads/main",
    "sha": "3bf12613f4a2a8f9d24a5e0c1b7d9e3a5c8f0b21",
    "before": "1111111111111111111111111111111111111111",
    "actor": "octocat", "payload": { "ref": "refs/heads/main", "head_commit": { "message": "fix" } } } } }
```

`fetch_token` (2.6, A72) is optional, and is what the plan's fetch authenticates
with, as on a `run`. It is not in the example because it is never stored or logged.

Which workflow runs does this event start at this commit? The control plane holds
no workflow definitions and parses none (INV-5); the machine fetches, reads
`.github/workflows` at `event.sha` from its own mirror, and answers with a `plan`
frame (§4.8). Nothing runs.

| Field | Type | Required | Notes |
|---|---|---|---|
| `id` | string | **yes** | Same validation as `run.id`. Echoed in the answer. |
| `repo` | string | **yes** | A key into the agent's local config — the one the machine advertised beside the repository's `owner/name` (§4.5). |
| `event.name` | string | **yes** | `push`, `pull_request`, `pull_request_target`, `release`, `repository_dispatch` or `workflow_dispatch`. Any other is answered with an error, by name; `schedule` is not planned yet. |
| `event.action` | string | for pull requests, releases and repository dispatches | The activity type; a repository dispatch's `event_type`. |
| `event.ref` | string | **yes** | `refs/heads/…` or `refs/tags/…` for a push or dispatch; `refs/pull/N/merge` for a pull request. |
| `event.sha` | string | **yes** | 40 or 64 hex. A pull request's merge commit. |
| `event.before` | string | no | A push's previous tip, for `paths` filters. Absent for a new branch, where the agent diffs against the commit's first parent. A pull request's diff is its merge commit against its first parent. |
| `event.base_ref`, `event.head_ref` | string | for pull requests | Branch names. `branches` filters read `base_ref`. |
| `event.workflow` | string | for `workflow_dispatch` only | Same pattern as `run.workflow`. |
| `event.inputs` | object, string → string | `workflow_dispatch` only | Checked against the workflow's declarations; defaults are filled in. |
| `event.actor` | string | no | `github.actor`. |
| `event.payload` | object | no | The webhook body: `github.event`. A JSON object of at most 256 KiB. |

#### `cancel` — `protocol.CancelRequest`

```json
{ "kind": "cancel", "cancel": { "id": "r7k9…", "actor": "michael@example.com", "reason": "wrong branch" } }
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `id` | string | **yes** | Same validation as `run.id`. |
| `actor` | string | no | Display. |
| `reason` | string | no | Display only. **Truncated to 200 runes on decode** (`utf8.RuneCountInString`, so an emoji is one). Never interpolated, never passed to a shell, redacted before it is logged or persisted. |

Semantics: **idempotent, and a no-op for an unknown, unclaimed, or already
terminal id.** A cancel during `preparing` or `running` cancels the run context.
A cancel during `collecting` is **ignored** — artifacts and logs from a build
that already ran are worth more than a few seconds of teardown latency.

A cancel is **durable nowhere on the agent**. No table remembers it and only the
goroutine holding the run's context can act on it, so the control plane is the
only thing that can re-offer one after a partition.

#### `fetch` — `protocol.FetchRequest` (2.10, A120)

```json
{ "kind": "fetch", "fetch": { "id": "f7k9m2p4", "run_id": "r2yxf4zp3aae2uy3u53x2ujhj", "path": "t4.zip/t4.zip" } }
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `id` | string | **yes** | Names this fetch, and is the last segment of the stream's URL (§4.9), so it is held to `run.id`'s class. |
| `run_id` | string | **yes** | Same validation as `run.id`. |
| `path` | string | **yes** | An artifact's `path` exactly as the agent reported it (§4.4): relative, `/`-separated, at most 1024 bytes, with no empty, `.` or `..` segment, no backslash and no control character. |

The agent matches `(run_id, path)` exactly against its own artifacts table and
opens only a regular file under `artifacts/<run-id>/` whose size is the one it
recorded. A `fetch` runs nothing and is durable nowhere. The local broker
refuses it.

#### `setup` — `protocol.SetupRequest` (2.14, A124)

```json
{ "kind": "setup", "setup": { "id": "s7k9m2p4", "tools": ["go", "jdk-17", "rust-1.100.1"], "repo": "me/myapp",
  "origin": { "kind": "manual", "actor": "Dana", "requested_at": "2026-12-29T10:15:00Z" } } }
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `id` | string | **yes** | Becomes a run id: same validation as `run.id`, and never one a run has. |
| `tools` | array of string | **yes** | 1 to 16 names, none twice, each at most 40 bytes and matching `^[a-z][a-z0-9]*(-[a-z][a-z0-9]*)*(-[0-9]{1,4}(\.[0-9]{1,4}){0,2})?$`. The names are those of `test/conformance/testdata/tools.json` in the agent's repository. |
| `repo` | string | no | `owner/name`, at most 140 bytes: the repository the owner was looking at. Display only. The machine need not have it. |
| `origin` | object | **yes** | As a run's. Display only: `actor` is written to the log as what the control plane says. |

It asks the machine to install tools by the names in the agent's own list, and
has no field for anything else. The setup is a run on the machine: it has
`update` and `logs` frames under its `id`, a `cancel` ends it, and its last
`update` says what came of each tool (§4.2). It carries no repository, ref or
commit. The local broker refuses it.

#### `self_update` — `protocol.SelfUpdateRequest` (2.19, A136)

```json
{ "kind": "self_update", "self_update": { "id": "u7k9m2p4", "action": "on",
  "origin": { "kind": "manual", "actor": "Dana", "requested_at": "2027-01-01T10:15:00Z" } } }
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `id` | string | **yes** | For the log and the ack. Same validation as `run.id`. It is no run. |
| `action` | string | **yes** | `on` and `off` write `[agent] auto_update`. `now` looks for a release and installs it. `stop` ends an update that has not installed anything. |
| `origin` | object | **yes** | As a run's. Display only. |

It says nothing of what would be installed, and has no field to: the agent finds the release
in its own feed, and takes only a newer one signed with the key it was built with. Each action done twice
is the same as done once, so a control plane that lost the ack sends it again. The local broker refuses it.

#### What the agent answers

`handleCommand` makes an inbound run durable **before** it acknowledges, then
answers, then wakes the runner pool. So `ok: true` means "this run will happen —
by this agent in a moment, or by the next agent to start if this one dies".

It is **idempotent by run id**: a run already queued is re-queued; a run that
already finished is refused rather than resurrected under its old identifier.
That is what makes replay after a resume safe.

For a `cancel`, the answer is delivery: `ok: true` if it reached the command
channel, `ok: false` with *"the agent is not reading commands; the cancel was not
delivered"* if the buffer was full.

A `fetch` is answered by the broker itself. `ok: true` means the file is there
and its stream (§4.9) is being dialled. `ok: false` with `code: "E_ARTIFACT"`
means there is no such file to send: the run reported none at that path,
retention or the budget removed it, it changed since it was recorded, or the
agent is already sending two.

A `setup` is answered once it is on the queue: `ok: true`, and `queued` is durable.
`ok: false` carries the code of the first check that failed, in this order:
`E_SETUP_OFF`, `E_SETUP_UNKNOWN_TOOL`, `E_NO_RUNNER` (no native runner),
`E_SETUP_BUSY`, `E_SETUP_LIMIT`. Nothing was installed then, `error` is a sentence
for the owner, and an `update` with `rejected` and the same code follows. It is
idempotent by `id`, as a `run` is: one the machine has is not installed again.
A frame that is not of this shape is malformed, and has no answer (§2.3).

A `self_update` is answered once it is done for `on` and `off`, and once the agent has begun for `now` and
`stop`: how it went is in the next heartbeats (§4.5). `ok: false` carries the code of the first check that
failed: `E_UPDATE_CONFIG` (config.toml does not load), `E_UPDATE_OFF` (`web_updates = false`),
`E_UPDATE_UNAVAILABLE` (Homebrew's, or built by hand), `E_UPDATE_CONFIG` (it could not be written).

A `plan` is answered the same way — delivery, not the plan. Fetching and reading
a repository takes longer than an acknowledgement should, so the plan itself
follows as a `plan` frame (§4.8). A plan is durable nowhere on the agent; if the
answer does not come, ask again, here or of another machine with the repository.

### 3.3 `ack` (server → agent)

```json
{ "kind": "ack", "id": "7", "protocol_version": "2.6", "ack": { "ok": true, "run_id": "r7k9…" } }
```

| Field | Type | Required | Notes |
|---|---|---|---|
| `ok` | bool | **yes** | No `omitempty` on the Go side, so `false` is present, not absent. |
| `run_id` | string | no | Echo, for logging. |
| `code` | string | no | One of §21's codes, set when `ok` is false. For an `id_token`, one of the `E_ID_TOKEN_*` codes (§4.10). For a `self_update`, `E_UPDATE_HELD` (§4.11). |
| `error` | string | no | Human-facing, already redacted. |
| `id_token` | string | no | 2.11, A121. The signed token answering an `id_token` frame: one printable word, at most 8192 bytes. **Only when `ok` is true, and always with `expires_at`.** |
| `expires_at` | string, RFC 3339 | no | 2.11, A121. When the token stops being valid, its `exp`. **Only with `id_token`.** |

The agent decodes an `ack` strictly (2.11): it refuses, as a malformed frame, an
`ack` with `id_token` or `expires_at` and `ok: false`, one with either field and
not the other, and one whose token is not one printable word. A refused `ack`
answers nothing, so the request it was for times out.

`ackReason` renders these as `error (code)`, `error`, `code`, or *"the control
plane refused without saying why"*.

Per frame kind:

- **`claim`** — `ok: false` means another runner won. The agent maps it to
  `broker.ErrAlreadyClaimed`, an ordinary outcome. A transport error is
  explicitly **not** a refusal: "reporting 'somebody else has it' for 'I could
  not ask' would silently idle a machine that could have taken the work."
- **`update`** — `ok: false` is the control plane's **final answer**. `Report`
  does not replay a refusal, ever, because that would loop on every reconnect
  for the life of the run. A transport error *is* replayed. Choose accordingly:
  refuse only what will never become acceptable.
- **`logs`** — a refusal is **treated as acceptance, with a warning**. The
  alternative is re-offering the same batch on every reconnect forever, and the
  lines are still in the run's log file on the machine. **The ack must not be
  sent until the frames are durable**, because `sink.ack` advances the resume
  point on receipt and drops everything at or below it from the buffer.
- **`id_token`** — `ok: true` with `id_token` and `expires_at` is the token;
  `ok: false` with an `E_ID_TOKEN_*` code is a denial, and the agent tells the
  job which. Either is final for that request. No answer is not a denial: the
  agent does not replay the request, and the job asks again (§4.10).
- **`self_update`** — `ok: true` is go ahead. `ok: false` with `E_UPDATE_HELD` is not yet,
  and `error` may say why. Anything else is no answer (§4.11).

An `ack` for an unknown `id` is discarded silently by `resolve`. An `ack` with an
empty `id` is discarded.

---

## 4. Agent → server

### 4.1 `resume` — the first frame of every session

```json
{
  "kind": "resume",
  "protocol_version": "2.7",
  "resume": {
    "machine_id": "mac-mini-01",
    "runs": [{ "run_id": "r-alpha", "state": "running", "last_acked_seq": 4200 }]
  }
}
```

Sent immediately on connect, **before anything else**, carrying
`{run_id, state, last_acked_seq}` for every non-terminal run the machine owns,
and for every run whose end the control plane has not answered, in that
terminal state (A119).
No `id`; **no ack is expected or wanted**.

| Field | Type | Notes |
|---|---|---|
| `machine_id` | string | May be `""` on a machine that has never completed registration. |
| `runs` | array (never `null`) | See §5. |
| `runs[].run_id` | string | |
| `runs[].state` | string | One of §11's thirteen (2.0 added `skipped`). Terminal for a run whose end is owed (A119). |
| `runs[].last_acked_seq` | number (uint64) | **This transport's own** position, never the machine's. |
| `runs[].needs_tokens` | boolean, omitted when false | A workflow job, `queued` or `claimed`, that lost its tokens to a restart (2.7, A75). |

The server owes two things in reply:

1. **Replay the commands the agent missed.** Every handler is idempotent by run
   id.
2. **Resume log ingestion from `last_acked_seq + 1`.**

`last_acked_seq` is the live sink's position when there is one, and
`broker_state` under `broker = 'remote'` otherwise (amendment A28). It is
**never** the machine's high-water mark, which a local broker writing to the same
disk keeps far ahead of any network. Zero is the safe direction and the agent
sends it when it cannot read the real value: the server re-sends from 1 and its
`(run_id, seq)` dedupe discards what it already has.

**What to replay, and what not to** — this server's rules, in
`convex/lib/ingest.ts`:

| Server's view | Agent holds it? | Action |
|---|---|---|
| `queued`, unclaimed | no | Replay the `run` command. |
| past `queued` | no | **Do not replay.** Mark unaccounted and wait. |
| any non-terminal | yes | Adopt the agent's state, terminal ones included (A119); replay a pending `cancel`; resume logs at `last_acked_seq + 1`. |
| non-terminal, and the agent says `needs_tokens` | yes, `queued` or `claimed` | Replay the `run` command: its delivery mints fresh tokens. A run the agent has claimed takes them and stays claimed (A75). |
| terminal | either | Nothing. |
| unknown to this server | yes | Report it; do not adopt. Nothing here can invent an intent. |

The second row is the expensive one to get wrong. `claimed`, `preparing`,
`running` and `collecting` all mean a build started; a `run` command for one asks
a Mac to check out, sign, and possibly upload the same commit again. The
agent settles it instead: §6 step 5 reconciles an abandoned run to `interrupted`
and reports that through its own replay.

### 4.2 `update`

```json
{
  "kind": "update",
  "id": "9",
  "protocol_version": "2.6",
  "update": { "run_id": "r-alpha", "update": { "state": "running", "started_at": "…" } }
}
```

**`update` is the one frame whose envelope adds a field to the payload.**
`protocol.Update` has **no run id** — `Broker.Report` takes it as a separate
argument — while `protocol.LogFrame` does have one. A transport putting an
update on a wire has to pair them itself, which is why `updateFrame` exists. This
is the second recorded contract defect.

`update.update` is `protocol.Update`:

| Field | JSON | Type | Notes |
|---|---|---|---|
| State | `state` | string | **Required.** One of §11's thirteen. `skipped` (2.0, A52) is terminal: a workflow job whose `if:` was false as it started — neither success nor failure. |
| ExitCode | `exit_code` | number \| absent | Pointer on the Go side. A real run sends it only on failure; see §5. |
| ErrorCode | `error_code` | string | One of §21's codes. |
| ErrorMsg | `error_message` | string | Already redacted. |
| StartedAt | `started_at` | RFC 3339 | When the attempt that builds began. Sent with every state but the waiting ones, and later than what `preparing` said first when the run went back to `queued` in between (A133): take the latest. |
| FinishedAt | `finished_at` | RFC 3339 | |
| Artifacts | `artifacts` | array | §4.4. |
| Runner | `runner` | string | A8. The slot that claimed the run; not known at create time. With `queued`, the one it waits for (A133). |
| ExpiresAt | `expires_at` | RFC 3339 | A8. The `approval_ttl` / `queue_ttl` deadline. Set on entering a waiting state; **a transition out of one clears it.** |
| CancelReason | `cancel_reason` | string | A8. Echo of `CancelRequest.Reason`, redacted and truncated. |
| RefNormalized | `ref_normalized` | string | A21. The fully-qualified ref policy matched (INV-5). |
| SHA | `sha` | string | A21. The commit it resolved to. |
| Outputs | `outputs` | object, string → string | 2.0, A52. A workflow job's `outputs:`, evaluated as it ended, on its **terminal** update only. One holding a value the redactor knows is dropped and named in the run's log. |
| ReleaseUsed, Began | `release_used`, `began` | booleans | 2.17, A132. On every **terminal** update, also one made again after a restart, and `false` is written out. `release_used`: the run used the owner's release it came with. `began`: its first step was let through. `began: false` proves that nothing of the job ran; `true` proves nothing. Both absent when an older agent took the run on, which is not known. Sent only to a control plane that said 2.17. |
| Usage | `usage` | object | 2.18, A134. On the **terminal** update of a job that ran a step: the CPU and memory it used. Below. Absent when the machine cannot tell, and on an update made again after a restart, like `versions`. Sent only to a control plane that said 2.18. |
| Versions | `versions` | array | 2.13, A127. On the `running` update of a job on a native runner: one for each tool of latem's list that has version files and that the job uses. Below. |
| Tools | `tools` | array of `{name, result, version}` | 2.14, A124. What came of each tool a `setup` asked for, on its **terminal** update only: one entry for each name. `result` is `installed`, `present` (it was here already), `yours` (its next step is a person's, which the log says), `failed` or `not_tried`. `version` is what the tool says it is, and is absent when it was not asked. Absent when the setup was refused, or its agent died. |

A `versions` entry:

| JSON | Type | Notes |
|---|---|---|
| `tool` | string | Its name on latem's list: `bun`. |
| `used` | string, omitted when unknown | The version the job has: `1.3.3`. A JDK's is one number. |
| `from` | string | Whose it is. `machine`: the machine's own. `latem`: a copy latem keeps, because the commit asks for it. `config`: one that the machine's config.toml names for the repository. `action`: whatever a setup action of the job puts there, which latem does not know; nothing else is set then. |
| `asked`, `file` | strings, omitted when no file asks | What the deciding file asks for, `1.3.3`, `22` or `>=22.18 <23`, and its name. `file` alone means that it names no version latem can read. |
| `differs` | boolean, omitted when false | `used` is not what was asked for. The job runs all the same. |
| `install` | string, omitted when none | The name `latem setup apply` takes to put the right one on that machine: `bun-1.3.3`, `node-22`. |
| `other_file`, `other_asked` | strings, omitted when none | A second file, the first one that disagrees with `file`, and what it asks for. |

A version is digits and dots, a range has `>=` and `<` besides, and a file is one
of the names in `test/conformance/testdata/versions.json`: never a path, and never
a file's own text. A `running` that a restarted agent replays (§6)
is made from the stored run and has no `versions`: they are in the run's log all
the same. Take an unknown `from` or `tool` as it is, since a newer agent
has a longer list.

A `usage` object (2.18, A134) has numbers alone: no process, command or path. **A field
that is absent was not measured, and never means none.**

| JSON | Type | Notes |
|---|---|---|
| `method` | string | What was read. `container`: the job's own containers, which is all of the job and nothing else. `processes`: what the job's steps started and, on a Mac, the simulators that booted while it ran. |
| `measured_ms`, `samples` | numbers | The time from the first step to the last that the numbers cover, and how many times the job was looked at in it. |
| `cpu_ms` | number, omitted when unknown | CPU time used, of all cores together. Over `measured_ms` it is the average number of cores. |
| `cpu_p95` | number, omitted when unknown | Cores, to two decimals. For 95% of the time the job kept this many busy or fewer, in windows of a second. |
| `cpu_wait_ms` | number, omitted when unknown | For how much of `measured_ms` at least one of the job's processes had work and no CPU to do it on. `0` is a job that never waited. Containers only. |
| `cpus` | number, omitted when unknown | How many cores the job could have used: its runner's limit, or all that Docker or the machine has. |
| `memory_peak_bytes`, `memory_p95_bytes` | numbers, omitted when unknown | The most the job held, and what it held or less for 95% of the time. Files that the system keeps cached are not in it. |
| `memory_total_bytes` | number, omitted when unknown | How much the job could have held, as `cpus` is. |
| `others`, `shared_ms` | numbers | The most other jobs that this agent ran steps for at one moment meanwhile, and for how long there was one. `0` says nothing of the rest of the machine: a Mac can be somebody's desk. |
| `simulators`, `simulators_left_out` | numbers, omitted when 0 | Simulators that are in the numbers, and those that are not because they ran before the job did. With one left out, the job may have used more than this says. |

A job with fewer than 3 samples has `cpu_ms` and no `cpu_p95` or memory. `cpu_p95` and the memory of
a `container` are the job's own also when `shared_ms` is not 0, but a job that had to wait for a CPU
would have used more: `cpu_wait_ms` says so.

An `installs` entry (2.15, A128). There is one for each tool that the job surely needs
and that a step would not find, or not in the version the commit asks for. The list is
on the `running` update and the terminal one of a job on a native runner, and absent
when nothing was lacking:

| JSON | Type | Notes |
|---|---|---|
| `name` | string | The name `latem setup apply` takes: `go`, `jdk-17`, `node-22`, `bun-1.3.3`. |
| `result` | string | A setup's words. `installed`. `present`: another job had just installed it. `yours`: a person's to install or to finish. `failed`. `not_tried`. |
| `version` | string, omitted when unknown | What a step finds now, for `installed` and `present`. |
| `reason` | string | Set for every other `result`, from the table below. |
| `other` | boolean, omitted when false | The machine has the tool in another version than the commit asks for, so the job had one to run with. Without it, the tool was not there at all. |
| `started_at`, `finished_at` | RFC 3339, omitted when nothing was tried | The install's own time, a wait for another install included. |

| `reason` | Why it was not installed | What ends that |
|---|---|---|
| `pull_request` | The job is a pull request's, or runs for one of its events | Nothing: also not `latem approve` |
| `ref` | The ref is no branch or tag that this repository's `allowed_refs` names | The person who runs the machine names it there |
| `local` | A `latem try` or a changes run | Pushing it |
| `off` | `install_tools` is off on the machine | `latem setup apply install-tools`, typed there |
| `person` | It needs sudo, a licence, or Homebrew | Its command, typed there |
| `limit` | 20 installs nobody typed have started there in 24 hours | Time |
| `disk` | The runner has less free than its floor. The run is `failed` with `E_DISK` | Room on the disk |
| `busy` | Another install did not end in 30 minutes, or the runner had no place | The next job |
| `failed_before` | It failed there for an earlier run in the last 24 hours | 24 hours, a `setup` for it, or its command typed there |
| `failed` | It was tried for this job and failed | As `failed_before` |
| `cancelled` | The job was cancelled first | |

Read an unknown `reason` as "not installed". A missing tool does not end the job: it runs, and
when a step fails its `error_code` is the step's own, and `error_message` goes on with the tool,
the reason and `latem setup apply <name>`. An entry with `other` is never in that message. As
with `versions`, a transition that a restarted agent replays has no `installs`.

In the run's log each install that was tried is a step of its own, before `step 1/N`, in lines of latem's own
stream that begin `[latem] install 1/2: Go` and end `[latem] install 1/2: Go finished in 38.2s` or `failed after
38.2s`. The state is `preparing` meanwhile, for up to 60 minutes for one tool.

A setup's run is `succeeded` when none of its tools is `failed` or `not_tried`, else
`failed` with `E_INSTALL` or, below the runner's disk floor, `E_DISK`. `cancelled`
and `interrupted` are as for any run.

`ref_normalized` and `sha` together are the answer to the only question anyone
asks about a surprising build: "requested as `main`, built `refs/heads/main` at
`3bf1261`".

**What counts as an answer (A119).** An `ack`, `ok: true` or `ok: false`,
answers an update, and the agent records either in `broker_state` and does not
send it again. No `ack` is no answer: the agent sends the update again, and a
run's end keeps being sent while the session lasts. So a server that cannot
handle an update must send nothing rather than `ok: false`; latem-cloud's
gateway does, logging the exception.

**Idempotent by `(run_id, state)`.** A broker receiving the same transition twice
must treat the second as a no-op. This is not defensive: the agent replays
unacknowledged transitions on reconnect *and* re-sends anything
`store.Unreported` still holds after a restart, and **both fire on the same
reconnect** — we observed a terminal `succeeded` arrive twice from one healed
partition (`tests/e2e.test.ts`).

Two further properties this server implements and recommends:

- **A terminal run does not leave its terminal state.** Replay order is not
  guaranteed across a restart — `store.Unreported` returns rows, not a stream —
  so `running` can arrive after `succeeded`. Letting it win shows a finished
  build as running forever.
- **The late transition is still recorded**, for the audit trail.

### 4.3 `logs`

```json
{
  "kind": "logs",
  "id": "15",
  "protocol_version": "2.6",
  "logs": [
    { "run_id": "r-alpha", "seq": 1, "stream": "agent", "at": "2026-08-08T09:15:00Z", "line": "[latem] preparing" }
  ]
}
```

| Field | Type | Notes |
|---|---|---|
| `run_id` | string | Every frame in a batch names the same run; a sink refuses a foreign frame. |
| `seq` | number (uint64) | **Per run, monotonic from 1**, assigned by the emitter after redaction and before fan-out (§16). |
| `stream` | string | `"stdout"`, `"stderr"`, or `"agent"`. |
| `at` | RFC 3339 | The machine's clock. Display only — **order by `seq`**. |
| `line` | string | **Already redacted** (INV-4). ≤64 KB; longer lines are truncated with a marker upstream. |

Batching is 100 frames or 250 ms (§16), chunked to 256 KiB per message on the
way out so a reconnect flush advances the resume point while it is still running.

**The dedupe rule, and it is the whole contract:**

> The server keeps the **first** frame it sees for a given `(run_id, seq)` and
> discards later ones.

Keep the *first*, not the last. A re-offered frame is normally byte-identical, so
which wins looks like it cannot matter; it matters when they are not identical,
and a second or confused agent process must not be able to rewrite log history
that has already been read.

**Acknowledge the batch's own high sequence, including frames refused as
duplicates.** The agent advances `sink.acked` to the high sequence of the batch
it sent; a server that acked only as far as what it stored would rewind the
agent's resume point and make it re-offer the same batch on every reconnect for
the life of the run.

**A gap marker** is an ordinary frame on `stream: "agent"` whose `line` begins
`[latem] N log lines were dropped while the control plane was unreachable`. It
takes the sequence of the **first** frame it stands in for, so the stream stays
contiguous at the point the resume frame named, and it dedupes like anything
else. Sequences keep incrementing across the gap — the server sees 1…1000, a
marker, then 15001 — so the hole is visible rather than silent.

### 4.4 Artifacts — inside `update.artifacts`

```json
{ "path": "build/app.ipa", "size_bytes": 84233216, "sha256": "9f2c1a…", "expires_at": "…" }
```

`path`, `size_bytes`, `sha256` are required; `expires_at` is optional.

**Content never crosses the boundary** (§17, INV-4). An `.ipa` is 50–300 MB and
belongs on the machine that signed it, or in TestFlight. There is no field here
that could carry one and no table in `convex/schema.ts` that could store one.

### 4.5 `heartbeat`

```json
{
  "kind": "heartbeat",
  "protocol_version": "2.6",
  "heartbeat": {
    "machine_id": "mac-mini-01", "agent_version": "0.4.1", "os": "darwin", "arch": "arm64",
    "runners": [{ "name": "ios", "executor": "tart", "labels": ["ios"], "concurrency": 1, "active": 1, "available": true }],
    "disk_free_gb": 412.5, "draining": false,
    "repos": [
      { "key": "myapp", "github": "Abyssinia-Labs/myapp", "vars": { "LATEM": "b5bea41b6c623f7c" } },
      { "key": "scratch" }
    ],
    "label_aliases": { "blacksmith-4vcpu-ubuntu-2404": ["linux"] }
  }
}
```

`repos` (2.0, A52) is how a GitHub event finds the machines that can plan and run
it: an installation's repository `owner/name` matched against `repos[].github`,
and `repos[].key` sent back as `plan.repo` and `run.repo`. A repository that is
not on GitHub has a key and no `github`. Absent on a machine with no repositories.

`repos[].vars` (2.4, A68) is a digest of each of the repository's variables, by
name as `[repos.<key>.vars]` writes it: the first 8 bytes of the value's SHA-256,
in hex. On a machine that reads the vault (Kist) it is of the value a job reads, the
vault's over config.toml's (A96), and while the service does not answer it is
what was read last. An unset variable is an absent name; an environment's are not sent. It
tells two machines' answers apart and carries no value. Sent only to a control
plane that said 2.4, which keeps a machine out of a job it would answer
differently from the machine that stands for the repository.

`label_aliases` (2.4, A68) is the machine's `[label_aliases]`, which is how it
will compile a job's `runs-on`. Absent on a machine with none, which a control
plane must read as none: a 2.4 agent's silence is an answer, as an older one's is
not. Sent only to a control plane that said 2.4.

`toolchains` (2.2, A61) is what the machine has for builds, as a step on its
native runners would find it: `xcode` (versions, `"26.0.1"`), `ios_simulator`,
`jdk` (majors), `android_sdk`, `android_platforms`, `android_emulator`, `tools`
(the probed commands a step's PATH finds: `xcodegen`, `docker`) and
`passwordless_sudo`. Versions and names, never a path. Sent only to a control
plane that said 2.2, and absent until the agent's probe has run.

`tools` (2.12, A125) is which tools of latem's own list this machine has: `have`,
a list of `name` and, for an exact version, `repos`, the keys of the repositories
whose jobs find it. The names are those `latem setup --tools` takes, as
`test/conformance/testdata/tools.json` in the agent's repository lists them. A
JDK is named by its major, `jdk-17`, and the Android SDK once for itself and once
for each platform, `android-sdk-36`. A tool is there when a step on a native
runner finds it. `have` is `[]` when the machine looked and has none, and `tools`
is absent until it has looked. A control plane ignores a name it does not know: a
newer agent has a longer list. Sent only to a control plane that said 2.12.

```json
"tools": { "have": [{ "name": "node" }, { "name": "jdk-17" }, { "name": "rust-1.100.1", "repos": ["kist"] }] }
```

`install_tools` (2.14, A124) is whether a person at this machine lets a control plane
send it a `setup`, as config.toml says at this beat. `false` is said, so absent means
an agent from before 2.14 or, briefly, one that has not heard this control plane's
`hello`. No frame changes it: `latem setup apply install-tools`, typed at the
machine's terminal, does. Sent only to a control plane that said 2.14.

`self_update` (2.19, A136) is what the agent says of its own updates. Sent only to a control plane that
said 2.19, so absent means an older agent or, briefly, one that has not heard the `hello`.

```json
"self_update": { "automatic": true, "web": true, "installer": "latem", "state": "waiting",
                 "to": "v0.22.0", "since": "2027-01-01T09:12:44Z", "runs": 1, "checked_at": "2027-01-01T09:12:41Z" }
```

| JSON | Type | Notes |
|---|---|---|
| `automatic` | boolean, always there | `[agent] auto_update`, as config.toml says at this beat. `false` too when the file does not load. |
| `web` | boolean, always there | Whether a `self_update` would be obeyed: `[agent] web_updates`. |
| `installer` | string, always there | Who replaces this binary: `latem`, `homebrew`, or `hand` for a build that cannot tell a newer release. Only `latem` takes a `self_update`. |
| `state` | string | Absent when there is nothing to say. `downloading`; `waiting` for `runs` jobs, taking no new ones; `installing`, and the next heartbeat is the new version's; `held`, another machine goes first; `late`, a job outlasted the wait, and it takes jobs again; `failed`; `refused`, not signed with latem's key. |
| `to` | string | The release that is about, `v0.22.0`. Absent when the feed gave none. |
| `since` | string | When `state` began. RFC 3339. |
| `runs` | number | With `waiting`. |
| `why` | string | With `failed`: `feed`, `download`, `install`, `restart` (installed, and the old process still runs) or `config` (config.toml does not load). The error itself is in the machine's log. |
| `checked_at` | string | When the feed last answered. |

`release_key` and `release_origin` (2.16, A129) are the passkey this machine takes a
`release` from: its fingerprint, the first 8 bytes of the SHA-256 of its COSE key as
`2DA4-5F2C-D1F9-C8E6`, and the page it signs on. Both are absent when none is pinned, and then
every release is refused. A `repos[].release_refs` is the list of patterns of the refs that this machine
deploys only with one, as its config has them; an entry without `refs/` is a branch.
With the three a control plane can say, before the owner signs, that this machine
would refuse. A fingerprint is for comparing and explaining, and nothing here is looked
up by it. No frame changes any of them: a person at the machine's terminal does. Sent only to
a control plane that said 2.16.

`repos[].release_environments` (2.17, A132) is the list of environments that this machine deploys to only
with a `release`, on any ref. A job that names one and has none is refused with `E_RELEASE`.
Every key of the same `github` says the same list. A repository without one has no such field.

```json
"release_environments": [{ "name": "production", "since": "2026-12-30T09:12:44.103926Z", "ready": true }]
```

| JSON | Type | Notes |
|---|---|---|
| `name` | string | As the person typed it. Two names are one environment when they read the same once every character but `A-Z a-z 0-9 _` is a `_` and all is lower case. |
| `since` | string | When this machine first went by it. Compared as text: another text means that a job may have run without the list since. It stays through a restart. |
| `ready` | boolean, always there | Whether every run of the repository from before `since` is over and left nothing running. |

On a new connection to a control plane that said 2.17, the heartbeat follows the `resume` and is ahead of
everything else but an `ack` (§6). Until it comes a control plane doesn't know the list and sends no job
that one would be about. No list means none: it is never "as before".

`now` and `started_at` (2.17, A132) are the machine's clock as it wrote this heartbeat, and when its
agent started by that clock. When the clock is set forward `started_at` moves with it, and it moves by the
time that the machine sleeps too, so a later one is no proof of a restart. RFC 3339, with fractions of a second.
A `release` that the owner was shown less than a minute after `started_at` is refused, and so is one
in the last minute before it runs out.

`capacity` (2.3, A63) is the machine's size and what each runner's `concurrency`
should be: `cpus`, `memory_gb`, `docker` (`cpus`, `memory_gb`: what the Docker
daemon is given, Docker Desktop's VM on a Mac; absent when no daemon answered)
and `runners` (`name`, `recommended`, `why`, a sentence saying what the number
comes from). A native runner is recommended 1; a docker runner one job per 2
CPUs and 4 GB of what Docker has, shared between docker runners; a tart runner as
many macOS VMs as fit in memory, at most two. Sent only to a control plane that
said 2.3, measured beside the toolchains and as often.

`readiness` (2.5, A70) is each kind of build in the machine's repositories, where
it stands here, and what is in the way, in a person's words. `kinds` is at most
16: `kind` (`android`), `title` (`Android`), `state` (`ready`, `missing`, `off` or
`impossible`), and when they have something to say `why`, `runner`, `repos` (keys,
at most 64), `jobs`, `elsewhere` (jobs whose workflows still ask for another
machine's labels), `items` (at most 32: `title`, `have`, `soft`) and `more` (what is
in the way and not in `items`). `unread` counts the repositories it could not read
and `unclassified` the jobs whose kind it could not tell. Words are at most 120
characters on one line, with no `/` or `\`. There are no commands in it and no
config edits, so nothing on the far side can act on it, and no path, action
or image: those are counted. A secret's name is said, never its value (A73):
a secrets item's `have` is `A, B (staging) not set`, ending `and N more` when
they do not fit. Sent only to a control plane that said
2.5, and absent until the agent has looked, which it does beside the toolchains
and as often, from its own mirrors.

```json
"readiness": {
  "kinds": [
    { "kind": "android", "title": "Android", "state": "off", "runner": "host", "repos": ["tsedal"], "jobs": 2, "elsewhere": 2,
      "items": [{ "title": "JDK 17", "have": "JDK 27" }, { "title": "tsedal's secrets set here", "have": "ANDROID_KEYSTORE_B64 (preview), PLAY_SERVICE_ACCOUNT_JSON (preview) not set" }] },
    { "kind": "ios", "title": "iOS", "state": "impossible", "why": "needs a Mac" }
  ],
  "unread": 1
}
```

```json
"capacity": {
  "cpus": 8, "memory_gb": 8,
  "docker": { "cpus": 6, "memory_gb": 3.8 },
  "runners": [
    { "name": "macos", "recommended": 1, "why": "native runs one job at a time: …" },
    { "name": "linux", "recommended": 1, "why": "Docker has 6 CPUs and 3.8 GB, and a job takes about 2 CPUs and 4 GB" }
  ]
}
```

No `id`; no ack expected. Every 15 seconds (§20). **Three missed beats — 45
seconds — is offline.** Because nothing answers it, a heartbeat tells the agent
nothing about its link: a beat written into a dead socket succeeds as far as the
agent can see. The agent's pings are what tell it (§1, A98).

`runner.available` is false when preflight failed: Docker unreachable, no GPU
toolkit, a missing Tart image, disk below the runner's floor.
`unavailable_reason` carries the words for a human. Recovery is automatic.

`draining` means the agent is shutting down: in-flight runs continue, no new ones
are accepted, **and heartbeats continue** — "a machine that stops beating and a
machine that is draining need to look different to whoever is watching".

**`MachineHealth` carries no timestamp**, and that is right: liveness is stamped
by the server on arrival. §22 and §7.1 are explicit that another machine's clock
is audit and display only, and a machine with a fast clock must not be able to
report itself online forever.

One more thing the agent does that a naive server will get wrong: on every
reconnect it publishes its **last known health immediately**, before the next
15-second tick, so a machine away for ten minutes is current the moment it
returns.

### 4.6 `claim`

```json
{ "kind": "claim", "id": "7", "protocol_version": "2.6", "claim": { "run_id": "r-alpha" } }
```

An identifier and nothing else: "the control plane already knows everything about
the run, and a claim that could assert anything would be an inbound verb pointed
backwards."

**It must be atomic at the control plane.** The agent's own comment: the
atomicity "belongs to the far side here, not to this process: the control plane
is the only thing that can see every machine racing for the same run, which is
the whole reason the method exists." Convex mutations are serializable
transactions, so the read and the write are one.

### 4.7 `ack` (agent → server)

The agent's answer to a `command`, echoing the envelope `id` the command carried.
Same payload shape as §3.3.

### 4.8 `plan` (2.0, A52)

```json
{ "kind": "plan", "id": "12", "protocol_version": "2.6", "plan": {
    "id": "p7k9m2p4",
    "workflows": [{
      "file": ".github/workflows/checks.yml", "name": "Checks",
      "concurrency": { "group": "checks-refs/heads/main", "cancel_in_progress": true },
      "jobs": [
        { "key": "lint", "name": "lint", "labels": ["linux"], "permissions": { "contents": "read" }, "timeout_minutes": 360 },
        { "key": "web", "name": "Web build", "needs": ["lint"], "labels": ["linux"], "environment": "staging",
          "permissions": {}, "if_checks_status": true, "timeout_minutes": 30 }
      ] }] } }
```

The answer to a `plan` command, correlated by `plan.id`, and acked like an
`update`. Structure and names, never steps.

| Field | Type | Notes |
|---|---|---|
| `id` | string | The plan command's id. |
| `workflows` | array \| null | One entry per workflow the event triggers, in file order. **`[]` when the event triggers nothing; `null` when there is no plan** — read `error`. |
| `error_code`, `error` | string | Why the request could not be planned at all: an unknown repository, a fetch that failed, a dispatch the workflow refuses (unknown input, missing required one, no `workflow_dispatch` trigger). |
| `workflows[].file`, `.name` | string | The path, and `name:` or the path when there is none. |
| `workflows[].run_name` | string | `run-name:` evaluated; absent when the workflow has none. |
| `workflows[].concurrency` | `{group, cancel_in_progress?}` | Evaluated. **Enforced by the control plane**, which alone sees every run in a group. |
| `workflows[].inputs` | object | A dispatch's inputs with defaults filled in; give every job of the run these. |
| `workflows[].error` | string | Why this workflow could not be planned — it cannot be parsed, its `on:` or `needs:` is invalid, its `concurrency` reads something unknown when planning. **Report it as a failed run**, as GitHub reports an invalid workflow file. |
| `jobs[]` | array | Ordered so each job comes after every job it needs. |
| `jobs[].key`, `.name` | string | The id under `jobs:` (send it as `run.job`), and the display name a check run is named by. 2.8, A82: a job of a called workflow is keyed by its **job path**, the caller's id and its own joined by `/` (`release/pack`, at most four ids, each a job id), and named as GitHub names it, `release / pack`. Schedule it as any job; send it only to an agent that said 2.8. The caller itself is not in the plan: no machine runs it. |
| `jobs[].needs` | array | Keys of jobs in the same workflow run, job paths included. A job that needs a call needs every job of it; a job of a call needs its caller's needs. |
| `jobs[].labels` | array | `runs-on` after the **planning** machine's aliases and GitHub's hosted labels. Dispatch to a runner whose labels cover these only when `runs_on` is absent or the machine is too old to report its aliases. |
| `jobs[].runs_on` | `[{label, hosted?}]` | 2.4, A68. `runs-on` before any machine's aliases: each `label` lowercased, without `self-hosted`, and `hosted`, what it stands for on a machine with no alias for it when that is not itself. **Read it per machine**: the machine's alias for `label`, else `hosted`, else `label` itself, which is how that machine will compile the job. Sent only to a control plane that said 2.4. |
| `jobs[].reads_vars` | array | 2.4, A68. The variables that decide whether the job runs, where, and as what: everything of it but its steps. Names as the file writes them, read without case, or `"*"` when no list can say. Never a value. **Do not send the job to a machine whose `repos[].vars` differ on these from the machine that stands for the repository.** Sent only to a control plane that said 2.4. |
| `jobs[].artifacts_from` | array | 2.9, A84. Keys of jobs it needs, directly or further up, whose uploads its `download-artifact` reads; job paths included. **Dispatch it only to the machine that ran these jobs**, every leg of a matrix among them, skipped ones aside, and only to an agent that said 2.9. Wait while that machine is offline. Fail the job, saying which, when it is lost, when they ran on two machines, or when it has no runner whose labels cover the job's. Sent only to a control plane that said 2.9. |
| `jobs[].environment` | string | The environment's name. |
| `jobs[].permissions` | object | The token's scopes in the workflow's vocabulary (`pull-requests`, not `pull_requests`), `read` or `write`; a scope absent has none. Always present: the job's, else the workflow's, else GitHub's restricted default (`contents` and `packages` read). |
| `jobs[].concurrency` | object | Job-level, evaluated, enforced like the workflow's. |
| `jobs[].if_checks_status` | bool | The job's `if:` calls `success()`, `failure()`, `always()` or `cancelled()`. **Only then** dispatch it after a need did not succeed — the machine evaluates the condition. Otherwise skip it without asking: GitHub's implicit `success()`. |
| `jobs[].continue_on_error` | bool | A failure of this job does not fail the workflow run. |
| `jobs[].timeout_minutes` | number | 360 unless the job says. |
| `jobs[].matrix` | object | 2.1, A55. Set on each **leg** of a matrix job: its values. A matrix job is planned as one entry per leg, all with the job's `key`, each with its own `name` (GitHub's: `check (linux, 22)`), `labels`, `environment` and `concurrency`. **Send it back as `run.matrix`.** |
| `jobs[].strategy` | `{job_index, job_total, fail_fast, max_parallel?}` | 2.1, A55. Set on each leg. Legs are jobs to schedule, with three rules the control plane enforces: **a job that needs `key` waits for every leg**, and reads `needs.<key>.result` as `failure` if a leg failed, else `cancelled` if one was, else `skipped` if all were, else `success`, and `needs.<key>.outputs` as the legs' outputs merged in the order they ended; **`fail_fast`** cancels a failed leg's queued and running siblings, unless that leg is `continue_on_error`; **`max_parallel`**, when set, caps how many legs run at once. |
| `jobs[].error` | string | This job cannot run — a matrix computed from another job's outputs, a workflow of another repository, a Windows label. It fails alone; jobs that need it are skipped as after any failure. |
| `jobs[].requires` | `[{key, version?}]` | 2.2, A61. What the job needs of a machine that nothing in it provides, read from the commit: `xcode` at `27`, `ios-simulator`, `jdk` at `17`, `docker-daemon`. Keys from a closed vocabulary that may grow (a control plane keeps a key it has no words for), versions only digits and dots, at most 32. **Never route on it**: it is for saying a job is likely to fail on the machine it went to. Sent only to a control plane that said 2.2. |

---

### 4.9 The artifact stream (2.10, A120)

An accepted `fetch` is answered on a second WebSocket the agent dials to its
control plane: **its broker URL with `/artifact/<fetch id>` after the path**
(`wss://gw.latem.dev/agent` → `wss://gw.latem.dev/agent/artifact/f7k9m2p4`),
with the same `Authorization: Bearer <machine token>` and
`Latem-Protocol-Version` as the command connection. It is outbound, like every
connection (INV-1), and carries no frames of §2.

| Direction | Message | Meaning |
|---|---|---|
| agent → server | binary, ≤ 256 KiB | The file's next bytes, in order. |
| server → agent | text `{"received": 1048576}` | The bytes the server has passed on so far. The agent keeps at most 4 MiB sent and not yet acknowledged. |
| agent → server | text `{"done": {"size_bytes": 307407, "sha256": "dfe1…"}}` | The last message: everything was sent, and this is what it hashed to, the recorded size and digest. |
| agent → server | text `{"error": {"code": "E_ARTIFACT", "message": "…"}}` | The last message instead of `done`: the file could not be read, or no longer matches its record. |
| server → agent | text `{"error": "…"}` | The server is ending the stream, for instance because whoever asked for the file has gone. |

The server closes with 1000 after `done`, once it has acknowledged every byte.
It hashes what it receives and must not trust `done` alone. A stream that
acknowledges nothing for 60 s is given up by the agent, and none lasts longer
than 30 minutes.

### 4.10 `id_token` (2.11, A121)

```json
{ "kind": "id_token", "id": "12", "protocol_version": "2.11",
  "id_token": { "run_id": "r7k9m2p4q6r8s0t2",
                "audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem" } }
```

A job the agent is running asks for an identity token: an OIDC token, signed by
the control plane, for **one** verifier. The job reaches the agent on loopback;
the agent asks here, on the connection it already has. It is `protocol.IDTokenRequest`,
decoded strictly.

| Field | Type | Required | Notes |
|---|---|---|---|
| `run_id` | string | **yes** | The run the token is for, a workflow job this agent is running. Same validation as `run.id`. |
| `audience` | string | **yes** | The verifier the token is for, its `aud`. Printable ASCII (space to `~`), at most 256 characters. No default: a request without one is refused. |

**The job chooses the audience and nothing else.** There is no field for a claim,
a lifetime or a second audience, and an unknown field fails the frame. Every
claim the token carries is the control plane's own record of the run, never
what a machine reports.

**Rules for the agent.**

- Send it only to a control plane whose `hello` said 2.11 or later
  (`protocol.SupportsIDToken`). Before that hello, or after one that said less,
  answer the job without asking.
- Never replay it. It is not in `resume`, it is not re-sent on reconnect, and a
  request whose answer was lost to a dropped link is an error to the job, which
  asks again. A token is good for minutes; an old request answered late is worth
  less than a fresh one.
- Hold the token in memory only. Register it with the job's redactor before the
  job sees it, and never write it to a log, an artifact or the database (INV-4).

**The answer** is an `ack` echoing the `id` (§3.3): `ok: true` with `id_token`
and `expires_at`, or `ok: false` with one of these codes. The control plane
checks in this order and answers with the first that fails. The first two are
the agent's own, decided before anything is sent; it uses them to tell the job
why, and never receives them.

| Code | Means |
|---|---|
| `E_ID_TOKEN_UNKNOWN_JOB` | The agent knows no running job for the request (agent). |
| `E_ID_TOKEN_UNSUPPORTED` | The job cannot ask: not a control-plane workflow job, or not on the native executor (agent). |
| `E_ID_TOKEN_AUDIENCE` | The audience is missing or malformed, or is not in the repository's allowlist for the job's environment. |
| `E_ID_TOKEN_DISABLED` | Issuance is switched off, or there is no active signing key. |
| `E_ID_TOKEN_MACHINE` | The machine token is invalid, revoked, or not this machine's. |
| `E_ID_TOKEN_NOT_RUNNING` | The run does not exist, is on another machine, or is not `running`. |
| `E_ID_TOKEN_NOT_WORKFLOW` | The run is not a workflow job of its workflow run's current attempt. |
| `E_ID_TOKEN_TENANT` | The installation is missing, or not the run's tenant's. |
| `E_ID_TOKEN_PERMISSION` | The job does not have `id-token: write`. |
| `E_ID_TOKEN_FORK` | The event is a pull request, from a fork or not, or the ref is neither a branch nor a tag. |
| `E_ID_TOKEN_ENVIRONMENT` | The job's environment no longer allows its ref, or lacks an approval it requires. |
| `E_ID_TOKEN_LIMIT` | The job has been issued as many tokens as one job may have. |

**Why this is not a hole in INV-2.** The server still sends only `hello`,
`command` and `ack`, and the command set is unchanged. An `ack` that carries a
token answers a request this agent made, for a job it is running; with nobody
waiting on its `id` it is discarded, as any `ack` is. A control plane cannot use
it to start, change or name work.

### 4.11 `self_update` (2.19, A136)

```json
{ "kind": "self_update", "id": "13", "protocol_version": "2.19", "self_update": { "version": "v0.22.0" } }
```

The agent found a newer release by itself and asks whether it may install it, so that one machine
of an owner's can go before the others. `version` is the release's tag, `v` and three numbers. An update that a person
asked for, at the machine or with a `self_update` command, is not asked about.

**The answer** is an `ack` echoing the `id` (§3.3). `ok: true`: go ahead. `ok: false` with
`E_UPDATE_HELD`: not yet. The agent says `held` in its heartbeats and asks again each hour. Any other
refusal, and no answer, is not a yes: it asks again in an hour. A control plane can only put
an update off. Nothing in an `ack` names another release, and the agent would not read it.

Send it only to a control plane whose `hello` said 2.19 or later. To one that said less, or that
revoked this machine's token, there is nothing to ask, and the agent goes ahead.

## 5. Encoding traps

Things a hand-written mirror gets wrong. Every one below is in
`fixtures/frames.jsonl` and covered in `tests/conformance.test.ts`.

1. **`resume.runs` is always an array, never `null`.** `protocol.Resume.Runs`
   has no `omitempty`, so a *nil* slice would encode as `"runs": null` — but
   `conn.go` always builds it with `make([]protocol.RunResume, 0, len(runs))`,
   including on the error path, so the nil case is unreachable. A machine's very
   first connection sends `"runs": []`.

   This entry previously claimed the opposite and called `null` the common case.
   It was wrong, and wrong in the direction that matters: a reader written to
   that claim would carry a branch it can never exercise, and would look
   defensive while being untested. The corpus records the real shape. Per §26.6
   this document is descriptive of the Go side, so the document was the defect.

2. **`heartbeat.runners` and `runners[].labels` can be `null`,** for the same
   reason.

3. **`ack.ok` is always present.** No `omitempty` on a Go bool means `false` is
   written, not omitted.

4. **RFC 3339 with variable fractional precision.** Go writes
   `2026-08-08T09:15:03.5Z` — one digit. Comparing timestamps as strings sorts
   that before `…03.50Z`. Parse to epoch milliseconds and compare numbers.

5. **`inputs` is absent, not `{}`,** when empty. Likewise `origin.actor`,
   `cancel.actor`, `cancel.reason`, and every `omitempty` field. Emitting `{}`
   decodes fine; matching Go's own encoding keeps a fixture comparison exact.

6. **`exit_code` is a pointer, and a real run never sends `0`.** Absent means
   "no exit code"; do not coalesce absent to zero, because the two are different
   facts and a control plane that conflates them will report a green build as
   having exited 0 when the agent never said so.

   In practice only a *failing* step sets it. `internal/run` returns success
   with a nil exit code, so `exit_code: 0` is reachable only from a hand-built
   `Update` — it appears in the fixture corpus for exactly that reason, since a
   reader must still handle a present zero if the agent ever starts sending one.
   Whether it *should* — a successful step did exit 0, and saying so is more
   informative than silence — is an open question for §7.2 rather than a defect
   in either side.

7. **`error_code: ""` never appears** — it is `omitempty` — but treat an empty
   string as absent anyway.

8. **`seq` is a `uint64`.** JSON numbers are IEEE 754 doubles in every JavaScript
   runtime, so sequences above 2^53 lose precision silently. A run producing nine
   quadrillion log lines is not a real concern; a `uint64` on the wire with no
   agreed encoding is a real defect. Recorded in §7.

---

## 6. Session order

What the agent does, in this order, on every connection (`runSession` →
`onConnect`):

1. Start reading. **Before** sending anything, because the acknowledgements for
   the replay and the flush arrive on that goroutine.
2. Send `resume`.
3. Send `heartbeat` with the last known health, if there is any. An agent that has just
   started has none yet, and sends its first as soon as it has.
   **To a control plane whose `hello` said 2.17 or later nothing else goes before that first
   heartbeat** (A132) but an `ack`: no `update`, no `logs`, and no answer to a command that is a
   frame of its own, such as a plan. They follow it. To an older one the rest follows without waiting.
4. Replay undelivered `update`s — first from the transport's own memory, then
   from `store.Unreported` under `broker = 'remote'`. **Both fire.**
   From here until the session ends, a run's end that is still unanswered is
   sent again on the reconnect backoff (A119).
5. Flush every sink's unacknowledged log frames.

A session that got as far as sending its resume frame resets the backoff to one
second. A server that accepts a connection and immediately hangs up would
otherwise hold the agent at the base delay indefinitely.

Beside the reader, from the handshake on, the agent pings every 15 s and gives
the session up once nothing has arrived for 30 s (§1, A98). A session given up
that way had got past its resume frame, so the next dial comes after the
backoff's first step, about a second.

On disconnect the agent re-offers every batch that was written but never
acknowledged. "Without it the frames covering the outage would be marked sent,
never acknowledged, and never seen again."

---

## 7. Defects found, and not fixed here

Reported, per the brief. None is fixed in `pkg/protocol`, which is frozen.

**D1 — There is no envelope type, and now two implementations of one.**
Previously recorded by WS-14 as a Go-side observation; this document is the
consequence made concrete. `internal/broker/remote/wire.go` defines `frame`
unexported; `convex/lib/wire.ts` defines it again, in another language, from
reading that source. There is no shared definition, no test that both agree, and
no version on the envelope's own shape. The fix is promoting `frame`,
`helloFrame`, `updateFrame` and `claimRequest` into `pkg/protocol`. This document
plus `fixtures/` is the evidence for that promotion.

**D2 — `protocol.Update` has no run id.** `Broker.Report` takes it as a separate
argument, so every transport pairs them itself. `protocol.LogFrame` has a
`RunID`; `Update` does not. Already recorded in `remote.go`'s package comment.
Confirmed from this side: `updateFrame` is a wrapper that exists purely to carry
a field the payload should own.

**D3 — `protocol.Ack` has no correlation identifier.** Amendment A18 added the
type, not a request/response discipline, so `frame.ID` carries it. Already
recorded. Confirmed.

**D4 — `Latem-Protocol-Version` is undocumented.** `Broker.authHeader` and
`remote.Verify` both set this handshake header. RUNNER_SPEC §7.4 documents only
`Authorization`. A conformant control plane written from the spec would not know
it exists; one written from the Go source would. *New.*

**D5 — `LogFrame.Seq` is a `uint64` with no agreed JSON encoding.** Every
JavaScript control plane — including the one the spec's own §21 assumes, "the web
app maps these to human copy" — parses it as a double, so values above 2^53 are
silently wrong. Either bound it in the spec or encode it as a string. *New.*

**D6 — the `hello` frame is not in RUNNER_SPEC at all.** §7.4 describes the
resume frame in prose and A3 formalised `Resume` for exactly that reason. `hello`
is the mechanism by which a machine learns its own id — the thing `latem
register` writes into `[machine] id` — and it exists only in
`internal/broker/remote/wire.go`. It should be a type in `pkg/protocol` and a
paragraph in §7.4. *New.*

**D7 — `RUNNER_SPEC` §7.2's `LogFrame.Stream` is `string`; the code's is a typed
`Stream`.** The spec snippet writes `Stream string` with a comment listing three
values; `pkg/protocol` declares `type Stream string` with three constants. Not a
wire difference, and the code is right. Noted so a reader of §7.2 alone does not
implement an open set. *New, cosmetic.*

**D8 — nothing defines what a server should do with a `resume` frame naming a run
it has never heard of.** §7.4 says the server "replays commands the agent missed"
and is silent on the reverse. This server reports it and adopts nothing, because
nothing here can invent an intent and an intent is what INV-2 says a run is — but
the choice is ours, not the spec's, and two control planes could reasonably
differ. *New, a specification gap rather than a defect.*

---

## 8. Regenerating the corpus

`fixtures/frames.jsonl` and the verdict files need a Go toolchain and the Latem
source. The generator is a throwaway module outside the repository that imports
`pkg/protocol` — the only exported package — and mirrors `wire.go`'s envelope
verbatim.

```console
$ mkdir /tmp/gofix && cd /tmp/gofix
$ cat > go.mod <<'EOF'
module latemfix
go 1.24
require github.com/Abyssinia-Labs/latem v0.0.0
replace github.com/Abyssinia-Labs/latem => /path/to/latem
EOF
$ # main.go: copy `frame`, `helloFrame`, `updateFrame`, `claimRequest`, `encode`,
$ # `decode`, `validate` verbatim from internal/broker/remote/wire.go, plus
$ # `decodeAny` from helpers_test.go. Add a `gen` mode that emits the corpus and
$ # a `check` mode that decodes stdin line by line and prints a verdict per line.
$ go run . gen  > frames.jsonl                    # what the agent emits
$ go run . check < server-frames.jsonl           # what a server may send back
```

**This section describes a cross-check that no longer runs here.** It was built
when the control plane lived in this repository: frames from each side were fed
through the other's decoder, and that caught real encoding mistakes in both.
The hosted layer is now a separate repository, so nothing in this tree exercises
the far end of the wire.

What remains on this side is the strictness of `protocol.Command.UnmarshalJSON`
— a closed command set, unknown fields refused at every level — which stops a
malformed or hostile frame being *accepted*, but says nothing about whether the
frames this agent *emits* are the ones a server expects.

Restoring the check means committing the generated corpus here and replaying it
in `test/integration`, so a change to `wire.go` fails a test in this repository
rather than surfacing as a decode error in another one. That belongs to WS-16
and is recorded with the build plan.
