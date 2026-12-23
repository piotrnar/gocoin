package utxo

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/sys"
	"github.com/piotrnar/gocoin/lib/script"
)

const (
	DATA_SIZE_EXTRA_PER_RECORD = 24 + 8 //slice header + pointer
)

var (
	UTXO_WRITING_TIME_TARGET        = 5 * time.Minute // Take it easy with flushing UTXO.db onto disk
	UTXO_SKIP_SAVE_BLOCKS    uint32 = 0
	UTXO_PURGE_UNSPENDABLE   bool   = false
)

var Memory_Malloc = func(le int) *[]byte {
	p := make([]byte, le)
	return &p
}

var Memory_Free = func(*[]byte) {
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
	Key  UtxoKeyType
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
	HashMap         [256](map[UtxoKeyType]*[]byte)
	DeletedRecords  [256]int // used to decide whether to defragment the map
	CB              CallbackFunctions
	hurryup         chan bool
	abortwritingnow chan bool
	dir_utxo        string
	dir_undo        string
	LastBlockHash   []byte
	lastFileClosed  sync.WaitGroup
	writingDone     sync.WaitGroup
	MapMutex        [256]paddedMutex // used to access HashMap
	sync.Mutex
	DirtyDB             sys.SyncBool
	WritingInProgress   sys.SyncBool
	UnwindBufLen        uint32
	CurrentHeightOnDisk uint32
	LastBlockHeight     uint32
	volatimemode        bool
	ComprssedUTXO       bool
	DoNotWriteUndoFiles bool
	undo_dir_created    bool

	mag2defrag      int
	mapDefragsCnt   int
	mapNoDefragsCnt int
	mapDefragsTime  time.Duration
	recRelocateCnt  atomic.Int64
	dataSize        atomic.Int64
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
		for i := range db.HashMap {
			db.HashMap[i] = make(map[UtxoKeyType]*[]byte, 100e3)
		}
		return
	}

	// Load data from disk
	var cnt_dwn, cnt_dwn_from, perc int
	var le uint64
	var u64, tot_recs uint64
	var info string
	var rd *bufio.Reader
	var of *os.File

	const BUFFERS_CNT = 6
	const CHANNEL_SIZE = BUFFERS_CNT - 2
	const RECS_PACK_SIZE = 0x10000
	var wg sync.WaitGroup
	type one_rec struct {
		b *[]byte
		k UtxoKeyType
	}
	//var rec *one_rec
	var rec_idx, pool_idx int
	var recpool [BUFFERS_CNT][RECS_PACK_SIZE]one_rec
	var ch chan []one_rec
	var recs []one_rec

	fname := "UTXO.db"

