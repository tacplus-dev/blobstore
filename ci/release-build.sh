#!/usr/bin/env bash
# The release build of a source tree, run in its build image (ci/in-build-image.sh) at the tree's root: its
# gates, then the static blobstore binary for each platform, as OUT/blobstore-linux-<arch>.
#
# Usage:  ci/release-build.sh OUT PLATFORM...
#
# The gates are the tree's own `just gates` (its justfile, every release has one), so a tag is gated as its
# main was.
set -euo pipefail

out="$1"
shift
mkdir -p "$out"

just gates
for arch in "$@"; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags="-s -w" -o "$out/blobstore-linux-$arch" .
done
go version
