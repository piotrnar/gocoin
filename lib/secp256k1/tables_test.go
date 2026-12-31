package secp256k1

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
)

func hash_points(tabs ...[]XY) string {
	var b [64]byte
	s := sha256.New()
	for _, tab := range tabs {
		for _, p := range tab {
			p.X.Normalize()
			p.Y.Normalize()
			p.X.GetB32(b[:32])
			p.Y.GetB32(b[32:])
			s.Write(b[:])
		}
	}
	return hex.EncodeToString(s.Sum(nil))
}

// The hashes come from the tables that used to be embedded in the source code (z_consts_5x52.go).
func TestPrecalculatedTables(t *testing.T) {
	init_pre_g()
	init_prec()

	if len(pre_g) != 4096 || len(pre_g_128) != 4096 {
		t.Fatal("wrong size of pre_g")
	}
	if h := hash_points(pre_g); h != "9da345f688f716866ccc8a8fb3deb3375563a23dfb47f3ae1bcce32697b378d2" {
		t.Error("wrong pre_g", h)
	}
	if h := hash_points(pre_g_128); h != "5ac933e8ee205d1f25e09f891e1cec039d6a62d889bf45d87266201ed6b51cb7" {
		t.Error("wrong pre_g_128", h)
	}
	var all []XY
	for i := range prec {
		all = append(all, prec[i][:]...)
	}
	if h := hash_points(all, []XY{fin}); h != "9ce45db9ab3f07a4c5b8894495ed76f58329277c4eaaa183611e7683b4a8946d" {
		t.Error("wrong prec or fin", h)
	}
	for _, tab := range [][]XY{pre_g, pre_g_128, all, {fin}} {
		for i := range tab {
			p := tab[i]
			p.X.Normalize()
			p.Y.Normalize()
			if p != tab[i] || !p.IsValid() {
				t.Fatal("point not normalized or not on the curve", i)
			}
		}
	}
}

// Many threads needing the tables at the same time, before they are ready (run it with -race).
func TestTablesFirstUse(t *testing.T) {
	pre_g_once, prec_once = sync.Once{}, sync.Once{}
	pre_g, pre_g_128 = nil, nil
	prec, fin = [64][16]XY{}, XY{}

	key, _ := hex.DecodeString(ta[0][0])
	sig, _ := hex.DecodeString(ta[0][1])
	msg, _ := hex.DecodeString(ta[0][2])
	one := make([]byte, 32)
	one[31] = 1
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				if !Verify(key, sig, msg) {
					t.Error("Verify failed")
				}
				return
			}
			var g XY
			out := make([]byte, 33)
			BaseMultiply(one, out)
			if !g.ParsePubkey(out) || !g.X.Equals(&TheCurve.G.X) || !g.Y.Equals(&TheCurve.G.Y) {
				t.Error("BaseMultiply failed")
			}
		}(i)
	}
	wg.Wait()
}

func BenchmarkCalcPreG(b *testing.B) {
	for i := 0; i < b.N; i++ {
		calc_pre_g()
	}
}

func BenchmarkCalcPrec(b *testing.B) {
	for i := 0; i < b.N; i++ {
		calc_prec()
	}
}
