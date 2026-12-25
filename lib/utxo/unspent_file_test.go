package utxo

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/lib/others/memory"
)

func useAllocator(t *testing.T) *memory.Allocator {
	m, mm, f, tt := Memory_Malloc, Memory_MallocMany, Memory_Free, UTXO_WRITING_TIME_TARGET
	t.Cleanup(func() {
		Memory_Malloc, Memory_MallocMany, Memory_Free, UTXO_WRITING_TIME_TARGET = m, mm, f, tt
	})
	a := memory.NewAllocator()
	Memory_Malloc, Memory_MallocMany, Memory_Free = a.Malloc, a.MallocMany, a.Free
	return a
}

// newTestDB makes a database with random records, some of them bigger than the file buffers.
func newTestDB(dir string, cnt int) *UnspentDB {
	rnd := rand.New(rand.NewSource(int64(cnt)))
	db := NewUnspentDb(&NewUnspentOpts{Dir: dir, Rescan: true})
	for i := 0; i < cnt; i++ {
		le := 40 + rnd.Intn(400)
		if i%5000 == 17 {
			le = fileBufRoom + rnd.Intn(3*fileBufSize)
		}
		rec := Memory_Malloc(le)
		rnd.Read(*rec)
		k := UtxoKeyType(*rec)
		db.HashMap[k[0]][k] = rec
		db.dataSize.Add(int64(le))
	}
	db.LastBlockHeight = 1234
	db.LastBlockHash = bytes.Repeat([]byte{0xab}, 32)
	db.DirtyDB.Set()
	return db
}

func compareDBs(t *testing.T, a, b *UnspentDB) {
	t.Helper()
	if a.LastBlockHeight != b.LastBlockHeight || !bytes.Equal(a.LastBlockHash, b.LastBlockHash) {
		t.Fatal("last block mismatch")
	}
	if a.dataSize.Load() != b.dataSize.Load() {
		t.Fatal("data size mismatch", a.dataSize.Load(), b.dataSize.Load())
	}
	for i := range a.HashMap {
		if len(a.HashMap[i]) != len(b.HashMap[i]) {
			t.Fatal("records count mismatch in map", i)
		}
		for k, v := range a.HashMap[i] {
			if w := b.HashMap[i][k]; w == nil || !bytes.Equal(*v, *w) {
				t.Fatal("record mismatch in map", i)
			}
		}
	}
}

func TestSaveAndLoad(t *testing.T) {
	useAllocator(t)
	for _, cnt := range []int{0, 1, 100, 60000} {
		dir := t.TempDir() + string(os.PathSeparator)
		db := newTestDB(dir, cnt)
		db.Close()
		if db.DirtyDB.Get() {
			t.Fatal("DB still dirty")
		}
		compareDBs(t, db, NewUnspentDb(&NewUnspentOpts{Dir: dir}))
	}
}

func TestSaveAbortAndPace(t *testing.T) {
	useAllocator(t)
	UTXO_WRITING_TIME_TARGET = time.Hour
	dir := t.TempDir() + string(os.PathSeparator)
	db := newTestDB(dir, 60000)
	for i := 0; i < 20; i++ {
		db.Save()
		time.Sleep(time.Duration(i) * time.Millisecond)
		sta := time.Now()
		db.AbortWriting()
		if time.Since(sta) > 5*time.Second {
			t.Fatal("aborting took too long")
		}
		if !db.DirtyDB.Get() || db.WritingInProgress.Get() || atomic.LoadUint32(&db.CurrentHeightOnDisk) != 0 {
			t.Fatal("bad state after aborting")
		}
	}
	db.lastFileClosed.Wait()
	if files, _ := filepath.Glob(dir + "*"); len(files) != 0 {
		t.Fatal("files left after aborting", files)
	}

	// should take about one second
	UTXO_WRITING_TIME_TARGET = time.Second
	sta := time.Now()
	db.Save()
	db.writingDone.Wait()
	db.lastFileClosed.Wait()
	if took := time.Since(sta); took < 800*time.Millisecond || took > 5*time.Second {
		t.Error("saving took", took)
	}
	compareDBs(t, db, NewUnspentDb(&NewUnspentOpts{Dir: dir}))

	// Close() must not wait for the slow saving that is already in progress
	UTXO_WRITING_TIME_TARGET = time.Hour
	db.DirtyDB.Set()
	db.Save()
	time.Sleep(50 * time.Millisecond)
	sta = time.Now()
	db.Close()
	if time.Since(sta) > 10*time.Second {
		t.Error("closing took too long")
	}
	compareDBs(t, db, NewUnspentDb(&NewUnspentOpts{Dir: dir}))
}

func TestLoadCorrupt(t *testing.T) {
	a := useAllocator(t)
	dir := t.TempDir() + string(os.PathSeparator)
	db := newTestDB(dir, 60000)
	db.Close()
	good, _ := os.ReadFile(dir + "UTXO.db")
	os.WriteFile(dir+"UTXO.old", good, 0600)

	bad_len := append([]byte(nil), good...)
	bad_len[48] = 1 // the first record too short
	bad_cnt := append([]byte(nil), good...)
	binary.LittleEndian.PutUint64(bad_cnt[40:], 1<<60)
	more := append([]byte(nil), good...)
	more[40]++ // one record more than there is in the file
	for i, dat := range [][]byte{nil, good[:20], good[:48], good[:len(good)/2], good[:len(good)-1], bad_len, bad_cnt, more} {
		os.WriteFile(dir+"UTXO.db", dat, 0600)
		before := a.Allocs.Load()
		db2 := NewUnspentDb(&NewUnspentOpts{Dir: dir})
		compareDBs(t, db, db2)
		if n := a.Allocs.Load() - before; n != 60000 {
			t.Error(i, "records left in memory:", n-60000)
		}
	}

	os.Remove(dir + "UTXO.old")
	if db = NewUnspentDb(&NewUnspentOpts{Dir: dir}); db.LastBlockHeight != 0 || db.LastBlockHash != nil || db.HashMap[255] == nil {
		t.Error("DB should be empty")
	}
}

func TestSaveError(t *testing.T) {
	useAllocator(t)
	dir := t.TempDir() + string(os.PathSeparator)
	db := newTestDB(dir+"missing"+string(os.PathSeparator), 60000)
	db.Close() // must not hang
	if !db.DirtyDB.Get() {
		t.Error("DB should be still dirty")
	}
}
