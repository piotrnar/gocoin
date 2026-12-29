package memory

import (
	"math/rand"
	"sync"
	"testing"
)

// TestDefragEmptyPages checks that the pages without any records are given back to the system.
func TestDefragEmptyPages(t *testing.T) {
	a := NewAllocator()
	a.DefragFromPages, a.DefragToPages = 0, 0
	recs := make([]*Rec, 200000)
	for i := range recs {
		recs[i] = a.Malloc(100)
	}
	keep := recs[0]
	keep.Bytes()[99] = 77
	for _, r := range recs[1:] {
		a.Free(r)
	}
	a.DefragAllImproved(func(old, moved *Rec) {
		if old != keep {
			t.Error("moved a record that is not there")
		}
		keep = moved
	})
	if n := a.SharedMmaps.Load(); n != 1 {
		t.Error("pages left:", n)
	}
	if keep.Len() != 100 || keep.Bytes()[99] != 77 {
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

// TestDefragGain checks that the promised amount of memory is what gets given back.
func TestDefragGain(t *testing.T) {
	a := NewAllocator()
	a.DefragFromPages, a.DefragToPages = 0, 0
	rnd := rand.New(rand.NewSource(1))
	recs := make(map[*Rec]bool)
	for i := 0; i < 1000000; i++ {
		recs[a.Malloc(50+i%200)] = true
	}
	if n := a.DefragGain(); n != 0 {
		t.Error("nothing to give back yet, but got", n)
	}
	for r := range recs {
		if rnd.Intn(3) != 0 {
			delete(recs, r)
			a.Free(r)
		}
	}
	gain, before := a.DefragGain(), a.Bytes.Load()
	if gain < before/3 {
		t.Error("gain too low:", gain, "of", before)
	}
	var mu sync.Mutex // the classes are defragmented in parallel
	a.DefragAllImproved(func(old, moved *Rec) {
		mu.Lock()
		delete(recs, old)
		recs[moved] = true
		mu.Unlock()
	})
	// the pages are evacuated entirely, so it may be a bit different
	if got := before - a.Bytes.Load(); got < gain*9/10 || got > gain*11/10 {
		t.Error("given back", got, "instead of", gain)
	}
	if n := a.DefragGain(); n > gain/10 {
		t.Error("still something to give back:", n)
	}
	for r := range recs {
		a.Free(r)
	}
}
