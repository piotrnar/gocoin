package btc

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"hash"

	"github.com/piotrnar/gocoin/lib/others/ripemd160"
)

const (
	HASHER_TAPSIGHASH = 0
	HASHER_TAPLEAF    = 1
	HASHER_TAPBRANCH  = 2
	HASHER_TAPTWEAK   = 3
)

var (
	hash_tags = []string{"TapSighash", "TapLeaf", "TapBranch", "TapTweak"}
	hashers   [HASHER_TAPTWEAK + 1][]byte
	tag_pads  [HASHER_TAPTWEAK + 1][64]byte // what goes in front of the data being hashed
)

func _TaggedHash(tag string) hash.Hash {
	sha := sha256.New()
	sha.Write([]byte(tag))
	taghash := sha.Sum(nil)
	sha.Reset()
	sha.Write(taghash)
	sha.Write(taghash)
	return sha
}

func Hasher(idx int) hash.Hash {
	s := sha256.New()
	unmarshaler, _ := s.(encoding.BinaryUnmarshaler)
	unmarshaler.UnmarshalBinary(hashers[idx])
	return s
}

// TaggedHash returns the same as writing all the data to Hasher(idx), but for short data it is faster.
func TaggedHash(idx int, data ...[]byte) [32]byte {
	b := append(make([]byte, 0, 512), tag_pads[idx][:]...)
	for _, d := range data {
		b = append(b, d...)
	}
	return sha256.Sum256(b)
}

func init() {
	for i, t := range hash_tags {
		tag := sha256.Sum256([]byte(t))
		copy(tag_pads[i][:32], tag[:])
		copy(tag_pads[i][32:], tag[:])

		sha := _TaggedHash(t)
		marshaler, _ := sha.(encoding.BinaryMarshaler)
		hashers[i], _ = marshaler.MarshalBinary()
	}
}

func ShaHash(b []byte, out []byte) {
	h := sha256.Sum256(b)
	h = sha256.Sum256(h[:])
	copy(out, h[:])
}

// Sha2Sum returns hash: SHA256( SHA256( data ) ).
// Where possible, using ShaHash() should be a bit faster.
func Sha2Sum(b []byte) (out [32]byte) {
	ShaHash(b, out[:])
	return
}

func RimpHash(in []byte, out []byte) {
	h := sha256.Sum256(in)
	rim := ripemd160.Sum160(h[:])
	copy(out, rim[:])
}

// Rimp160AfterSha256 returns hash: RIMP160( SHA256( data ) ).
// Where possible, using RimpHash() should be a bit faster.
func Rimp160AfterSha256(b []byte) (out [20]byte) {
	RimpHash(b, out[:])
	return
}

// HashFromMessage is used to sign and verify messages using the Bitcoin standard.
// The second parameter must point to a 32-bytes buffer, where the hash will be stored.
func HashFromMessage(msg []byte, out []byte) {
	b := new(bytes.Buffer)
	WriteVlen(b, uint64(len(MessageMagic)))
	b.Write([]byte(MessageMagic))
	WriteVlen(b, uint64(len(msg)))
	b.Write(msg)
	ShaHash(b.Bytes(), out)
}

type HMAC_SHA256 struct {
	inner, outer hash.Hash
}

type RFC6979_HMAC_SHA256 struct {
	v, k  [32]byte
	retry bool
}

func HMAC_Init(key []byte) (res *HMAC_SHA256) {
	var rkey [64]byte
	res = new(HMAC_SHA256)
	if len(key) <= 64 {
		copy(rkey[:], key)
	} else {
		sha := sha256.New()
		sha.Write(key)
		copy(rkey[:], sha.Sum(nil))
	}
	res.outer = sha256.New()
	for i := range rkey {
		rkey[i] ^= 0x5c
	}
	res.outer.Write(rkey[:])

	res.inner = sha256.New()
	for i := range rkey {
		rkey[i] ^= 0x5c ^ 0x36
	}
	res.inner.Write(rkey[:])
	ClearBuffer(rkey[:])
	return
}

func (res *HMAC_SHA256) Write(p []byte) {
	res.inner.Write(p)
}

func (res *HMAC_SHA256) Finalize(out []byte) {
	temp := res.inner.Sum(nil)
	res.outer.Write(temp)
	ClearBuffer(temp)
	copy(out, res.outer.Sum(nil))
}

func RFC6979_HMAC_Init(key []byte) (rng *RFC6979_HMAC_SHA256) {
	rng = new(RFC6979_HMAC_SHA256)
	FillBuffer(rng.v[:], 1) /* RFC6979 3.2.b. */

	/* RFC6979 3.2.d. */
	hmac := HMAC_Init(rng.k[:])
	hmac.Write(rng.v[:])
	hmac.Write([]byte{0})
	hmac.Write(key)
	hmac.Finalize(rng.k[:])
	hmac = HMAC_Init(rng.k[:])
	hmac.Write(rng.v[:])
	hmac.Finalize(rng.v[:])

	/* RFC6979 3.2.f. */
	hmac = HMAC_Init(rng.k[:])
	hmac.Write(rng.v[:])
	hmac.Write([]byte{1})
	hmac.Write(key)
	hmac.Finalize(rng.k[:])
	hmac = HMAC_Init(rng.k[:])
	hmac.Write(rng.v[:])
	hmac.Finalize(rng.v[:])
	return
}

func (rng *RFC6979_HMAC_SHA256) Generate(out []byte) {
	var hmac *HMAC_SHA256
	var outlen int

	if rng.retry {
		hmac = HMAC_Init(rng.k[:])
		hmac.Write(rng.v[:])
		hmac.Write([]byte{0})
		hmac.Finalize(rng.k[:])
		hmac = HMAC_Init(rng.k[:])
		hmac.Write(rng.v[:])
		hmac.Finalize(rng.v[:])
	}

	for outlen < len(out) {
		hmac = HMAC_Init(rng.k[:])
		hmac.Write(rng.v[:])
		hmac.Finalize(rng.v[:])
		copy(out[outlen:], rng.v[:])
		outlen += 32
	}

	rng.retry = true
}

func (rng *RFC6979_HMAC_SHA256) Finalize() {
	ClearBuffer(rng.v[:])
	ClearBuffer(rng.k[:])
}

// ClearBuffer fills the given bytes buffer with zero
func ClearBuffer(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ClearBuffer fills the given bytes buffer with the gikven value
func FillBuffer(b []byte, v byte) {
	for i := range b {
		b[i] = v
	}
}

// RFC6979_Nonce generates a nonce for ECDSA signature, as per RFC6979
// Set counter to zero, unless it returned an unacceptable value, then increase by one...
func RFC6979_Nonce(prv32, msg32, data32, algo16 []byte, counter int, out []byte) {
	/* We feed a byte array to the PRNG as input, consisting of:
	 * - the private key (32 bytes) and reduced message (32 bytes), see RFC 6979 3.2d.
	 * - optionally 32 extra bytes of data, see RFC 6979 3.6 Additional Data.
	 * - optionally 16 extra bytes with the algorithm name.
	 * Because the arguments have distinct fixed lengths it is not possible for
	 *  different argument mixtures to emulate each other and result in the same
	 *  nonces.
	 */
	keydata := make([]byte, 64, 112)
	copy(keydata[0:32], prv32)
	copy(keydata[32:64], msg32)
	keydata = append(keydata, data32...)
	keydata = append(keydata, algo16...)
	rng := RFC6979_HMAC_Init(keydata)
	ClearBuffer(keydata)
	for i := 0; i <= counter; i++ {
		rng.Generate(out)
	}
	rng.Finalize()
}
