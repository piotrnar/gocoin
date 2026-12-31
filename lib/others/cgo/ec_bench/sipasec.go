package main

import (
	"encoding/hex"
	"github.com/piotrnar/gocoin/lib/others/cgo/sipasec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

var CNT int = 100e3

func main() {
	key, _ := hex.DecodeString("040eaebcd1df2df853d66ce0e1b0fda07f67d1cabefde98514aad795b86a6ea66dbeb26b67d7a00e2447baeccc8a4cef7cd3cad67376ac1c5785aeebb4f6441c16")
	sig, _ := hex.DecodeString("3045022100fe00e013c244062847045ae7eb73b03fca583e9aa5dbd030a8fd1c6dfcf11b1002207d0d04fed8fa1e93007468d5a9e134b0a7023b6d31db4e50942d43a250f4d07c01")
	msg, _ := hex.DecodeString("3382219555ddbb5b00e0090f469e590ba1eae03c7f28ab937de330aa60294ed6")

	// With an almost empty heap, the garbage collector would run hundreds of times per second, stopping all
	// the threads each time. Keep some data there, as a running node does, so it does not spoil the results.
	heap := make([]byte, 64<<20)
	runtime.GC()

	verify := func() {
		if sipasec.EC_Verify(key, sig, msg) != 1 {
			panic("Verify error")
		}
	}
	verify() // do not measure the things that are only done once

	var wg sync.WaitGroup
	var started atomic.Int64
	threads := runtime.NumCPU()
	println("Number of threads:", threads)
	sta := time.Now()
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func() {
			for started.Add(1) <= int64(CNT) {
				verify()
			}
			wg.Done()
		}()
	}
	wg.Wait()
	tim := time.Since(sta)
	runtime.KeepAlive(heap)
	println((tim/time.Duration(CNT)).String(), "per ECDSA_Verify")
}
