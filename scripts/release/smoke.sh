#!/usr/bin/env bash
#
# Run a release binary on a machine like its users': smoke.sh VERSION BINARY
#
# Cross-compiling is the one step of a release that could produce a perfectly
# signed binary the target platform refuses to execute, and no amount of
# checksumming would notice.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 VERSION BINARY" >&2
  exit 2
fi
version=$1 latem=$2

# Named in the log, because "the smoke test passed" is worth nothing without
# knowing which of the four archives it opened.
echo "==> smoke-testing $latem on $(uname -srm)"

# `version --short` is not a formality: internal/selfupdate runs exactly this
# on a downloaded binary and refuses the update when the answer disagrees with
# the release. A stamp that did not take would make every self-update fail, and
# nothing else in the pipeline looks at it.
got=$("$latem" version --short)
if [ "$got" != "$version" ]; then
  echo "::error::the binary reports $got and the release is $version" >&2
  exit 1
fi
"$latem" version

# init then doctor, with a config directory that has never been seen before:
# the first two commands the README tells a stranger to run, and M7's
# acceptance criterion in miniature. A directory of its own also keeps it away
# from the agent's, on a machine that runs one.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
"$latem" init --config-dir "$tmp/latem" --name ci-smoke \
  --repo smoke=https://github.com/Abyssinia-Labs/latem.git

# doctor exits 1 on a machine with no Docker or no Xcode, which is the correct
# answer rather than a failure of this test. What is being checked is that it
# loads the config it was just handed and reports, instead of crashing on it.
code=0
"$latem" doctor --config-dir "$tmp/latem" || code=$?
if [ "$code" -gt 1 ]; then
  echo "::error::doctor exited $code (a usage error or a crash, not a failed check)" >&2
  exit 1
fi
