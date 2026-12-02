#!/usr/bin/env bash
# The build image a source tree builds in (ci/in-build-image.sh): the image its tacplus.lock pins by digest
# (`tacplus pin` writes it). Every release of blobstore has one, v0.1.0 included; a tree without it, or with an
# image not pinned by digest, is refused: a release never builds in an image it does not name exactly.
#
# Usage:  ci/build-image.sh DIR
#
# Tested by ci/release_test.go.
set -euo pipefail

dir="$1"
[[ -f "$dir/tacplus.lock" ]] || { echo "build-image.sh: $dir has no tacplus.lock" >&2; exit 1; }
image="$(sed -n -E 's/^build_image:[[:space:]]*"?([^"[:space:]]+)"?.*$/\1/p' "$dir/tacplus.lock" | head -1)"
[[ "$image" == *@sha256:* ]] || { echo "build-image.sh: $dir/tacplus.lock names no build_image by digest" >&2; exit 1; }
echo "$image"
