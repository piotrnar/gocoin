package secp256k1

import (
	"fmt"
	"math/big"
	"math/bits"
)


type XYZ struct {
	X, Y, Z Field
	Infinity bool
}

func (gej XYZ) Print(lab string) {
	if gej.Infinity {
		fmt.Println(lab + " - INFINITY")
		return
	}
	fmt.Println(lab + ".X", gej.X.String())
	fmt.Println(lab + ".Y", gej.Y.String())
	fmt.Println(lab + ".Z", gej.Z.String())
}


func (r *XYZ) SetXY(a *XY) {
	r.Infinity = a.Infinity
	r.X = a.X
	r.Y = a.Y
	r.Z.SetInt(1)
}

func (r *XYZ) IsInfinity() bool {
	return r.Infinity
}

func (a *XYZ) IsValid() bool {
	if a.Infinity {
		return false
	}
	var y2, x3, z2, z6 Field
	a.Y.Sqr(&y2)
	a.X.Sqr(&x3); x3.Mul(&x3, &a.X)
	a.Z.Sqr(&z2)
	z2.Sqr(&z6); z6.Mul(&z6, &z2)
	z6.MulInt(7)
	x3.SetAdd(&z6)
	y2.Normalize()
	x3.Normalize()
	return y2.Equals(&x3)
}

func (a *XYZ) get_x(r *Field) {
	var zi2 Field
	a.Z.InvVar(&zi2)
	zi2.Sqr(&zi2)
	a.X.Mul(r, &zi2)
}

// eq_x returns true if the affine X coordinate of a (which must not be infinity) equals x.
// It compares x*Z^2 with the jacobian X, so no field inversion is needed.
// The magnitude of x must not exceed 8 (a normalized value is always fine).
func (a *XYZ) eq_x(x *Field) bool {
	var r, ax Field
	a.Z.Sqr(&r)
	r.Mul(&r, x)
	r.Normalize()
	ax = a.X
	ax.Normalize()
	return r.Equals(&ax)
}

func (a *XYZ) Normalize() {
	a.X.Normalize()
	a.Y.Normalize()
	a.Z.Normalize()
}

func (a *XYZ) Equals(b *XYZ) bool {
	if a.Infinity != b.Infinity {
		return false
	}
	// TODO: is the normalize really needed here?
	a.Normalize()
	b.Normalize()
	return a.X.Equals(&b.X) && a.Y.Equals(&b.Y) && a.Z.Equals(&b.Z)
}


// nat_bits returns cnt bits (cnt must be smaller than the word size)
// of the absolute value x, starting from the bit number pos.
func nat_bits(x []big.Word, pos, cnt uint) (res uint) {
	i := pos / bits.UintSize
	if i >= uint(len(x)) {
		return 0
	}
	off := pos % bits.UintSize
	res = uint(x[i]) >> off
	if off+cnt > bits.UintSize && i+1 < uint(len(x)) {
		res |= uint(x[i+1]) << (bits.UintSize - off)
	}
	return res & ((1 << cnt) - 1)
}

// ecmult_wnaf converts a into its wNAF representation, so that:
//
//	a = sum(wnaf[i] * 2^i), for i from 0 to ret-1
//
// Each non-zero wnaf[i] is odd and its absolute value is below 2^(w-1).
// The slice must be able to hold one element more than the bit length of a.
// A negative number gives the digits of its absolute value, with the opposite signs.
// It reads the bits directly from a, without modifying or copying it (no memory allocations).
func ecmult_wnaf(wnaf []int, a *Number, w uint) (ret int) {
	words := a.Int.Bits()
	nbits := uint(a.Int.BitLen())
	sign := 1
	if a.Int.Sign() < 0 {
		sign = -1
	}

	var bit, carry uint
	for bit < nbits || carry != 0 {
		if nat_bits(words, bit, 1) == carry {
			bit++
			continue
		}
		// the lowest bit differs from the carry, so the word is always odd
		word := int(nat_bits(words, bit, w) + carry)
		carry = uint(word>>(w-1)) & 1
		word -= int(carry << w)
		for ret < int(bit) {
			wnaf[ret] = 0
			ret++
		}
		wnaf[ret] = sign * word
		ret++
		bit += w
	}
	return
}

func (a *XYZ) Neg(r *XYZ) {
	r.Infinity = a.Infinity
	r.X = a.X
	r.Y = a.Y
	r.Z = a.Z
	r.Y.Normalize()
	r.Y.Negate(&r.Y, 1)
}

