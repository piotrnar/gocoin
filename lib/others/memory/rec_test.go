package memory

import "testing"

func TestRec(t *testing.T) {
	a := NewAllocator()
	for _, size := range []int{0, 1, 32, 63, 64, 65, 5000, a.MaxSharedSize, 3 << 20} {
		r := a.Malloc(size)
		if r.Len() != size || len(r.Bytes()) != size || cap(r.Bytes()) != size {
			t.Error("bad length for size", size)
		}
		a.Extend(r)
		if r.Len() < size || (r.Len()+RecHeaderSize)&7 != 0 {
			t.Error("not extended properly", size, r.Len())
		}
		for i := range r.Bytes() { // must not damage the neighbors nor the header
			r.Bytes()[i] = 0xff
		}
		a.Free(r)
	}
	if a.Allocs.Load() != 0 || a.PrivateMmaps.Load() != 0 {
		t.Error("memory not freed")
	}

	buf := make([]byte, 100+RecBufferExtra+8)
	for i := 0; i < 8; i++ { // any alignment of the buffer
		r := RecInBuffer(buf[i:i+100+RecBufferExtra], 100)
		if copy(r.Bytes(), buf) != 100 || r.Len() != 100 {
			t.Error("bad record in buffer", i)
		}
	}
}
