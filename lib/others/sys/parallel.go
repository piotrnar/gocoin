package sys

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// Parallel calls do_some for all the indexes from 0 to cnt-1, in packs of up to at_once.
// It uses more goroutines only if there are at least min_per_task indexes for each of them.
func Parallel(cnt, at_once, min_per_task int, do_some func(from, to int)) {
	var wg sync.WaitGroup
	var next atomic.Int64
	task := func() {
		for {
			to := int(next.Add(int64(at_once)))
			from := to - at_once
			if from >= cnt {
				return
			}
			do_some(from, min(to, cnt))
		}
	}
	for tasks := min(runtime.GOMAXPROCS(0), cnt/min_per_task); tasks > 1; tasks-- {
		wg.Add(1)
		go func() {
			task()
			wg.Done()
		}()
	}
	task() // this goroutine is one of the tasks
	wg.Wait()
}
