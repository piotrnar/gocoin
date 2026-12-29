package wallet

import (
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestZZBench(t *testing.T) {
	dir := os.Getenv("BALDIR")
	if dir == "" {
		t.Skip()
	}
	useMapCnt = 5000
	for run := 0; run < 2; run++ {
		allBalances = [IDX_CNT]*addrMap{}
		runtime.GC()
		var wg sync.WaitGroup
		mem := newAddrAllocator()
		sta := time.Now()
		for i := range allBalances {
			wg.Add(1)
			go load_map(dir+"/v/", i, mem, &wg)
		}
		wg.Wait()
		t.Log("load", time.Since(sta))
		for i := range allBalances {
			t.Log(IDX2SYMB[i], allBalances[i].count())
		}
		os.MkdirAll(dir+"/out", 0770)
		sta = time.Now()
		for i := range allBalances {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				save_map(dir+"/out/"+IDX2SYMB[i], allBalances[i])
			}(i)
		}
		wg.Wait()
		t.Log("save", time.Since(sta))
	}
}
