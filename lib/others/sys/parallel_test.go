package sys

import (
	"sync/atomic"
	"testing"
)

func TestParallel(t *testing.T) {
	for _, cnt := range []int{0, 1, 31, 32, 33, 1000, 4096} {
		done := make([]atomic.Int32, cnt)
		Parallel(cnt, 32, 64, func(from, to int) {
			if from >= to || to-from > 32 {
				t.Error("wrong range", from, to)
			}
			for i := from; i < to; i++ {
				done[i].Add(1)
			}
		})
		for i := range done {
			if n := done[i].Load(); n != 1 {
				t.Fatal("index", i, "of", cnt, "done", n, "times")
			}
		}
	}
}
