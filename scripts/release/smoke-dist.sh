#!/usr/bin/env bash
#
# Unpack this machine's archive of a release and run it: smoke-dist.sh VERSION DIST
#
# The platform is read off the machine rather than passed in. It was hardcoded
# in the workflow once, and the assumption did not survive the runners being
# swapped to a different provider: a label is a promise about a machine, and
# `uname -m` is the machine.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 VERSION DIST" >&2
  exit 2
fi
version=$1 dist=$2

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "::error::unexpected runner OS $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64 | aarch64) arch=arm64 ;;
  x86_64 | amd64) arch=amd64 ;;
  *) echo "::error::unexpected runner arch $(uname -m)" >&2; exit 1 ;;
esac

tar -xzf "$dist/latem_${version#v}_${os}_${arch}.tar.gz" -C "$dist" latem
"$(dirname "$0")/smoke.sh" "$version" "$dist/latem"
