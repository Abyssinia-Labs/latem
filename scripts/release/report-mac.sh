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
printf 'header = "Authorization: Bearer %s"\n' "$GH_TOKEN" |
  curl -fsS --retry 5 --retry-all-errors --max-time 30 -K - \
    -H 'Accept: application/vnd.github+json' \
    -X POST "${GITHUB_API_URL:-https://api.github.com}/repos/$GITHUB_REPOSITORY/check-runs" \
    -d "$body" -o /dev/null
echo "posted \"release test $version\": $conclusion, $title"
