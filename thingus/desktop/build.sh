#!/bin/sh
# Build the companion and cdrop from one checkout, in a disposable tree.
set -eu
cd "$(dirname "$0")"
target=${1:-$(go env GOOS)}
arch=${2:-$(go env GOARCH)}
out=${3:-"$(pwd)/dist/$target-$arch"}
mkdir -p "$out"
out=$(cd "$out" && pwd)
case "$target-$arch" in
  windows-amd64|windows-arm64) host=linux ;;
  linux-amd64|linux-arm64|darwin-amd64|darwin-arm64) host=$target ;;
  *) echo "Unsupported platform $target-$arch" >&2; exit 2 ;;
esac
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
touch "$tmp/.metadata_never_index"
cp -R *.go go.mod web payload "$tmp/"
export CGO_ENABLED=0 GOARCH="$arch"
(cd ../../cli && GOOS="$host" go build -trimpath -ldflags='-s -w' -o "$tmp/payload/cdrop" ./cmd/cdrop)
ld='-s -w'
case "$target" in
  darwin)
    app="$out/Thingus.app"
    mkdir -p "$app/Contents/MacOS"
    cp Info.plist "$app/Contents/"
    output="$app/Contents/MacOS/Thingus"
    ;;
  windows) output="$out/Thingus.exe"; ld="$ld -H windowsgui" ;;
  *) output="$out/thingus" ;;
esac
(cd "$tmp" && GOOS="$target" go build -trimpath -ldflags="$ld" -o "$output" .)
if [ "$target" = darwin ] && [ "$(uname)" = Darwin ]; then
    codesign --sign - --force "$app"
fi
printf '%s\n' "$output"
