package script

import (
	"encoding/hex"
	"fmt"
	"github.com/piotrnar/gocoin/lib/btc"
)

const nMaxNumSize = 4

type scrStack struct {
	data [][]byte
}

// smallInts are the numbers from 0 to 16, the way they are kept on the stack.
// It is safe to share them, as the content of the elements is never modified.
var smallInts [17][]byte

func init() {
	for i := 1; i < len(smallInts); i++ {
		smallInts[i] = []byte{byte(i)}
	}
}

// condStack keeps the state of the nested OP_IF blocks. There can be a huge number of them (tapscript
// has no limit of opcodes) and we need to know before each opcode whether it shall be executed, so do not
// keep all the values - the position of the first false one is enough, as there is no way to reach above it.
type condStack struct {
	size        int
	first_false int // counting from one, zero if all the values are true
}

func (s *condStack) allTrue() bool {
	return s.first_false == 0
}

func (s *condStack) push(v bool) {
	s.size++
	if !v && s.first_false == 0 {
		s.first_false = s.size
	}
}

// pop must not be called on an empty stack
func (s *condStack) pop() {
	if s.first_false == s.size {
		s.first_false = 0
	}
	s.size--
}

// toggleTop negates the top value. It must not be called on an empty stack.
func (s *condStack) toggleTop() {
	switch s.first_false {
	case 0:
		s.first_false = s.size
	case s.size:
		s.first_false = 0
	} // otherwise it does not matter, as there is a false value below the top one
}

func (s *scrStack) copy_from(x *scrStack) {
	// leave some space for the elements that the script is going to push
	s.data = append(make([][]byte, 0, len(x.data)+4), x.data...)
}

func (s *scrStack) push(d []byte) {
	s.data = append(s.data, d)
}

func (s *scrStack) pushBool(v bool) {
	s.pushInt(b2i(v))
}

func (s *scrStack) pushInt(val int64) {
	if val >= 0 && val < int64(len(smallInts)) {
		s.data = append(s.data, smallInts[val])
		return
	}

	var negative bool

	if val < 0 {
		negative = true
		val = -val
	}
	var d []byte

	for val != 0 {
		d = append(d, byte(val))
		val >>= 8
	}

	if negative {
		if (d[len(d)-1] & 0x80) != 0 {
			d = append(d, 0x80)
		} else {
			d[len(d)-1] |= 0x80
		}
	} else if (d[len(d)-1] & 0x80) != 0 {
		d = append(d, 0x00)
	}

	s.data = append(s.data, d)
}

func bts2int(d []byte) (res int64) {
	if len(d) > nMaxNumSize {
		panic("Int on the stack is too long")
		// Make sure this panic is captured in evalScript (cause the script to fail, not crash)
	}

	if len(d) == 0 {
		return
	}

	var i int
	for i < len(d)-1 {
		res |= int64(d[i]) << uint(i*8)
		i++
	}

	if (d[i] & 0x80) != 0 {
		res |= int64(d[i]&0x7f) << uint(i*8)
		res = -res
	} else {
		res |= int64(d[i]) << uint(i*8)
	}

	return
}

func bts2int_ext(d []byte, max_bytes int, forcemin bool) (res int64) {
	if len(d) > max_bytes {
		panic("bts2int_ext: Int on the stack is too long")
		// Make sure this panic is captured in evalScript (cause the script to fail, not crash)
	}

	if len(d) == 0 {
		return
	}

	if forcemin && !is_minimal(d) {
		panic("bts2int_ext: Not a minimal length")
	}

	var i int
	for i < len(d)-1 {
		res |= int64(d[i]) << uint(i*8)
		i++
	}

	if (d[i] & 0x80) != 0 {
		res |= int64(d[i]&0x7f) << uint(i*8)
		res = -res
	} else {
		res |= int64(d[i]) << uint(i*8)
	}

	return
}

func bts2bool(d []byte) bool {
	if len(d) == 0 {
		return false
	}
	for i := 0; i < len(d)-1; i++ {
		if d[i] != 0 {
			return true
		}
	}
	return (d[len(d)-1] & 0x7f) != 0 // -0 (0x80) is also false (I hope..)
}

func is_minimal(d []byte) bool {
	// Check that the number is encoded with the minimum possible
	// number of bytes.
	if len(d) > 0 {
		// If the most-significant-byte - excluding the sign bit - is zero
		// then we're not minimal. Note how this test also rejects the
		// negative-zero encoding, 0x80.
		if (d[len(d)-1] & 0x7f) == 0 {
			// One exception: if there's more than one byte and the most
			// significant bit of the second-most-significant-byte is set
			// it would conflict with the sign bit. An example of this case
			// is +-255, which encode to 0xff00 and 0xff80 respectively.
			// (big-endian).
			if len(d) <= 1 || (d[len(d)-2]&0x80) == 0 {
				return false
			}
		}
	}
	return true
}

func (s *scrStack) popInt(check_for_min bool) int64 {
	d := s.pop()
	if check_for_min && !is_minimal(d) {
		panic("Not minimal value")
	}
	return bts2int(d)
}

func (s *scrStack) popBool() bool {
	return bts2bool(s.pop())
}

func (s *scrStack) top(idx int) (d []byte) {
	return s.data[len(s.data)+idx]
}

func (s *scrStack) at(idx int) (d []byte) {
	return s.data[idx]
}

func (s *scrStack) topInt(idx int, check_for_min bool) int64 {
	d := s.data[len(s.data)+idx]
	if check_for_min && !is_minimal(d) {
		panic("Not minimal value")
	}
	return bts2int(d)
}

func (s *scrStack) topBool(idx int) bool {
	return bts2bool(s.data[len(s.data)+idx])
}

func (s *scrStack) pop() (d []byte) {
	l := len(s.data)
	if l == 0 {
		panic("stack is empty")
	}
	d = s.data[l-1]
	s.data = s.data[:l-1]
	return
}

func (s *scrStack) size() int {
	return len(s.data)
}

func (s *scrStack) print() {
	fmt.Println(len(s.data), "elements on stack:")
	for i := range s.data {
		fmt.Printf("%3d: len=%d, data:%s\n", i, len(s.data[i]), hex.EncodeToString(s.data[i]))
	}
}

func (s *scrStack) resize(siz int) {
	s.data = s.data[:siz]
}

func (s *scrStack) GetSerializeSize() (res int) {
	res += btc.VLenSize(uint64(len(s.data)))
	for _, d := range s.data {
		res += btc.VLenSize(uint64(len(d)))
		res += len(d)
	}
	return
}
