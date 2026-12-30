# Cutting a release

The pipeline is [`.github/workflows/release.yml`](../.github/workflows/release.yml).
This document is the part of it that a person does.

RUNNER_SPEC [§25](./RUNNER_SPEC.md#m7--operational-polish) owns the milestone,
[§20](./RUNNER_SPEC.md#20-health-heartbeat-self-update) owns what a release has
to be for self-update to trust it, and amendment A41 records why each of those
requirements exists.

---

## 1. What a release is

Three kinds of file, and their names are a contract rather than a convention —
`install.sh` builds them in POSIX sh and `internal/selfupdate` builds them in
Go, and `test/scripts/install_test.go` fails if the two ever disagree.

```
latem_<version>_<os>_<arch>.tar.gz      the binary at the archive root, plus LICENSE and README.md
latem_<version>_checksums.txt           sha256 of every archive above
latem_<version>_checksums.txt.minisig   a minisign signature over that manifest
```

`<version>` has no leading `v`; the tag does. The difference is load-bearing:
`install.sh` strips it with `${VERSION#v}` and `selfupdate.AssetName` takes the
stripped form, so an asset published with the `v` in its name is an asset
nothing can find.

Four platforms: `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`.

**One signature, over the manifest, not over the binaries.** That is what keeps
the release feed out of the trust boundary: the feed supplies a version string,
and everything that reaches a machine's disk is covered by a signature from a
key compiled into the binary already running there. §20 has the full chain.

---

## 2. The signing key — done

**This repository's releases are signed by key `D73938C642AD64D3`**, generated
2026-09-18. Its public half is committed in the two places that need it and its
secret half is the `MINISIGN_SECRET_KEY` Actions secret, so §3 and §4 work as
written and nothing below is owed.

The procedure is kept because it is what a rotation needs, and what anyone
forking this repository needs. Two minutes.

Generate a password-less keypair, on a machine you trust, not in CI:

```bash
minisign -G -p latem.pub -s latem.key -W
```

`-W` means no password, and that is deliberate rather than lazy: the secret key
is going into a GitHub Actions secret, and a password stored in the same secret
store as the key it protects adds a step and no security. (If you would rather
have one, drop `-W` and set `MINISIGN_PASSWORD` too; the workflow handles both.)

Then three places, all of which must agree:

1. **`internal/selfupdate/trusted.pub`** — replace the placeholder comment with
   the two lines of `latem.pub`. This is what every agent embeds and verifies
   its own updates against, and populating it is what makes
   `agent.auto_update = true` a config the loader accepts.
2. **`PUBKEY` in [`install.sh`](../install.sh)** — the single base64 line from
   `latem.pub` (the second line, not the comment). `install.sh` is POSIX sh and
   cannot read the embedded copy, so this is a second copy by necessity; the
   test named above is what keeps it honest.

   **The key itself, not a path to the key file.** The obvious move is to point
   `PUBKEY` at `internal/selfupdate/trusted.pub`, and it fails twice: this
   script is fetched with `curl` and piped into `sh`, so there is no checkout on
   the machine running it, and `minisign -P` takes base64 key material while the
   file form is `-p`. The key-agreement test catches it either way.
3. **The `MINISIGN_SECRET_KEY` Actions secret** — the whole contents of
   `latem.key`.

```bash
gh secret set MINISIGN_SECRET_KEY < latem.key
```

Commit the two public copies. Keep `latem.key` somewhere you will still have it
in two years — losing it does not break installed agents, but it does mean
every future release is signed by a key they do not trust, and the only way out
is a new release that nobody with `auto_update` can reach automatically.

**Do not commit `latem.key`.** `.gitignore` covers that name and the two other
spellings minisign suggests, because the cost of the miss is not recoverable by
a later commit — anything that reaches a published repository is disclosed, and
the only remedy for a leaked signing key is a rotation that strands every agent
carrying the old one. The `.pub` halves are deliberately *not* ignored: that key
belongs in the tree.

### Rotating it

Publish a release signed by the old key whose `trusted.pub` and `PUBKEY` carry
the new one, then sign everything afterwards with the new key. Agents update to
that release using the key they already trust, and arrive carrying the next
one. Skipping that step strands every machine on the last release its key can
verify.

The Homebrew tap pins a copy too, `latem.pub` in
[`Abyssinia-Labs/homebrew-tap`](https://github.com/Abyssinia-Labs/homebrew-tap),
and verifies each release's checksums with it before it writes a formula. Update
it with the release that carries the new key, or the tap stops at the last
release the old one signed (RUNNER_SPEC A78).

### The Homebrew tap's token

`tap`, the last job, starts the tap's `bump.yml` for the release it just
published, so Homebrew has it in minutes rather than at the tap's next hourly
check, which GitHub runs late on a quiet repository. It needs the
`HOMEBREW_TAP_TOKEN` Actions secret: a fine-grained token whose only
repository is `Abyssinia-Labs/homebrew-tap`, with **Actions: read and write**
and nothing else.

```bash
gh secret set HOMEBREW_TAP_TOKEN --repo Abyssinia-Labs/latem
```

Without it the job warns and passes, and the tap picks the release up on its
own schedule. The token can only start the tap's workflows; what they write is
still checked against `latem.pub` there. When it expires, `tap` fails while the
release stays published: renew it, and run the bump by hand for that release:

```bash
gh workflow run bump.yml -R Abyssinia-Labs/homebrew-tap -f version=v0.1.0
```

---

## 3. Rehearsing, before there is anything to lose

`workflow_dispatch` builds all four targets, writes the manifest, has the
result run on a real Mac and a real Linux box, and publishes and signs nothing.
It needs no secrets, so it works before §2 has been done.

```bash
gh workflow run release.yml
```

The Mac's half is a workflow of its own, and GitHub does not tell latem that
you started this one by hand. Start `release-mac.yml` on `main` too, in latem.
Without it, the rehearsal waits ten minutes and then asks GitHub for a Mac,
which is how to rehearse that path.

Watch it, and read the Mac test's output rather than only its colour: it is
the only thing in the pipeline that proves a cross-compiled `darwin/arm64`
binary executes on macOS at all.

### The Mac that tests it

GitHub's Linux machines are always there and its Macs are not: on 29 December
2026 a release waited fifteen minutes for one and was cancelled, twice. So the
Mac test runs on a Mac of ours, through latem, and GitHub's is the fallback.

Two machines that never meet have to agree on one file. `release-mac.yml`
builds the tag's commit with the script `release.yml` builds with, runs the
result, and posts a check on the commit, `release test <version>`, whose title
is the sha256 of what it ran. `release.yml`'s `mac` job compares that with the
file about to be signed. A Mac that says no, or that built other bytes, stops
the release. Silence for ten minutes does not: `mac-github` runs the same test
on GitHub's Mac.

It is set up once, on a Mac that runs latem:

```bash
latem repo add Abyssinia-Labs/latem --allowed-refs 'main,refs/tags/v*'
latem vars set --repo latem LATEM true
```

Then turn on `release-mac.yml`, and only that one, for the repository in latem.

**Give `--allowed-refs` as it is above.** Without it `latem repo add` also
admits `refs/pull/*/merge` and `refs/pull/*/head`, and this is a public repository whose job runs
natively, as you. With it the machine refuses a pull request's code itself,
whatever a workflow is changed to say. A tag is something only a maintainer
can push.

---

## 4. Cutting one

If this release changes behaviour somebody relies on, **write the note first**,
at `docs/release-notes/<tag>.md`, and commit it before the tag:

```bash
$EDITOR docs/release-notes/v0.1.1.md
```

`publish` prepends that file to the notes when it exists, ahead of the install
and verification block, and its absence is not an error — most releases do not
need one. The block below it is identical every release and `--generate-notes`
adds a commit list; neither says what changed or why it matters. Say plainly
whether an operator on the previous version is affected and what they have to do
about it, because that is the sentence they came to the page for.

```bash
git tag -a v0.1.0 -m "v0.1.0"
git push origin v0.1.0
```

The tag must be `vMAJOR.MINOR.PATCH`, optionally with a `-prerelease` suffix.
The workflow refuses anything else before it builds, because §20's version
comparison refuses it too — and a release no agent can parse is one that fails
days later, in a log nobody is reading, rather than here where somebody is
watching.

What then runs, in order, with each stage gating the next:

| Job | What it is for |
|---|---|
| `gate` | `make check`'s four parts — build, vet, `test -race`, lint — against the exact tree being shipped. A tag can be pushed at any commit, including one that never passed `ci.yml` |
| `build` | Four targets from one Linux runner, with `scripts/release/build.sh`: `-trimpath`, `-s -w`, `-X main.version=<tag>`, and go.mod's `toolchain`, so another machine gets the same bytes; archives; the sha256 manifest, verified with `sha256sum -c` on the spot |
| `smoke` | Unpacks the artefact on a real Linux box and runs `version --short`, `init` and `doctor`. It reads the platform off `uname` and prints which archive it opened. `version --short` is not a formality — self-update runs exactly that on a downloaded binary and refuses the release if the answer disagrees |
| `mac` | Waits up to ten minutes for a Mac of ours to have run the same test (§3), and compares the sha256 it tested with this release's `darwin/arm64` binary. A no, or another sha256, stops the release |
| `mac-github` | Only when no Mac of ours answered: the smoke test on GitHub's Mac |
| `sign` | minisign over the manifest, then **verification against the committed `trusted.pub`**. That check is what catches an Actions secret holding a key no binary in the release trusts, which is otherwise discovered by an agent, silently, a day later |
| `publish` | `gh release create` with all six assets and notes |
| `tap` | Starts the Homebrew tap's `bump.yml` for this release, so brew has it in minutes. Skipped for a prerelease, and a warning without `HOMEBREW_TAP_TOKEN` (§2) |

### Approving it

`sign` uses the `release` environment, which holds the signing key and waits for
its reviewer. About ten minutes after the tag, the run stops there and says
"waiting". Open it under Actions, choose "Review deployments", tick `release` and
approve. Signing, publishing and the tap take about a minute from there.

Do it within 7 days. The archives that `build` made are deleted then, and `sign`
fails without them. If it is later than that, reject the run, choose "Re-run all
jobs" and approve the new one.

The release is out when `publish` is green and the release page has its six files.

---

## 5. When it goes wrong

**`publish` is deliberately not idempotent.** It does not pass `--clobber` and
it fails if the release exists. A re-run over a published artefact, or a moved
tag, wants a person rather than a retry.

**A pushed tag is final.** The ruleset "Protect release tags" lets nobody move or
delete a `v*` tag, and nobody can bypass it. So a mistake in what was tagged
means the next version: fix it on `main` and tag v0.1.1. Don't reuse the number
in any other way either. Agents refuse a version that is not strictly newer than
the one they are running, so a machine that has one v0.1.0 would never take
another.

To withdraw a release that is out, delete it and leave its tag:

```bash
gh release delete v0.1.0 --yes
```

Nobody can download it after that. A machine that already has it keeps it until
v0.1.1 is out.

**The run says "waiting":** it waits at `sign` for the approval (§4). GitHub
shows no error for that, and v0.18.1 never came out because nobody gave it.

**No Mac tested it:** ours didn't answer and GitHub had none free. `sign` is
skipped then, and nothing is published. Choose "Re-run failed jobs" on the run.
It needs no new tag.

**Our Mac said no, or built other bytes:** the release stops on purpose. Find out
why before you run anything again.

**A failed `sign` leaves the archives built and unpublished**, which is the
right place to fail. Fix the secret and re-run the workflow.

---

## 6. What this pipeline does not do

Stated rather than left to be discovered:

- **The macOS binaries are ad-hoc signed by the Go linker, not by a Developer
  ID, and not notarized.** That is enough to execute — macOS requires an arm64
  binary to carry at least an ad-hoc signature, and `install.sh` strips the
  quarantine attribute `curl` leaves behind — and it is not enough for
  Gatekeeper to approve a double-click. Notarizing a CLI needs a Developer ID
  certificate in CI and is worth doing the first time someone installs by
  double-clicking rather than by `curl | sh`.
- **Two of the four archives are published untested.** The tests cover
  whatever their two machines turn out to be — one macOS, one Linux, printed in
  the log — which in practice is `darwin/arm64` and `linux/amd64`. Covering the
  other two means runners of those architectures, which this repository does
  not currently have.
- **`install.sh` resolves `latest` through `api.github.com`**, which is
  rate-limited by IP at 60 requests an hour unauthenticated. A machine behind a
  shared NAT can exhaust that without having run the script, and
  `LATEM_VERSION` is the way past it.
- **`install.sh` cannot install from a private repository.** Release assets
  behind a private repo need a token, and the script deliberately sends none.
  Until this repository is public, install by downloading the asset with `gh`
  and running the tar and rename steps by hand.
