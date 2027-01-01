package utxo

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/memory"
)

// contentOf returns copies of all the records, checking the size of the data on the way.
func contentOf(t *testing.T, db *UnspentDB) (res map[[32]byte]string) {
	t.Helper()
	var size int64
	res = make(map[[32]byte]string)
	for i := 0; i < MapsCnt; i++ {
		db.BrowseMap(i, func(v *memory.Rec) {
			res[[32]byte(v.Bytes())] = string(v.Bytes())
			size += int64(v.Len())
		})
	}
	if size != db.dataSize.Load() {
		t.Error("data size is", db.dataSize.Load(), "but should be", size)
	}
	return
}

// TestUndoMemory checks that undoing a block restores the previous state, without leaving anything in memory.
func TestUndoMemory(t *testing.T) {
	for _, wallet := range []bool{false, true} {
		a := useAllocator(t)
		db := NewUnspentDb(&NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true})
		if wallet {
			db.CB.NotifyTxAdd = func(*UtxoRec) {}
			db.CB.NotifyTxDel = func(*UtxoRec, []bool) {}
		}
		start := a.Allocs.Load()

		newrec := func(id, height uint32, outs int) *UtxoRec {
			rec := &UtxoRec{InBlock: height, Outs: make([]*UtxoTxOut, outs)}
			binary.LittleEndian.PutUint32(rec.TxID[:], id*0x01010101)
			for i := range rec.Outs {
				rec.Outs[i] = &UtxoTxOut{Value: uint64(id), PKScr: bytes.Repeat([]byte{0x51}, 20+i)}
			}
			return rec
		}
		add := func(recs []*UtxoRec) func(int, *UtxoRec) bool {
			return func(i int, rec *UtxoRec) bool {
				*rec = *recs[i]
				return true
			}
		}
		var recs []*UtxoRec
		for id := uint32(1); id <= 100; id++ {
			recs = append(recs, newrec(id, 1, 3))
		}
		db.CommitBlockTxs(&BlockChanges{Height: 1, AddRec: add(recs), AddCnt: len(recs)}, make([]byte, 32))
		before := contentOf(t, db)

		// the second block spends all the outputs of the first 30 txs and one of the next 30
		chg := &BlockChanges{Height: 2, UndoData: make(map[[32]byte]*UtxoRec)}
		for i, rec := range recs[:60] {
			outs := []bool{i < 30, true, i < 30}
			undo := &UtxoRec{TxID: rec.TxID, InBlock: 1, Outs: make([]*UtxoTxOut, 3)}
			for vout, spent := range outs {
				if spent {
					undo.Outs[vout] = rec.Outs[vout]
				}
			}
			chg.UndoData[rec.TxID] = undo
			chg.DeledTxs = append(chg.DeledTxs, SpentRec{TxID: rec.TxID, Outs: outs})
		}
		bl := new(btc.Block)
		var added []*UtxoRec
		for id := uint32(101); id <= 140; id++ {
			rec := newrec(id, 2, 2)
			added = append(added, rec)
			bl.Txs = append(bl.Txs, &btc.Tx{Hash: btc.Uint256{Hash: rec.TxID}, TxOut: make([]*btc.TxOut, 2)})
		}
		bl.Txs = append(bl.Txs, &btc.Tx{TxOut: make([]*btc.TxOut, 1)}) // it is not in the db (e.g. unspendable)
		chg.AddRec, chg.AddCnt = add(added), len(added)
		db.CommitBlockTxs(chg, bytes.Repeat([]byte{2}, 32))
		if got := contentOf(t, db); len(got) != 100-30+40 {
			t.Fatal("records after the block:", len(got))
		}

		// nothing may change, if there is no (proper) undo file
		undo_fn := db.dir_undo + "2"
		undo, _ := os.ReadFile(undo_fn)
		for name, dat := range map[string][]byte{"missing": nil, "other block": append([]byte{9}, undo[1:]...),
			"truncated": undo[:len(undo)-1], "short": undo[:20]} {
			if os.Remove(undo_fn); dat != nil {
				os.WriteFile(undo_fn, dat, 0600)
			}
			if db.CanUndo() == nil {
				t.Error("undo possible with the file being", name)
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Error("no panic with the undo file being", name)
					}
				}()
				db.UndoBlockTxs(bl, make([]byte, 32))
			}()
			if len(contentOf(t, db)) != 100-30+40 || db.LastBlockHeight != 2 {
				t.Fatal("db changed with the undo file being", name)
			}
		}
		os.WriteFile(undo_fn, undo, 0600)
		if er := db.CanUndo(); er != nil {
			t.Error(er)
		}

		db.UndoBlockTxs(bl, make([]byte, 32))
		after := contentOf(t, db)
		if len(after) != len(before) || db.LastBlockHeight != 1 {
			t.Fatal("records after undoing the block:", len(after))
		}
		for k, v := range before {
			if after[k] != v {
				t.Fatal("record mismatch")
			}
		}
		if n := a.Allocs.Load() - start; n != 100 {
			t.Error("wallet:", wallet, "- records left in memory:", n-100)
		}
	}
}

