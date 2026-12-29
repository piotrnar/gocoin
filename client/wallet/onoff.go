package wallet

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/others/memory"
	"github.com/piotrnar/gocoin/lib/utxo"
)

var (
	OnOff chan bool = make(chan bool, 1)
)

const (
	buildReaders  = 4    // how many goroutines read UTXO records when building the balances; more do not help
	buildBatchLen = 1024 // how many outputs are passed between the goroutines at once
)

// addrOut is a single unspent output, to be added to one of the allBalances maps
type addrOut struct {
	key   OneAddrIndex
	value uint64
	inp   OneAllAddrInp
}

// LoadBalancesFromUtxo builds the balances from the UTXO db and enables the wallet.
// It may run in the background, but UTXO db must not be changed until it returns.
// Setting abort makes it return early, with the wallet still disabled.
func LoadBalancesFromUtxo(abort *atomic.Bool) {
	if common.Get(&common.WalletON) {
		//fmt.Println("wallet.LoadBalance() ignore: ", common.GetBool(&common.WalletON))
		return
	}

	common.Set(&common.WalletProgress, 1)
	defer common.Set(&common.WalletProgress, 0)
	common.ApplyBalMinVal()
	useMapCnt = int(common.Get(&common.CFG.AllBalances.UseMapCnt))
	LoadMapSizes()

	themaps := build_maps(abort)
	if abort.Load() {
		freeMaps(themaps[0].mem, themaps)
		return
	}
	defragMaps(themaps)

	accessMutex.Lock()
	allBalances = themaps
	accessMutex.Unlock()
	common.BlockChain.Unspent.CB.NotifyTxAdd = TxNotifyAdd
	common.BlockChain.Unspent.CB.NotifyTxDel = TxNotifyDel
	common.Set(&common.WalletON, true)
}

// build_maps goes through the entire UTXO db. Several goroutines read the records,
// while each of the maps is being filled by its own one, so the maps need no locking.
func build_maps(abort *atomic.Bool) (themaps [IDX_CNT]*addrMap) {
	var readers, writers sync.WaitGroup
	var batches [IDX_CNT]chan []addrOut
	var next, ready atomic.Uint32

	szs := WalletAddrsCount[common.AllBalMinVal()] // if yet unknown, just continue with zero size maps
	mem := newAddrAllocator()
	for i := range batches {
		batches[i] = make(chan []addrOut, 32)
		writers.Add(1)
		go func(i int) {
			defer writers.Done()
			themap := newAddrMap(mem, szs[i])
			for batch := range batches[i] {
				for j := range batch {
					themap.add(batch[j].key, batch[j].value, batch[j].inp)
				}
			}
			themaps[i] = themap
		}(i)
	}

	db := common.BlockChain.Unspent
	for r := 0; r < buildReaders; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			var pending [IDX_CNT][]addrOut
			add := func(idx int, uidx OneAddrIndex, value uint64, inp OneAllAddrInp) {
				if pending[idx] == nil {
					pending[idx] = make([]addrOut, 0, buildBatchLen)
				}
				pending[idx] = append(pending[idx], addrOut{key: uidx, value: value, inp: inp})
				if len(pending[idx]) == buildBatchLen {
					batches[idx] <- pending[idx]
					pending[idx] = nil
				}
			}
			decode := utxo.NewUtxoRecReader()
			for !abort.Load() {
				n := int(next.Add(1)) - 1
				if n >= utxo.MapsCnt {
					break
				}
				db.BrowseMap(n, func(v *memory.Rec) {
					for_each_out(decode(v.Bytes()), add)
				})
				common.Set(&common.WalletProgress, max(1, 1000*ready.Add(1)/utxo.MapsCnt))
			}
			for i := range pending {
				batches[i] <- pending[i]
			}
		}()
	}

	readers.Wait()
	for i := range batches {
		close(batches[i])
	}
	writers.Wait()
	return
}

func Disable() {
	if !common.Get(&common.WalletON) {
		//fmt.Println("wallet.Disable() ignore: ", common.GetBool(&common.WalletON))
		return
	}
	UpdateMapSizes()
	common.BlockChain.Unspent.CB.NotifyTxAdd = nil
	common.BlockChain.Unspent.CB.NotifyTxDel = nil
	common.Set(&common.WalletON, false)
	accessMutex.Lock()
	old := allBalances
	allBalances = [IDX_CNT]*addrMap{}
	accessMutex.Unlock()
	if old[0] != nil {
		go freeMaps(old[0].mem, old) // it takes a moment
	}
}

const (
	MAPSIZ_FILE_NAME = "mapsize.gob"
)

var (
	WalletAddrsCount map[uint64][IDX_CNT]int = make(map[uint64][IDX_CNT]int) //index:MinValue, [0]-P2KH, [1]-P2SH, [2]-P2WSH, [3]-P2WKH, [4]-P2TAP
)

func UpdateMapSizes() {
	var tmp [IDX_CNT]int
	for i := range tmp {
		tmp[i] = allBalances[i].count()
	}
	WalletAddrsCount[common.AllBalMinVal()] = tmp
	buf := new(bytes.Buffer)
	gob.NewEncoder(buf).Encode(WalletAddrsCount)
	os.WriteFile(common.GocoinHomeDir+MAPSIZ_FILE_NAME, buf.Bytes(), 0600)
}

func LoadMapSizes() {
	d, er := os.ReadFile(common.GocoinHomeDir + MAPSIZ_FILE_NAME)
	if er != nil {
		fmt.Println("LoadMapSizes:", er.Error())
		return
	}

	buf := bytes.NewBuffer(d)

	er = gob.NewDecoder(buf).Decode(&WalletAddrsCount)
	if er != nil {
		fmt.Println("LoadMapSizes:", er.Error())
	}
}
