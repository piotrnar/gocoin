package txpool

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

var (
	END_MARKER = []byte("END_OF_FILE")
)

const (
	MEMPOOL_FILE_NAME = "mempool.dmp"
	FILE_VERSION_MAX  = 0xffffffff // this is version 3
	FILE_VERSION_9    = FILE_VERSION_MAX - 6
	FILE_VERSION_CUR  = FILE_VERSION_9

	HAS_WAITING4_FLAG = 1 << 23
	HAS_TX_FLAG       = 1 << 22

	fileBufferSize = 1 << 20
)

func bool2byte(v bool) byte {
	if v {
		return 1
	} else {
		return 0
	}
}

func (t2s *OneTxToSend) WriteBytes(wr io.Writer) {
	btc.WriteVlen(wr, uint64(len(t2s.Raw)))
	wr.Write(t2s.Raw)

	binary.Write(wr, binary.LittleEndian, t2s.Invsentcnt)
	binary.Write(wr, binary.LittleEndian, t2s.SentCnt)
	binary.Write(wr, binary.LittleEndian, uint32(t2s.Firstseen.Unix()))
	binary.Write(wr, binary.LittleEndian, uint32(t2s.Lastseen.Unix()))
	if t2s.Lastsent.IsZero() {
		binary.Write(wr, binary.LittleEndian, uint32(0)) // never sent
	} else {
		binary.Write(wr, binary.LittleEndian, uint32(t2s.Lastsent.Unix()))
	}
	binary.Write(wr, binary.LittleEndian, t2s.Volume)
	binary.Write(wr, binary.LittleEndian, t2s.Fee)
	binary.Write(wr, binary.LittleEndian, t2s.SigopsCost)
	binary.Write(wr, binary.LittleEndian, t2s.VerifyTime)
	wr.Write([]byte{bool2byte(t2s.Local), t2s.Blocked, bool2byte(t2s.MemInputs != nil), bool2byte(t2s.Final)})
}

func (txr *OneTxRejected) WriteBytes(wr io.Writer) {
	wr.Write(txr.Id.Hash[:])
	binary.Write(wr, binary.LittleEndian, uint32(txr.Time.Unix()))

	// the next 32 bits is: (reason << 24) | has_waiting4 << 23 | has tx << 22
	tmp32 := txr.Size | (uint32(txr.Reason) << 24)
	if txr.Waiting4 != nil {
		tmp32 |= HAS_WAITING4_FLAG
	}
	if txr.Tx != nil {
		if txr.Size != uint32(len(txr.Tx.Raw)) {
			fmt.Println("ERROR: Rejected Tx Size mismatch. THIS SHOUDL NOT HAPPEN - PLEASE REPORT!")
			fmt.Println(txr.Id.String())
			fmt.Println(txr.Tx.Hash.String())
			fmt.Println(txr.Size, uint32(len(txr.Tx.Raw)))
			fmt.Println(hex.EncodeToString(txr.Tx.Raw))
			txr.Tx = nil
		} else {
			tmp32 |= HAS_TX_FLAG
		}
	}
	binary.Write(wr, binary.LittleEndian, tmp32)
	if txr.Waiting4 != nil {
		wr.Write(txr.Waiting4.Hash[:])
	}
	if txr.Tx != nil {
		wr.Write(txr.Tx.Raw[:])
	}
}

