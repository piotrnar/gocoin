package memory

import (
	"math/rand"
	"sync"
	"testing"
)

func TestMallocMany(t *testing.T) {
	var wg sync.WaitGroup
	a := NewAllocator()
	for task := 0; task < 8; task++ {
		wg.Add(1)
		go func(task int) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(int64(task)))
			for n := 0; n < 20; n++ {
				sizes := make([]int, rnd.Intn(3000))
				res := make([]*Rec, len(sizes))
				for i := range sizes {
					sizes[i] = 1 + rnd.Intn(500)
					if i%500 == 3 {
						sizes[i] = a.MaxSharedSize + rnd.Intn(100000)
					}
				}
				a.MallocMany(sizes, res)
				for i, r := range res {
					if r.Len() != sizes[i] {
						t.Error("bad length")
						return
					}
					for j := range r.Bytes() {
						r.Bytes()[j] = byte(i + task)
					}
				}
				for i, r := range res {
					for _, b := range r.Bytes() {
						if b != byte(i+task) {
							t.Error("overlapping memory")
							return
						}
					}
					a.Free(r)
				}
			}
		}(task)
	}
	wg.Wait()
	if a.Allocs.Load() != 0 {
		t.Error("Allocs should be zero, not", a.Allocs.Load())
	}
}
