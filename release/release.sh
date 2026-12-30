#!/usr/bin/env bash
# Makes the release archives of Gocoin, so that anyone can rebuild them bit for bit. Needs git and Docker or Podman.
#
#   release/release.sh 1.12.3 [folder]
#
# The folder has the macOS clients made by macos-client.sh: client-amd64 and client-arm64. Without them there are no
# macOS archives. All the archives and their sha256sum.txt go to the folder gocoin-1.12.3-release, next to the repository.
#
# The source and the build scripts are taken from the tag, not from the checked out files.
# This script never needs your key. To make the release, sign the list yourself: gpg --clearsign sha256sum.txt
# To check a release, compare your sha256sum.txt with the list in the official sha256sum.txt.asc
set -euo pipefail
version=${1:-} macos=${2:-}
[ -n "$version" ] || { sed -n '2,/^set/{/^#/p;}' "$0"; exit 1; }

repo=$(cd "$(dirname "$0")/.." && pwd)
out=$(dirname "$repo")/gocoin-$version-release
docker=$(command -v docker || command -v podman) || { echo "Please install Docker or Podman."; exit 1; }
[ ! -e "$out" ] || { echo "STOP: $out already exists."; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/scripts" "$tmp/in" "$tmp/out"
# autocrlf would change the line ends of the scripts on Windows
git -C "$repo" -c core.autocrlf=false archive "refs/tags/$version" release | tar -C "$tmp/scripts" -xf -
git -C "$repo" bundle create -q "$tmp/in/source.bundle" "refs/tags/$version"
for f in client-amd64 client-arm64; do
  [ -z "$macos" ] || cp "$macos/$f" "$tmp/in/"
done

"$docker" build --platform linux/amd64 -t gocoin-release "$tmp/scripts/release"
tar -C "$tmp/in" -cf - . |
  "$docker" run --rm -i --network none --platform linux/amd64 gocoin-release "$version" > "$tmp/out.tar"
tar -C "$tmp/out" -xf "$tmp/out.tar"
mv "$tmp/out" "$out"
cat "$out/sha256sum.txt"
echo "Done. The archives are in $out"
