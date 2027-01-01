package utxo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/memory"
	"github.com/piotrnar/gocoin/lib/others/sys"
	"github.com/piotrnar/gocoin/lib/script"
)

const (
	DATA_SIZE_EXTRA_PER_RECORD = memory.RecHeaderSize
	minRecSize                 = 32 // each record starts with the full TxID
)

var (
	UTXO_WRITING_TIME_TARGET        = 5 * time.Minute // Take it easy with flushing UTXO.db onto disk
	UTXO_SKIP_SAVE_BLOCKS    uint32 = 0
	UTXO_PURGE_UNSPENDABLE   bool   = false
)

// defaultMemory is used if the functions below do not get replaced
var defaultMemory = sync.OnceValue(memory.NewAllocator)

// Memory_Malloc allocates memory for a record. It must not come from Go's heap, as the
// garbage collector does not see the references to the records (see recIndex).
var Memory_Malloc = func(le int) *memory.Rec {
	return defaultMemory().Malloc(le)
}

// Memory_MallocMany allocates memory for many records at once
var Memory_MallocMany = func(sizes []int, res []*memory.Rec) {
	defaultMemory().MallocMany(sizes, res)
}

var Memory_Free = func(rec *memory.Rec) {
	defaultMemory().Free(rec)
}

type FunctionWalkUnspent func(*UtxoRec)

type CallbackFunctions struct {
	// If NotifyTx is set, it will be called each time a new unspent
	// output is being added or removed. When being removed, btc.TxOut is nil.
	NotifyTxAdd func(*UtxoRec)
	NotifyTxDel func(*UtxoRec, []bool)
}

// SpentRec tells which outputs of the given UTXO record have been spent
type SpentRec struct {
	Outs []bool
	TxID [32]byte
}

// BlockChanges is used to pass block's changes to UnspentDB.
type BlockChanges struct {
	DeledTxs        []SpentRec
	UndoData        map[[32]byte]*UtxoRec
	AddRec          func(int, *UtxoRec) bool // gets the n-th record to add (false if none); called from parallel tasks
	AddCnt          int                      // number of the records to add
	Height          uint32
	LastKnownHeight uint32 // put here zero to disable this feature
}

// paddedMutex takes an entire line of the CPU's cache, so using it does not slow down using its neighbors
type paddedMutex struct {
	sync.RWMutex
	_ [64 - unsafe.Sizeof(sync.RWMutex{})%64]byte
}

// When a block is being committed, the mutex is only held for as long as it takes to access a map,
// while putting a goroutine to sleep and waking it up takes hundreds of times longer, so insist
// a bit before giving up.
const mutexTries = 1000

func (m *paddedMutex) Lock() {
	for i := 0; i < mutexTries; i++ {
		if m.TryLock() {
			return
		}
	}
	m.RWMutex.Lock()
}

func (m *paddedMutex) RLock() {
	for i := 0; i < mutexTries; i++ {
		if m.TryRLock() {
			return
		}
	}
	m.RWMutex.RLock()
}

type UnspentDB struct {
	index           *recIndex
	CB              CallbackFunctions
	hurryup         chan bool
	abortwritingnow chan bool
	dir_utxo        string
	dir_undo        string
	LastBlockHash   []byte
	lastFileClosed  sync.WaitGroup
	fileMutex       sync.Mutex // so only one writeFile() is running at a time
	writingDone     sync.WaitGroup
	MapMutex        [MapsCnt]paddedMutex // used to access the index
	sync.Mutex
	DirtyDB             sys.SyncBool
	WritingInProgress   sys.SyncBool
	undoSync            sync.Mutex // locked when the last undo file is being written or flushed to the disk
	UnwindBufLen        uint32
	CurrentHeightOnDisk uint32
	LastBlockHeight     uint32
	volatimemode        bool
	ComprssedUTXO       bool
	DoNotWriteUndoFiles bool
	undo_dir_created    bool
	db_file_corrupt     sys.SyncBool // UTXO.db could not be loaded, so do not replace UTXO.old with it

	indexDefragsCnt  int
	indexDefragsTime time.Duration
	recRelocateCnt   atomic.Int64
	dataSize         atomic.Int64
}

type NewUnspentOpts struct {
	CB              CallbackFunctions
	AbortNow        *bool
	Dir             string
	Rescan          bool
	VolatimeMode    bool
	CompressRecords bool
}

