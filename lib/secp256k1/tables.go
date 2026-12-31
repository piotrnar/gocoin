package secp256k1

import "sync"

// The tables with precalculated multiples of G are not calculated until they are needed for the first
// time, so they neither slow down starting of the programs, nor take their memory if not used.

const pre_g_size = 1 << (WINDOW_G - 2)

var (
	// pre_g[i] = (2*i+1)*G, pre_g_128[i] = (2*i+1)*2^128*G - used by ECmult; call init_pre_g() first
	pre_g, pre_g_128 []XY
	pre_g_once       sync.Once

	// prec[j][i] = (i+1)*16^j*G, fin = -(sum of all prec[j][0]) - used by ECmultGen; call init_prec() first
	prec      [64][16]XY
	fin       XY
	prec_once sync.Once
)

func init_pre_g() {
	pre_g_once.Do(calc_pre_g)
}

func init_prec() {
	prec_once.Do(calc_prec)
}

// batch_add sets r[i] = a[i] + b[i%len(b)], or 2*a[i] if both the points are the same.
// It costs only one field inversion for all of them, no matter how many there are.
//
// All the points must be normalized, and so are the results. There must be no points at infinity,
// neither in the input, nor in the results. r may be the same slice as a or b, but not overlap them partially.
func batch_add(r, a, b []XY) {
	var inv, d, l, t, x, y Field

	// the slope's denominator: x2-x1 or (when doubling) 2*y1
	denominator := func(p, q *XY) {
		if p.X.Equals(&q.X) {
			d = p.Y
			d.MulInt(2)
		} else {
			p.X.Negate(&d, 1)
			d.SetAdd(&q.X)
		}
	}

	// prod[i] is the product of all the denominators before i
	prod := make([]Field, len(r))
	inv.SetInt(1)
	for i := range r {
		prod[i] = inv
		denominator(&a[i], &b[i%len(b)])
		inv.Mul(&inv, &d)
	}
	inv.InvVar(&inv)

	for i := len(r) - 1; i >= 0; i-- {
		p, q := &a[i], &b[i%len(b)]

		// here inv is the inverse of the product of all the denominators up to (and including) i
		denominator(p, q)
		inv.Mul(&l, &prod[i])
		inv.Mul(&inv, &d)

		// the slope's numerator: y2-y1 or (when doubling) 3*x1^2
		if p.X.Equals(&q.X) {
			p.X.Sqr(&t)
			t.MulInt(3)
		} else {
			p.Y.Negate(&t, 1)
			t.SetAdd(&q.Y)
		}
		l.Mul(&l, &t)

		// x3 = l^2 - x1 - x2
		l.Sqr(&x)
		t = p.X
		t.SetAdd(&q.X)
		t.Negate(&t, 2)
		x.SetAdd(&t)
		x.Normalize()

		// y3 = l*(x1 - x3) - y1
		x.Negate(&t, 1)
		t.SetAdd(&p.X)
		l.Mul(&y, &t)
		p.Y.Negate(&t, 1)
		y.SetAdd(&t)
		y.Normalize()

		r[i].SetXY(&x, &y)
	}
}

// set_xyz_normalized sets r to the normalized affine coordinates of a, without modifying a.
func (r *XY) set_xyz_normalized(a *XYZ) {
	t := *a
	r.SetXYZ(&t)
	r.X.Normalize()
	r.Y.Normalize()
}

// calc_odd_multiples returns the points g, 3*g, 5*g, ...
func calc_odd_multiples(g *XY) []XY {
	res := make([]XY, pre_g_size)
	res[0] = *g
	step := []XY{*g}
	batch_add(step, step, step)
	for n := 1; n < len(res); n *= 2 {
		// step = 2*n*g, so adding it to the first n points gives the next n
		batch_add(res[n:2*n], res[:n], step)
		batch_add(step, step, step)
	}
	return res
}

func calc_pre_g() {
	var g_128 XY
	var p XYZ

	p.SetXY(&TheCurve.G)
	for i := 0; i < 128; i++ {
		p.double_fast(&p)
	}
	g_128.set_xyz_normalized(&p)

	pre_g = calc_odd_multiples(&TheCurve.G)
	pre_g_128 = calc_odd_multiples(&g_128)
}

func calc_prec() {
	const rows = len(prec)
	const cols = len(prec[0])
	var p, sum XYZ

	// multiples[i*rows+j] = (i+1)*16^j*G
	multiples := make([]XY, cols*rows)

	p.SetXY(&TheCurve.G)
	sum.Infinity = true
	for j := 0; j < rows; j++ {
		multiples[j].set_xyz_normalized(&p)
		sum.AddXY(&sum, &multiples[j])
		for i := 0; i < 4; i++ {
			p.double_fast(&p)
		}
	}

	for n := 1; n < cols; n *= 2 {
		// adding n*16^j*G to the first n multiples gives the next n
		batch_add(multiples[n*rows:2*n*rows], multiples[:n*rows], multiples[(n-1)*rows:n*rows])
	}

	for j := range prec {
		for i := range prec[j] {
			prec[j][i] = multiples[i*rows+j]
		}
	}

	fin.set_xyz_normalized(&sum)
	fin.Neg(&fin)
	fin.Y.Normalize()
}
