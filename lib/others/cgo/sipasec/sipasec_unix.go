//go:build darwin || dragonfly || freebsd || linux || openbsd || solaris || netbsd
// +build darwin dragonfly freebsd linux openbsd solaris netbsd

package sipasec

/*
To build and install secp256k1 lib on Debian Linux system, execute the following steps:

 * sudo apt-get install gcc automake autoconf libtool make git
 * git clone -b v0.8.0 https://github.com/bitcoin-core/secp256k1.git
 * cd secp256k1/
 * ./autogen.sh
 * ./configure
 * make
 * sudo make install

When the lib is properly installed, executing "go test" in this folder will say "PASS".
Then copy "gocoin/client/speedups/sipasec.go" to "gocoin/client/" to boost your client.
*/

// The release scripts use the tag sipasec_customlib, to link the library given in CGO_LDFLAGS

// #cgo !sipasec_customlib LDFLAGS: /usr/local/lib/libsecp256k1.a
import "C"
