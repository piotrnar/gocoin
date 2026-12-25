package wallet

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/utxo"
)

const (
	CURRENT_FILE_VERSION = 3
	BALANCES_SUBDIR      = "bal"

	diskBatchLen    = 1024    // how many records are passed between the goroutines at once
	saveWorkers     = 4       // number of goroutines encoding the records of each map
	saveBufferSize  = 1 << 20 // each of them writes to disk in chunks of about this size
	minSavedRecSize = 8 + 1 + 1 + len(OneAllAddrInp{})
)

// addrBalKV is a single record of one of the allBalances maps
type addrBalKV struct {
	key OneAddrIndex
	rec *OneAllAddrBal
}

var (
	LAST_SAVED_FNAME string
)

func dump_folder_name() string {
	return fmt.Sprint(common.Last.Block.Height, "-",
		common.Last.Block.BlockHash.String()[64-8:64], "-",
		utxo.UtxoIdxLen, "-", common.AllBalMinVal(), "-",
		CURRENT_FILE_VERSION)
}

// appendTo appends the serialized record to the given buffer.
func (b *OneAllAddrBal) appendTo(buf []byte, key OneAddrIndex) []byte {
	buf = binary.LittleEndian.AppendUint64(buf, uint64(key))
	buf = btc.AppendVarInt(buf, btc.CompressAmount(b.Value))
	buf = btc.AppendVarInt(buf, uint64(b.Count()))
	if b.unspMap != nil {
		for k := range b.unspMap {
			buf = append(buf, k[:]...)
		}
	} else {
		for i := range b.unsp {
			buf = append(buf, b.unsp[i][:]...)
		}
	}
	return buf
}

// newAddrBal reads a record (without its key). maxcnt is a sanity limit for the number of outputs.
func newAddrBal(rd *bufio.Reader, maxcnt uint64) (*OneAllAddrBal, error) {
	val, er := btc.ReadVarInt(rd)
	if er != nil {
		return nil, er
	}
	le, er := btc.ReadVarInt(rd)
	if er != nil {
		return nil, er
	}
	if le == 0 || le > maxcnt {
		return nil, errors.New("incorrect number of outputs")
	}
	b := &OneAllAddrBal{Value: btc.DecompressAmount(val)}
	if int(le) >= useMapCnt {
		var k OneAllAddrInp
		b.unspMap = make(map[OneAllAddrInp]struct{}, int(le))
		for ; le > 0; le-- {
			if _, er = io.ReadFull(rd, k[:]); er != nil {
				return nil, er
			}
			b.unspMap[k] = struct{}{}
		}
	} else {
		b.unsp = make([]OneAllAddrInp, int(le))
		for i := range b.unsp {
			if _, er = io.ReadFull(rd, b.unsp[i][:]); er != nil {
				return nil, er
			}
		}
	}
	return b, nil
}

// load_map leaves allBalances[idx] untouched, if the file is missing or not complete.
func load_map(dir string, idx int, wg *sync.WaitGroup) {
	defer wg.Done()

	f, er := os.Open(dir + IDX2SYMB[idx])
	if er != nil {
		return
	}
	defer f.Close()

	fi, er := f.Stat()
	if er != nil {
		return
	}
	rd := bufio.NewReaderSize(f, 0x40000)
	cnt, er := btc.ReadVLen(rd)
	if er != nil || cnt > uint64(fi.Size())/uint64(minSavedRecSize) {
		fmt.Println("ERROR:", f.Name(), "is corrupt")
		return
	}
	total := int(cnt)
	maxouts := uint64(fi.Size()) / uint64(len(OneAllAddrInp{}))

	// Decode the records in a separate goroutine, as adding them to a big map takes most of the time
	batches := make(chan []addrBalKV, 16)
	var read_error error // only valid after the channel is closed
	go func() {
		defer close(batches)
		var key [8]byte
		for cnt > 0 {
			batch := make([]addrBalKV, min(cnt, diskBatchLen))
			for i := range batch {
				if _, read_error = io.ReadFull(rd, key[:]); read_error != nil {
					return
				}
				batch[i].key = OneAddrIndex(binary.LittleEndian.Uint64(key[:]))
				if batch[i].rec, read_error = newAddrBal(rd, maxouts); read_error != nil {
					return
				}
			}
			cnt -= uint64(len(batch))
			batches <- batch
		}
	}()

	themap := make(map[OneAddrIndex]*OneAllAddrBal, total)
	for batch := range batches {
		for i := range batch {
			themap[batch[i].key] = batch[i].rec
		}
	}
	if read_error != nil {
		fmt.Println("ERROR:", f.Name(), "is corrupt:", read_error.Error())
		return
	}
	allBalances[idx] = themap
}