redo:
	of, er := os.Open(db.dir_utxo + fname)
	if er != nil {
		goto fatal_error
	}

	rd = bufio.NewReaderSize(of, 0x40000) // read ahed buffer size

	er = binary.Read(rd, binary.LittleEndian, &u64)
	if er != nil {
		goto fatal_error
	}
	db.LastBlockHeight = uint32(u64)

	// If the highest bit of the block number is set, the UTXO records are compressed
	db.ComprssedUTXO = (u64 & 0x8000000000000000) != 0

	db.LastBlockHash = make([]byte, 32)
	_, er = rd.Read(db.LastBlockHash)
	if er != nil {
		goto fatal_error
	}
	er = binary.Read(rd, binary.LittleEndian, &u64)
	if er != nil {
		goto fatal_error
	}

	//fmt.Println("Last block height", db.LastBlockHeight, "   Number of records", u64)
	cnt_dwn_from = int(u64 / 100)
	perc = 0

	for i := range db.HashMap {
		db.HashMap[i] = make(map[UtxoKeyType]*[]byte, int(u64)/256)
	}
	if db.ComprssedUTXO {
		info = fmt.Sprint("\rLoading ", u64, " compressed txs from ", fname, " - ")
	} else {
		info = fmt.Sprint("\rLoading ", u64, " plain txs from ", fname, " - ")
	}

	// use background routine for map updates
	ch = make(chan []one_rec, CHANNEL_SIZE)
	recs = recpool[pool_idx][:]
	wg.Add(1)
	go func() {
		for {
			if recs := <-ch; recs == nil {
				wg.Done()
				return
			} else {
				for _, r := range recs {
					db.HashMap[r.k[0]][r.k] = r.b
				}
			}
		}
	}()

	for tot_recs = 0; tot_recs < u64; tot_recs++ {
		if opts.AbortNow != nil && *opts.AbortNow {
			break
		}
		le, er = btc.ReadVLen(rd)
		if er != nil {
			goto fatal_error
		}

		rec := &recs[rec_idx]
		rec.b = Memory_Malloc(int(le))
		if _, er = io.ReadFull(rd, *rec.b); er != nil {
			goto fatal_error
		}
		copy(rec.k[:], (*rec.b)[:])
		db.dataSize.Add(int64(le))

		if rec_idx == len(recs)-1 {
			ch <- recs
			rec_idx = 0
			pool_idx = (pool_idx + 1) % BUFFERS_CNT
			recs = recpool[pool_idx][:]
		} else {
			rec_idx++
		}

		if cnt_dwn == 0 {
			fmt.Print(info, perc, "% complete ... ")
			perc++
			cnt_dwn = cnt_dwn_from
		} else {
			cnt_dwn--
		}
	}
	if rec_idx > 0 {
		ch <- recs[:rec_idx]
	}
	ch <- nil
	wg.Wait()
	of.Close()

	fmt.Print("\r                                                                 \r")

	atomic.StoreUint32(&db.CurrentHeightOnDisk, db.LastBlockHeight)
	if db.ComprssedUTXO {
		NewUtxoRecOwn = NewUtxoRecOwnC
		OneUtxoRec = OneUtxoRecC
		Serialize = SerializeC
		nextOut = nextOutC
	}

	return

fatal_error:
	if of != nil {
		of.Close()
	}

	fmt.Println(er.Error())
	if fname != "UTXO.old" {
		fname = "UTXO.old"
		goto redo
	}
	db.LastBlockHeight = 0
	db.LastBlockHash = nil
	for i := range db.HashMap {
		db.HashMap[i] = make(map[UtxoKeyType]*[]byte, 100e3)
	}

	return
}