func (a *XYZ) Double(r *XYZ) {
	var t1, t2, t3, t4, t5 Field

	t5 = a.Y
	t5.Normalize()
	if (a.Infinity || t5.IsZero()) {
		r.Infinity = true
		return
	}

	t5.Mul(&r.Z, &a.Z)
	r.Z.MulInt(2)
	a.X.Sqr(&t1)
	t1.MulInt(3)
	t1.Sqr(&t2)
	t5.Sqr(&t3)
	t3.MulInt(2)
	t3.Sqr(&t4)
	t4.MulInt(2)
	a.X.Mul(&t3, &t3)
	r.X = t3
	r.X.MulInt(4)
	r.X.Negate(&r.X, 4)
	r.X.SetAdd(&t2)
	t2.Negate(&t2, 1)
	t3.MulInt(6)
	t3.SetAdd(&t2)
	t1.Mul(&r.Y, &t3)
	t4.Negate(&t2, 2)
	r.Y.SetAdd(&t2)
	r.Infinity = false
}


func (a *XYZ) AddXY(r *XYZ, b *XY) {
	if a.Infinity {
		r.Infinity = b.Infinity
		r.X = b.X
		r.Y = b.Y
		r.Z.SetInt(1)
		return
	}
	if b.Infinity {
		*r = *a
		return
	}
	r.Infinity = false
	var z12, u1, u2, s1, s2 Field
	a.Z.Sqr(&z12)
	u1 = a.X
	u1.Normalize()
	b.X.Mul(&u2, &z12)
	s1 = a.Y
	s1.Normalize()
	b.Y.Mul(&s2, &z12)
	s2.Mul(&s2, &a.Z)
	u1.Normalize()
	u2.Normalize()

	if u1.Equals(&u2) {
		s1.Normalize()
		s2.Normalize()
		if (s1.Equals(&s2)) {
			a.Double(r)
		} else {
			r.Infinity = true
		}
		return
	}

	var h, i, i2, h2, h3, t Field
	u1.Negate(&h, 1)
	h.SetAdd(&u2)
	s1.Negate(&i, 1)
	i.SetAdd(&s2)
	i.Sqr(&i2)
	h.Sqr(&h2)
	h.Mul(&h3, &h2)
	r.Z = a.Z
	r.Z.Mul(&r.Z, &h)
	u1.Mul(&t, &h2)
	r.X = t
	r.X.MulInt(2)
	r.X.SetAdd(&h3)
	r.X.Negate(&r.X, 3)
	r.X.SetAdd(&i2)
	r.X.Negate(&r.Y, 5)
	r.Y.SetAdd(&t)
	r.Y.Mul(&r.Y, &i)
	h3.Mul(&h3, &s1)
	h3.Negate(&h3, 1)
	r.Y.SetAdd(&h3)
}


func (a *XYZ) Add(r, b *XYZ) {
	if a.Infinity {
		*r = *b
		return
	}
	if b.Infinity {
		*r = *a
		return
	}
	r.Infinity = false
	var z22, z12, u1, u2, s1, s2 Field

	b.Z.Sqr(&z22)
	a.Z.Sqr(&z12)
	a.X.Mul(&u1, &z22)
	b.X.Mul(&u2, &z12)
	a.Y.Mul(&s1, &z22)
	s1.Mul(&s1, &b.Z)
	b.Y.Mul(&s2, &z12)
	s2.Mul(&s2, &a.Z)
	u1.Normalize()
	u2.Normalize()
	if u1.Equals(&u2) {
		s1.Normalize()
		s2.Normalize()
		if s1.Equals(&s2) {
			a.Double(r)
		} else {
			r.Infinity = true
		}
		return
	}
	var h, i, i2, h2, h3, t Field

	u1.Negate(&h, 1)
	h.SetAdd(&u2)
	s1.Negate(&i, 1)
	i.SetAdd(&s2)
	i.Sqr(&i2)
	h.Sqr(&h2)
	h.Mul(&h3, &h2)
	a.Z.Mul(&r.Z, &b.Z)
	r.Z.Mul(&r.Z, &h)
	u1.Mul(&t, &h2)
	r.X = t
	r.X.MulInt(2)
	r.X.SetAdd(&h3)
	r.X.Negate(&r.X, 3)
	r.X.SetAdd(&i2)
	r.X.Negate(&r.Y, 5)
	r.Y.SetAdd(&t)
	r.Y.Mul(&r.Y, &i)
	h3.Mul(&h3, &s1)
	h3.Negate(&h3, 1)
	r.Y.SetAdd(&h3)
}


// r = a*G
func ECmultGen(r *XYZ, a *Number) {
	init_prec()
	var n Number;
	n.Set(&a.Int)
	r.SetXY(&prec[0][n.rsh_x(4)])
	for j:=1; j<64; j++ {
		r.AddXY(r, &prec[j][n.rsh_x(4)])
	}
	r.AddXY(r, &fin)
}
