//go:build amd64 && !purego

package secp256k1

// The functions from field_mul_amd64.s give exactly the same results (all the limbs)
// as field_mul_go and field_sqr_go. Use "-tags purego" to build without them.

//go:noescape
func field_mul_asm(r, a, b *Field)

//go:noescape
func field_sqr_asm(r, a *Field)

// Mul sets r = a*b. The magnitudes of a and b must not exceed 8. All the pointers may be the same.
func (a *Field) Mul(r, b *Field) {
	field_mul_asm(r, a, b)
}

// Sqr sets r = a*a. The magnitude of a must not exceed 8. r and a may be the same.
func (a *Field) Sqr(r *Field) {
	field_sqr_asm(r, a)
}
