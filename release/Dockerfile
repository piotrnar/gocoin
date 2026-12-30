# The fixed build environment. Change a version only here (and in macos-client.sh), before tagging a release.
# Debian 13 with Go; the hash pins the exact image, which also contains GCC 14.2 for Linux
FROM docker.io/library/golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50

# Everything else comes from Debian's archive as it was on this day: GCC 14.2 for Windows, zip
ARG DEBIAN_DATE=20261228T000000Z
RUN rm -f /etc/apt/sources.list.d/* \
 && echo "deb [check-valid-until=no signed-by=/usr/share/keyrings/debian-archive-keyring.gpg]" \
      "https://snapshot.debian.org/archive/debian/$DEBIAN_DATE trixie main" > /etc/apt/sources.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gcc-mingw-w64-ucrt64 zip

# libsecp256k1 v0.8.0, for Linux and for Windows. macos-client.sh uses the same commit and flags
ARG SECP256K1=6e2c8bc4ecdc6e71dbe7a368f360d8d453ce435d
RUN git init -q /secp256k1 && cd /secp256k1 \
 && git fetch -q --depth 1 https://github.com/bitcoin-core/secp256k1 $SECP256K1 && git checkout -q $SECP256K1 \
 && set -e && for t in x86_64-linux-gnu:/usr/local x86_64-w64-mingw32ucrt:/usr/x86_64-w64-mingw32ucrt; do \
      ${t%:*}-gcc -O2 -DUSE_ASM_X86_64 -DENABLE_MODULE_EXTRAKEYS -DENABLE_MODULE_SCHNORRSIG -c \
        src/secp256k1.c src/precomputed_ecmult.c src/precomputed_ecmult_gen.c; \
      ${t%:*}-ar rcsD ${t#*:}/lib/libsecp256k1.a *.o; \
      cp include/*.h ${t#*:}/include/; \
    done

COPY in-container.sh /
ENTRYPOINT ["bash", "/in-container.sh"]
