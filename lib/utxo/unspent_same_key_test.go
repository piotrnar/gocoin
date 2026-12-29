package utxo

import (
	"bytes"
	"math/rand"
	"os"
	"sync"
	"testing"

	"github.com/piotrnar/gocoin/lib/btc"
)

// TestSameKey checks that transactions having the same first 8 bytes of their IDs do not get mixed up.
func TestSameKey(t *testing.T) {
	for _, wallet := range []bool{false, true} {
		a := useAllocator(t)
		dir := t.TempDir() + string(os.PathSeparator)
		db := NewUnspentDb(&NewUnspentOpts{Dir: dir, Rescan: true})
		if wallet {
			db.CB.NotifyTxAdd = func(*UtxoRec) {}
			db.CB.NotifyTxDel = func(*UtxoRec, []bool) {}
		}
		var ids [3][32]byte
		for i := range ids {
			copy(ids[i][:], "samekey!")
			ids[i][8+i] = 1
		}
		newrec := func(i int) UtxoRec {
			return UtxoRec{TxID: ids[i], InBlock: uint32(i), Outs: []*UtxoTxOut{{Value: uint64(100 + i), PKScr: []byte{0x51}}}}
		}
		check := func(db *UnspentDB, present ...bool) {
			t.Helper()
			for i, exp := range present {
				out := db.UnspentGet(&btc.TxPrevOut{Hash: ids[i]})
				if (out != nil) != exp || db.TxPresent(btc.NewUint256(ids[i][:])) != exp {
					t.Fatal("tx", i, "present:", out != nil)
				}
				if out != nil && out.Value != uint64(100+i) {
					t.Fatal("output of a different tx returned")
				}
			}
		}

		db.CommitBlockTxs(&BlockChanges{Height: 1, AddCnt: 2, AddRec: func(i int, rec *UtxoRec) bool {
			*rec = newrec(i)
			return true
		}}, bytes.Repeat([]byte{1}, 32))
		check(db, true, true, false)
		before := contentOf(t, db)

		// spend the first one and add the third one
		rec0 := newrec(0)
		db.CommitBlockTxs(&BlockChanges{Height: 2, AddCnt: 1, AddRec: func(i int, rec *UtxoRec) bool {
			*rec = newrec(2)
			return true
		}, DeledTxs: []SpentRec{{TxID: ids[0], Outs: []bool{true}}},
			UndoData: map[[32]byte]*UtxoRec{ids[0]: &rec0}}, bytes.Repeat([]byte{2}, 32))
		check(db, false, true, true)

		db.Close()
		check(NewUnspentDb(&NewUnspentOpts{Dir: dir}), false, true, true)

		start := a.Allocs.Load()
		db.UndoBlockTxs(&btc.Block{Txs: []*btc.Tx{{Hash: btc.Uint256{Hash: ids[2]}, TxOut: make([]*btc.TxOut, 1)}}}, bytes.Repeat([]byte{1}, 32))
		check(db, true, true, false)
		if after := contentOf(t, db); len(after) != len(before) || after[ids[0]] != before[ids[0]] || after[ids[1]] != before[ids[1]] {
			t.Fatal("wrong records after undo")
		}

		// the same tx again must replace the previous one, without leaving it in the memory
		db.AddRecord(Serialize(&rec0, nil))
		contentOf(t, db)
		if a.Allocs.Load() != start {
			t.Error("replaced record not freed")
		}
	}
}

func TestPurgeUnspendable(t *testing.T) {
	for _, all := range []bool{false, true} {
		a := useAllocator(t)
		db := NewUnspentDb(&NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true})
		rnd := rand.New(rand.NewSource(1))
		exp := make(map[[32]byte]string)
		good, bad := &UtxoTxOut{Value: 1, PKScr: []byte{0x51}}, &UtxoTxOut{PKScr: []byte{0x6a, 1, 2}}
		for i := 0; i < 50000; i++ {
			rec := &UtxoRec{InBlock: uint32(i), Outs: [][]*UtxoTxOut{{good}, {bad}, {good, bad}}[i%3]}
			rnd.Read(rec.TxID[:])
			db.AddRecord(Serialize(rec, nil))
			if i%3 != 1 {
				if all && i%3 == 2 {
					rec.Outs = []*UtxoTxOut{good, nil}
				}
				v := Serialize(rec, nil)
				exp[rec.TxID] = string(v.Bytes())
				Memory_Free(v)
			}
		}
		db.PurgeUnspendable(all)
		got := contentOf(t, db)
		if len(got) != len(exp) || int(a.Allocs.Load()) != len(exp) {
			t.Fatal("wrong number of records left", len(got), a.Allocs.Load(), len(exp))
		}
		for k, v := range exp {
			if got[k] != v {
				t.Fatal("record mismatch")
			}
		}
	}
}

// TestDefrag moves the records and the tables of the index, while they are being read.
func TestDefrag(t *testing.T) {
	a := useAllocator(t)
	db := NewUnspentDb(&NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true})
	const cnt = 1200000
	rnd := rand.New(rand.NewSource(1))
	ids := make([][32]byte, cnt)
	for i := range ids {
		rnd.Read(ids[i][:])
		rec := Memory_Malloc(40)
		copy(rec.Bytes(), ids[i][:])
		db.AddRecord(rec)
	}
	stays := func(i int) bool { return i%5 == 0 }
	for i := range ids {
		if stays(i) {
			continue
		}
		rec := db.getRec(&ids[i])
		if !db.index.replace(rec, nil) {
			t.Fatal("record not removed")
		}
		db.dataSize.Add(-int64(rec.Len()))
		Memory_Free(rec)
	}

	var wg sync.WaitGroup
	stop := make(chan bool)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if i = (i + 7) % cnt; db.TxPresent(btc.NewUint256(ids[i][:])) != stays(i) {
					t.Error("wrong result when defragmenting")
					return
				}
			}
		}(i)
	}
	moved := a.DefragAllImproved(db.Relocate)
	before := db.IndexSize()
	db.DefragIndex()
	close(stop)
	wg.Wait()
	if moved == 0 || db.indexDefragsCnt == 0 || db.IndexSize() >= before {
		t.Error("nothing defragmented:", moved, db.indexDefragsCnt, before, db.IndexSize())
	}
	if len(contentOf(t, db)) != cnt/5 {
		t.Error("wrong number of records")
	}
	for i := range ids {
		if rec := db.getRec(&ids[i]); (rec != nil) != stays(i) || rec != nil && [32]byte(rec.Bytes()) != ids[i] {
			t.Fatal("wrong record after defragmenting")
		}
	}
}
