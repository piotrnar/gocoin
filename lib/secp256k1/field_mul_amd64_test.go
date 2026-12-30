//go:build amd64 && !purego

package secp256k1

import (
	"math/rand"
	"testing"
)

// The assembly must give the same limbs as the Go code, for all the allowed magnitudes.
func TestFieldMulAsm(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	rand_raw := func() (f Field) {
		max := uint64(2 * (1 + rnd.Intn(8))) // the magnitude, from 1 to 8
		for i := range f.n {
			m := max * M
			if i == 4 {
				m = max * (M >> 4)
			}
			switch rnd.Intn(4) {
			case 0:
			case 1:
				f.n[i] = m
			default:
				f.n[i] = rnd.Uint64() % (m + 1)
			}
		}
		return
	}
	for i := 0; i < 1000000; i++ {
		a, b := rand_raw(), rand_raw()
		var exp, res Field

		field_mul_go(&exp, &a, &b)
		field_mul_asm(&res, &a, &b)
		if res != exp {
			t.Fatalf("mul mismatch for %x %x", a.n, b.n)
		}
		res = a
		field_mul_asm(&res, &res, &b)
		if res != exp {
			t.Fatalf("mul mismatch with r=a for %x %x", a.n, b.n)
		}
		res = b
		field_mul_asm(&res, &a, &res)
		if res != exp {
			t.Fatalf("mul mismatch with r=b for %x %x", a.n, b.n)
		}

		field_sqr_go(&exp, &a)
		field_sqr_asm(&res, &a)
		if res != exp {
			t.Fatalf("sqr mismatch for %x", a.n)
		}
		res = a
		field_sqr_asm(&res, &res)
		if res != exp {
			t.Fatalf("sqr mismatch with r=a for %x", a.n)
		}
		res = a
		field_mul_asm(&res, &res, &res)
		field_mul_go(&exp, &a, &a)
		if res != exp {
			t.Fatalf("mul mismatch with r=a=b for %x", a.n)
		}
	}
}
