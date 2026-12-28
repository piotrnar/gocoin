package secp256k1

import (
	"crypto/sha256"
	"testing"
)

func TestParsePubkeyInvalid(t *testing.T) {
	var pk XY

	// there is no point on the curve with X=5
	comp := make([]byte, 33)
	comp[0], comp[32] = 0x02, 5
	if pk.ParsePubkey(comp) {
		t.Error("Compressed key with a wrong X accepted")
	}
	if pk.ParseXOnlyPubkey(comp[1:]) {
		t.Error("X-only key with a wrong X accepted")
	}

	// (1,1) is not on the curve
	unc := make([]byte, 65)
	unc[0], unc[32], unc[64] = 0x04, 1, 1
	if pk.ParsePubkey(unc) {
		t.Error("Uncompressed key off the curve accepted")
	}

	// X=1 is on the curve, but not when encoded as p+1
	comp[32] = 1
	if !pk.ParsePubkey(comp) || !pk.ParseXOnlyPubkey(comp[1:]) {
		t.Fatal("Correct key rejected")
	}
	copy(comp[1:], field_p)
	comp[32]++
	if pk.ParsePubkey(comp) || pk.ParseXOnlyPubkey(comp[1:]) {
		t.Error("X above the field order accepted")
	}
}

func TestVerifyHighS(t *testing.T) {
	// private key and nonce equal 1, so the public key is G and R is its X coordinate
	var key XY
	var sig Signature
	var msg Number
	var one [32]byte
	one[31] = 1
	pub := make([]byte, 33)
	BaseMultiply(one[:], pub)
	if !key.ParsePubkey(pub) {
		t.Fatal("ParsePubkey failed")
	}
	hash := sha256.Sum256([]byte("test"))
	msg.SetBytes(hash[:])
	sig.R.SetBytes(pub[1:])
	sig.S.Add(&msg.Int, &sig.R.Int)
	sig.S.Mod(&sig.S.Int, &TheCurve.Order.Int)
	if !sig.Verify(&key, &msg) {
		t.Fatal("Correct signature rejected")
	}
	sig.S.Add(&sig.S.Int, &TheCurve.Order.Int)
	if sig.Verify(&key, &msg) {
		t.Error("Signature with S above the curve order accepted")
	}
}