func NewUnspentDb(opts *NewUnspentOpts) (db *UnspentDB) {
	//var maxbl_fn string
	db = new(UnspentDB)
	db.dir_utxo = opts.Dir
	db.dir_undo = db.dir_utxo + "undo" + string(os.PathSeparator)
	db.volatimemode = opts.VolatimeMode
	db.UnwindBufLen = 2560
	db.CB = opts.CB
	db.index = newRecIndex()
	db.abortwritingnow = make(chan bool, 1)
	db.hurryup = make(chan bool, 1)

	os.Remove(db.dir_undo + "tmp") // Remove unfinished undo file
	if files, er := filepath.Glob(db.dir_utxo + "*.db.tmp"); er == nil {
		for _, f := range files {
			os.Remove(f) // Remove unfinished *.db.tmp files
		}
	}

	db.ComprssedUTXO = opts.CompressRecords
	if opts.Rescan {
		return
	}

	// Load data from disk
	for _, fname := range []string{"UTXO.db", "UTXO.old"} {
		er := db.load(fname, opts.AbortNow)
		if er == nil {
			if fname != "UTXO.db" {
				db.db_file_corrupt.Set()
			}
			atomic.StoreUint32(&db.CurrentHeightOnDisk, db.LastBlockHeight)
			if db.ComprssedUTXO {
				NewUtxoRecOwn = NewUtxoRecOwnC
				OneUtxoRec = OneUtxoRecC
				Serialize = SerializeC
				nextOut = nextOutC
			}
			return
		}
		fmt.Println(er.Error())
		db.LastBlockHeight = 0
		db.LastBlockHash = nil
		db.ComprssedUTXO = opts.CompressRecords
	}
	return
}

const (
	fileBufSize  = 0x100000  // UTXO.db is read and written in chunks of about 1MB
	fileBufRoom  = 0x10000   // free space at the front of a buffer, for the last record of the previous one
	fileMaxRec   = 0x4000000 // no record can be that big, so the file must be corrupt
	fileMaxTasks = 16        // more parallel tasks than this do not make it any faster
	fileReadsCnt = 6         // a fast SSD needs parallel reads to show its full speed
)

func fileTasks() int {
	return min(runtime.GOMAXPROCS(0), fileMaxTasks)
}

// fileBlock is a part of UTXO.db read from the disk
type fileBlock struct {
	buf []byte
	er  error // io.EOF if this is the last block
}

// readBlocks reads the file from the given offset, several blocks at a time, but returns them in order.
// Each block has fileBufRoom bytes of free space at the front.
func readBlocks(of *os.File, off int64, buffers <-chan []byte, stop <-chan struct{}) <-chan chan fileBlock {
	blocks := make(chan chan fileBlock, fileReadsCnt-1)
	go func() {
		defer close(blocks)
		for ; ; off += fileBufSize {
			var buf []byte
			select {
			case buf = <-buffers:
			case <-stop:
				return
			}
			res := make(chan fileBlock, 1)
			go func(off int64) {
				if buf == nil {
					buf = make([]byte, fileBufRoom+fileBufSize)
				}
				n, er := of.ReadAt(buf[fileBufRoom:cap(buf)], off)
				res <- fileBlock{buf: buf[:fileBufRoom+n], er: er}
			}(off)
			select {
			case blocks <- res:
			case <-stop:
				<-res // so the file does not get closed while being read
				return
			}
		}
	}()
	return blocks
}

// load reads all the records from the given file.
// This goroutine only finds out where the records are, as the rest of the work (reading the file,
// allocating memory, copying the data and updating the maps) can be done in parallel.
func (db *UnspentDB) load(fname string, abort *bool) (er error) {
	var hdr [8 + 32 + 8]byte

	of, er := os.Open(db.dir_utxo + fname)
	if er != nil {
		return
	}
	defer of.Close()

	if _, er = io.ReadFull(of, hdr[:]); er != nil {
		return
	}
	u64 := binary.LittleEndian.Uint64(hdr[:8])
	db.LastBlockHeight = uint32(u64)
	// If the highest bit of the block number is set, the UTXO records are compressed
	db.ComprssedUTXO = (u64 & 0x8000000000000000) != 0
	db.LastBlockHash = append([]byte(nil), hdr[8:40]...)
	tot_recs := binary.LittleEndian.Uint64(hdr[40:])
	if fi, e := of.Stat(); e == nil && tot_recs > uint64(fi.Size())/minRecSize {
		return errors.New(fname + " is corrupt")
	}

	db.index.reserve(int(tot_recs))
	defer db.index.reserve(0)

	info := fmt.Sprint("\rLoading ", tot_recs, " plain txs from ", fname, " - ")
	if db.ComprssedUTXO {
		info = fmt.Sprint("\rLoading ", tot_recs, " compressed txs from ", fname, " - ")
	}

	type chunk struct {
		buf  []byte // the entire buffer, to be used again
		recs []byte // complete records
		cnt  int
	}
	var wg sync.WaitGroup
	tasks := fileTasks()
	chunks := make(chan chunk, tasks)
	buffers := make(chan []byte, 2*tasks+fileReadsCnt)
	for i := 0; i < cap(buffers); i++ {
		buffers <- nil // these get allocated when needed
	}
	for i := 0; i < tasks; i++ {
		wg.Add(1)
		go func() {
			for c := range chunks {
				db.loadRecords(c.recs, c.cnt)
				buffers <- c.buf
			}
			wg.Done()
		}()
	}

	stop := make(chan struct{})
	blocks := readBlocks(of, int64(len(hdr)), buffers, stop)
	var cnt, perc uint64
	var tail []byte // incomplete record from the end of the previous block
	for cnt < tot_recs && er == nil && (abort == nil || !*abort) {
		block := <-<-blocks
		var dat []byte
		if len(tail) <= fileBufRoom {
			dat = block.buf[fileBufRoom-len(tail):]
			copy(dat, tail)
		} else {
			dat = append(tail, block.buf[fileBufRoom:]...)
			tail = nil
		}

		var pos, recs int
		for cnt < tot_recs {
			le, n := btc.VLen(dat[pos:])
			if n != 0 && (le < minRecSize || le > fileMaxRec) {
				er = errors.New(fname + " is corrupt")
				break
			}
			if n == 0 || le > len(dat)-pos-n {
				if block.er != nil {
					er = fmt.Errorf("%s is incomplete: %w", fname, block.er)
				}
				break
			}
			pos += n + le
			recs++
			cnt++
		}
		tail = append(tail[:0], dat[pos:]...)
		chunks <- chunk{buf: block.buf, recs: dat[:pos], cnt: recs}

		if tot_recs > 0 && 100*cnt/tot_recs != perc {
			perc = 100 * cnt / tot_recs
			fmt.Print(info, perc, "% complete ... ")
		}
	}
	close(stop)
	close(chunks)
	for b := range blocks {
		<-b // wait for the unfinished reads, before closing the file
	}
	wg.Wait()
	fmt.Print("\r                                                                 \r")

	if er != nil { // free the records that have been loaded so far
		for i := 0; i < MapsCnt; i++ {
			db.index.browse(i, func(v *memory.Rec) bool {
				Memory_Free(v)
				return true
			})
		}
		db.index.clear()
		db.dataSize.Store(0)
	}
	return
}

