package utxo

import (
	"bytes"
	"encoding/hex"
	"math/rand"
	"testing"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/script"
)

const (
	UtxoRecord = "B26B877AF9D16E5F634C4997A8393C9496BAA14C34D73829767723D96D4AE368FE19AC0700060100166A146F6D6E69000000000000001F0000008B3B93DC0002FD22021976A914A25DEC4D0011064EF106A983C39C7A540699F22088AC"
	//UtxoRecord = "875207AE844E25A60BB57C7E68FDEA8C3BD04FBF678866EF3E7E9FDD408B9E98FEF07A06000401FD60EA17A914379238E99325F2BD2D1F773B8D95CFB9EA92C31887"
)

func TestFullUtxoRec(t *testing.T) {
	raw, _ := hex.DecodeString(UtxoRecord)
	rec := FullUtxoRec(raw)
	if rec == nil {
		t.Error("nil returned")
		return
	}
	refid := btc.NewUint256FromString("68e34a6dd92377762938d7344ca1ba96943c39a897494c635f6ed1f97a876bb2")
	txid := btc.NewUint256(rec.TxID[:])
	if !refid.Equal(txid) {
		t.Error("TxID mismatch")
	}
	if rec.Coinbase {
		t.Error("Coibase mismatch")
	}
	if rec.InBlock != 502809 {
		t.Error("InBlock mismatch")
	}
	if len(rec.Outs) != 3 {
		t.Error("Outs count mismatch")
	}
	if rec.Outs[0] != nil {
		t.Error("Outs[0] not nil")
	}
	if rec.Outs[1] == nil {
		t.Error("Outs[1] is nil")
	}
	if rec.Outs[1].Value != 0 {
		t.Error("Outs[1] bad value")
	}
	if len(rec.Outs[1].PKScr) != 22 {
		t.Error("Outs[1] bad script")
	}
	if rec.Outs[2].Value != 546 {
		t.Error("Outs[2] bad value")
	}
	if len(rec.Outs[2].PKScr) != 25 {
		t.Error("Outs[2] bad script")
	}
	if !bytes.Equal(raw, Serialize(rec, nil).Bytes()) {
		t.Error("Serialize error")
	}
}

func BenchmarkFullUtxoRec(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if FullUtxoRec(raw) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkNewUtxoRec(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	copy(key[:], raw[:])
	dat := raw
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if NewUtxoRec(dat) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkNewUtxoRecStatic(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	copy(key[:], raw[:])
	dat := raw
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if NewUtxoRecStatic(dat) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkSerialize(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	var buf [0x100000]byte
	copy(key[:], raw[:])
	dat := raw
	rec := NewUtxoRecStatic(dat)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if Serialize(rec, buf[:]) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkSerializeFull(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	var buf [0x100000]byte
	copy(key[:], raw[:])
	dat := raw
	rec := NewUtxoRecStatic(dat)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if Serialize(rec, buf[:]) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkSerializeWithAlloc(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	copy(key[:], raw[:])
	dat := raw
	rec := NewUtxoRecStatic(dat)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if Serialize(rec, nil) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkSerializeCompress(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	var buf [0x100000]byte
	copy(key[:], raw[:])
	dat := raw
	rec := NewUtxoRecStatic(dat)
	SerializeC(rec, buf[:]) // serialize once to allocate the pools
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if SerializeC(rec, buf[:]) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

func BenchmarkSerializeCompressWithAlloc(b *testing.B) {
	raw, _ := hex.DecodeString(UtxoRecord)
	var key UtxoKeyType
	copy(key[:], raw[:])
	dat := raw
	rec := NewUtxoRecStatic(dat)
	SerializeC(rec, nil) // serialize once to allocate the pools
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if SerializeC(rec, nil) == nil {
			b.Fatal("Nil pointer returned")
		}
	}
}

// TestRemoveOuts checks that removing outputs from a serialized record gives
// the same result as decoding it, removing the outputs and encoding it again.
func TestRemoveOuts(t *testing.T) {
	defer func(purge bool) {
		UTXO_PURGE_UNSPENDABLE = purge
		Serialize, NewUtxoRecOwn, nextOut = SerializeU, NewUtxoRecOwnU, nextOutU
	}(UTXO_PURGE_UNSPENDABLE)

	p2kh := append(append([]byte{0x76, 0xa9, 20}, make([]byte, 20)...), 0x88, 0xac)
	scripts := [][]byte{{}, {0x51}, p2kh, {0x6a, 1, 2}, bytes.Repeat([]byte{0x51}, 300), append([]byte{0, 20}, make([]byte, 20)...)}

	rnd := rand.New(rand.NewSource(1))
	for _, compressed := range []bool{false, true} {
		if compressed {
			Serialize, NewUtxoRecOwn, nextOut = SerializeC, NewUtxoRecOwnC, nextOutC
		}
		for n := 0; n < 5000; n++ {
			UTXO_PURGE_UNSPENDABLE = n&1 != 0
			var rec UtxoRec
			rnd.Read(rec.TxID[:])
			rec.InBlock = uint32(rnd.Intn(1e6))
			rec.Coinbase = rnd.Intn(2) == 0
			rec.Reset(1 + rnd.Intn(1+rnd.Intn(300)))
			for i := range rec.Outs {
				if i == 0 || rnd.Intn(4) != 0 {
					rec.SetOut(i, uint64(rnd.Int63n(21e14)), scripts[rnd.Intn(len(scripts))])
				}
			}
			dat := Serialize(&rec, nil).Bytes()
			spent := make([]bool, len(rec.Outs))
			for i, how_many := 0, rnd.Intn(4); i < len(spent); i++ {
				spent[i] = rnd.Intn(4) <= how_many
			}

			exp_rec := NewUtxoRec(dat)
			for i, out := range exp_rec.Outs {
				if out != nil && (spent[i] || UTXO_PURGE_UNSPENDABLE && script.IsUnspendable(out.PKScr)) {
					exp_rec.Outs[i] = nil
				}
			}
			exp, got := Serialize(exp_rec, nil), removeOuts(dat, spent)
			if (exp == nil) != (got == nil) || exp != nil && !bytes.Equal(exp.Bytes(), got.Bytes()) {
				t.Fatal("compressed:", compressed, " record", n, "\n", got, "\n", exp)
			}
		}
	}
}
