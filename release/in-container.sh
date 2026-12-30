# Runs inside the container, started by release.sh. It has no network and sees no files of your computer:
# files come in through stdin and go out through stdout, both as a tar stream.
# In: source.bundle and, optionally, client-amd64 and client-arm64 (the macOS clients). Out: archives and sha256sum.txt
set -euo pipefail
version=$1
in=/tmp/in out=/tmp/out
mkdir $in $out
exec 3>&1 1>&2 # messages go to the terminal, only the tar stream goes to stdout
tar -C $in -xf -

git -c advice.detachedHead=false clone -q -b "$version" $in/source.bundle /gocoin
cd /gocoin
grep -qxF "const Version = \"$version\"" version.go || { echo "STOP: version.go does not say \"$version\"."; exit 1; }
date=$(git log -1 --format=%ct) # the date of the release's commit is used for all the packed files
echo "Building $version from commit $(git rev-parse HEAD)"

linux=$out/gocoin-$version-linux-amd64 windows=$out/gocoin-$version-win macos=$out/gocoin-$version-macos
mkdir $linux $windows $macos-amd64 $macos-arm64

cp client/speedups/sipasec.go client/ # git ignores this file, so Go still records an unmodified source
export GOFLAGS='-trimpath -buildvcs=true'
GOAMD64=v1 CGO_ENABLED=1 go build -C client -o $linux/
GOOS=windows GOAMD64=v1 CGO_ENABLED=1 CC=x86_64-w64-mingw32ucrt-gcc CGO_CFLAGS='-g -O2 -DSECP256K1_STATIC' \
  go build -C client -ldflags=-extldflags=-static -o $windows/
export CGO_ENABLED=0
for p in wallet tools/balio; do
  GOAMD64=v1 go build -C $p -o $linux/
  GOOS=windows GOARCH=386 go build -C $p -o $windows/
  GOOS=darwin GOAMD64=v3 go build -C $p -o $macos-amd64/
  GOOS=darwin GOARCH=arm64 go build -C $p -o $macos-arm64/
done

cd $out
for d in *; do
  arch=${d##*-} start=start.sh
  case $d in
    *-win) start=start.bat ;;
    *-macos-*)
      if [ ! -f $in/client-$arch ]; then
        echo "NOTE: no $d archive, because there is no client-$arch (see macos-client.sh)"
        rm -r "$d"
        continue
      fi
      # A client left over from another release, or for the other processor, must not get into the archive
      info=$(go version -m $in/client-$arch 2>&1) || true
      for want in GOOS=darwin "GOARCH=$arch" "vcs.revision=$(git -C /gocoin rev-parse HEAD)" vcs.modified=false; do
        grep -qF "$want" <<< "$info" || { echo "STOP: client-$arch was not built from this release: no $want"; exit 1; }
      done
      cp $in/client-$arch "$d/client" ;;
  esac
  cp -r /gocoin/client/www /gocoin/client/miners.json /gocoin/wallet/wallet.cfg /gocoin/client/$start "$d/"

  # The archive has to be the same for everyone: fixed dates, modes and owner, sorted by name
  find "$d" -type d -exec chmod 755 {} +
  find "$d" -type f -exec chmod 644 {} +
  chmod 755 "$d"/{balio,client,wallet}* "$d/$start"
  chmod 644 "$d/wallet.cfg"
  find "$d" -exec touch -h -d "@$date" {} +
  case $d in
    *-win) find "$d" | LC_ALL=C sort | TZ=UTC zip -9 -X -q "$d.zip" -@ ;;
    *) tar --format=gnu --sort=name --owner=0 --group=0 --numeric-owner -cf - "$d" | gzip -9 -n > "$d.tar.gz" ;;
  esac
  sha256sum "$d"/{balio,client,wallet}* | grep -v 'wallet.cfg$' # only shown, to see which file differs if an archive does
  rm -r "$d"
done
sha256sum * > /tmp/sha256sum.txt
mv /tmp/sha256sum.txt .
tar -cf - * >&3
