#!/bin/bash
set -euo pipefail

if [[ "$#" -ne 2 ]]; then
    printf 'Usage: %s ABSOLUTE_ASSET_DIRECTORY VERSION_TAG\n' "$0" >&2
    exit 2
fi
asset_dir=$1
tag=$2
checkout=$(git rev-parse --show-toplevel)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# Use the updater code shipped in helper.2, not the current release parser.
git archive v1.1.6-helper.2 | tar -xf - -C "$work"
cp "$checkout/tests/helper2_compat_test.go" "$work/"
cd "$work"
DUN_HELPER2_ASSETS="$asset_dir" DUN_HELPER2_TARGET_TAG="$tag" \
    go test -tags helper2_compat -count=1 -v -run '^TestHelper2DualArchRelease$' .