// loadRecords adds cnt records from the given part of UTXO.db file to the index.
func (db *UnspentDB) loadRecords(dat []byte, cnt int) {
	var size int64
	sizes := make([]int, cnt)
	recs := make([]*memory.Rec, cnt)
	pos := 0
	for i := range sizes {
		le, n := btc.VLen(dat[pos:])
		sizes[i] = le
		size += int64(le)
		pos += n + le
	}
	Memory_MallocMany(sizes, recs)
	pos = 0
	for i := range recs {
		_, n := btc.VLen(dat[pos:])
		pos += n
		pos += copy(recs[i].Bytes(), dat[pos:])
	}
	db.dataSize.Add(size)

	// The records are stored map by map, so do not lock the mutex for each of them
	locked := -1
	for _, rec := range recs {
		if m := int(rec.Bytes()[0]); m != locked {
			if locked >= 0 {
				db.MapMutex[locked].Unlock()
			}
			db.MapMutex[m].Lock()
			locked = m
		}
		if old := db.index.set(rec); old != nil { // the same transaction twice in the file
			db.dataSize.Add(-int64(old.Len()))
			Memory_Free(old)
		}
	}
	if locked >= 0 {
		db.MapMutex[locked].Unlock()
	}
}

// save stores all the records in UTXO.db file.
// The content of the file is prepared by parallel tasks, each one taking care of a different map.
// This also mixes chunks from different maps in the file, so they can be loaded in parallel later.
func (db *UnspentDB) save() {
	type chunk struct {
		buf  []byte
		recs int
	}
	var wg sync.WaitGroup
	var next_map atomic.Int32
	var total_records, records_done int

	defer db.writingDone.Done()
	defer db.WritingInProgress.Clr()

	start_time := time.Now()
	time_target := UTXO_WRITING_TIME_TARGET
	hurryup := time_target == 0

	for i := 0; i < MapsCnt; i++ {
		total_records += db.index.count(i)
	}

	tasks := fileTasks()
	buffers := make(chan []byte, 3*tasks)
	for i := 0; i < cap(buffers); i++ {
		buffers <- nil // these get allocated when needed
	}
	// There are not enough buffers to fill up any of the two channels, so writing to them never blocks
	chunks := make(chan chunk, cap(buffers))
	data_channel := make(chan []byte, cap(buffers)+1)
	aborted := make(chan struct{})

	hdr := make([]byte, 0, 8+32+8)
	u64 := uint64(db.LastBlockHeight)
	if db.ComprssedUTXO {
		u64 |= 0x8000000000000000
	}
	hdr = binary.LittleEndian.AppendUint64(hdr, u64)
	hdr = append(hdr, db.LastBlockHash...)
	hdr = binary.LittleEndian.AppendUint64(hdr, uint64(total_records))

	// The data is written in a separate process
	// so we can abort without waiting for disk.
	db.lastFileClosed.Add(1)
	go db.writeFile(db.dir_utxo+btc.NewUint256(db.LastBlockHash).String()+".db.tmp", hdr, data_channel, buffers, aborted)

	for i := 0; i < tasks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var c chunk
			for {
				i := int(next_map.Add(1)) - 1
				if i >= MapsCnt {
					break
				}
				db.MapMutex[i].RLock()
				done := db.index.browse(i, func(v *memory.Rec) bool {
					if c.buf == nil {
						select {
						case c.buf = <-buffers:
						case <-aborted:
							return false
						}
						if c.buf == nil {
							c.buf = make([]byte, 0, fileBufSize+0x1000) // add 4K extra for the last record (it will still be able to grow over it)
						}
						c.buf = c.buf[:0]
					}
					c.buf = append(btc.AppendVlen(c.buf, uint64(v.Len())), v.Bytes()...)
					c.recs++
					if len(c.buf) >= fileBufSize {
						chunks <- c
						c = chunk{}
					}
					return true
				})
				db.MapMutex[i].RUnlock()
				if !done {
					return
				}
			}
			if c.recs > 0 {
				chunks <- c
			}
		}()
	}
	go func() {
		wg.Wait()
		close(chunks)
	}()

	// Pass the chunks to the disk, but not faster than UTXO_WRITING_TIME_TARGET tells
	var pause <-chan time.Time
	for {
		in := chunks
		if pause != nil {
			in = nil
		}
		select {
		case <-db.abortwritingnow:
			close(aborted)
			close(data_channel)
			wg.Wait() // the maps may get modified after we return
			return

		case <-db.hurryup:
			hurryup = true
			pause = nil

		case <-pause:
			pause = nil

		case c, ok := <-in:
			if !ok {
				// writeFile() sets DirtyDB back, if it fails
				db.DirtyDB.Clr()
				atomic.StoreUint32(&db.CurrentHeightOnDisk, db.LastBlockHeight)
				close(data_channel)
				return
			}
			data_channel <- c.buf
			records_done += c.recs
			if !hurryup {
				ahead := time.Duration(float64(time_target)*float64(records_done)/float64(total_records)) - time.Since(start_time)
				if ahead > 0 {
					pause = time.After(ahead)
				}
			}
		}
	}
}