// TestCorruptFileKeepsOld checks that a corrupt UTXO.db never replaces UTXO.old, being the only good copy.
func TestCorruptFileKeepsOld(t *testing.T) {
	useAllocator(t)
	dir := t.TempDir() + string(os.PathSeparator)
	newTestDB(dir, 60000).Close()
	good, _ := os.ReadFile(dir + "UTXO.db")
	os.Rename(dir+"UTXO.db", dir+"UTXO.old")
	os.WriteFile(dir+"UTXO.db", good[:len(good)/2], 0600)

	db := NewUnspentDb(&NewUnspentOpts{Dir: dir})
	db.DirtyDB.Set()
	UTXO_WRITING_TIME_TARGET = time.Hour
	db.Save()
	time.Sleep(50 * time.Millisecond)
	db.AbortWriting()
	db.lastFileClosed.Wait()
	if dat, _ := os.ReadFile(dir + "UTXO.old"); !bytes.Equal(dat, good) {
		t.Fatal("UTXO.old lost after an interrupted save")
	}

	UTXO_WRITING_TIME_TARGET = 0
	save := func() {
		db.DirtyDB.Set()
		db.Save()
		db.writingDone.Wait()
		db.lastFileClosed.Wait()
	}
	save()
	compareDBs(t, db, NewUnspentDb(&NewUnspentOpts{Dir: dir}))
	if dat, _ := os.ReadFile(dir + "UTXO.old"); !bytes.Equal(dat, good) {
		t.Fatal("UTXO.old should not be touched by the first save")
	}
	first, _ := os.ReadFile(dir + "UTXO.db")
	save() // back to normal
	if dat, _ := os.ReadFile(dir + "UTXO.old"); !bytes.Equal(dat, first) {
		t.Fatal("UTXO.old should be the previous UTXO.db")
	}
}

func TestStatsOfEmptyDB(t *testing.T) {
	db := NewUnspentDb(&NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true})
	db.LastBlockHash = make([]byte, 32)
	if db.GetStats() == "" {
		t.Error("no stats")
	}
}

// TestUndoAfterReorgAndCrash checks that the block at which UTXO.db was saved can still be undone, if it was replaced
// by another one and then the node got killed, before saving UTXO.db again.
func TestUndoAfterReorgAndCrash(t *testing.T) {
	useAllocator(t)
	dir := t.TempDir() + string(os.PathSeparator)
	db := NewUnspentDb(&NewUnspentOpts{Dir: dir, Rescan: true})

	// each block spends the only output of tx 1 and makes a new tx
	id2tx := func(id byte) (res [32]byte) {
		res[0] = id
		return
	}
	commit := func(db *UnspentDB, height uint32, hash, spend, txid byte) *btc.Block {
		out := []*UtxoTxOut{{Value: 1, PKScr: []byte{0x51}}}
		chg := &BlockChanges{Height: height, UndoData: make(map[[32]byte]*UtxoRec), AddCnt: 1}
		chg.AddRec = func(_ int, rec *UtxoRec) bool {
			*rec = UtxoRec{TxID: id2tx(txid), InBlock: height, Outs: out}
			return true
		}
		if spend != 0 {
			tx := id2tx(spend)
			chg.UndoData[tx] = &UtxoRec{TxID: tx, InBlock: 1, Outs: out}
			chg.DeledTxs = []SpentRec{{TxID: tx, Outs: []bool{true}}}
		}
		db.CommitBlockTxs(chg, bytes.Repeat([]byte{hash}, 32))
		return &btc.Block{Txs: []*btc.Tx{{Hash: btc.Uint256{Hash: id2tx(txid)}, TxOut: make([]*btc.TxOut, 1)}}}
	}
	block1 := bytes.Repeat([]byte{1}, 32)

	commit(db, 1, 1, 0, 1)
	before := contentOf(t, db)
	block2a := commit(db, 2, 0x2a, 1, 10)
	db.HurryUp()
	db.Save()
	db.writingDone.Wait()
	db.lastFileClosed.Wait()

	// two reorgs in a row, both not saved
	db.UndoBlockTxs(block2a, block1)
	block2b := commit(db, 2, 0x2b, 1, 11)
	db.UndoBlockTxs(block2b, block1)
	commit(db, 2, 0x2c, 1, 12)

	// the node gets killed here
	db = NewUnspentDb(&NewUnspentOpts{Dir: dir})
	if db.LastBlockHeight != 2 || db.LastBlockHash[0] != 0x2a {
		t.Fatal("wrong block in UTXO.db")
	}
	for i := 0; i < 2; i++ { // must also work if it gets killed again
		if er := db.CanUndo(); er != nil {
			t.Fatal(er)
		}
		db.UndoBlockTxs(block2a, block1)
		after := contentOf(t, db)
		if len(after) != len(before) || db.LastBlockHeight != 1 {
			t.Fatal("wrong records after undoing the block:", len(after))
		}
		for k, v := range before {
			if after[k] != v {
				t.Fatal("record mismatch")
			}
		}
		commit(db, 2, 0x2c, 1, 12)
		db = NewUnspentDb(&NewUnspentOpts{Dir: dir})
	}

	// the files must not stay there forever
	db.UnwindBufLen = 10
	commit(db, 12, 0x12, 0, 20)
	db.undoSync.Lock() // they get removed in the background
	db.undoSync.Unlock()
	if files, _ := os.ReadDir(db.dir_undo); len(files) != 2 || files[0].Name() != "1" || files[1].Name() != "12" {
		t.Error("old undo files not removed:", files)
	}
}

