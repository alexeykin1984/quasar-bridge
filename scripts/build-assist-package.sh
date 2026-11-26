#!/bin/sh
# Build the speaker package with the buffered ALAC AirPlay adapter.
set -eu

project=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd -P)
arch=${ARCH:-arm64}
case "$arch" in
    arm64|armv7) ;;
    *) echo "Unsupported architecture: $arch" >&2; exit 1 ;;
esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/src" "$work/dist"
(cd "$project" && git ls-files -z | tar --null -T - -cf -) | tar -xf - -C "$work/src"

package="quasar-bridge-linux-$arch.tar.gz"
docker run --rm -e DEBIAN_FRONTEND=noninteractive \
    -v "$work/src:/src" -v "$work/dist:/dist" -v qb-gomod:/go/pkg/mod \
    -v qb-gocache:/root/.cache/go-build -w /src golang:1.27.3 sh -ec '
        module=github.com/skrashevich/station-airplay
        version=v0.3.0
        test "$(go list -m -f "{{.Version}}" "$module")" = "$version"
        go mod download "$module@$version"
        cp -r "$(go env GOMODCACHE)/$module@$version" /tmp/station-airplay
        chmod -R u+w /tmp/station-airplay
        (cd /tmp/station-airplay && git apply /src/patches/station-airplay-v0.3.0-buffered-alac.patch)
        go mod edit -replace "$module=/tmp/station-airplay"
        go test "$module/..."
        go test ./...
        apt-get update -qq
        apt-get install -y -qq upx-ucl >/dev/null
        python3 scripts/build-speaker-package.py --arch "$1" --tag v0.8.2 --upx --output "/dist/$2"
        chown "$3:$4" "/dist/$2" "/dist/$2.sha256"
    ' sh "$arch" "$package" "$(id -u)" "$(id -g)"

(cd "$work/dist" && sha256sum -c "$package.sha256")
mkdir -p "$project/dist"
mv "$work/dist/$package" "$work/dist/$package.sha256" "$project/dist/"