func MempoolSave(force bool) {
	TxMutex.Lock() // this should not be needed in our application, but just to have everything consistent
	defer TxMutex.Unlock()

	if !force && !common.CFG.TXPool.SaveOnDisk {
		os.Remove(common.GocoinHomeDir + MEMPOOL_FILE_NAME)
		return
	}

	f, er := os.Create(common.GocoinHomeDir + MEMPOOL_FILE_NAME)
	if er != nil {
		fmt.Println(er.Error())
		return
	}

	fmt.Println("Saving", MEMPOOL_FILE_NAME, "version", FILE_VERSION_MAX-FILE_VERSION_CUR+3)
	wr := bufio.NewWriterSize(f, fileBufferSize)

	wr.Write(common.Last.Block.BlockHash.Hash[:])

	btc.WriteVlen(wr, FILE_VERSION_CUR)

	btc.WriteVlen(wr, uint64(len(TransactionsToSend)))
	for _, t2s := range TransactionsToSend {
		t2s.WriteBytes(wr)
	}

	btc.WriteVlen(wr, uint64(len(TransactionsRejected)))
	for idx := TRIdxTail; ; idx = TRIdxNext(idx) {
		if txr := TransactionsRejected[TRIdxArray[idx]]; txr != nil {
			txr.WriteBytes(wr)
		}
		if idx == TRIdxHead {
			break
		}
	}

	wr.Write(END_MARKER[:])

	// The rejected txs that were loaded locally. It is after the marker, so older versions just ignore it.
	var local []*OneTxRejected
	for _, txr := range TransactionsRejected {
		if txr.Local {
			local = append(local, txr)
		}
	}
	btc.WriteVlen(wr, uint64(len(local)))
	for _, txr := range local {
		wr.Write(txr.Id.Hash[:])
	}
	er = wr.Flush() // this returns the first error from any of the writes
	if e := f.Close(); er == nil {
		er = e
	}
	if er != nil {
		fmt.Println("Error saving", MEMPOOL_FILE_NAME, ":", er.Error())
		os.Remove(f.Name())
	}
}

// newOneTxToSendFromFile only reads the data. Call parseFromFile() to have the record completed.
func newOneTxToSendFromFile(rd io.Reader) (t2s *OneTxToSend, er error) {
	var tina uint32
	var le uint64
	var tmp [4]byte

	t2s = new(OneTxToSend)

	if le, er = btc.ReadVLen(rd); er != nil {
		return
	}
	raw := make([]byte, int(le))

	if _, er = io.ReadFull(rd, raw); er != nil {
		return
	}

	t2s.Tx = &btc.Tx{Raw: raw}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.Invsentcnt); er != nil {
		return
	}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.SentCnt); er != nil {
		return
	}

	if er = binary.Read(rd, binary.LittleEndian, &tina); er != nil {
		return
	}
	t2s.Firstseen = time.Unix(int64(tina), 0)

	if er = binary.Read(rd, binary.LittleEndian, &tina); er != nil {
		return
	}
	t2s.Lastseen = time.Unix(int64(tina), 0)

	if er = binary.Read(rd, binary.LittleEndian, &tina); er != nil {
		return
	}
	if tina != 0 { // zero means that it has never been sent
		t2s.Lastsent = time.Unix(int64(tina), 0)
	}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.Volume); er != nil {
		return
	}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.Fee); er != nil {
		return
	}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.SigopsCost); er != nil {
		return
	}

	if er = binary.Read(rd, binary.LittleEndian, &t2s.VerifyTime); er != nil {
		return
	}

	if _, er = io.ReadFull(rd, tmp[:4]); er != nil {
		return
	}
	t2s.Local = tmp[0] != 0
	t2s.Blocked = tmp[1]
	if tmp[2] != 0 {
		t2s.MemInputs = []bool{} // parseFromFile() will set the proper size
	}
	t2s.Final = tmp[3] != 0
	return
}

// parseFromFile decodes the raw tx and calculates its hashes, which can be done for many txs in parallel.
func (t2s *OneTxToSend) parseFromFile() bool {
	raw := t2s.Raw
	tx, i := btc.NewTx(raw)
	if tx == nil || i != len(raw) {
		return false
	}
	tx.SetHash(raw)
	t2s.Tx = tx
	if t2s.MemInputs != nil {
		t2s.MemInputs = make([]bool, len(tx.TxIn)) // do not use memInputsSet() here as we calc footprint below
	}
	t2s.Footprint = uint32(t2s.SysSize())
	return true
}

