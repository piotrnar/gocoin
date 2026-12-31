package secp256k1

import (
	"fmt"
	"math/rand"
	"testing"
)

// ecmult_ref is the original (slower) implementation of ECmult, together with the two functions
// that only it needs. It uses the separate (normalizing) implementation of the points' addition.
func (a *XYZ) ecmult_ref(r *XYZ, na, ng *Number) {
	init_pre_g()
	var na_1, na_lam, ng_1, ng_128 Number

	// split na into na_1 and na_lam (where na = na_1 + na_lam*lambda, and na_1 and na_lam are ~128 bit)
	na.split_exp(&na_1, &na_lam)

	// split ng into ng_1 and ng_128 (where gn = gn_1 + gn_128*2^128, and gn_1 and gn_128 are ~128 bit)
	ng.split(&ng_1, &ng_128, 128)

	// build wnaf representation for na_1, na_lam, ng_1, ng_128
	var wnaf_na_1, wnaf_na_lam, wnaf_ng_1, wnaf_ng_128 [129]int
	bits_na_1 := ecmult_wnaf(wnaf_na_1[:], &na_1, WINDOW_A)
	bits_na_lam := ecmult_wnaf(wnaf_na_lam[:], &na_lam, WINDOW_A)
	bits_ng_1 := ecmult_wnaf(wnaf_ng_1[:], &ng_1, WINDOW_G)
	bits_ng_128 := ecmult_wnaf(wnaf_ng_128[:], &ng_128, WINDOW_G)

	// calculate a_lam = a*lambda
	var a_lam XYZ
	a.mul_lambda(&a_lam)

	// calculate odd multiples of a and a_lam
	pre_a_1 := a.precomp(WINDOW_A)
	pre_a_lam := a_lam.precomp(WINDOW_A)

	bits := bits_na_1
	if bits_na_lam > bits {
		bits = bits_na_lam
	}
	if bits_ng_1 > bits {
		bits = bits_ng_1
	}
	if bits_ng_128 > bits {
		bits = bits_ng_128
	}

	r.Infinity = true

	var tmpj XYZ
	var tmpa XY
	var n int

	for i := bits - 1; i >= 0; i-- {
		r.Double(r)

		if i < bits_na_1 {
			n = wnaf_na_1[i]
			if n > 0 {
				r.Add(r, &pre_a_1[((n)-1)/2])
			} else if n != 0 {
				pre_a_1[(-(n)-1)/2].Neg(&tmpj)
				r.Add(r, &tmpj)
			}
		}

		if i < bits_na_lam {
			n = wnaf_na_lam[i]
			if n > 0 {
				r.Add(r, &pre_a_lam[((n)-1)/2])
			} else if n != 0 {
				pre_a_lam[(-(n)-1)/2].Neg(&tmpj)
				r.Add(r, &tmpj)
			}
		}

		if i < bits_ng_1 {
			n = wnaf_ng_1[i]
			if n > 0 {
				r.AddXY(r, &pre_g[((n)-1)/2])
			} else if n != 0 {
				pre_g[(-(n)-1)/2].Neg(&tmpa)
				r.AddXY(r, &tmpa)
			}
		}

		if i < bits_ng_128 {
			n = wnaf_ng_128[i]
			if n > 0 {
				r.AddXY(r, &pre_g_128[((n)-1)/2])
			} else if n != 0 {
				pre_g_128[(-(n)-1)/2].Neg(&tmpa)
				r.AddXY(r, &tmpa)
			}
		}
	}
}

func (a *XYZ) precomp(w int) (pre []XYZ) {
	var d XYZ
	pre = make([]XYZ, (1 << (uint(w) - 2)))
	pre[0] = *a
	pre[0].Double(&d)
	for i := 1; i < len(pre); i++ {
		d.Add(&pre[i], &pre[i-1])
	}
	return
}

func (a *XYZ) mul_lambda(r *XYZ) {
	*r = *a
	r.X.Mul(&r.X, &TheCurve.beta)
}

// same_point compares the affine coordinates, as the jacobian ones may differ for the same point
func same_point(a, b XYZ) bool {
	var aa, bb XY
	aa.SetXYZ(&a)
	bb.SetXYZ(&b)
	if a.Infinity || b.Infinity {
		return a.Infinity == b.Infinity
	}
	aa.X.Normalize()
	aa.Y.Normalize()
	bb.X.Normalize()
	bb.Y.Normalize()
	return aa.X.Equals(&bb.X) && aa.Y.Equals(&bb.Y)
}