// writeFile creates UTXO.db from the header and the data received from the channel (until it gets closed).
// The used buffers are given back, to be filled again.
func (db *UnspentDB) writeFile(fname string, hdr []byte, data <-chan []byte, buffers chan<- []byte, aborted <-chan struct{}) {
	defer db.lastFileClosed.Done()

	// The previous file may still be getting flushed to the disk
	db.fileMutex.Lock()
	defer db.fileMutex.Unlock()

	select {
	case <-aborted: // before we have even started, so leave UTXO.db where it is
		for dat := range data {
			buffers <- dat
		}
		return
	default:
	}

	if !db.db_file_corrupt.Get() { // otherwise UTXO.old is the only good copy that we have
		os.Rename(db.dir_utxo+"UTXO.db", db.dir_utxo+"UTXO.old")
	}

	of, er := os.Create(fname)
	if er == nil {
		_, er = of.Write(hdr)
	}
	var abort bool
	for dat := range data {
		select {
		case <-aborted:
			abort = true
		default:
		}
		if er == nil && !abort {
			_, er = of.Write(dat)
		}
		buffers <- dat
	}
	select {
	case <-aborted:
		abort = true
	default:
	}

	if of != nil {
		// Without it, a power cut could leave us with UTXO.db having a part of the data missing
		if er == nil && !abort {
			er = of.Sync()
		}
		if e := of.Close(); er == nil {
			er = e
		}
	}
	if er == nil && !abort {
		db.undoSync.Lock() // wait for the undo file of this block
		db.undoSync.Unlock()
		syncDir(db.dir_undo) // we may need the undo files after starting from this UTXO.db
		if er = os.Rename(fname, db.dir_utxo+"UTXO.db"); er == nil {
			db.db_file_corrupt.Clr()
			syncDir(db.dir_utxo)
		}
	}
	if er != nil && !abort {
		fmt.Println("ERROR: UTXO.db not saved:", er.Error())
		db.DirtyDB.Set()
	}
	if er != nil || abort {
		os.Remove(fname)
	}
}

// syncDir makes sure that the new names of the files in the given folder are stored on the disk.
// Not every system supports it (e.g. Windows does not), so the errors are ignored.
func syncDir(dir string) {
	if d, er := os.Open(dir); er == nil {
		d.Sync()
		d.Close()
	}
}

// syncFile makes sure that the content of the file is stored on the disk.
func syncFile(fname string) (er error) {
	f, er := os.OpenFile(fname, os.O_RDWR, 0) // Windows needs the write access for it
	if er != nil {
		return
	}
	er = f.Sync()
	if e := f.Close(); er == nil {
		er = e
	}
	return
}

// removeOldUndo removes the undo file that is not needed anymore, after commiting a block at the given height.
func (db *UnspentDB) removeOldUndo(height uint32, undone bool) {
	if height <= db.UnwindBufLen {
		return
	}
	old_fn := fmt.Sprint(db.dir_undo, height-db.UnwindBufLen)
	os.Remove(old_fn)
	if undone { // never the case when syncing the chain, as this takes a while
		files, _ := filepath.Glob(old_fn + "-*") // see undoneFileName()
		for _, f := range files {
			os.Remove(f)
		}
	}
}

