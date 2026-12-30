//go:build !amd64 || purego

package secp256k1

// Mul sets r = a*b. The magnitudes of a and b must not exceed 8. All the pointers may be the same.
func (a *Field) Mul(r, b *Field) {
	field_mul_go(r, a, b)
}

// Sqr sets r = a*a. The magnitude of a must not exceed 8. r and a may be the same.
func (a *Field) Sqr(r *Field) {
	field_sqr_go(r, a)
}
