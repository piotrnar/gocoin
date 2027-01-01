package wallet

import (
	"bytes"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/piotrnar/gocoin/lib/others/memory"
	"github.com/piotrnar/gocoin/lib/others/sys"
	"github.com/piotrnar/gocoin/lib/utxo"
)

// plainBal is a balance in a form that is easy to compare
type plainBal struct {
	value uint64
	isMap bool
	unsp  []OneAllAddrInp // sorted
}

func plain(m *addrMap) map[OneAddrIndex]plainBal {
	res := make(map[OneAddrIndex]plainBal)
	m.browse(func(key OneAddrIndex, b *OneAllAddrBal) {
		p := plainBal{value: b.Value, isMap: b.unspMap != nil}
		b.Browse(func(inp *OneAllAddrInp) { p.unsp = append(p.unsp, *inp) })
		slices.SortFunc(p.unsp, func(a, b OneAllAddrInp) int { return bytes.Compare(a[:], b[:]) })
		res[key] = p
	})
	return res
}

func newTestMaps() (res [IDX_CNT]*addrMap) {
	mem := newAddrAllocator()
	for i := range res {
		res[i] = newAddrMap(mem, 0)
	}
	return
}

// setDefrag makes defragmenting move everything it can, also when there is not much of it.
func setDefrag(mem *memory.Allocator) {
	mem.DefragFromPages, mem.DefragToPages = 0, 0
}

// TestAddrMap does random operations, comparing the results with a simple implementation.
func TestAddrMap(t *testing.T) {
	setupTest(t)
	maps := newTestMaps()
	setDefrag(maps[0].mem)
	type output struct {
		idx   int
		key   OneAddrIndex
		value uint64
		inp   OneAllAddrInp
	}
	rnd := rand.New(rand.NewSource(1))
	keys := make([]OneAddrIndex, 60000)
	for i := range keys {
		keys[i] = OneAddrIndex(rnd.Uint64())
	}
	var all []output
	check := func() {
		t.Helper()
		var want [IDX_CNT]map[OneAddrIndex]plainBal
		for i := range want {
			want[i] = make(map[OneAddrIndex]plainBal)
		}
		for _, o := range all {
			b := want[o.idx][o.key]
			b.value += o.value
			b.unsp = append(b.unsp, o.inp)
			want[o.idx][o.key] = b
		}
		for i := range want {
			got := plain(maps[i])
			if len(got) != len(want[i]) || maps[i].count() != len(got) {
				t.Fatal("wrong number of addresses", len(got), maps[i].count(), len(want[i]))
			}
			for k, w := range want[i] {
				slices.SortFunc(w.unsp, func(a, b OneAllAddrInp) int { return bytes.Compare(a[:], b[:]) })
				g := got[k]
				w.isMap = g.isMap // it does not go back from a map
				if !g.isMap && len(g.unsp) >= useMapCnt || !reflect.DeepEqual(g, w) {
					t.Fatal("wrong balance", g, w)
				}
				if b := maps[i].get(k); b == nil || b.Value != w.value || b.Count() != len(w.unsp) {
					t.Fatal("get returned a wrong balance")
				}
			}
		}
	}
	for round := 0; round < 6; round++ {
		for i := 0; i < 100000; i++ {
			if len(all) == 0 || rnd.Intn(100) < []int{90, 60, 20, 70, 15, 60}[round] {
				n := rnd.Intn(len(keys))
				if rnd.Intn(3) == 0 {
					n %= 300 // these get many outputs
				}
				o := output{idx: rnd.Intn(IDX_CNT), key: keys[n], value: uint64(rnd.Intn(1e9))}
				rnd.Read(o.inp[:])
				maps[o.idx].add(o.key, o.value, o.inp)
				all = append(all, o)
			} else {
				n := rnd.Intn(len(all))
				o := all[n]
				all[n] = all[len(all)-1]
				all = all[:len(all)-1]
				if er := maps[o.idx].del(o.key, o.value, o.inp); er != nil {
					t.Fatal(er)
				}
			}
		}
		check()
		before := maps[0].mem.Bytes.Load()
		defragMaps(maps)
		if round == 4 && maps[0].mem.Bytes.Load() >= before {
			t.Error("nothing defragmented")
		}
		check()
	}
	if maps[0].del(1, 1, OneAllAddrInp{}) != errNoAddress || maps[all[0].idx].del(all[0].key, 1, OneAllAddrInp{}) != errNoOutput {
		t.Error("deleted something that is not there")
	}
	mem := maps[0].mem
	freeMaps(mem, maps)
	if mem.Allocs.Load() != 0 || mem.Bytes.Load() != 0 {
		t.Error("memory not freed")
	}
	for _, m := range maps {
		if m.index.Count() != 0 || m.index.Bytes() != 0 {
			t.Error("index not freed")
		}
	}
}

// testParallelRecs makes UTXO records paying to random addresses, some of them used many times.
func testParallelRecs(cnt, addrs int) (recs []*utxo.UtxoRec) {
	rnd := rand.New(rand.NewSource(1))
	scripts := make([][]byte, addrs)
	for i := range scripts {
		scripts[i] = append([]byte{0, 20}, make([]byte, 20)...) // P2WPKH
		rnd.Read(scripts[i][2:])
	}
	for i := 0; i < cnt; i++ {
		rec := &utxo.UtxoRec{}
		rnd.Read(rec.TxID[:])
		for j := 0; j < 3; j++ {
			scr := scripts[rnd.Intn(addrs)]
			if rnd.Intn(4) == 0 {
				scr = scripts[rnd.Intn(3)] // enough outputs to use a map
			}
			rec.Outs = append(rec.Outs, &utxo.UtxoTxOut{Value: 1e8 + uint64(rnd.Intn(1e6)), PKScr: scr})
		}
		recs = append(recs, rec)
	}
	return
}

// TestParallelNotify checks that changing the balances from many goroutines gives the same result as from one.
func TestParallelNotify(t *testing.T) {
	setupTest(t)
	useMapCnt = 50
	recs := testParallelRecs(20000, 5000)
	del := []bool{true, false, true}

	allBalances = newTestMaps()
	for _, rec := range recs {
		TxNotifyAdd(rec)
	}
	for _, rec := range recs[:len(recs)/2] {
		TxNotifyDel(rec, del)
	}
	expected := allBalances

	allBalances = newTestMaps()
	sys.Parallel(len(recs), 32, 64, func(from, to int) {
		for _, rec := range recs[from:to] {
			TxNotifyAdd(rec)
		}
	})
	sys.Parallel(len(recs)/2, 32, 64, func(from, to int) {
		for _, rec := range recs[from:to] {
			TxNotifyDel(rec, del)
		}
	})
	for i := range expected {
		want, got := plain(expected[i]), plain(allBalances[i])
		for k, w := range want { // when an address starts using a map depends on the order
			if g := got[k]; g.value != w.value || !slices.Equal(g.unsp, w.unsp) {
				t.Fatal("balance mismatch", IDX2SYMB[i], k)
			}
		}
		if len(want) != len(got) {
			t.Fatal("number of addresses", IDX2SYMB[i], len(got), len(want))
		}
	}
}