// CommitBlockTxs commits the given add/del transactions to UTXO and Unwind DBs.
func (db *UnspentDB) CommitBlockTxs(changes *BlockChanges, blhash []byte) (e error) {
	var wg sync.WaitGroup

	undo_fn := fmt.Sprint(db.dir_undo, changes.Height)

	db.Mutex.Lock()
	defer db.Mutex.Unlock()
	db.abortWriting()

	if changes.UndoData != nil {
		wg.Add(1)
		go func() {
			var tmp [0x100000 + memory.RecBufferExtra]byte // static record for Serialize to serialize to
			bu := new(bytes.Buffer)
			bu.Write(blhash)
			if changes.UndoData != nil {
				for _, xx := range changes.UndoData {
					bin := Serialize(xx, tmp[:])
					btc.WriteVlen(bu, uint64(bin.Len()))
					bu.Write(bin.Bytes())
				}
			}
			if !db.undo_dir_created { // (try to) create undo folder before writing the first file
				os.MkdirAll(db.dir_undo, 0770)
				db.undo_dir_created = true
			}
			db.undoSync.Lock() // the previous file must be closed before we can replace it (on Windows)
			er := os.WriteFile(db.dir_undo+"tmp", bu.Bytes(), 0666)
			if er == nil {
				er = os.Rename(db.dir_undo+"tmp", undo_fn)
			}
			if er != nil {
				db.undoSync.Unlock()
				fmt.Println("ERROR: undo file for block", changes.Height, "not saved:", er.Error())
			} else {
				// Flushing takes a while (over 20ms on a Mac) and the file must be on the disk only before UTXO.db
				// of this (or a higher) block gets there, so do not hold up the block - writeFile() will wait for it.
				go func() {
					defer db.undoSync.Unlock()
					if er := syncFile(undo_fn); er != nil {
						fmt.Println("ERROR: undo file for block", changes.Height, "not flushed:", er.Error())
					}
					db.removeOldUndo(changes.Height, true) // looking for the files also takes a while
				}()
			}
			wg.Done()
		}()
	}

	db.commit(changes)

	if db.LastBlockHash == nil {
		db.LastBlockHash = make([]byte, 32)
	}
	copy(db.LastBlockHash, blhash)
	db.LastBlockHeight = changes.Height

	if changes.UndoData == nil { // otherwise it is done after flushing the undo file
		db.removeOldUndo(changes.Height, false)
	}

	db.DirtyDB.Set()
	wg.Wait()
	return
}

// Relocate tells that the record has been moved to a different place in the memory.
func (db *UnspentDB) Relocate(oldRec, newRec *memory.Rec) {
	m := &db.MapMutex[oldRec.Bytes()[0]]
	m.Lock()
	db.index.replace(oldRec, newRec)
	m.Unlock()
	db.recRelocateCnt.Add(1)
}

// DefragIndex gives back to the system the memory that was left unused by the index, if there is enough of it.
// Only call it from the main thread
func (db *UnspentDB) DefragIndex() {
	if db.WritingInProgress.Get() {
		return // it keeps the maps locked
	}
	sta := time.Now()
	if db.index.defrag(&db.MapMutex) != 0 {
		db.indexDefragsCnt++
	}
	db.indexDefragsTime += time.Since(sta)
}

// IndexDefragGain returns how many bytes DefragIndex would give back.
// Only call it from the main thread
func (db *UnspentDB) IndexDefragGain() int64 {
	if db.WritingInProgress.Get() {
		return 0
	}
	return db.index.mem.DefragGain()
}

// undoneFileName returns the name that the undo file of the last block gets after undoing this block.
// UTXO.db on the disk may still be at this block (or above it), so if the node does not get closed properly, it will
// have to undo it again after the restart. This is why the file must not be overwritten by the block that comes next.
func (db *UnspentDB) undoneFileName() string {
	return fmt.Sprintf("%s%d-%x", db.dir_undo, db.LastBlockHeight, db.LastBlockHash)
}

// loadUndo returns the records that were changed by the last block and the name of the file they came from.
func (db *UnspentDB) loadUndo() (addback []*UtxoRec, fname string, er error) {
	fname = fmt.Sprint(db.dir_undo, db.LastBlockHeight)
	dat, er := os.ReadFile(fname)
	if er != nil || len(dat) < 32 || !bytes.Equal(dat[:32], db.LastBlockHash) {
		if er == nil {
			er = errors.New("the undo file is from a different block")
		}
		// it may have been undone before
		undone, e := os.ReadFile(db.undoneFileName())
		if e != nil || len(undone) < 32 || !bytes.Equal(undone[:32], db.LastBlockHash) {
			return
		}
		fname, dat, er = db.undoneFileName(), undone, nil
	}
	for off := 32; off < len(dat); { // skip the block hash
		le, n := btc.VLen(dat[off:])
		off += n
		if n == 0 || le < minRecSize || le > len(dat)-off {
			return nil, fname, errors.New("the undo file is corrupt")
		}
		addback = append(addback, FullUtxoRec(dat[off:off+le]))
		off += le
	}
	return
}

// CanUndo returns an error if the last block cannot be undone. The undo files are not being created for
// the blocks that are far below the top of the chain (when syncing it), nor kept forever.
func (db *UnspentDB) CanUndo() (er error) {
	db.Mutex.Lock()
	_, _, er = db.loadUndo()
	db.Mutex.Unlock()
	return
}

