package secp256k1

// The functions from this file do not normalize the field elements, so their magnitudes matter:
// a value of magnitude m has all its limbs not bigger than 2*m times the maximum limbs
// of a normalized one.
// Mul and Sqr accept magnitudes up to 8 and return 1, SetAdd sums them up, MulInt multiplies them,
// Negate(r, m) takes a value of up to m and returns m+1, half() turns m into m/2+1.
//
// The accumulator (XYZ) always has X and Y of a magnitude up to 4, and Z of 1.

// number of the precomputed odd multiples of the public key
const pre_a_size = 1 << (WINDOW_A - 2)

// double_fast sets r = 2*a (3M + 4S). r and a may be the same.
// Y of a valid point is never zero, as the order of the curve is odd.
func (a *XYZ) double_fast(r *XYZ) {
	if a.Infinity {
		r.Infinity = true
		return
	}

	var l, s, t Field

	r.Infinity = false
	a.Y.Mul(&r.Z, &a.Z) // Z3 = Y1*Z1
	a.Y.Sqr(&s)         // S = Y1^2
	a.X.Sqr(&l)
	l.MulInt(3)
	l.half() // L = (3/2)*X1^2 (2)
	s.Negate(&t, 1)
	t.Mul(&t, &a.X) // T = -X1*S (1)
	l.Sqr(&r.X)
	r.X.SetAdd(&t)
	r.X.SetAdd(&t) // X3 = L^2 + 2*T (3)
	s.Sqr(&s)      // S^2 (1)
	t.SetAdd(&r.X) // T + X3 (4)
	t.Mul(&r.Y, &l)
	r.Y.SetAdd(&s)
	r.Y.Negate(&r.Y, 2) // Y3 = -(L*(T + X3) + S^2) (3)
}

// add_fast sets r = a + (bx, by), where bz is what a.Z would be, if b was expressed on the same curve as a.
// So bz is just a.Z when (bx, by) are normal affine coordinates (8M + 3S).
// The magnitudes of bx and by must not exceed 8. r and a may be the same.
// Unless a = +/-b, h gets the ratio r.Z / a.Z (of a magnitude 6). a must not be infinity.
func (a *XYZ) add_fast(r *XYZ, bx, by, bz, h *Field) {
	var z2, u2, s2, i, h2, h3, t Field

	bz.Sqr(&z2)
	bx.Mul(&u2, &z2)
	by.Mul(&s2, &z2)
	s2.Mul(&s2, bz)

	a.X.Negate(h, 4)
	h.SetAdd(&u2) // H = U2 - X1 (6)
	s2.Negate(&i, 1)
	i.SetAdd(&a.Y) // I = Y1 - S2 (6)

	if h.is_zero_raw() {
		if i.is_zero_raw() {
			a.double_fast(r)
		} else {
			r.Infinity = true
		}
		return
	}

	r.Infinity = false
	a.Z.Mul(&r.Z, h) // Z3 = Z1*H
	h.Sqr(&h2)
	h2.Negate(&h2, 1) // -H^2 (2)
	h2.Mul(&h3, h)    // -H^3 (1)
	a.X.Mul(&t, &h2)  // T = -X1*H^2 (1)
	h3.Mul(&s2, &a.Y) // -Y1*H^3 (1)
	i.Sqr(&r.X)
	r.X.SetAdd(&h3)
	r.X.SetAdd(&t)
	r.X.SetAdd(&t) // X3 = I^2 - H^3 - 2*X1*H^2 (4)
	t.SetAdd(&r.X) // (5)
	t.Mul(&r.Y, &i)
	r.Y.SetAdd(&s2) // Y3 = I*(X3 - X1*H^2) - Y1*H^3 (2)
}

// precomp_same_z calculates the odd multiples of a (1*a, 3*a, 5*a, ...), all having the same Z coordinate.
//
// It means that pre holds affine points of the isomorphic curve y^2 = x^3 + 7*z^6, on which they can be
// added using the cheaper formula for the affine points, as the formulas do not depend on the curve's
// constant. Multiplying Z of the result by z brings it back to secp256k1.
//
// a must not be infinity.
func (a *XYZ) precomp_same_z(pre *[pre_a_size]XY, z *Field) {
	var d, p XYZ
	var h [pre_a_size]Field // h[i] is the ratio between Z of pre[i] and of pre[i-1]
	var zs, z2, z3 Field

	p = *a
	p.Normalize()
	p.double_fast(&d)

	// go to the curve on which 2*a is affine
	d.Z.Sqr(&z2)
	z2.Mul(&z3, &d.Z)
	p.X.Mul(&p.X, &z2)
	p.Y.Mul(&p.Y, &z3)

	pre[0].SetXY(&p.X, &p.Y)
	for i := 1; i < pre_a_size; i++ {
		// the order of the curve is a huge prime, so it never adds two points with the same X
		p.add_fast(&p, &d.X, &d.Y, &p.Z, &h[i])
		pre[i].SetXY(&p.X, &p.Y)
	}
	p.Z.Mul(z, &d.Z)

	// bring all the points to Z of the last one
	zs.SetInt(1)
	for i := pre_a_size - 2; i >= 0; i-- {
		zs.Mul(&zs, &h[i+1])
		zs.Sqr(&z2)
		z2.Mul(&z3, &zs)
		pre[i].X.Mul(&pre[i].X, &z2)
		pre[i].Y.Mul(&pre[i].Y, &z3)
	}
}