func TestUTXOStats(t *testing.T) {
	ser, own, one, next := Serialize, NewUtxoRecOwn, OneUtxoRec, nextOut
	defer func() { Serialize, NewUtxoRecOwn, OneUtxoRec, nextOut = ser, own, one, next }()

	p2pkh := append(append([]byte{0x76, 0xa9, 20}, make([]byte, 20)...), 0x88, 0xac)
	for _, compressed := range []bool{false, true} {
		db := NewUnspentDb(&NewUnspentOpts{Dir: t.TempDir() + string(os.PathSeparator), Rescan: true, CompressRecords: compressed})
		if compressed {
			Serialize, NewUtxoRecOwn, OneUtxoRec, nextOut = SerializeC, NewUtxoRecOwnC, OneUtxoRecC, nextOutC
		} else {
			Serialize, NewUtxoRecOwn, OneUtxoRec, nextOut = SerializeU, NewUtxoRecOwnU, OneUtxoRecU, nextOutU
		}
		db.ComprssedUTXO = compressed
		for i, outs := range [][]*UtxoTxOut{
			{{Value: 5e8, PKScr: p2pkh}, nil, {Value: 123456789, PKScr: []byte{0x51}}}, // coinbase
			{nil, {Value: 1, PKScr: p2pkh}, {Value: 1000, PKScr: make([]byte, 300)}, {PKScr: []byte{0x6a, 1, 2}}},
			{{Value: 7, PKScr: append([]byte{0x6a}, make([]byte, 2039)...)}}, // nothing to spend
		} {
			rec := &UtxoRec{TxID: [32]byte{byte(i)}, InBlock: 100000, Coinbase: i == 0, Outs: outs}
			db.AddRecord(Serialize(rec, nil))
		}
		db.LastBlockHash = make([]byte, 32)
		s := db.UTXOStats()
		for _, exp := range []string{
			"UNSPENT: 6.23457797 BTC in 6 outs from 3 txs. 6.23456789 BTC in coinbase.\n",
			"Unspendable Outputs: 2 (2KB)  txs:1 ",
		} {
			if !strings.Contains(s, exp) {
				t.Errorf("compressed: %t - expected %q in:\n%s", compressed, exp, s)
			}
		}
	}
}

// TestSaveWaitsForUndoFile checks that UTXO.db never gets to the disk before the undo file of its last block.
func TestSaveWaitsForUndoFile(t *testing.T) {
	useAllocator(t)
	dir := t.TempDir() + string(os.PathSeparator)
	db := NewUnspentDb(&NewUnspentOpts{Dir: dir, Rescan: true})
	chg := &BlockChanges{Height: 1, UndoData: make(map[[32]byte]*UtxoRec)}
	db.CommitBlockTxs(chg, bytes.Repeat([]byte{1}, 32))
	if er := db.CanUndo(); er != nil {
		t.Fatal("the undo file must be there when the block is commited:", er)
	}

	db.undoSync.Lock() // as if the file was still getting flushed
	db.HurryUp()
	db.Save()
	db.writingDone.Wait()
	time.Sleep(50 * time.Millisecond)
	if _, er := os.Stat(dir + "UTXO.db"); er == nil {
		t.Error("UTXO.db saved before the undo file")
	}
	db.undoSync.Unlock()
	db.lastFileClosed.Wait()
	if _, er := os.Stat(dir + "UTXO.db"); er != nil {
		t.Error("UTXO.db not saved:", er)
	}
}
