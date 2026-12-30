#!/bin/bash
# Builds the macOS clients (Intel and Apple Silicon), the only programs that need Apple's compiler. Runs on an Intel Mac.
# Other Apple compilers give other files, so the version is fixed here.
#
#   release/macos-client.sh 1.12.3 [repository or bundle]    writes client-amd64 and client-arm64 into the current folder
#
# It installs nothing: everything is made in /tmp/gocoin-release
set -euo pipefail
version=${1:?usage: $0 version [repository or bundle]}
needed="Apple clang version 21.0.0 (clang-2100.1.1.101), SDK 26.5" # Xcode or Command Line Tools 26.5
secp256k1=6e2c8bc4ecdc6e71dbe7a368f360d8d453ce435d                 # v0.8.0, as in the Dockerfile
go=go1.27.5.darwin-amd64.tar.gz
go_sha256=830cfc7aa9cac957f03908131bee2a0e0e5d5b22f1596e2b5dcdd8740e1ee597

out=$PWD
source=${2:-$(dirname "$0")/..}
[ -d "$source" ] && source=$(cd "$source" && pwd) || source=$(cd "$(dirname "$source")" && pwd)/$(basename "$source")
work=/tmp/gocoin-release # always the same folder, because its name influences the build
export PATH=$work/go/bin:/usr/bin:/bin:/usr/sbin:/sbin
# Settings from your shell must not change the build
unset SDKROOT CPATH C_INCLUDE_PATH LIBRARY_PATH CC CXX GOROOT GOOS GOARCH GOARM64 GOEXPERIMENT GOFIPS140 GOWORK \
  GO111MODULE CGO_CPPFLAGS CGO_CXXFLAGS CGO_LDFLAGS
export LC_ALL=C # the language changes the order of ./*.o, and so the clients

found=$(clang --version)
found="${found%%$'\n'*}, SDK $(xcrun --show-sdk-version)"
[ "$(uname -m)" = x86_64 ] || { echo "STOP: this needs an Intel Mac."; exit 1; }
[ "$found" = "$needed" ] || { printf 'STOP: wrong Apple compiler.\nneeded: %s\nfound:  %s\n' "$needed" "$found"; exit 1; }

rm -rf $work
mkdir $work
cd $work
curl -fsSLO https://go.dev/dl/$go
echo "$go_sha256  $go" | shasum -a 256 -c -
tar -xzf $go

git -c init.defaultBranch=main init -q secp256k1
git -C secp256k1 fetch -q --depth 1 https://github.com/bitcoin-core/secp256k1 $secp256k1
git -C secp256k1 checkout -q $secp256k1
# Only the release's tag is taken, because the other ones could change the version that Go records
git -c init.defaultBranch=main init -q src
git -C src fetch -q --no-tags "$source" "refs/tags/$version:refs/tags/$version"
git -C src -c advice.detachedHead=false checkout -q "refs/tags/$version"
echo "Building the macOS clients $version from commit $(git -C src rev-parse HEAD)"
cp src/client/speedups/sipasec.go src/client/ # git ignores this file, so Go still records an unmodified source

export MACOSX_DEPLOYMENT_TARGET=13.0 # the oldest macOS that Go 1.27 supports
export GOENV=off GOTOOLCHAIN=local GOCACHE=$work/cache GOFLAGS='-trimpath -buildvcs=true' GOAMD64=v3
for arch in amd64 arm64; do
  case $arch in amd64) target="-arch x86_64" asm=-DUSE_ASM_X86_64 ;; arm64) target="-arch arm64" asm= ;; esac
  mkdir $work/lib-$arch
  cd $work/lib-$arch
  clang $target -O2 $asm -DENABLE_MODULE_EXTRAKEYS -DENABLE_MODULE_SCHNORRSIG -I../secp256k1/include -c \
    ../secp256k1/src/secp256k1.c ../secp256k1/src/precomputed_ecmult.c ../secp256k1/src/precomputed_ecmult_gen.c
  ZERO_AR_DATE=1 ar rcs libsecp256k1.a ./*.o
  cd $work
  # The tag makes sipasec use this library, not the one from /usr/local/lib
  # No -g: with it, the folder of Apple's SDK would be stored in the client
  GOARCH=$arch CGO_ENABLED=1 CGO_CFLAGS="-O2 -I$work/secp256k1/include" CGO_LDFLAGS=$work/lib-$arch/libsecp256k1.a \
    go build -C src/client -tags sipasec_customlib -o "$out/client-$arch"
done
cd "$out"
shasum -a 256 client-amd64 client-arm64
