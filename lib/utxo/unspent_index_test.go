package utxo

import (
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/piotrnar/gocoin/lib/others/memory"
)

func newTestRec(a *memory.Allocator, txid *[32]byte) *memory.Rec {
	rec := a.Malloc(34 + int(txid[31]))
	copy(rec.Bytes(), txid[:])
	return rec
}

func checkIndex(t *testing.T, x *recIndex, model map[[32]byte]*memory.Rec) {
	t.Helper()
	var cnt, browsed int
	for n := range x.tables {
		cnt += x.count(n)
		x.browse(n, func(rec *memory.Rec) bool {
			browsed++
			if txid := [32]byte(rec.Bytes()); model[txid] != rec || int(txid[0]) != n {
				t.Fatal("unexpected record")
			}
			return true
		})
	}
	if cnt != len(model) || browsed != len(model) {
		t.Fatal("records count", cnt, browsed, "but should be", len(model))
	}
	for txid, rec := range model {
		if x.get(&txid) != rec {
			t.Fatal("record not found")
		}
	}
}

// TestIndex compares the index with a regular map, having many records in just a few of its tables,
// where a quarter of them have the first 8 bytes of TxID the same as some other one.
func TestIndex(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	a := memory.NewAllocator()
	x := newRecIndex()
	model := make(map[[32]byte]*memory.Rec)
	txids := make([][32]byte, 20000)
	for i := range txids {
		id := &txids[i]
		rnd.Read(id[:])
		if i&3 == 1 {
			copy(id[:8], txids[i-1][:8])
			continue
		}
		for id[0] = 0; ; rnd.Read(id[1:8]) {
			if tab, _ := x.find((*UtxoKeyType)(id[:])); tab == &x.tables[0][0] || tab == &x.tables[0][255] {
				break
			}
		}
	}
	for n := 0; n < 1000000; n++ {
		// use a different number of the records in each phase, so the tables grow and shrink
		id := &txids[rnd.Intn(len(txids))]
		rec := model[*id]
		add := 7
		if n/200000&1 != 0 {
			add = 1
		}
		if rnd.Intn(8) < add {
			if rec == nil || rnd.Intn(2) == 0 {
				nr := newTestRec(a, id)
				if x.set(nr) != rec {
					t.Fatal("set returned a wrong record")
				}
				model[*id] = nr
			} else {
				nr := newTestRec(a, id)
				if x.replace(nr, rec) {
					t.Fatal("replaced a record that is not there")
				}
				if !x.replace(rec, nr) {
					t.Fatal("record not replaced")
				}
				model[*id] = nr
			}
			if rec != nil {
				a.Free(rec)
			}
		} else if rec != nil {
			if !x.replace(rec, nil) || x.replace(rec, nil) {
				t.Fatal("record not removed properly")
			}
			delete(model, *id)
			a.Free(rec)
		}
		if x.get(id) != model[*id] {
			t.Fatal("wrong record")
		}
		if n%100000 == 0 {
			checkIndex(t, x, model)
		}
	}
	checkIndex(t, x, model)

	for txid, rec := range model {
		if found := x.getByKey((*UtxoKeyType)(txid[:])); found == nil || *recKey(found) != *recKey(rec) {
			t.Fatal("record not found by the key")
		}
	}

	// replace one third, remove one third and leave the rest
	x.update(0, func(rec *memory.Rec) *memory.Rec {
		txid := [32]byte(rec.Bytes())
		if txid[10]%3 == 0 {
			return rec
		}
		defer a.Free(rec)
		if txid[10]%3 == 1 {
			delete(model, txid)
			return nil
		}
		nr := newTestRec(a, &txid)
		model[txid] = nr
		return nr
	})
	checkIndex(t, x, model)

	x.update(0, func(rec *memory.Rec) *memory.Rec {
		delete(model, [32]byte(rec.Bytes()))
		a.Free(rec)
		return nil
	})
	checkIndex(t, x, model)
	if x.mem.Allocs.Load() != 0 || a.Allocs.Load() != 0 {
		t.Error("memory not freed:", x.mem.Allocs.Load(), a.Allocs.Load())
	}
}

// TestIndexTables checks the memory used by the tables, also after getting rid of most of the records.
func TestIndexTables(t *testing.T) {
	const cnt = 3000000
	rnd := rand.New(rand.NewSource(1))
	a := memory.NewAllocator()
	for _, reserve := range []bool{false, true} {
		x := newRecIndex()
		if reserve {
			x.reserve(cnt)
		}

		txid := make([][32]byte, cnt)
		recs := make([]*memory.Rec, cnt)
		for i := range recs {
			binary.LittleEndian.PutUint64(txid[i][:], rnd.Uint64())
			recs[i] = newTestRec(a, &txid[i])
			x.set(recs[i])
		}
		if !reserve {
			x.defrag(new([MapsCnt]paddedMutex))
		}
		if per_rec := float64(x.mem.Bytes.Load()) / cnt; per_rec > 24 {
			t.Error("reserved:", reserve, " too much memory used:", per_rec, "bytes per record")
		}
		for i := range recs {
			if x.get(&txid[i]) != recs[i] {
				t.Fatal("record not found")
			}
			if i&15 != 0 {
				x.replace(recs[i], nil)
			}
		}
		for i := range recs {
			if (x.get(&txid[i]) != nil) != (i&15 == 0) {
				t.Fatal("wrong record removed")
			}
		}
		var slots int
		for n := range x.tables {
			for i := range x.tables[n] {
				slots += len(x.tables[n][i].slots)
			}
		}
		if slots > 3*cnt/16+65536*16 {
			t.Error("tables have not shrunk:", slots)
		}
		x.clear()
		if x.mem.Allocs.Load() != 0 {
			t.Error("tables not freed")
		}
		for _, rec := range recs { // not any earlier, as the index looks into the records
			a.Free(rec)
		}
		x.mem.Close()
	}
	a.Close()
}