func (db *UnspentDB) save() {
	//var cnt_dwn, cnt_dwn_from, perc int
	var abort, hurryup, check_time bool
	var total_records, current_record, data_progress, time_progress int64

	const save_buffer_min = 0x10000 // write in chunks of ~64KB
	const save_buffer_cnt = 100

	os.Rename(db.dir_utxo+"UTXO.db", db.dir_utxo+"UTXO.old")
	data_channel := make(chan []byte, save_buffer_cnt)
	exit_channel := make(chan bool, 1)

	start_time := time.Now()

	for _i := range db.HashMap {
		total_records += int64(len(db.HashMap[_i]))
	}

	buf := bytes.NewBuffer(make([]byte, 0, save_buffer_min+0x1000)) // add 4K extra for the last record (it will still be able to grow over it)
	u64 := uint64(db.LastBlockHeight)
	if db.ComprssedUTXO {
		u64 |= 0x8000000000000000
	}
	binary.Write(buf, binary.LittleEndian, u64)
	buf.Write(db.LastBlockHash)
	binary.Write(buf, binary.LittleEndian, uint64(total_records))

	// The data is written in a separate process
	// so we can abort without waiting for disk.
	db.lastFileClosed.Add(1)
	go func(fname string) {
		of_, er := os.Create(fname)
		if er != nil {
			fmt.Println("Create file:", er.Error())
			return
		}

		of := bufio.NewWriter(of_)

		var dat []byte
		var abort, exit bool

		for !exit || len(data_channel) > 0 {
			select {

			case dat = <-data_channel:
				if len(exit_channel) > 0 {
					if abort = <-exit_channel; abort {
						goto exit
					} else {
						exit = true
					}
				}
				of.Write(dat)

			case abort = <-exit_channel:
				if abort {
					goto exit
				} else {
					exit = true
				}
			}
		}
	exit:
		if abort {
			of_.Close() // abort
			os.Remove(fname)
		} else {
			of.Flush()
			of_.Close()
			os.Rename(fname, db.dir_utxo+"UTXO.db")
		}
		db.lastFileClosed.Done()
	}(db.dir_utxo + btc.NewUint256(db.LastBlockHash).String() + ".db.tmp")

	if UTXO_WRITING_TIME_TARGET == 0 {
		hurryup = true
	}
	for _i := range db.HashMap {
		db.MapMutex[_i].RLock()
		defer db.MapMutex[_i].RUnlock()
		for _, v := range db.HashMap[_i] {
			if check_time {
				check_time = false
				data_progress = int64(current_record<<20) / int64(total_records)
				time_progress = int64(time.Since(start_time)<<20) / int64(UTXO_WRITING_TIME_TARGET)
				if data_progress > time_progress {
					select {
					case <-db.abortwritingnow:
						abort = true
						goto finito
					case <-db.hurryup:
						hurryup = true
					case <-time.After((time.Duration(data_progress-time_progress) * UTXO_WRITING_TIME_TARGET) >> 20):
					}
				}
			}

			for len(data_channel) >= cap(data_channel) {
				select {
				case <-db.abortwritingnow:
					abort = true
					goto finito
				case <-db.hurryup:
					hurryup = true
				case <-time.After(time.Millisecond):
				}
			}

			btc.WriteVlen(buf, uint64(len(*v)))
			buf.Write(*v)
			if buf.Len() >= save_buffer_min {
				data_channel <- buf.Bytes()
				if !hurryup {
					check_time = true
				}
				buf = bytes.NewBuffer(make([]byte, 0, save_buffer_min+0x1000)) // add 4K extra for the last record
			}

			current_record++
		}
	}
finito:

	if !abort && buf.Len() > 0 {
		data_channel <- buf.Bytes()
	}
	exit_channel <- abort

	if !abort {
		db.DirtyDB.Clr()
		//fmt.Println("utxo written OK in", time.Now().Sub(start_time).String(), timewaits)
		atomic.StoreUint32(&db.CurrentHeightOnDisk, db.LastBlockHeight)
	}
	db.WritingInProgress.Clr()
	db.writingDone.Done()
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
			var tmp [0x100000]byte // static record for Serialize to serialize to
			bu := new(bytes.Buffer)
			bu.Write(blhash)
			if changes.UndoData != nil {
				for _, xx := range changes.UndoData {
					bin := Serialize(xx, tmp[:])
					btc.WriteVlen(bu, uint64(len(*bin)))
					bu.Write(*bin)
				}
			}
			if !db.undo_dir_created { // (try to) create undo folder before writing the first file
				os.MkdirAll(db.dir_undo, 0770)
				db.undo_dir_created = true
			}
			os.WriteFile(db.dir_undo+"tmp", bu.Bytes(), 0666)
			os.Rename(db.dir_undo+"tmp", undo_fn)
			wg.Done()
		}()
	}

	db.commit(changes)

	if db.LastBlockHash == nil {
		db.LastBlockHash = make([]byte, 32)
	}
	copy(db.LastBlockHash, blhash)
	db.LastBlockHeight = changes.Height

	if changes.Height > db.UnwindBufLen {
		os.Remove(fmt.Sprint(db.dir_undo, changes.Height-db.UnwindBufLen))
	}

	db.DirtyDB.Set()
	wg.Wait()
	return
}

func (db *UnspentDB) Relocate(oldRec, newRec *[]byte) {
	var ind UtxoKeyType
	copy(ind[:], *oldRec)
	db.MapMutex[ind[0]].Lock()
	db.HashMap[ind[0]][ind] = newRec
	db.MapMutex[ind[0]].Unlock()
	db.recRelocateCnt.Add(1)
}