func (db *UnspentDB) UndoBlockTxs(bl *btc.Block, newhash []byte) {
	db.Mutex.Lock()
	defer db.Mutex.Unlock()
	db.abortWriting()

	addback, undo_fn, er := db.loadUndo() // do it before changing anything
	if er != nil {
		panic("UndoBlockTxs: " + er.Error() + "\nIf it keeps happening after a restart, replace UTXO.db with UTXO.old " +
			"or, if that does not help, rebuild it with the -r switch")
	}

	// first we have to delete all bl.Txs from our set
	if db.CB.NotifyTxDel == nil {
		// if we don't need to notify the wallet, we can do it quicker
		for _, tx := range bl.Txs {
			m := &db.MapMutex[tx.Hash.Hash[0]]
			m.Lock()
			v := db.index.get(&tx.Hash.Hash)
			if v != nil {
				db.index.replace(v, nil)
			}
			m.Unlock()
			if v != nil {
				db.dataSize.Add(-int64(v.Len()))
				Memory_Free(v)
			}
		}
	} else {
		// otherwise do it the slow way, using db.del()
		outs := make([]bool, 0, 0x10000)
		for _, tx := range bl.Txs {
			for len(outs) < len(tx.TxOut) {
				outs = append(outs, true)
			}
			db.del(&tx.Hash.Hash, outs[:len(tx.TxOut)])
		}
	}

	for _, rec := range addback {
		if db.CB.NotifyTxAdd != nil {
			db.CB.NotifyTxAdd(rec)
		}

		v := db.getRec(&rec.TxID)
		if v != nil {
			oldrec := NewUtxoRec(v.Bytes())
			for a := range rec.Outs {
				if rec.Outs[a] == nil {
					rec.Outs[a] = oldrec.Outs[a]
				}
			}
		}
		vn := Serialize(rec, nil)
		db.setRec(vn)
		db.dataSize.Add(int64(vn.Len()))
		if v != nil { // rec might have been pointing to its data, so do not free it any earlier
			db.dataSize.Add(-int64(v.Len()))
			Memory_Free(v)
		}
	}

	// do not remove the undo file - we may need it again, if the node does not get closed properly
	if undone_fn := db.undoneFileName(); undo_fn != undone_fn {
		db.undoSync.Lock() // it may still be getting flushed to the disk, under its current name
		defer db.undoSync.Unlock()
		if er = os.Rename(undo_fn, undone_fn); er != nil {
			fmt.Println("ERROR: undo file not kept:", er.Error())
		}
	}
	db.LastBlockHeight--
	copy(db.LastBlockHash, newhash)
	db.DirtyDB.Set()
}

// Idle should be called when the main thread is idle to trigger UTXO.db saving
func (db *UnspentDB) Idle() bool {
	if db.volatimemode {
		return false
	}

	db.Mutex.Lock()
	defer db.Mutex.Unlock()

	if db.DirtyDB.Get() && db.LastBlockHeight-atomic.LoadUint32(&db.CurrentHeightOnDisk) > UTXO_SKIP_SAVE_BLOCKS {
		return db.Save()
	}

	return false
}

func (db *UnspentDB) Save() bool {
	if db.WritingInProgress.Get() {
		return false
	}
	db.WritingInProgress.Set()
	db.writingDone.Add(1)
	go db.save() // this one will call db.writingDone.Done()
	return true
}

func (db *UnspentDB) HurryUp() {
	select {
	case db.hurryup <- true:
	default:
	}
}

// Close flushes the data and closes all the files.
func (db *UnspentDB) Close() {
	db.volatimemode = false
	if db.DirtyDB.Get() {
		db.HurryUp()
		db.Save()
	}
	db.writingDone.Wait()
	db.lastFileClosed.Wait()
}

// getRec returns the record of the given transaction or nil if there is no such.
func (db *UnspentDB) getRec(txid *[32]byte) (rec *memory.Rec) {
	m := &db.MapMutex[txid[0]]
	m.RLock()
	rec = db.index.get(txid)
	m.RUnlock()
	return
}

// setRec puts the record in the index and returns the one that was there before (if any).
func (db *UnspentDB) setRec(rec *memory.Rec) (old *memory.Rec) {
	m := &db.MapMutex[rec.Bytes()[0]]
	m.Lock()
	old = db.index.set(rec)
	m.Unlock()
	return
}

// AddRecord stores a serialized record (allocated by Memory_Malloc), replacing any other one with the same TxID.
func (db *UnspentDB) AddRecord(rec *memory.Rec) {
	old := db.setRec(rec)
	db.dataSize.Add(int64(rec.Len()))
	if old != nil {
		db.dataSize.Add(-int64(old.Len()))
		Memory_Free(old)
	}
}

// GetRecord returns the first found serialized record that has TxID starting with the given bytes.
func (db *UnspentDB) GetRecord(key UtxoKeyType) (rec *memory.Rec) {
	db.MapMutex[key[0]].RLock()
	rec = db.index.getByKey(&key)
	db.MapMutex[key[0]].RUnlock()
	return
}

// BrowseMap calls cb for each (serialized) record from the given map. There are MapsCnt maps.
// The map stays locked for writing in the meantime, so the function must not change the database.
func (db *UnspentDB) BrowseMap(n int, cb func(rec *memory.Rec)) {
	db.MapMutex[n].RLock()
	db.index.browse(n, func(rec *memory.Rec) bool {
		cb(rec)
		return true
	})
	db.MapMutex[n].RUnlock()
}