// edge_scalar often returns a scalar close to zero, to the order, to 2^128 or to a multiple of lambda
func edge_scalar(rnd *rand.Rand) (n Number) {
	n.SetInt64(int64(rnd.Intn(40)))
	switch rnd.Intn(8) {
	case 0:
	case 1:
		n.Sub(&TheCurve.Order.Int, &n.Int)
	case 2:
		n.mod_mul(&n, &TheCurve.lambda, &TheCurve.Order)
	case 3:
		var x Number
		x.Lsh(BigInt1, 128)
		n.Sub(&x.Int, &n.Int)
	default:
		return rand_scalar(rnd)
	}
	n.mod(&TheCurve.Order)
	return
}

func TestECmultRandom(t *testing.T) {
	for seed := int64(1); seed <= 8; seed++ {
		seed := seed
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			test_ecmult_random(t, rand.New(rand.NewSource(seed)), 2500)
		})
	}
}

func test_ecmult_random(t *testing.T, rnd *rand.Rand, cnt int) {
	infs := 0
	for i := 0; i < cnt; i++ {
		var p, res, ref XYZ
		k, na, ng := edge_scalar(rnd), edge_scalar(rnd), edge_scalar(rnd)
		if k.is_zero() {
			p.Infinity = true
		} else {
			var zero Number
			var g XYZ
			g.SetXY(&TheCurve.G)
			g.ecmult_ref(&p, &k, &zero) // Z is not 1 here
			if i%2 == 0 {
				var a XY
				a.SetXYZ(&p)
				p.SetXY(&a)
			}
		}
		if i%5 == 0 {
			// na*a + ng*G = 0
			ng.mod_mul(&k, &na, &TheCurve.Order)
			ng.sub(&TheCurve.Order, &ng)
			ng.mod(&TheCurve.Order)
		} else if i%5 == 1 {
			// na*a = ng*G
			ng.mod_mul(&k, &na, &TheCurve.Order)
		}
		org := p
		p.ecmult_ref(&ref, &na, &ng)
		p = org
		p.ECmult(&res, &na, &ng)
		if p != org {
			t.Fatal("ECmult has modified its input")
		}
		if !same_point(res, ref) {
			t.Fatal("ECmult mismatch for", k.String(), na.String(), ng.String())
		}
		if ref.Infinity {
			infs++
		}
		p.ECmult(&p, &na, &ng)
		if !same_point(p, ref) {
			t.Fatal("in-place ECmult mismatch for", k.String(), na.String(), ng.String())
		}
	}
	if infs < cnt/10 {
		t.Error("too few results at infinity:", infs)
	}
}

// rand_field returns a normalized element, often having many zeros or ones
func rand_field(rnd *rand.Rand) (f Field) {
	var b [32]byte
	rnd.Read(b[:])
	for i := range b {
		switch rnd.Intn(4) {
		case 0:
			b[i] = 0
		case 1:
			b[i] = 0xff
		}
	}
	f.SetB32(b[:])
	f.Normalize()
	return
}

func TestFieldHalf(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 100000; i++ {
		a := rand_field(rnd)
		if i%2 != 0 {
			a.MulInt(3)
		}
		h := a
		h.half()
		h.MulInt(2)
		h.Normalize()
		a.Normalize()
		if !h.Equals(&a) {
			t.Fatal("half failed for", a.String())
		}
	}
}

func TestFieldIsZeroRaw(t *testing.T) {
	var zero, one Field
	one.SetInt(1)
	rnd := rand.New(rand.NewSource(1))
	if !zero.is_zero_raw() || one.is_zero_raw() {
		t.Fatal("wrong result for 0 or 1")
	}
	for i := 0; i < 100000; i++ {
		// a - a, with different magnitudes, gives various multiples of the prime
		a := rand_field(rnd)
		var z Field
		switch i % 3 {
		case 0:
			a.Negate(&z, 1)
		case 1:
			a.Negate(&z, 2)
		case 2:
			a.Negate(&z, 5)
		}
		z.SetAdd(&a)
		if !z.is_zero_raw() {
			t.Fatal("zero not detected for", a.String())
		}
		z.SetAdd(&one)
		if z.is_zero_raw() {
			t.Fatal("one taken for zero for", a.String())
		}
		if a.is_zero_raw() != a.IsZero() {
			t.Fatal("wrong result for", a.String())
		}
	}
}