// Only call it from the main thread
func (db *UnspentDB) DefragMap(force bool) {
	if db.WritingInProgress.Get() {
		return
	}
	//db.Mutex.Lock()
	sta := time.Now()
	db.MapMutex[db.mag2defrag].Lock()
	if force || (len(db.HashMap[db.mag2defrag]) > 100e3 && 2*db.DeletedRecords[db.mag2defrag] > len(db.HashMap[db.mag2defrag])) {
		new_map := make(map[UtxoKeyType]*[]byte, len(db.HashMap[db.mag2defrag]))
		for k, v := range db.HashMap[db.mag2defrag] {
			new_map[k] = v
		}
		db.HashMap[db.mag2defrag] = new_map
		db.DeletedRecords[db.mag2defrag] = 0
		db.mapDefragsCnt++
	} else {
		db.mapNoDefragsCnt++
	}
	db.MapMutex[db.mag2defrag].Unlock()
	db.mag2defrag = (db.mag2defrag + 1) % len(db.HashMap)
	db.mapDefragsTime += time.Since(sta)
	//db.Mutex.Unlock()
}

func (db *UnspentDB) UndoBlockTxs(bl *btc.Block, newhash []byte) {
	db.Mutex.Lock()
	defer db.Mutex.Unlock()
	db.abortWriting()

	// first we have to delete all bl.Txs from our set
	if db.CB.NotifyTxDel == nil {
		// if we don't need to notify the wallet, we can do it quicker
		for _, tx := range bl.Txs {
			var ind UtxoKeyType
			copy(ind[:], tx.Hash.Hash[:])
			db.MapMutex[ind[0]].Lock()
			delete(db.HashMap[ind[0]], ind)
			db.DeletedRecords[ind[0]]++
			db.MapMutex[ind[0]].Unlock()
		}
	} else {
		// otherwise do it the slow way, using db.del()
		outs := make([]bool, 0, 0x10000)
		var ind UtxoKeyType
		for _, tx := range bl.Txs {
			for len(outs) < len(tx.TxOut) {
				outs = append(outs, true)
			}
			copy(ind[:], tx.Hash.Hash[:])
			db.del(ind, outs[:len(tx.TxOut)])
		}
	}

	fn := fmt.Sprint(db.dir_undo, db.LastBlockHeight)
	var addback []*UtxoRec

	dat, er := os.ReadFile(fn)
	if er != nil {
		panic(er.Error())
	}

	off := 32 // ship the block hash
	for off < len(dat) {
		le, n := btc.VLen(dat[off:])
		off += n
		qr := FullUtxoRec(dat[off : off+le])
		off += le
		addback = append(addback, qr)
	}

	for _, rec := range addback {
		if db.CB.NotifyTxAdd != nil {
			db.CB.NotifyTxAdd(rec)
		}

		var ind UtxoKeyType
		copy(ind[:], rec.TxID[:])
		db.MapMutex[ind[0]].RLock()
		v := db.HashMap[ind[0]][ind]
		db.MapMutex[ind[0]].RUnlock()
		if v != nil {
			oldrec := NewUtxoRec(*v)
			for a := range rec.Outs {
				if rec.Outs[a] == nil {
					rec.Outs[a] = oldrec.Outs[a]
				}
			}
		}
		db.MapMutex[ind[0]].Lock()
		db.HashMap[ind[0]][ind] = Serialize(rec, nil)
		db.MapMutex[ind[0]].Unlock()
	}

	//os.Remove(fn) - it may crash while test-doing the undo, so we keep this file just in case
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
	ind := *(*UtxoKeyType)(unsafe.Pointer(&po.Hash[0]))
	db.MapMutex[ind[0]].RLock()
	v := db.HashMap[ind[0]][ind]
	db.MapMutex[ind[0]].RUnlock()
	return v != nil && OneUtxoRec(*v, po.Vout, res)
}