func save_map(fn string, tm map[OneAddrIndex]*OneAllAddrBal, wg *sync.WaitGroup) (er error) {
	defer wg.Done()

	f, er := os.Create(fn)
	if er != nil {
		return
	}
	defer func() {
		if e := f.Close(); er == nil {
			er = e
		}
	}()
	if _, er = f.Write(btc.AppendVlen(nil, uint64(len(tm)))); er != nil {
		return
	}

	// The order of the records in the file does not matter, so each worker just writes its own chunks
	var workers sync.WaitGroup
	var errs [saveWorkers]error
	batches := make(chan []addrBalKV, 2*saveWorkers)
	for w := range errs {
		workers.Add(1)
		go func(er *error) {
			defer workers.Done()
			buf := make([]byte, 0, saveBufferSize+0x10000)
			for batch := range batches {
				if *er != nil {
					continue // just drain the channel
				}
				for _, r := range batch {
					buf = r.rec.appendTo(buf, r.key)
					if len(buf) >= saveBufferSize {
						if _, *er = f.Write(buf); *er != nil {
							break
						}
						buf = buf[:0]
					}
				}
			}
			if *er == nil {
				_, *er = f.Write(buf)
			}
		}(&errs[w])
	}

	batch := make([]addrBalKV, 0, diskBatchLen)
	for k, rec := range tm {
		if batch = append(batch, addrBalKV{k, rec}); len(batch) == diskBatchLen {
			batches <- batch
			batch = make([]addrBalKV, 0, diskBatchLen)
		}
	}
	batches <- batch
	close(batches)
	workers.Wait()
	return errors.Join(errs[:]...)
}

func LoadBalances() (er error) {
	useMapCnt = int(common.Get(&common.CFG.AllBalances.UseMapCnt))

	fname := dump_folder_name()
	dir := common.GocoinHomeDir + BALANCES_SUBDIR + string(os.PathSeparator) + fname
	if _, er = os.Stat(dir); os.IsNotExist(er) {
		er = errors.New(dir + " does not exist")
		return
	}

	dir += string(os.PathSeparator)

	var wg sync.WaitGroup
	for i := range allBalances {
		wg.Add(1)
		go load_map(dir, i, &wg)
	}
	wg.Wait()

	for i := range allBalances {
		if allBalances[i] == nil {
			er = errors.New(IDX2SYMB[i] + " balances could not be restored from " + dir)
			return
		}
	}

	common.BlockChain.Unspent.CB.NotifyTxAdd = TxNotifyAdd
	common.BlockChain.Unspent.CB.NotifyTxDel = TxNotifyDel
	common.Set(&common.WalletON, true)
	common.Set(&common.WalletOnIn, 0)
	LAST_SAVED_FNAME = fname
	return

}

func SaveBalances() (er error) {
	if !common.Get(&common.WalletON) {
		er = errors.New("the wallet is not on")
		return
	}

	fname := dump_folder_name()
	if fname == LAST_SAVED_FNAME {
		er = errors.New(LAST_SAVED_FNAME + " already on disk")
		return
	}

	dir := common.GocoinHomeDir + BALANCES_SUBDIR
	os.RemoveAll(dir)
	if !common.CFG.AllBalances.SaveBalances {
		er = errors.New("saving not requested")
		return
	}

	dir += string(os.PathSeparator) + fname
	if er = os.MkdirAll(dir, 0770); er != nil {
		return
	}
	dir += string(os.PathSeparator)

	var wg sync.WaitGroup
	var errs [IDX_CNT]error
	for i := range allBalances {
		wg.Add(1)
		go func(i int) {
			errs[i] = save_map(dir+IDX2SYMB[i], allBalances[i], &wg)
		}(i)
	}
	wg.Wait()
	if er = errors.Join(errs[:]...); er != nil {
		os.RemoveAll(dir) // do not leave incomplete files
		return
	}
	LAST_SAVED_FNAME = fname
	return
}