// UpdateMap calls cb for each (serialized) record from the given map. The function returns either the same
// record, or a new one (with the same TxID) to replace it, or nil to remove it. The old ones get freed.
// Mind that the same record may be passed to the function twice.
func (db *UnspentDB) UpdateMap(n int, cb func(rec *memory.Rec) *memory.Rec) {
	var to_free []*memory.Rec
	var size int64
	db.MapMutex[n].Lock()
	db.index.update(n, func(old *memory.Rec) (rec *memory.Rec) {
		if rec = cb(old); rec != old {
			to_free = append(to_free, old)
			size -= int64(old.Len())
			if rec != nil {
				size += int64(rec.Len())
			}
		}
		return
	})
	db.MapMutex[n].Unlock()
	db.dataSize.Add(size)
	for _, rec := range to_free {
		Memory_Free(rec)
	}
}

// UnspentGet gets the given unspent output.
func (db *UnspentDB) UnspentGet(po *btc.TxPrevOut) (res *btc.TxOut) {
	res = new(btc.TxOut)
	if !db.UnspentGetTo(po, res) {
		res = nil
	}
	return
}

// UnspentGetTo gets the given unspent output, storing it at the given place.
// Returns false if there is no such output.
func (db *UnspentDB) UnspentGetTo(po *btc.TxPrevOut, res *btc.TxOut) bool {
	v := db.getRec(&po.Hash)
	return v != nil && OneUtxoRec(v.Bytes(), po.Vout, res)
}

// TxPresent returns true if gived TXID is in UTXO.
func (db *UnspentDB) TxPresent(id *btc.Uint256) bool {
	return db.getRec(&id.Hash) != nil
}

func (db *UnspentDB) del(txid *[32]byte, outs []bool) {
	v := db.getRec(txid)
	if v == nil {
		return // no such txid in UTXO (just ignore delete request)
	}
	if db.CB.NotifyTxDel != nil {
		db.CB.NotifyTxDel(NewUtxoRec(v.Bytes()), outs)
	}
	size_diff := -int64(v.Len())
	vn := removeOuts(v.Bytes(), outs)
	if vn != nil {
		size_diff += int64(vn.Len())
	}
	m := &db.MapMutex[txid[0]]
	m.Lock()
	db.index.replace(v, vn)
	m.Unlock()
	db.dataSize.Add(size_diff)
	Memory_Free(v)
}

func (db *UnspentDB) add(rec *UtxoRec) {
	if db.CB.NotifyTxAdd != nil {
		db.CB.NotifyTxAdd(rec)
	}
	if UTXO_PURGE_UNSPENDABLE {
		var add_this_tx bool
		for idx, r := range rec.Outs {
			if r != nil {
				if script.IsUnspendable(r.PKScr) {
					rec.Outs[idx] = nil
				} else {
					add_this_tx = true
				}
			}
		}
		if !add_this_tx {
			return
		}
	}
	// Some old coinbase transactions are in the chain twice, in which case the previous record gets replaced
	db.AddRecord(Serialize(rec, nil))
}

func (db *UnspentDB) commit(changes *BlockChanges) {
	dels := changes.DeledTxs
	sys.Parallel(len(dels)+changes.AddCnt, 32, 64, func(from, to int) {
		rec := new(UtxoRec) // re-used, as allocating memory for each record would take a while
		for i := from; i < to; i++ {
			if i < len(dels) {
				db.del(&dels[i].TxID, dels[i].Outs)
			} else if changes.AddRec(i-len(dels), rec) {
				db.add(rec)
				if db.CB.NotifyTxAdd != nil {
					rec = new(UtxoRec) // the callback might have kept the old one
				}
			}
		}
	})
}

func (db *UnspentDB) AbortWriting() {
	db.Mutex.Lock()
	db.abortWriting()
	db.Mutex.Unlock()
}

func (db *UnspentDB) abortWriting() {
	if db.WritingInProgress.Get() {
		db.abortwritingnow <- true
		db.writingDone.Wait()
		select {
		case <-db.abortwritingnow:
		default:
		}
	}
}