// TxPresent returns true if gived TXID is in UTXO.
func (db *UnspentDB) TxPresent(id *btc.Uint256) (res bool) {
	var ind UtxoKeyType
	copy(ind[:], id.Hash[:])
	db.MapMutex[ind[0]].RLock()
	_, res = db.HashMap[ind[0]][ind]
	db.MapMutex[ind[0]].RUnlock()
	return
}

func (db *UnspentDB) del(ind UtxoKeyType, outs []bool) {
	db.MapMutex[ind[0]].RLock()
	v := db.HashMap[ind[0]][ind]
	db.MapMutex[ind[0]].RUnlock()
	if v == nil {
		return // no such txid in UTXO (just ignore delete request)
	}
	if db.CB.NotifyTxDel != nil {
		db.CB.NotifyTxDel(NewUtxoRec(*v), outs)
	}
	size_diff := -int64(len(*v))
	vn := removeOuts(*v, outs)
	db.MapMutex[ind[0]].Lock()
	if vn != nil {
		db.HashMap[ind[0]][ind] = vn
		size_diff += int64(len(*vn))
	} else {
		delete(db.HashMap[ind[0]], ind)
		db.DeletedRecords[ind[0]]++
	}
	db.MapMutex[ind[0]].Unlock()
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
	ind := *(*UtxoKeyType)(unsafe.Pointer(&rec.TxID[0]))
	v := Serialize(rec, nil)
	db.MapMutex[ind[0]].Lock()
	db.HashMap[ind[0]][ind] = v
	db.MapMutex[ind[0]].Unlock()
	db.dataSize.Add(int64(len(*v)))
}

