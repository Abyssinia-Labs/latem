#!/usr/bin/env bash
#
# Say on the commit what this Mac tested, for await-mac.sh to read:
# report-mac.sh COMMIT VERSION BINARY success|failure
#
# With curl and jq, which macOS has, and not gh, which a machine may not. The
# token goes in on stdin: an argument is in every process listing.
set -euo pipefail

if [ $# -ne 4 ]; then
  echo "usage: $0 COMMIT VERSION BINARY success|failure" >&2
  exit 2
fi
commit=$1 version=$2 binary=$3 conclusion=$4
: "${GITHUB_REPOSITORY:?}" "${GH_TOKEN:?}"

title="It did not pass on a Mac"
if [ "$conclusion" = success ]; then
  title="sha256 $(shasum -a 256 "$binary" | cut -d' ' -f1)"
fi

body=$(jq -n --arg name "release test $version" --arg sha "$commit" \
  --arg conclusion "$conclusion" --arg title "$title" --arg on "$(uname -srm)" '{
    name: $name, head_sha: $sha, status: "completed", conclusion: $conclusion,
    output: {title: $title, summary: ("The darwin/arm64 binary, built and run on " + $on + ".")}
  }')
# Retried here and judged by the answer's status, not by curl's --retry and exit
# code: macOS 27's curl 8.14.1 exits 0 on a 404 once --retry is given, and a
# check that was never posted would read as posted.
for attempt in 1 2 3 4 5; do
  status=$(printf 'header = "Authorization: Bearer %s"\n' "$GH_TOKEN" |
    curl -sS --max-time 30 -K - -o /dev/null -w '%{http_code}' \
      -H 'Accept: application/vnd.github+json' \
      -X POST "${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY/check-runs" \
      -d "$body") || true
  if [ "$status" = 201 ]; then
    echo "posted \"release test $version\": $conclusion, $title"
    exit 0
  fi
  echo "GitHub answered ${status:-nothing} to attempt $attempt" >&2
  sleep "${RETRY_SECONDS:-5}"
done
echo "::error::could not post what this Mac tested" >&2
exit 1