func newOneTxRejectedFromFile(rd io.Reader) (txr *OneTxRejected, er error) {
	var tina uint32
	var i int
	txr = new(OneTxRejected)
	if _, er = io.ReadFull(rd, txr.Id.Hash[:]); er != nil {
		return
	}
	if er = binary.Read(rd, binary.LittleEndian, &tina); er != nil {
		return
	}
	txr.Time = time.Unix(int64(tina), 0)
	if er = binary.Read(rd, binary.LittleEndian, &tina); er != nil {
		return
	}
	txr.Size = tina & (HAS_TX_FLAG - 1)
	txr.Reason = byte(tina >> 24)

	//fmt.Println(" ", len(TransactionsRejected), "+txr", txr.Id.String(), txr.Size, ReasonToString(txr.Reason), (tina&HAS_WAITING4_FLAG) != 0, (tina&HAS_TX_FLAG) != 0)
	if (tina & HAS_WAITING4_FLAG) != 0 {
		txr.Waiting4 = new(btc.Uint256)
		if _, er = io.ReadFull(rd, txr.Waiting4.Hash[:]); er != nil {
			return
		}
	}
	if (tina & HAS_TX_FLAG) != 0 {
		raw := make([]byte, txr.Size)
		if _, er = io.ReadFull(rd, raw); er != nil {
			return
		}
		txr.Tx, i = btc.NewTx(raw)
		if txr.Tx == nil || i != len(raw) {
			er = errors.New(fmt.Sprint("Error parsing rejected tx from ", MEMPOOL_FILE_NAME, " at idx ", len(TransactionsRejected)))
			return
		}
		txr.SetHash(raw) // this will update the sizes and wtxid
	} else if txr.Waiting4 != nil {
		fmt.Println("WARNING: RejectedTx", txr.Id.String(), "was waiting for inputs, but has no data")
		txr.Waiting4 = nil
	}
	txr.Footprint = uint32(txr.SysSize())

	return
}

