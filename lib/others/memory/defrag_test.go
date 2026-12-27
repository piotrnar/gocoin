package memory

import "testing"

// TestDefragEmptyPages checks that the pages without any records are given back to the system.
func TestDefragEmptyPages(t *testing.T) {
	a := NewAllocator()
	a.DefragFromPages, a.DefragToPages = 0, 0
	recs := make([]*[]byte, 200000)
	for i := range recs {
		recs[i] = a.Malloc(100)
	}
	keep := recs[0]
	(*keep)[99] = 77
	for _, r := range recs[1:] {
		a.Free(r)
	}
	a.DefragAllImproved(func(old, moved *[]byte) {
		if old != keep {
			t.Error("moved a record that is not there")
		}
		keep = moved
	})
	if n := a.SharedMmaps.Load(); n != 1 {
		t.Error("pages left:", n)
	}
	if len(*keep) != 100 || (*keep)[99] != 77 {
		t.Error("record damaged")
	}
	for i := range recs { // must still work after giving back all the pages
		recs[i] = a.Malloc(100)
	}
	for _, r := range recs {
		a.Free(r)
	}
	a.Free(keep)
	if a.Allocs.Load() != 0 {
		t.Error("records left")
	}
}