func (db *UnspentDB) UTXOStats() string {
	type counters struct {
		recs, outs, sum, sumcb, filesize                 uint64
		unspendable, unspendable_recs, unspendable_bytes uint64
	}
	var total counters
	var mutex sync.Mutex
	var wg sync.WaitGroup
	o := new(bytes.Buffer)

	total.filesize = 8 + 32 + 8 // UTXO.db: block_no + block_hash + rec_cnt

	for _i := 0; _i < MapsCnt; _i++ {
		wg.Add(1)
		go func(_i int) {
			defer wg.Done()
			// Count in local variables, as sharing them between the goroutines is very slow
			var cnt counters
			db.BrowseMap(_i, func(v *memory.Rec) {
				dat := v.Bytes()
				cnt.recs++
				cnt.filesize += uint64(btc.VLenSize(uint64(len(dat))) + len(dat))

				// Work on the serialized data, which is much faster than decoding the entire record
				off := 32
				_, n := btc.VULe(dat[off:]) // block height
				off += n
				u64, n := btc.VULe(dat[off:]) // number of outputs and the coinbase flag
				off += n
				coinbase := (u64 & 1) != 0

				var spendable_found bool
				for off < len(dat) {
					_, value, scr, next := nextOut(dat, off)
					off = next
					if db.ComprssedUTXO {
						value = btc.DecompressAmount(value)
					}
					cnt.outs++
					cnt.sum += value
					if coinbase {
						cnt.sumcb += value
					}
					if script.IsUnspendable(scr) {
						cnt.unspendable++
						cnt.unspendable_bytes += uint64(8 + len(scr))
					} else {
						spendable_found = true
					}
				}
				if !spendable_found {
					cnt.unspendable_recs++
				}
			})

			mutex.Lock()
			total.recs += cnt.recs
			total.outs += cnt.outs
			total.sum += cnt.sum
			total.sumcb += cnt.sumcb
			total.filesize += cnt.filesize
			total.unspendable += cnt.unspendable
			total.unspendable_recs += cnt.unspendable_recs
			total.unspendable_bytes += cnt.unspendable_bytes
			mutex.Unlock()
		}(_i)
	}
	wg.Wait()

	fmt.Fprintf(o, "UNSPENT: %.8f BTC in %d outs from %d txs. %.8f BTC in coinbase.\n",
		float64(total.sum)/1e8, total.outs, total.recs, float64(total.sumcb)/1e8)
	fmt.Fprintf(o, " MaxTxOutCnt: %d  DirtyDB: %t  Writing: %t  Abort: %t  Compressed: %t\n",
		len(rec_outs), db.DirtyDB.Get(), db.WritingInProgress.Get(), len(db.abortwritingnow) > 0,
		db.ComprssedUTXO)
	fmt.Fprintf(o, " Last Block : %s @ %d\n", btc.NewUint256(db.LastBlockHash).String(),
		db.LastBlockHeight)
	fmt.Fprintf(o, " Unspendable Outputs: %d (%dKB)  txs:%d    UTXO.db file size: %d (%d)\n",
		total.unspendable, total.unspendable_bytes>>10, total.unspendable_recs, total.filesize, db.dataSize.Load())

	return o.String()
}

// GetStats returns DB statistics.
func (db *UnspentDB) GetStats() (s string) {
	data, count, fprint := db.GetUTXOSize()

	wr := new(bytes.Buffer)

	fmt.Fprintf(wr, "UNSPENT: %d txs.  MaxCnt:%d  Dirt:%t  Writ:%t  Abort:%t  Compr:%t\n",
		count, len(rec_outs), db.DirtyDB.Get(), db.WritingInProgress.Get(),
		len(db.abortwritingnow) > 0, db.ComprssedUTXO)
	fmt.Fprintf(wr, " Last Block : %s @ %d\n", btc.NewUint256(db.LastBlockHash).String(),
		db.LastBlockHeight)
	fmt.Fprintf(wr, " Defrags:  Index:%d in %s,  Relocations: %d recs\n",
		db.indexDefragsCnt, db.indexDefragsTime.String(), db.recRelocateCnt.Load())
	index := fprint - data - count*DATA_SIZE_EXTRA_PER_RECORD
	fmt.Fprintf(wr, " UTXO data size: %d bytes + (%d txs x %d) + index:%d (%.1f per tx) = %d bytes of footprint\n",
		data, count, DATA_SIZE_EXTRA_PER_RECORD, index, float64(index)/float64(max(1, count)), fprint)
	return wr.String()
}

func (db *UnspentDB) PurgeUnspendable(all bool) {
	var unspendable_txs, unspendable_recs uint64
	db.Mutex.Lock()
	db.abortWriting()

	for _i := 0; _i < MapsCnt; _i++ {
		db.UpdateMap(_i, func(v *memory.Rec) *memory.Rec {
			rec := NewUtxoRecStatic(v.Bytes())
			var spendable_found bool
			var record_removed uint64
			for idx, r := range rec.Outs {
				if r != nil {
					if script.IsUnspendable(r.PKScr) {
						if all {
							rec.Outs[idx] = nil
							record_removed++
						}
					} else {
						spendable_found = true
					}
				}
			}
			if !spendable_found {
				unspendable_txs++
				return nil
			}
			if record_removed > 0 {
				unspendable_recs += record_removed
				return Serialize(rec, nil)
			}
			return v
		})
	}

	db.Mutex.Unlock()

	fmt.Println("Purged", unspendable_txs, "transactions and", unspendable_recs, "extra records")
}

func (db *UnspentDB) GetUTXOSize() (data, count, footprint int) {
	data = int(db.dataSize.Load())
	for i := range db.MapMutex {
		db.MapMutex[i].RLock()
		count += db.index.count(i)
		db.MapMutex[i].RUnlock()
	}
	footprint = data + count*DATA_SIZE_EXTRA_PER_RECORD + db.IndexSize()
	return
}

// IndexSize returns the size of the memory used by the index (it is not a part of Go's heap).
func (db *UnspentDB) IndexSize() int {
	return int(db.index.mem.Bytes.Load())
}