// wnaf_get returns the point for the given (non-zero) wNAF digit, from a table with odd multiples.
func wnaf_get(pre []XY, n int, y *Field) (x *Field) {
	if n > 0 {
		p := &pre[(n-1)/2]
		*y = p.Y
		return &p.X
	}
	p := &pre[(-n-1)/2]
	p.Y.Negate(y, 4)
	return &p.X
}

// add_pre_a adds a point from a table made with precomp_same_z.
func (r *XYZ) add_pre_a(pre []XY, n int) {
	var y, h Field
	x := wnaf_get(pre, n, &y)
	if r.Infinity {
		r.Infinity = false
		r.X = *x
		r.Y = y
		r.Y.Normalize()
		r.Z.SetInt(1)
		return
	}
	r.add_fast(r, x, &y, &r.Z, &h)
}

// add_pre_g adds a point from a table with points of secp256k1, while r is on the isomorphic curve of the given z.
func (r *XYZ) add_pre_g(pre []XY, n int, z *Field) {
	var y, h, bz Field
	x := wnaf_get(pre, n, &y)
	if r.Infinity {
		var z2 Field
		r.Infinity = false
		z.Sqr(&z2)
		x.Mul(&r.X, &z2)
		z2.Mul(&z2, z)
		y.Mul(&r.Y, &z2)
		r.Z.SetInt(1)
		return
	}
	r.Z.Mul(&bz, z)
	r.add_fast(r, x, &y, &bz, &h)
}

// ECmult sets r = na*a + ng*G. r and a may be the same.
func (a *XYZ) ECmult(r *XYZ, na, ng *Number) {
	var na_1, na_lam, ng_1, ng_128 Number
	var wnaf_na_1, wnaf_na_lam, wnaf_ng_1, wnaf_ng_128 [129]int
	var bits_na_1, bits_na_lam int
	var pre_a_1, pre_a_lam [pre_a_size]XY
	var z Field

	if a.Infinity || na.is_zero() {
		z.SetInt(1)
	} else {
		// split na into na_1 and na_lam (where na = na_1 + na_lam*lambda, and na_1 and na_lam are ~128 bit)
		na.split_exp(&na_1, &na_lam)
		bits_na_1 = ecmult_wnaf(wnaf_na_1[:], &na_1, WINDOW_A)
		bits_na_lam = ecmult_wnaf(wnaf_na_lam[:], &na_lam, WINDOW_A)

		// calculate odd multiples of a and of a*lambda (which only needs X to be multiplied by beta)
		a.precomp_same_z(&pre_a_1, &z)
		for i := range pre_a_1 {
			pre_a_1[i].X.Mul(&pre_a_lam[i].X, &TheCurve.beta)
			pre_a_lam[i].Y = pre_a_1[i].Y
		}
	}

	if !ng.is_zero() {
		init_pre_g()
	}

	// split ng into ng_1 and ng_128 (where gn = gn_1 + gn_128*2^128, and gn_1 and gn_128 are ~128 bit)
	ng.split(&ng_1, &ng_128, 128)
	bits_ng_1 := ecmult_wnaf(wnaf_ng_1[:], &ng_1, WINDOW_G)
	bits_ng_128 := ecmult_wnaf(wnaf_ng_128[:], &ng_128, WINDOW_G)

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

	// ecmult_wnaf does not write above the returned length, so the remaining digits are zeros
	r.Infinity = true
	for i := bits - 1; i >= 0; i-- {
		r.double_fast(r)
		if n := wnaf_na_1[i]; n != 0 {
			r.add_pre_a(pre_a_1[:], n)
		}
		if n := wnaf_na_lam[i]; n != 0 {
			r.add_pre_a(pre_a_lam[:], n)
		}
		if n := wnaf_ng_1[i]; n != 0 {
			r.add_pre_g(pre_g, n, &z)
		}
		if n := wnaf_ng_128[i]; n != 0 {
			r.add_pre_g(pre_g_128, n, &z)
		}
	}

	// go back to secp256k1
	if !r.Infinity {
		r.Z.Mul(&r.Z, &z)
	}
}
