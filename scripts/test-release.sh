#!/usr/bin/env bash
# Exercise the release path without creating any remote tag, branch or release.
set -euo pipefail
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
git clone --no-tags --quiet . "$scratch/src"
cd "$scratch/src"
tag=v1.12.1-hostvault.1-rc.1
git tag "$tag"
reject() {
    if bash scripts/build-release.sh "$1" "$2"; then
        echo "Unexpected success for $1 $2" >&2
        exit 1
    fi
}
reject 'v1.2.3;false' "$scratch/invalid"
reject v1.2.3 "$scratch/missing"
reject "$tag" "$scratch/src/dist"
touch untracked
reject "$tag" "$scratch/dirty"
rm untracked
bash scripts/build-release.sh "$tag" "$scratch/first"
bash scripts/build-release.sh "$tag" "$scratch/second"
cmp "$scratch/first/SHA256SUMS" "$scratch/second/SHA256SUMS"
test -z "$(git status --porcelain)"
