package secp256k1

import (
	"math/big"
	"math/rand"
	"testing"
)

// number of bits in each limb, except for the highest one
const limb_bits = 52

// field_from_big makes a non-normalized element, with everything above the lower limbs put in the highest one
func field_from_big(v *big.Int) (f Field) {
	var x, l big.Int
	mask := big.NewInt(1<<limb_bits - 1)
	x.Set(v)
	for i := range f.n {
		if i == len(f.n)-1 {
			f.n[i] = x.Uint64()
		} else {
			f.n[i] = l.And(&x, mask).Uint64()
			x.Rsh(&x, limb_bits)
		}
	}
	return
}

func check_normalize(t *testing.T, f Field) {
	var v, l big.Int
	for i := len(f.n) - 1; i >= 0; i-- {
		v.Lsh(&v, limb_bits)
		v.Add(&v, l.SetUint64(f.n[i]))
	}
	var exp [32]byte
	l.Mod(&v, &TheCurve.p.Int).FillBytes(exp[:])

	// all the limbs must be right, not only the bytes made of them
	var want Field
	want.SetB32(exp[:])
	org := f
	f.Normalize()
	if !f.Equals(&want) {
		t.Fatalf("Normalize of %x (limbs %x) gives %s instead of %s", &v, org.n, f.String(), want.String())
	}
}

func TestFieldNormalize(t *testing.T) {
	var v, d big.Int
	rnd := rand.New(rand.NewSource(1))
	r256 := new(big.Int).Lsh(BigInt1, 256)
	fold := new(big.Int).Sub(r256, &TheCurve.p.Int) // 2^256 - P

	// values close to the multiples of 2^256 and of P, also after folding the bits above 2^256
	for k := int64(0); k <= 32; k++ {
		for m := int64(0); m <= 34; m++ {
			for _, base := range []*big.Int{r256, &TheCurve.p.Int} {
				for e := int64(-3); e <= 3; e++ {
					v.Mul(base, big.NewInt(k))
					v.Sub(&v, d.Mul(fold, big.NewInt(m)))
					v.Add(&v, big.NewInt(e))
					if v.Sign() >= 0 {
						check_normalize(t, field_from_big(&v))
					}
				}
			}
		}
	}

	// limbs exceeding their nominal size
	for i := 0; i < 100000; i++ {
		var f Field
		for j := range f.n {
			max := uint64(1<<limb_bits - 1)
			if j == len(f.n)-1 {
				max >>= 4
			}
			switch rnd.Intn(4) {
			case 0:
			case 1:
				f.n[j] = max
			case 2:
				f.n[j] = max * uint64(1+rnd.Intn(32))
			default:
				f.n[j] = uint64(rnd.Int63n(int64(max * 32)))
			}
		}
		check_normalize(t, f)
	}
}
