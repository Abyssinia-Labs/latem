# Identity tokens: deploying with no stored key

> **Status, 2026-12-15: run against Google (LAT-49).** The agent's side
> (A121, LAT-47), the issuer and its checks in latem-cloud (LAT-45, LAT-46)
> and the Play path (LAT-48) are live at `token.latem.dev`. Tsedal's staging
> Android build uploads to Play's internal track with no key, through this
> page's §5 setup, and its `play-access.yml` opens and deletes a Play edit the
> same way in a second, to check the trust after changing either side. That
> run confirmed the refusals in §11's last table, `--no-disabled`, and the
> laptop path in §7. Steps still marked *(unverified)* were not exercised:
> the tsedal project already had its APIs on, it has no organization policy,
> and Latem refuses a job with no environment before Google sees it.

A workflow job that declares `id-token: write` can ask latem-cloud for a
short-lived OIDC token that says which job it is. A provider that trusts the
issuer trades that token for its own short-lived credential, so the
repository stores no key for that provider. Google Cloud's Workload Identity
Federation is the first such provider, and it is how a job uploads to Google
Play with no service account key. An independent broker can verify the same
token the same way ([§10](#10-an-independent-verifier)).

---

## Table of contents

- [1. What a job gets](#1-what-a-job-gets)
- [2. The claims](#2-the-claims)
- [3. What is not supported](#3-what-is-not-supported)
- [4. The machine](#4-the-machine)
- [5. Google Workload Identity Federation](#5-google-workload-identity-federation)
- [6. The repository's allowlist](#6-the-repositorys-allowlist)
- [7. A minimal workflow](#7-a-minimal-workflow)
- [8. Keeping the credentials file out of artifacts](#8-keeping-the-credentials-file-out-of-artifacts)
- [9. Rotation and revocation](#9-rotation-and-revocation)
- [10. An independent verifier](#10-an-independent-verifier)
- [11. Denials](#11-denials)

---

## 1. What a job gets

The token is a compact JWS, signed RS256 by the issuer at
**`https://token.latem.dev`**, with a `kid` naming the key. It is good for
**300 seconds** and names **exactly one audience**, the verifier it is for. A
job asks again for each use; latem-cloud issues at most 20 to one job.

The job asks the way a GitHub-hosted job asks GitHub, so existing actions work
unchanged. For a job that may have one, the agent sets:

| Variable | What it is |
|---|---|
| `ACTIONS_ID_TOKEN_REQUEST_URL` | `http://127.0.0.1:<port>/id-token?api-version=1`, the agent's loopback endpoint. An action appends `&audience=<aud>` |
| `ACTIONS_ID_TOKEN_REQUEST_TOKEN` | A 256-bit secret for this job alone, sent as `Authorization: Bearer <secret>` |

The endpoint answers `200 {"value": "<jwt>"}`; `401` for a secret it does not
know, as after the job ends; `403 {"message": …}` with an `E_ID_TOKEN_*` code
([§11](#11-denials)); and `503` when the control plane cannot be reached,
which `@actions/core` retries.

Behind it, the agent asks latem-cloud over the connection it already has
(protocol 2.11, `id_token` frame, RUNNER_SPEC A121). Nothing listens beyond
loopback. Every claim comes from latem-cloud's record of the run, never from
the machine; the job chooses only the audience. The agent registers the
secret, and each token it hands over, with the job's log redactor before the
job sees them.

What a verifier is trusting, in one sentence: latem-cloud dispatched this job,
from this repository at this ref and commit, to a machine of this tenant, the
job declared `id-token: write`, and it was running when the token was signed.
It is not trusting the machine's software: whoever controls a machine can get
a token for any job running on it, as with a GitHub self-hosted runner. So a
trust policy pins the tenant, the repository's numeric id, the ref and the
environment, and an environment that deploys should require approval.

## 2. The claims

The set is fixed, and adding one is a spec change. Names follow GitHub's
issuer where the meaning is the same, so a policy written for one reads the
other. **Ids, `run_attempt` and `run_number` are strings**, as GitHub gives
them.

| Claim | Example | Meaning |
|---|---|---|
| `iss` | `https://token.latem.dev` | The issuer. Permanent: trust policies name it |
| `aud` | `https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/latem/providers/latem` | The one audience the job asked for, after the allowlist check ([§6](#6-the-repositorys-allowlist)). Always a single string |
| `sub` | `repo:acme/app:environment:staging` | `repo:<repository>:environment:<name>` when the job names an environment, else `repo:<repository>:ref:<ref>`. Never truncated, so it can exceed Google's 127-byte limit on `google.subject`: map that from the ids instead ([§5](#5-google-workload-identity-federation)) |
| `iat`, `nbf` | `1797292800` | When it was signed. `nbf` equals `iat` |
| `exp` | `1797293100` | `iat` + 300 |
| `jti` | `idt_8k2…` | Unique per token. A broker keeps it until `exp` to refuse a replay |
| `tenant_id` | `org_…` or `user_…` | The workspace that owns the run |
| `repository` | `acme/app` | Owner and name. Pin `repository_id` instead |
| `repository_owner` | `acme` | |
| `repository_id` | `"812345678"` | GitHub's numeric id. A renamed or re-created repository keeps or loses it, never inherits it |
| `repository_owner_id` | `"1234567"` | GitHub's numeric id of the owner |
| `workflow` | `.github/workflows/play.yml` | The workflow file |
| `workflow_ref` | `acme/app/.github/workflows/play.yml@refs/heads/main` | `<repository>/<workflow>@<ref>` |
| `ref` | `refs/heads/main` | The ref the run is for |
| `ref_type` | `branch` | `branch` or `tag`; no other ref gets a token |
| `sha` | `9f2c…` | The commit latem-cloud resolved at dispatch |
| `event_name` | `workflow_dispatch` | The event that started the run |
| `environment` | `staging` | The job's `environment:`. **Absent** when it names none |
| `job` | `play-internal` | The job's key in the workflow |
| `run_id` | `wr_…` | The workflow run |
| `run_attempt` | `"1"` | The attempt of the workflow run |
| `run_number` | `"42"` | The workflow run's number |
| `job_run_id` | `jr_…` | This job, in this attempt |
| `latem_run_id` | `r_…` | The run id the machine knows the job by |
| `machine_id` | `m_…` | The machine it ran on. A policy may pin a build machine |
| `started_by` | `octocat` | The GitHub login that started the run, when there is one |

The discovery document lists the same names in `claims_supported`:

```console
$ curl -s https://token.latem.dev/.well-known/openid-configuration | jq .
$ curl -s https://token.latem.dev/.well-known/jwks | jq -r '.keys[].kid'
```

To see one job's real claims while you write a policy, run this as a step of
that job once (the audience must already be on the allowlist). It prints the
claims, never the token:

```yaml
- name: Show this job's identity token claims
  run: |
    curl -fsS -H "Authorization: Bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
      "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=https://iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/latem/providers/latem" \
      | python3 -c 'import base64,json,sys; p=json.load(sys.stdin)["value"].split(".")[1]; print(json.dumps(json.loads(base64.urlsafe_b64decode(p+"="*(-len(p)%4))),indent=2))'
```

## 3. What is not supported

A job that asks and may not gets neither variable and a line in its log saying
why, so an action that needs one fails on its own terms.

- **Container jobs.** Only a job on the native executor reaches the agent's
  loopback; a docker job's `127.0.0.1` is the container's. Run the deploying
  job on a native runner.
- **`.latem/jobs.yaml` jobs.** They have no workflow job record and no
  `permissions:` block, so there is nothing to vouch for. Deploy from a GitHub
  workflow.
- **`latem try`.** A trial has no run on the control plane, and is told so.
- **Pull-request jobs, including same-repository ones.** A fork's pull request
  never gets one. A same-repository pull request is built at
  `refs/pull/<n>/merge`, which is neither a branch nor a tag, and is refused
  with `E_ID_TOKEN_FORK` until the claim set has a pull-request form. Deploy
  from a branch or a tag.
- **A control plane older than protocol 2.11**, which cannot answer: the
  endpoint returns 503.

## 4. The machine

The deploying job runs on a **native** runner, and its actions run as the
agent's user. Three things in `config.toml` follow from that:

```toml
[actions]
allowed = ["google-github-actions/auth"]
# A remote action on the native executor runs with everything the agent's user
# can reach. Identity tokens reach native jobs only, so this is the price.
allow_unisolated = true
# require_pinned stays true (the default): pin the action to a commit.
```

`latem workflows check` names each of these for a workflow that needs it,
with the line to add. `uses: actions/checkout` is a step latem performs, so it
needs no entry.

## 5. Google Workload Identity Federation

The job's token is presented to a workload identity pool that trusts the
issuer. The federated identity impersonates a service account that has **no
key**, and Play Console knows that service account by its address. The
organization policy `iam.disableServiceAccountKeyCreation` can stay on.

```text
job ── token (aud https://iam.googleapis.com/…/providers/latem) ──▶ Google STS
     ◀─ federated token ── (pool trusts token.latem.dev, condition admits job)
job ── federated token ──▶ IAM Credentials: act as play-uploader@ (workloadIdentityUser)
     ◀─ play-uploader@'s access token, scope androidpublisher
job ── access token ──▶ Play Developer API (play-uploader@ invited in Play Console)
```

Values used below: `PROJECT` is the Cloud project's id and `NUMBER` its
number; `REPO_ID` is `gh api repos/OWNER/NAME --jq .id`; `TENANT` is the
`tenant_id` from [§2](#2-the-claims).

```console
$ gcloud projects describe PROJECT --format='value(projectNumber)'
$ gh api repos/OWNER/NAME --jq .id
```

**APIs.** *(unverified: the exact set a fresh project needs)*

```bash
gcloud services enable iam.googleapis.com iamcredentials.googleapis.com \
  sts.googleapis.com androidpublisher.googleapis.com --project=PROJECT
```

**The pool, and the provider that trusts the issuer.**

```bash
gcloud iam workload-identity-pools create latem \
  --project=PROJECT --location=global --display-name="Latem jobs"

gcloud iam workload-identity-pools providers create-oidc latem \
  --project=PROJECT --location=global --workload-identity-pool=latem \
  --issuer-uri=https://token.latem.dev \
  --attribute-mapping="google.subject=assertion.repository_id+':'+assertion.job_run_id,attribute.tenant_id=assertion.tenant_id,attribute.repository_id=assertion.repository_id,attribute.ref=assertion.ref,attribute.environment=assertion.environment" \
  --attribute-condition="assertion.tenant_id=='TENANT' && assertion.repository_id=='REPO_ID' && assertion.ref=='refs/heads/main' && assertion.environment=='staging'"
```

- **`google.subject`** is what Cloud Audit Logs name the caller by, and is
  limited to 127 bytes. `sub` can be longer (an owner and name run to 140
  characters), so the subject is the repository's id and the job's
  `job_run_id`, which always fit and name one job.
- **The other mappings** are what a binding can name
  (`attribute.repository_id` below) and what audit logs show.
- **The condition** is the trust policy. It pins the tenant, the repository by
  id, `refs/heads/main`, and the environment `staging`. A job with no
  environment has no `environment` claim, so the condition cannot be met and
  it is refused, which is the intent here *(unverified: that Google reports a
  missing claim as a refusal rather than an error, both in the condition and
  in the `attribute.environment` mapping, which then has no value to map)*. Widen it on purpose, not
  by leaving a claim out: a condition without `tenant_id` and `repository_id`
  admits every Latem job anywhere.
- **No `--allowed-audiences`.** Google then accepts the provider's own
  name, `https://iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/latem/providers/latem`,
  which is the audience `google-github-actions/auth` asks for by default.
- An organization that restricts which issuers a pool may trust
  (`constraints/iam.workloadIdentityPoolProviders`) has to allow
  `https://token.latem.dev` first *(unverified)*.

**The service account, with no key, and who may act as it.**

```bash
gcloud iam service-accounts create play-uploader \
  --project=PROJECT --display-name="Play uploads from Latem jobs (keyless)"

gcloud iam service-accounts add-iam-policy-binding \
  play-uploader@PROJECT.iam.gserviceaccount.com \
  --project=PROJECT --role=roles/iam.workloadIdentityUser \
  --member="principalSet://iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/latem/attribute.repository_id/REPO_ID"
```

The binding names the repository by id, so another repository admitted by a
wider condition still cannot act as this service account.

**Play Console.** Users and permissions → Invite new users → the service
account's address, with release rights on the one app, exactly as for a keyed
account ([`android.md` §2](android.md#2-the-play-service-account)). The
service account needs no role in the Cloud project for Play.

**The proof that no key exists**, for LAT-49 and for anyone auditing:

```console
$ gcloud iam service-accounts keys list --iam-account=play-uploader@PROJECT.iam.gserviceaccount.com --managed-by=user
Listed 0 items.
```

## 6. The repository's allowlist

latem-cloud signs a token only for an audience on the repository's list.
Adding one is the explicit act that lets the repository's jobs reach a
provider; a workflow file alone cannot.

In latem-cloud: the repository's page → **Identity tokens** → Audience, and
optionally Environments. A workspace admin can edit it. For the setup above:

| Audience | Environments |
|---|---|
| `https://iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/latem/providers/latem` | `staging` |

**Use the `https://` form.** It is what `google-github-actions/auth@v2` asks
for unless its `audience` input says otherwise, and the match is exact: the
`//iam.googleapis.com/…` form, which is how STS names the provider, is a
different string, and a job asking for one would be refused
`E_ID_TOKEN_AUDIENCE` for the other.

An entry with no environments allows any environment, or none. Removing an
entry stops new tokens for it at once ([§9](#9-rotation-and-revocation)).

## 7. A minimal workflow

```yaml
name: Play internal
on: workflow_dispatch
jobs:
  play-internal:
    runs-on: [self-hosted, macos]
    environment: staging
    permissions:
      contents: read
      id-token: write
    steps:
      - uses: actions/checkout@v4
      - id: auth
        uses: google-github-actions/auth@c200f3691d83b41bf9bbd8638997a462592937ed # v2.1.13
        with:
          workload_identity_provider: projects/NUMBER/locations/global/workloadIdentityPools/latem/providers/latem
          service_account: play-uploader@PROJECT.iam.gserviceaccount.com
      - run: ci/android/build.sh internal
        env:
          ANDROID_KEYSTORE_B64: ${{ secrets.ANDROID_KEYSTORE_B64 }}
          ANDROID_KEYSTORE_PASSWORD: ${{ secrets.ANDROID_KEYSTORE_PASSWORD }}
          ANDROID_KEY_ALIAS: ${{ secrets.ANDROID_KEY_ALIAS }}
          ANDROID_KEY_PASSWORD: ${{ secrets.ANDROID_KEY_PASSWORD }}
      - run: latem store check --app . --package com.example.app --platform android --track internal --env staging
```

[`examples/android-native/.github/workflows/play-internal.yml`](../examples/android-native/.github/workflows/play-internal.yml)
is the same job with its reasons written in. What each step does:

- **The auth step** asks the agent for a token for
  `https://iam.googleapis.com/<provider>`, trades it at STS once to prove the
  setup, and writes `gha-creds-<random>.json` into the workspace. That file
  holds no key and no token: it names the agent's URL, the job's request
  secret, the provider and the service account. It exports
  `GOOGLE_APPLICATION_CREDENTIALS` naming it, and its post step deletes it.
  It must come after the checkout, which would delete it.
- **`build.sh`** uploads with `fastlane supply --json_key
  "$GOOGLE_APPLICATION_CREDENTIALS"`. fastlane 2.237.0 reads an
  `external_account` file through googleauth, which asks the agent for a fresh
  token, trades it, and acts as the service account with the
  `androidpublisher` scope. The script refuses to run with
  `PLAY_SERVICE_ACCOUNT_JSON` set beside that file (`ci/lib/play-auth.sh`): a job that deploys keyless must not
  hold the key it is retiring, and with both, which one uploaded would be a
  guess.
- **`latem store check`** reads the internal track with the same file, through
  Google's STS and IAM Credentials, and never opens an edit. It fails if a key
  is still stored for the repository. Each failure names the link that broke:
  the agent's denial code, STS's refusal, or the missing impersonation
  binding. `--env staging` makes it read the keystore's secrets the way the
  job's `${{ secrets.* }}` do, environment first.

**With an access token instead.** `token_format: access_token` makes the auth
step do the whole trade and output the service account's token. The Play API
needs its scope, which is not the action's default:

```yaml
      - id: auth
        uses: google-github-actions/auth@c200f3691d83b41bf9bbd8638997a462592937ed # v2.1.13
        with:
          workload_identity_provider: projects/NUMBER/locations/global/workloadIdentityPools/latem/providers/latem
          service_account: play-uploader@PROJECT.iam.gserviceaccount.com
          token_format: access_token
          access_token_scopes: https://www.googleapis.com/auth/androidpublisher
      - run: latem store check --app . --package com.example.app --platform android --track internal --env staging
        env:
          GOOGLE_OAUTH_ACCESS_TOKEN: ${{ steps.auth.outputs.access_token }}
```

`latem store check` takes `GOOGLE_OAUTH_ACCESS_TOKEN` over the credentials
file when both are there. The token lives an hour; the file lasts the job.
fastlane does not read the variable, so the upload keeps using the file.

**From your own machine**, with no key, a person allowed to act as the service
account (`roles/iam.serviceAccountTokenCreator` on it) can check the track.
`gcloud auth print-access-token` takes no scope, and its token is for
`cloud-platform`, which Play refuses, so ask IAM Credentials for a Play token
directly, with your own login as the bearer:

```bash
SA=play-uploader@PROJECT.iam.gserviceaccount.com
GOOGLE_OAUTH_ACCESS_TOKEN="$(curl -sf -X POST \
  -H "Authorization: Bearer $(gcloud auth print-access-token)" \
  -H "Content-Type: application/json" \
  -d '{"scope":["https://www.googleapis.com/auth/androidpublisher"],"lifetime":"600s"}' \
  "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/$SA:generateAccessToken" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["accessToken"])')" \
  latem store check --repo OWNER/NAME --package com.example.app --platform android
```

The request and its `accessToken` answer are as Google's reference for
[`generateAccessToken`][gat] gives them; `gcloud auth print-access-token` has
only `--lifetime` ([reference][pat]). Run against Tsedal's project, the token
opened an edit and read the internal track. Owning the project is not enough:
without Token Creator on the service account itself, IAM Credentials answers
`403 IAM_PERMISSION_DENIED` for `iam.serviceAccounts.getAccessToken`, and a
new grant took about two minutes to apply.

[gat]: https://cloud.google.com/iam/docs/reference/credentials/rest/v1/projects.serviceAccounts/generateAccessToken
[pat]: https://cloud.google.com/sdk/gcloud/reference/auth/print-access-token

## 8. Keeping the credentials file out of artifacts

The auth step's file is in the workspace until its post step runs at the end
of the job, and it holds the job's request secret: with it, anything on the
machine can ask for this job's tokens while the job runs. So:

- **Upload named outputs, never the workspace.** `path: build/app.aab`, not
  `path: .` or `**/*.json`.
- **Do not copy it.** Point tools at `$GOOGLE_APPLICATION_CREDENTIALS` where it
  is, as `build.sh` does.
- **Do not turn off cleanup.** Leave `cleanup_credentials` at its default.

The agent also refuses an artifact that contains the job's request secret or
any token it was given, naming the file, and masks both in the job's log.
That is the backstop, not the plan.

## 9. Rotation and revocation

**The issuer's keys** rotate every 90 days, with a `next` key published a day
before it signs, and an emergency path for a leaked key. Both are latem-cloud's
runbook: [`docs/oidc-keys.md`][keys]. A verifier needs nothing for a routine
rotation, beyond fetching the JWKS when it sees a new `kid`, which `jose` does
([§10](#10-an-independent-verifier)). A removed key is a different matter: a
verifier keeps trusting it until its cached JWKS expires, so cache it no longer
than the issuer's `max-age=300`.

**Stopping tokens at latem-cloud.**

| To stop | Do | Effect |
|---|---|---|
| One provider for one repository | Remove its audience under Identity tokens | New tokens refused at once (`E_ID_TOKEN_AUDIENCE`) |
| Everything | `OIDC_ISSUANCE=off` on the Convex deployment | Every request refused `E_ID_TOKEN_DISABLED`, and audited |
| Tokens signed by a leaked key | The emergency rotation in [`docs/oidc-keys.md`][keys] | Verifiers refuse its `kid` at their next JWKS fetch: within about five minutes at one that honours the issuer's `max-age=300`, as §10's does. Google's cache time is not documented *(unverified)* |

**Stopping it at Google.** A token already traded is a Google credential, and
latem-cloud cannot recall it. To cut off the pool:

```bash
# Stop every exchange through the provider.
gcloud iam workload-identity-pools providers update-oidc latem \
  --project=PROJECT --location=global --workload-identity-pool=latem \
  --disabled

# Or stop this repository acting as the service account.
gcloud iam service-accounts remove-iam-policy-binding \
  play-uploader@PROJECT.iam.gserviceaccount.com \
  --project=PROJECT --role=roles/iam.workloadIdentityUser \
  --member="principalSet://iam.googleapis.com/projects/NUMBER/locations/global/workloadIdentityPools/latem/attribute.repository_id/REPO_ID"
```

There is no `providers disable` command: `--disabled` on
[`update-oidc`][upd] is how, and Google's page says a disabled provider
exchanges nothing while tokens it already gave out keep working. The same
command with `--no-disabled` turns it back on. Both took effect by the next
job: a disabled provider's exchange fails at STS with `invalid_target`. A service account access token already issued lives
until it expires, an hour at most; Play Console → Users and permissions can
remove the service account outright.

[upd]: https://cloud.google.com/sdk/gcloud/reference/iam/workload-identity-pools/providers/update-oidc

**A leaked identity token** is good for at most five minutes, only for its one
audience, and only where that audience's condition admits it.

**Audit.** Every grant and denial is a row on the run's page in latem-cloud:
the audience, the decision or its code, `jti` and expiry, never a token. The
job's own log has one line per request. Google's side is in Cloud Audit Logs
under the `google.subject` above.

## 10. An independent verifier

A broker that is not Google, such as LAT-43's Apple broker, gets nothing
Google does not: discovery, the JWKS and the claims. It needs its own
audience on the repository's allowlist, so a token minted for Google fails
its `aud` check and the reverse. In TypeScript with [`jose`](https://github.com/panva/jose):

```ts
import { createRemoteJWKSet, jwtVerify, type JWTPayload } from "jose";

const ISSUER = "https://token.latem.dev";
// This broker's own audience, as it is on the repository's allowlist.
const AUDIENCE = "https://broker.example/testflight";

// Discovery alone: the issuer says where its keys are. jose fetches the
// JWKS when it meets a kid it has not seen, so a rotation needs nothing here.
// jose keeps a JWKS ten minutes by default and ignores Cache-Control; the
// issuer's is max-age=300, so a removed key stops verifying within five.
const discovery = await (await fetch(`${ISSUER}/.well-known/openid-configuration`)).json();
if (discovery.issuer !== ISSUER) throw new Error(`discovery names issuer ${discovery.issuer}`);
const jwks = createRemoteJWKSet(new URL(discovery.jwks_uri), { cacheMaxAge: 300_000 });

// What this broker trusts. Ids, not names: a repository can be renamed or
// re-created, and its id cannot follow.
const POLICY: Record<string, string> = {
  tenant_id: "org_…",
  repository_id: "812345678",
  ref: "refs/heads/main",
  environment: "testflight",
};

// jti → exp. A token is good for one use here.
const used = new Map<string, number>();

export async function verifyLatemToken(token: string): Promise<JWTPayload> {
  const { payload } = await jwtVerify(token, jwks, {
    issuer: ISSUER,
    audience: AUDIENCE,
    algorithms: ["RS256"],
    clockTolerance: 60,
    requiredClaims: ["jti", "nbf", "exp", "tenant_id", "repository_id", "ref", "job_run_id"],
  });
  for (const [claim, want] of Object.entries(POLICY)) {
    if (payload[claim] !== want) throw new Error(`${claim} is ${String(payload[claim])}, want ${want}`);
  }

  // Bind the request to a run that is still going: a five-minute token alone
  // shows only that it was going when the token was signed.
  const live = await fetch(`${ISSUER}/introspect`, { method: "POST", body: token });
  if (!live.ok || (await live.json()).active !== true) throw new Error("the job that asked has ended");

  const now = Math.floor(Date.now() / 1000);
  for (const [jti, exp] of used) if (exp + 60 < now) used.delete(jti);
  if (used.has(payload.jti!)) throw new Error(`token ${payload.jti} was used already`);
  used.set(payload.jti!, payload.exp!);
  return payload;
}
```

This code type-checks under `tsc --strict`, and was run with `jose` 6.3.1
under Bun against a local issuer serving discovery, a JWKS and `/introspect`
(its `ISSUER` pointed there): it accepted a fresh token, and refused a replay,
one for Google's audience, an expired one, one from another repository, one
with no environment, one whose run had ended, and a forged signature. It has
not met `token.latem.dev`.

`POST /introspect` takes the token as the body, or as `token=` in a form, and
answers `{"active": true}` only while the token is unexpired and its run is
still running; it never returns the token or its claims. A broker that keeps
`used` in memory forgets it on restart; one with more than one instance keeps
it where they all read.

## 11. Denials

Each request is checked in this order, and the first failure is the answer:
the agent's own checks, then latem-cloud's, in the order its
`convex/lib/idTokens.ts` makes them. The agent answers the step
`403 {"message": "<code>: …"}` (`401` for the first). RUNNER_SPEC §21 is the
reference.

| Code | Why | Fix |
|---|---|---|
| `E_ID_TOKEN_UNKNOWN_JOB` | No running job made the request: an unknown secret, or the job ended | Ask from a step of the running job |
| `E_ID_TOKEN_AUDIENCE` (malformed) | No audience, more than one, or one that is not 1 to 256 printable ASCII characters | Ask with `&audience=` and the verifier's audience |
| `E_ID_TOKEN_UNSUPPORTED` | Not a control-plane workflow job, or not native | [§3](#3-what-is-not-supported) |
| `E_ID_TOKEN_DISABLED` | Issuance is off, or no key can sign | latem-cloud's operator: [`docs/oidc-keys.md`][keys] |
| `E_ID_TOKEN_MACHINE` | The machine's token is invalid or revoked | `latem doctor` |
| `E_ID_TOKEN_NOT_RUNNING` | The run is not running on this machine | Ask while the job runs |
| `E_ID_TOKEN_NOT_WORKFLOW` | Not the current attempt of a workflow job | Re-run the workflow |
| `E_ID_TOKEN_TENANT` | The GitHub App installation is missing, or another workspace's | Reinstall the App for this workspace |
| `E_ID_TOKEN_PERMISSION` | The job lacks `id-token: write` | Add it under the job's `permissions:` |
| `E_ID_TOKEN_FORK` | A pull request, or a ref that is neither a branch nor a tag | [§3](#3-what-is-not-supported) |
| `E_ID_TOKEN_ENVIRONMENT` | The environment's rules do not allow the ref, or approval is missing | Approve the job, or deploy from an allowed ref |
| `E_ID_TOKEN_AUDIENCE` (not allowed) | The audience is not on the repository's allowlist for the job's environment | [§6](#6-the-repositorys-allowlist); the message says which |
| `E_ID_TOKEN_LIMIT` | The job has had 20 tokens | Ask once per use, not in a loop |

**Past Latem, at Google.** A token Latem gave out can still be refused. These
are the answers seen in LAT-49's run; the auth step prints them.

| What | Google's answer |
|---|---|
| The provider's condition is not met: another ref, environment or repository | STS `unauthorized_client`: the credential is rejected by the attribute condition |
| The provider is disabled, deleted or misnamed | STS `invalid_target`: the target service indicated by the audience is invalid |
| An access token with only `cloud-platform` (the action's default) | Play `403` on the first call. Ask for `androidpublisher` in `access_token_scopes` |
| A person without Token Creator on the service account, from a laptop | IAM Credentials `403 IAM_PERMISSION_DENIED`, `iam.serviceAccounts.getAccessToken` |

---

## See also

- [`android.md` §2](android.md#2-the-play-service-account): the Play service
  account, keyless first.
- [`RUNNER_SPEC.md`](RUNNER_SPEC.md) A121 and [`PROTOCOL.md`](PROTOCOL.md)
  §4.10: the wire.
- [latem-cloud `docs/oidc-keys.md`][keys]: the issuer's keys.
- [LAT-42's design](https://claude.ai/artifact/UkY6mN1pPcTLASq4Z24qDK).

[keys]: https://github.com/Abyssinia-Labs/latem-cloud/blob/main/docs/oidc-keys.md
