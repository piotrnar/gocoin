package btc

import (
	"bytes"
	"testing"
)

func TestNonCanonicalVLen(t *testing.T) {
	// a segwit tx with one input, one output and one witness item
	parts := [][]byte{
		{1, 0, 0, 0, 0, 1},          // version, marker and flag
		{1},                         // inputs count
		bytes.Repeat([]byte{1}, 36), // prevout
		{0},                         // script sig length
		{0, 0, 0, 0},                // sequence
		{1},                         // outputs count
		make([]byte, 8),             // value
		{0},                         // pk script length
		{1},                         // witness items count
		{0},                         // witness item length
		{0, 0, 0, 0},                // lock time
	}
	counts := []int{1, 3, 5, 7, 8, 9} // which parts are var_ints

	raw := bytes.Join(parts, nil)
	if tx, n := NewTx(raw); tx == nil || n != len(raw) {
		t.Fatal("Correct tx rejected")
	}

	for _, idx := range counts {
		mod := append([][]byte(nil), parts...)
		mod[idx] = []byte{0xfd, parts[idx][0], 0}
		if tx, _ := NewTx(bytes.Join(mod, nil)); tx != nil {
			t.Error("Non canonical var_int accepted in part", idx)
		}
	}

	// the number of txs in a block
	bl := append(make([]byte, 80), 1)
	if _, er := NewBlock(append(bl, raw...)); er != nil {
		t.Fatal(er.Error())
	}
	b, er := NewBlock(append(append(make([]byte, 80), 0xfd, 1, 0), raw...))
	if er == nil || b.BuildTxList() == nil {
		t.Error("Non canonical tx count accepted")
	}
}
