#!/usr/bin/env bash
#
# Build one release binary: build.sh VERSION OS ARCH OUT
#
# The one place a release's build flags are written. release.yml builds what it
# publishes with this, and release-mac.yml builds the same commit with it on
# another machine and expects the same bytes, so whatever could differ between
# two machines is settled here:
#
#   - the Go release, which is go.mod's `toolchain` and not whatever is
#     installed: a newer one compiles a different file;
#   - this user's own Go settings (GOENV, GOFLAGS, GOEXPERIMENT), not read;
#   - what git says of the tree. Go stamps a version it works out from the tags
#     and history it can see, and a full clone and a shallow one see different
#     ones. So the commit is built from a clone of its own, one commit deep,
#     whose only tag is VERSION.
set -euo pipefail

if [ $# -ne 4 ]; then
  echo "usage: $0 VERSION OS ARCH OUT" >&2
  exit 2
fi
version=$1 os=$2 arch=$3 out=$4

# selfupdate's version parser is deliberately strict, and a release it cannot
# parse is one no agent can ever update to.
if ! [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "$version is not a release tag: vMAJOR.MINOR.PATCH, with an optional -prerelease" >&2
  exit 1
fi

root=$(git rev-parse --show-toplevel)
mkdir -p "$(dirname "$out")"
out=$(cd "$(dirname "$out")" && pwd)/$(basename "$out")

tree=$(mktemp -d)
trap 'rm -rf "$tree"' EXIT
git init -q "$tree"
git -C "$tree" fetch -q --no-tags --depth 1 "file://$root" HEAD
git -C "$tree" -c advice.detachedHead=false checkout -q FETCH_HEAD
git -C "$tree" -c user.name=release -c user.email=release@localhost \
  -c tag.gpgSign=false tag "$version"

toolchain=$(awk '/^toolchain /{print $2; exit}' "$tree/go.mod")
if [ -z "$toolchain" ]; then
  echo "go.mod names no toolchain, so two machines could build with two Go releases" >&2
  exit 1
fi

cd "$tree"
# -trimpath and -s -w for a build that does not carry this machine's paths
# around; -X stamps the version the CLI prints and that selfupdate compares a
# release against. The VCS stamp debug.ReadBuildInfo() reads survives -s -w,
# which is what keeps `latem version`'s revision line working.
env -u GOEXPERIMENT -u GOARM64 -u GOAMD64 -u GODEBUG \
  GOENV=off GOFLAGS='' GOTOOLCHAIN="$toolchain" GOWORK=off \
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
  go build -buildvcs=true -trimpath -ldflags "-s -w -X main.version=$version" \
  -o "$out" ./cmd/latem
