#!/bin/sh
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
package=quasar-bridge-android-arm64.tar.gz
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -buildvcs=false -trimpath -ldflags '-s -w -X quasarbridge/internal/update.Version=0.8.2' -o "$stage/quasar-bridge" ./cmd/quasar-bridge
cp packaging/station1/install.sh packaging/station1/service.sh "$stage/"
mkdir -p dist
tar -czf "dist/$package" -C "$stage" quasar-bridge install.sh service.sh
(cd dist && sha256sum "$package" > "$package.sha256")
