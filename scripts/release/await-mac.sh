#!/usr/bin/env bash
#
# Whether one of our Macs has tested this binary: await-mac.sh COMMIT VERSION BINARY
#
# release-mac.yml builds the same commit on a latem Mac, tests it, and posts a
# check on the commit with the sha256 of what it tested. This waits for that
# check, and compares it with BINARY: the file about to be signed.
#
# Writes one line to $GITHUB_OUTPUT:
#
#   result=passed   a Mac tested these very bytes
#   result=none     no Mac answered within $WAIT_SECONDS; ask GitHub's
#
# and exits 1 when a Mac did answer, and said no: the test failed there, or it
# built something else. That is about the release and not about who is free, so
# no other machine is asked for a second opinion.
set -euo pipefail

if [ $# -ne 3 ]; then
  echo "usage: $0 COMMIT VERSION BINARY" >&2
  exit 2
fi
commit=$1 version=$2 binary=$3
: "${GITHUB_REPOSITORY:?}" "${GITHUB_OUTPUT:?}"
wait_seconds=${WAIT_SECONDS:-600}
poll_seconds=${POLL_SECONDS:-15}

# The latem-ci App. Its id and not its name: any App may post a check called
# whatever it likes.
app=5520242

want=$(shasum -a 256 "$binary" | cut -d' ' -f1)
echo "waiting up to ${wait_seconds}s for a Mac to test $version ($want)"

deadline=$((SECONDS + wait_seconds))
while :; do
  # The newest, since a re-run posts another. An answer GitHub did not give is
  # no answer, and is asked for again.
  found=$(gh api --method GET "repos/$GITHUB_REPOSITORY/commits/$commit/check-runs" \
    -f check_name="release test $version" -F app_id="$app" -f filter=all -F per_page=100 \
    --jq '[.check_runs[] | select(.app.id == '"$app"' and .status == "completed")]
          | sort_by(.id) | last // empty | [.conclusion, .output.title] | @tsv') || found=""
  if [ -n "$found" ]; then
    conclusion=$(printf '%s' "$found" | cut -f1)
    title=$(printf '%s' "$found" | cut -f2)
    if [ "$conclusion" != success ]; then
      echo "::error::the Mac's test of $version ended $conclusion: $title" >&2
      exit 1
    fi
    if [ "$title" != "sha256 $want" ]; then
      echo "::error::the Mac tested \"$title\", and this release's binary is sha256 $want" >&2
      echo "Two machines built one commit and got two files, so nothing is signed." >&2
      exit 1
    fi
    echo "a Mac tested these very bytes"
    echo "result=passed" >> "$GITHUB_OUTPUT"
    exit 0
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "::warning::no Mac of ours tested $version within ${wait_seconds}s; asking for one of GitHub's"
    echo "result=none" >> "$GITHUB_OUTPUT"
    exit 0
  fi
  sleep "$poll_seconds"
done