// this must be done before mempool is being used (it is not mutex protected)
func MempoolLoad() bool {
	var t2s *OneTxToSend
	var txr *OneTxRejected
	var totcnt uint64
	var tmp [32]byte
	var cnt1, cnt2 uint
	var list []*OneTxToSend
	var parse_failed atomic.Bool

	var file_version int

	InitMempool()

	f, er := os.Open(common.GocoinHomeDir + MEMPOOL_FILE_NAME)
	if er != nil {
		fmt.Println("MempoolLoad:", er.Error())
		return false
	}
	defer f.Close()

	rd := bufio.NewReaderSize(f, fileBufferSize)
	if _, er = io.ReadFull(rd, tmp[:32]); er != nil {
		goto fatal_error
	}
	if !bytes.Equal(tmp[:32], common.Last.Block.BlockHash.Hash[:]) {
		er = errors.New(MEMPOOL_FILE_NAME + " is for different last block hash")
		goto fatal_error
	}

	if totcnt, er = btc.ReadVLen(rd); er != nil {
		goto fatal_error
	}

	if totcnt > FILE_VERSION_MAX/2 {
		file_version = FILE_VERSION_MAX - int(totcnt) + 3 // FILE_VERSION_MAX is vesion 3

		if totcnt, er = btc.ReadVLen(rd); er != nil {
			goto fatal_error
		}
	} else {
		file_version = 2 // version 2 did not have the version field
	}
	fmt.Println(MEMPOOL_FILE_NAME, "file version", file_version)
	if file_version != 9 {
		er = errors.New("file version not supported")
		goto fatal_error
	}

	//fmt.Println("TransactionsToSend cnt:", totcnt)

	for ; totcnt > 0; totcnt-- {
		if t2s, er = newOneTxToSendFromFile(rd); er != nil {
			goto fatal_error
		}
		list = append(list, t2s)
	}
	sys.Parallel(len(list), 64, 64, func(from, to int) {
		for _, t2s := range list[from:to] {
			if !t2s.parseFromFile() {
				parse_failed.Store(true)
			}
		}
	})
	if parse_failed.Load() {
		er = errors.New("cannot parse a tx")
		goto fatal_error
	}

	TransactionsToSend = make(map[btc.BIDX]*OneTxToSend, len(list))
	WTxIDsToSend = make([]WTxIDToSend, 0, len(list)+len(list)/4)
	for _, t2s = range list {
		TransactionsToSend[t2s.Hash.BIdx()] = t2s
		t2s.wtxidsAdd()
		wtxRemember(t2s.Tx)
		TransactionsToSendSize += uint64(t2s.Footprint)
		TransactionsToSendWeight += uint64(t2s.Weight())
	}

	//fmt.Println("Rebuilding SpentOutputs")
	SpentOutputs = make(map[uint64]btc.BIDX, 4*len(TransactionsToSend))
	for bidx, t2s := range TransactionsToSend {
		for _, inp := range t2s.TxIn {
			SpentOutputs[inp.Input.UIdx()] = bidx
		}
	}

	if totcnt, er = btc.ReadVLen(rd); er != nil {
		goto fatal_error
	}
	for ; totcnt > 0; totcnt-- {
		if txr, er = newOneTxRejectedFromFile(rd); er != nil {
			goto fatal_error
		}
		txr.Add()
	}

	if _, er = io.ReadFull(rd, tmp[:len(END_MARKER)]); er != nil {
		goto fatal_error
	}

	if !bytes.Equal(tmp[:len(END_MARKER)], END_MARKER) {
		er = errors.New(MEMPOOL_FILE_NAME + " has marker missing")
		fmt.Println("marker error", string(tmp[:len(END_MARKER)]))
		fmt.Println(hex.EncodeToString(tmp[:len(END_MARKER)]))
		goto fatal_error
	}

	if totcnt, er = btc.ReadVLen(rd); er == nil {
		for ; totcnt > 0; totcnt-- {
			if _, er = io.ReadFull(rd, tmp[:32]); er != nil {
				goto fatal_error
			}
			markRejectedLocal(btc.BIdx(tmp[:32]))
		}
	} else {
		// File from an older version. We do not know which txs were local, and the scripts of the replaced
		// ones are assumed to be valid (see txChecker), so better be careful with them.
		for _, txr := range TransactionsRejected {
			if txr.Reason == TX_REJECTED_REPLACED {
				txr.Local = true
			}
		}
	}

	// recover MemInputs
	for _, t2s := range TransactionsToSend {
		if t2s.MemInputs != nil {
			cnt1++
			for i := range t2s.TxIn {
				if getMempoolTx(&t2s.TxIn[i].Input.Hash) != nil {
					t2s.MemInputs[i] = true
					t2s.MemInputCnt++
					cnt2++
				}
			}
			if t2s.MemInputCnt == 0 {
				fmt.Println("ERROR: MemInputs not nil but nothing found")
				t2s.memInputsSet(nil)
			}
		}
	}

	fmt.Println(len(TransactionsToSend), "transactions with total size of", TransactionsToSendSize, "bytes loaded")
	//fmt.Println(cnt1, "transactions use", cnt2, "memory inputs")
	if len(TransactionsRejected) > 0 {
		fmt.Println("Additionally loaded", len(TransactionsRejected), "rejected transactions taking", TransactionsRejectedSize, "bytes")
	}

	FeePackagesDirty = true
	SortListDirty = true

	if CheckForErrors() {
		if MempoolCheck() {
			fmt.Println("ERROR: TXPool not OK after loading. Start the client with -mp0 to recover.")
			os.Exit(1)
		}
		fmt.Println("Mempool OK so far. CheckErrors is on - will be checking for errors")
	}

	return true

fatal_error:
	fmt.Println("Error loading", MEMPOOL_FILE_NAME, ":", er.Error())
	InitMempool()
	return false
}
