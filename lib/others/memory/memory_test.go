package memory

import (
	"encoding/binary"
	"math/rand"
	"os"
	"sync"
	"testing"
)

// fill puts the record's id at the beginning and a pattern that depends on it in the rest
func fill(b []byte, id uint64) {
	binary.LittleEndian.PutUint64(b, id)
	for i := 8; i < len(b); i++ {
		b[i] = byte(id) + byte(i)
	}
}

func check(t *testing.T, b []byte, id uint64, size int) {
	t.Helper()
	if len(b) != size {
		t.Fatalf("record %d: length %d, expected %d", id, len(b), size)
	}
	if got := binary.LittleEndian.Uint64(b); got != id {
		t.Fatalf("record %d: has id %d", id, got)
	}
	for i := 8; i < len(b); i++ {
		if b[i] != byte(id)+byte(i) {
			t.Fatalf("record %d: wrong byte at %d of %d", id, i, size)
		}
	}
}

// Sizes around each class' limit, around the OS page size and the big ones, with their own mmap
func TestSizes(t *testing.T) {
	a := NewAllocator()
	var sizes []int
	for _, s := range sizeClassSlotSize[:a.ClassCont] {
		s := int(s) - recHdrLen
		sizes = append(sizes, s-1, s, s+1)
	}
	for _, s := range []int{os.Getpagesize(), 10 * os.Getpagesize(), pageSize, 4000000} {
		sizes = append(sizes, s-recHdrLen-1, s-recHdrLen, s-recHdrLen+1, s)
	}
	recs := make([]*Rec, len(sizes))
	for i, s := range sizes {
		if recs[i] = a.Malloc(s); recs[i] == nil {
			t.Fatal("Malloc failed for size", s)
		}
		fill(recs[i].Bytes(), uint64(i))
	}
	for i, s := range sizes {
		check(t, recs[i].Bytes(), uint64(i), s)
		a.Free(recs[i])
	}
	if n := a.Allocs.Load(); n != 0 {
		t.Error("Allocs not zero:", n)
	}
	if n := a.PrivateMmaps.Load(); n != 0 {
		t.Error("PrivateMmaps not zero:", n)
	}
}

func TestParallel(t *testing.T) {
	a := NewAllocator()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(g)))
			recs := make([]*Rec, 2000)
			sizes := make([]int, len(recs))
			for n := 0; n < 50000; n++ {
				i := rnd.Intn(len(recs))
				id := uint64(g)<<32 | uint64(i)
				if recs[i] != nil {
					if b := recs[i].Bytes(); len(b) != sizes[i] || binary.LittleEndian.Uint64(b) != id || b[len(b)-1] != byte(id) {
						t.Errorf("record %x got corrupt", id)
						return
					}
					a.Free(recs[i])
				}
				sizes[i] = 9 + rnd.Intn(2000)
				if rnd.Intn(1000) == 0 {
					sizes[i] = 150000 + rnd.Intn(100000)
				}
				if recs[i] = a.Malloc(sizes[i]); recs[i] == nil {
					t.Error("Malloc failed")
					return
				}
				binary.LittleEndian.PutUint64(recs[i].Bytes(), id)
				recs[i].Bytes()[sizes[i]-1] = byte(id)
			}
			for _, r := range recs {
				if r != nil {
					a.Free(r)
				}
			}
		}(g)
	}
	wg.Wait()
	if n := a.Allocs.Load(); n != 0 {
		t.Error("Allocs not zero:", n)
	}
}

// Free most of the records, so the defragmentation has pages to evacuate and give back to the OS
func TestDefrag(t *testing.T) {
	const count = 60000
	a := NewAllocator()
	size := func(id int) int { return 900 + id%100 }
	recs := make([]*Rec, count)
	rnd := rand.New(rand.NewSource(1))

	for round := 0; round < 3; round++ {
		for i := range recs {
			if recs[i] == nil {
				if recs[i] = a.Malloc(size(i)); recs[i] == nil {
					t.Fatal("Malloc failed")
				}
				fill(recs[i].Bytes(), uint64(i))
			}
		}
		left := count
		for i := range recs {
			if rnd.Intn(4) != 0 {
				a.Free(recs[i])
				recs[i] = nil
				left--
			}
		}

		pages := a.SharedMmaps.Load()
		var mu sync.Mutex // the classes are processed in parallel
		moved := a.DefragAllImproved(func(o, n *Rec) {
			id := binary.LittleEndian.Uint64(n.Bytes())
			mu.Lock()
			defer mu.Unlock()
			if id >= count || recs[id] != o {
				t.Errorf("relocating unknown record %d", id)
				return
			}
			recs[id] = n
		})
		if moved == 0 || a.SharedMmaps.Load() >= pages {
			t.Fatalf("nothing defragmented: moved %d, pages %d -> %d", moved, pages, a.SharedMmaps.Load())
		}
		if n := a.Allocs.Load(); n != int64(left) {
			t.Fatalf("Allocs %d, expected %d", n, left)
		}
		for i, r := range recs {
			if r != nil {
				check(t, r.Bytes(), uint64(i), size(i))
			}
		}
	}
}

func TestAllocatorForSizes(t *testing.T) {
	a := NewAllocatorForSizes([]int{10, 28, 40, 1000})
	var recs []*Rec
	for i := 0; i < 100000; i++ {
		size := 1 + i%1100 // the biggest ones get their own mmaps
		r := a.Malloc(size)
		if r.Len() != size {
			t.Fatal("wrong length", r.Len(), size)
		}
		b := r.Bytes()
		b[0], b[size-1] = byte(size), byte(size)
		recs = append(recs, r)
		if i >= 5000 {
			a.Free(recs[i-5000])
		}
	}
	for _, r := range recs[len(recs)-5000:] {
		if b := r.Bytes(); b[0] != byte(len(b)) || b[len(b)-1] != byte(len(b)) {
			t.Fatal("data damaged")
		}
		a.Free(r)
	}
	r := a.Malloc(29)
	if !a.Resize(r, 40) || r.Len() != 40 || a.Resize(r, 28) || a.Resize(r, 45) || r.Len() != 40 {
		t.Error("Resize does not keep to the slot")
	}
	a.Free(r)
	if a.Allocs.Load() != 0 || a.PrivateMmaps.Load() != 0 {
		t.Error("records left")
	}
	a.Close()
	if a.SharedMmaps.Load() != 0 || a.Bytes.Load() != 0 {
		t.Error("memory left:", a.SharedMmaps.Load(), a.Bytes.Load())
	}
}