func (db *UnspentDB) commit(changes *BlockChanges) {
	dels := changes.DeledTxs
	sys.Parallel(len(dels)+changes.AddCnt, 32, 64, func(from, to int) {
		rec := new(UtxoRec) // re-used, as allocating memory for each record would take a while
		for i := from; i < to; i++ {
			if i < len(dels) {
				db.del(dels[i].Key, dels[i].Outs)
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
	var outcnt, sum, sumcb, lele uint64
	var filesize, unspendable, unspendable_recs, unspendable_bytes uint64
	o := new(bytes.Buffer)

	filesize = 8 + 32 + 8 // UTXO.db: block_no + block_hash + rec_cnt

	var wg sync.WaitGroup
	for _i := range db.HashMap {
		wg.Add(1)
		go func(_i int) {
			var (
				sta_rec  UtxoRec
				rec_outs = make([]*UtxoTxOut, MAX_OUTS_SEEN)
				rec_pool = make([]UtxoTxOut, MAX_OUTS_SEEN)
				rec_idx  int
				sta_cbs  = NewUtxoOutAllocCbs{
					OutsList: func(cnt int) (res []*UtxoTxOut) {
						if len(rec_outs) < cnt {
							fmt.Println("utxo.MAX_OUTS_SEEN", len(rec_outs), "->", cnt)
							rec_outs = make([]*UtxoTxOut, cnt)
							rec_pool = make([]UtxoTxOut, cnt)
						}
						rec_idx = 0
						res = rec_outs[:cnt]
						for i := range res {
							res[i] = nil
						}
						return
					},
					OneOut: func() (res *UtxoTxOut) {
						res = &rec_pool[rec_idx]
						rec_idx++
						return
					},
				}
			)
			rec := &sta_rec
			db.MapMutex[_i].RLock()
			atomic.AddUint64(&lele, uint64(len(db.HashMap[_i])))
			for _, v := range db.HashMap[_i] {
				reclen := uint64(len(*v))
				atomic.AddUint64(&filesize, uint64(btc.VLenSize(reclen))+reclen)
				NewUtxoRecOwn(*v, rec, &sta_cbs)
				var spendable_found bool
				for _, r := range rec.Outs {
					if r != nil {
						atomic.AddUint64(&outcnt, 1)
						atomic.AddUint64(&sum, r.Value)
						if rec.Coinbase {
							atomic.AddUint64(&sumcb, r.Value)
						}
						if script.IsUnspendable(r.PKScr) {
							atomic.AddUint64(&unspendable, 1)
							atomic.AddUint64(&unspendable_bytes, uint64(8+len(r.PKScr)))
						} else {
							spendable_found = true
						}
					}
				}
				if !spendable_found {
					atomic.AddUint64(&unspendable_recs, 1)
				}
			}
			db.MapMutex[_i].RUnlock()
			wg.Done()
		}(_i)
	}
	wg.Wait()

	fmt.Fprintf(o, "UNSPENT: %.8f BTC in %d outs from %d txs. %.8f BTC in coinbase.\n",
		float64(sum)/1e8, outcnt, lele, float64(sumcb)/1e8)
	fmt.Fprintf(o, " MaxTxOutCnt: %d  DirtyDB: %t  Writing: %t  Abort: %t  Compressed: %t\n",
		len(rec_outs), db.DirtyDB.Get(), db.WritingInProgress.Get(), len(db.abortwritingnow) > 0,
		db.ComprssedUTXO)
	fmt.Fprintf(o, " Last Block : %s @ %d\n", btc.NewUint256(db.LastBlockHash).String(),
		db.LastBlockHeight)
	fmt.Fprintf(o, " Unspendable Outputs: %d (%dKB)  txs:%d    UTXO.db file size: %d (%d)\n",
		unspendable, unspendable_bytes>>10, unspendable_recs, filesize, db.dataSize.Load())

	return o.String()
}

// GetStats returns DB statistics.
func (db *UnspentDB) GetStats() (s string) {
	var hml, dels int
	for i := range db.HashMap {
		db.MapMutex[i].RLock()
		hml += len(db.HashMap[i])
		dels += db.DeletedRecords[i]
		db.MapMutex[i].RUnlock()
	}

	wr := new(bytes.Buffer)

	fmt.Fprintf(wr, "UNSPENT: %d txs.  MaxCnt:%d  Dirt:%t  Writ:%t  Abort:%t  Compr:%t\n",
		hml, len(rec_outs), db.DirtyDB.Get(), db.WritingInProgress.Get(),
		len(db.abortwritingnow) > 0, db.ComprssedUTXO)
	fmt.Fprintf(wr, " Last Block : %s @ %d\n", btc.NewUint256(db.LastBlockHash).String(),
		db.LastBlockHeight)
	fmt.Fprintf(wr, " Defrags:  Maps:%d (%d no) in %s (%d%% dels),  Relocations: %d recs\n",
		db.mapDefragsCnt, db.mapNoDefragsCnt, db.mapDefragsTime.String(), 100*dels/hml,
		db.recRelocateCnt.Load())
	data, count, fprint := db.GetUTXOSize()
	fmt.Fprintf(wr, " UTXO data size: %d bytes + (%d txs x %d) = %d bytes of footprint\n",
		data, count, DATA_SIZE_EXTRA_PER_RECORD, fprint)
	return wr.String()
}

func (db *UnspentDB) PurgeUnspendable(all bool) {
	var unspendable_txs, unspendable_recs uint64
	db.Mutex.Lock()
	db.abortWriting()

	for _i := range db.HashMap {
		db.MapMutex[_i].Lock()
		for k, v := range db.HashMap[_i] {
			rec := NewUtxoRecStatic(*v)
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
				Memory_Free(v)
				delete(db.HashMap[k[0]], k)
				db.DeletedRecords[k[0]]++
				unspendable_txs++
			} else if record_removed > 0 {
				db.HashMap[k[0]][k] = Serialize(rec, nil)
				Memory_Free(v)
				unspendable_recs += record_removed
			}
		}
		db.MapMutex[_i].Unlock()
	}

	db.Mutex.Unlock()

	fmt.Println("Purged", unspendable_txs, "transactions and", unspendable_recs, "extra records")
}

func (db *UnspentDB) GetUTXOSize() (data, count, footprint int) {
	data = int(db.dataSize.Load())
	for i := range db.HashMap {
		count += len(db.HashMap[i])
	}
	footprint = data + count*DATA_SIZE_EXTRA_PER_RECORD
	return
}
