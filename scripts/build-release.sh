#!/usr/bin/env bash
# Run from the root of a clean checkout on Linux AMD64.
set -euo pipefail

tag=${1:?expected release tag}
output=${2:?expected new artifact directory outside the checkout}
if [[ ! $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?(\+[a-zA-Z0-9.-]+)?$ ]]; then
    echo "Invalid release tag" >&2
    exit 1
fi
revision=$(git rev-parse HEAD)
if [[ $(git rev-parse --verify "refs/tags/$tag^{commit}") != "$revision" ]]; then
    echo "Release tag does not point at HEAD" >&2
    exit 1
fi
output=$(realpath -m "$output")
case "$output/" in
    "$(git rev-parse --show-toplevel)/"*) echo "Build outside the checkout" >&2; exit 1 ;;
esac

export CGO_ENABLED=0 GOOS=linux
mkdir "$output"
for arch in amd64 arm64; do
    if [[ -n $(git status --porcelain) ]]; then
        echo "Release checkout is dirty" >&2
        exit 1
    fi
    file="$output/wings_linux_$arch"
    GOARCH=$arch go build -trimpath -buildvcs=true -o "$file" \
        -ldflags="-s -w -X github.com/pterodactyl/wings/system.Version=${tag#v}" github.com/pterodactyl/wings
    chmod 755 "$file"
    metadata=$(go version -m "$file")
    for field in "vcs.revision=$revision" vcs.modified=false "GOARCH=$arch" GOOS=linux CGO_ENABLED=0; do
        grep -Fxq "$(printf '\tbuild\t%s' "$field")" <<<"$metadata" || {
            echo "Missing $field for $arch" >&2
            exit 1
        }
    done
done
cd "$output"
./wings_linux_amd64 version | grep -Fx "wings $tag"
sha256sum wings_linux_amd64 wings_linux_arm64 > SHA256SUMS
sha256sum -c SHA256SUMS
