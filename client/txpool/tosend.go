package txpool

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

var (
	TxMutex sync.Mutex

	// The actual memory pool:
	TransactionsToSend       map[btc.BIDX]*OneTxToSend
	TransactionsToSendSize   uint64
	TransactionsToSendWeight uint64

	// The wtxids of all TransactionsToSend, in a random order. Compact blocks need to go through all of them quickly,
	// while getting them via the map takes over 50ms for a big mempool, as almost each one is a CPU cache miss.
	WTxIDsToSend []WTxIDToSend

	// All the outputs that are currently spent in TransactionsToSend:
	// Each record is indexed by 64-bit-coded(TxID:Vout) and points to list of txs (from T2S)
	SpentOutputs map[uint64]btc.BIDX

	// Transactions that are received from network (via "tx"), but not yet processed:
	TransactionsPending map[btc.BIDX]bool = make(map[btc.BIDX]bool)

	RepackagingSinceLastRedoTime  time.Duration
	RepackagingSinceLastRedoCount uint
	RepackagingSinceLastRedoWhen  time.Time

	ResortingSinceLastRedoTime  time.Duration
	ResortingSinceLastRedoCount uint
	ResortingSinceLastRedoWhen  time.Time
)

type WTxIDToSend struct {
	WTxID [32]byte
	*OneTxToSend
}

type OneTxToSend struct {
	Firstseen, Lastseen, Lastsent time.Time
	*btc.Tx
	better, worse       *OneTxToSend
	MemInputs           []bool           // only use memInputsSet() to set this field
	inPackages          []*OneTxsPackage // only use inPackagesSet() to set this field
	Volume, Fee         uint64
	SigopsCost          uint64
	SortRank            uint64
	VerifyTime          time.Duration
	Invsentcnt, SentCnt uint32
	MemInputCnt         uint32
	Footprint           uint32
	wtxidsIdx           uint32
	Blocked             byte // if non-zero, it gives you the reason why this tx has not been routed
	sortFinger          bool // set if the tx is in sortFingers
	Local               bool
	Final               bool // if true RFB will not work on it
}

// wtxidsAdd must be called for each tx added to TransactionsToSend. It sets wtxidsIdx to its place in WTxIDsToSend.
func (t2s *OneTxToSend) wtxidsAdd() {
	t2s.wtxidsIdx = uint32(len(WTxIDsToSend))
	WTxIDsToSend = append(WTxIDsToSend, WTxIDToSend{WTxID: t2s.WTxID().Hash, OneTxToSend: t2s})
}

// wtxidsDel must be called for each tx deleted from TransactionsToSend
func (t2s *OneTxToSend) wtxidsDel() {
	last := len(WTxIDsToSend) - 1
	WTxIDsToSend[t2s.wtxidsIdx] = WTxIDsToSend[last]
	WTxIDsToSend[t2s.wtxidsIdx].wtxidsIdx = t2s.wtxidsIdx
	WTxIDsToSend[last] = WTxIDToSend{} // let the tx be freed
	WTxIDsToSend = WTxIDsToSend[:last]
}

func (t2s *OneTxToSend) Add(bidx btc.BIDX) {
	for _, inp := range t2s.TxIn {
		SpentOutputs[inp.Input.UIdx()] = bidx
	}
	t2s.Footprint = uint32(t2s.SysSize())
	TransactionsToSend[bidx] = t2s
	t2s.wtxidsAdd()
	wtxRemember(t2s.Tx)
	TransactionsToSendWeight += uint64(t2s.Weight())
	TransactionsToSendSize += uint64(t2s.Footprint)
	t2s.AddToSort()

	if FeePackagesDirty {
		return
	}

	if CheckForErrors() && t2s.inPackages != nil {
		fmt.Println("ERROR: Add to mempool called for tx that already has InPackages", len(t2s.inPackages))
		FeePackagesDirty = true
		return
	}

	// here we know that FeePackagesDirty is false
	if t2s.MemInputCnt > 0 { // go through all the parents...
		sta := time.Now()
		parents := t2s.getAllTopParents()
		for _, parent := range parents {
			if parent.MemInputCnt != 0 {
				fmt.Println("ERROR: parent.MemInputCnt!=0 must not happen here")
				continue
			}
			parent.addToPackages(t2s)
		}
		RepackagingSinceLastRedoTime += time.Since(sta)
		RepackagingSinceLastRedoCount++
	}
}

func (tx *OneTxToSend) getAllTopParents() (result []*OneTxToSend) {
	result = make([]*OneTxToSend, 0, 16)
	already_in := make(map[*OneTxToSend]struct{}, 16)
	already_checked := make(map[btc.BIDX]struct{}, 16)
	var do_one_parent func(*OneTxToSend)
	do_one_parent = func(t2s *OneTxToSend) {
		for vout, meminput := range t2s.MemInputs {
			if meminput {
				bidx := btc.BIdx(t2s.TxIn[vout].Input.Hash[:])
				if _, ok := already_checked[bidx]; ok {
					continue
				}
				already_checked[bidx] = struct{}{}
				if parent, has := TransactionsToSend[bidx]; has {
					if parent.MemInputCnt == 0 {
						if _, ok := already_in[parent]; !ok {
							already_in[parent] = struct{}{}
							result = append(result, parent)
						}
					} else {
						do_one_parent(parent)
					}
				} else {
					fmt.Println("ERROR: getAllTopParents t2s being added has mem input which does not exist")
				}
			}
		}
	}
	do_one_parent(tx)
	return
}

// Delete deletes the tx from the mempool.
// Deletes all the children as well if with_children is true.
// If reason is not zero, add the deleted txs to the rejected list.
// Make sure to call it with locked TxMutex.
func (tx *OneTxToSend) Delete(with_children bool, reason byte) {
	if CheckForErrors() {
		if _, ok := TransactionsToSend[tx.Hash.BIdx()]; !ok {
			fmt.Println("ERROR: Trying to delete already deleted tx", tx.Hash.String())
			debug.PrintStack()
			os.Exit(1)
		}
	}

	if with_children {
		// remove all the children that are spending from tx
		for vout := range tx.TxOut {
			if child, _ := spenderOf(&tx.Hash.Hash, uint32(vout)); child != nil {
				child.Delete(true, reason)
			}
		}
	}

	for _, txin := range tx.TxIn {
		uidx := txin.Input.UIdx()
		delete(SpentOutputs, uidx)
		// Mind that we do not want to check RejectedSpentOutputs and remove rejected txs
		// ... referring to these inputs. We will do it only later, if this tx is mined.
	}

	delete(TransactionsToSend, tx.Hash.BIdx())
	tx.wtxidsDel()
	wtxForget(tx.Tx)

	if !FeePackagesDirty && len(tx.inPackages) != 0 {
		if curBatch != nil {
			curBatch.takeApart(tx)
		} else {
			sta := time.Now()
			tx.delFromPackages() // remove it from FeePackages
			RepackagingSinceLastRedoTime += time.Since(sta)
			RepackagingSinceLastRedoCount++
		}
		tx.inPackagesSet(nil) // this one will update tx.Footprint
	}

	tx.DelFromSort()

	TransactionsToSendWeight -= uint64(tx.Weight())
	TransactionsToSendSize -= uint64(tx.Footprint)
	tx.Footprint = 0 // to track if something tries to modify it later

	if reason != 0 {
		rejectTx(tx.Tx, reason, nil)
		if tx.Local {
			markRejectedLocal(tx.Hash.BIdx())
		}
	}
}

// getMempoolTx returns the mempool's tx with the given id, or nil if there is no such.
// TransactionsToSend is indexed by only 64 bits of the txid, so it is possible to make two txs with the same
// index. This is why the entire txid must be compared, whenever it comes from someone else's input.
func getMempoolTx(txid *[32]byte) *OneTxToSend {
	if t2s := TransactionsToSend[btc.BIdx(txid[:])]; t2s != nil && t2s.Hash.Hash == *txid {
		return t2s
	}
	return nil
}

// spenderOf returns the mempool's tx that spends the given output and the index of its input that does it.
// Returns nil if there is no such tx. Use it instead of reading SpentOutputs directly, as that one is also
// indexed by only 64 bits, so its record may be about a different output.
func spenderOf(txid *[32]byte, vout uint32) (*OneTxToSend, int) {
	if bidx, ok := SpentOutputs[btc.UIdx(txid[:], vout)]; ok {
		if t2s := TransactionsToSend[bidx]; t2s != nil {
			if idx := t2s.IIdx(&btc.TxPrevOut{Hash: *txid, Vout: vout}); idx >= 0 {
				return t2s, idx
			}
		}
	}
	return nil, -1
}

func removeExcessiveTxs() {
	if len(GetMPInProgressTicket) != 0 {
		return // don't do it during mpget
	}
	maxsize := common.MaxMempoolSize()
	if TransactionsToSendSize < maxsize+PURGE_MARGIN_BYTES {
		return
	}
	cnt, bytes, spkb := purgeWorstTxs(TransactionsToSendSize - maxsize)
	if spkb != 0 {
		CurrentFeeAdjustedSPKB = spkb // new txs will need to pay at least as much as the worst one that has stayed
	}
	if cnt > 0 {
		common.CountSafeAdd("TxPurgedSizCnt", cnt)
		common.CountSafeAdd("TxPurgedSizBts", bytes)
		common.SetMinFeePerKB(CurrentFeeAdjustedSPKB)
		lastFeeAdjustedTime = time.Now()
	}
}

func txChecker(tx *btc.Tx) bool {
	bidx := tx.Hash.BIdx()
	TxMutex.Lock()
	rec, ok := TransactionsToSend[bidx]
	defer TxMutex.Unlock()
	if ok && rec.Local {
		common.CountSafe("TxScrOwn")
		return false // Assume own txs as non-trusted
	}
	if ok {
		ok = tx.WTxID().Equal(rec.WTxID())
		if !ok {
			//fmt.Println("wTXID mismatch at", tx.Hash.String(), tx.WTxID().String(), rec.WTxID().String())
			common.CountSafe("TxScrSWErr")
		}
	}
	if ok {
		common.CountSafe("TxScrBoosted-T2S")
	} else {
		if txr, ok := TransactionsRejected[bidx]; ok {
			// Replaced transaction also had their scripts verified OK (except for the local ones)
			if txr.Reason == TX_REJECTED_REPLACED {
				if txr.Tx != nil && !txr.Local && tx.WTxID().Equal(txr.WTxID()) {
					common.CountSafe("TxScrBoosted-TxR")
					return true
				}
				common.CountSafe("TxScrMissed-Replaced")
			} else {
				common.CountSafePar("TxScrMissed-", txr.Reason)
			}
		} else {
			common.CountSafe("TxScrMissed-???")
		}
	}
	return ok
}

// clusterBiggerThan returns true if there are more than max txs in the cluster(s) of the given txs.
// A cluster is all the mempool's txs that are connected with each other, through their unconfirmed
// parents or children, no matter how far away. The txs from skip are treated like if they were not there.
// It stops as soon as it knows the answer, so it never visits more than max+1 txs.
func clusterBiggerThan(txs []*OneTxToSend, skip map[*OneTxToSend]bool, max int) bool {
	seen := make(map[*OneTxToSend]struct{}, max+1)
	todo := make([]*OneTxToSend, 0, max+1)
	add := func(t2s *OneTxToSend) (too_many bool) {
		if t2s == nil || skip[t2s] {
			return
		}
		if _, ok := seen[t2s]; ok {
			return
		}
		seen[t2s] = struct{}{}
		todo = append(todo, t2s)
		return len(seen) > max
	}
	for _, t2s := range txs {
		if add(t2s) {
			return true
		}
	}
	for idx := 0; idx < len(todo); idx++ {
		t2s := todo[idx]
		for i, meminput := range t2s.MemInputs {
			if meminput && add(TransactionsToSend[btc.BIdx(t2s.TxIn[i].Input.Hash[:])]) {
				return true
			}
		}
		for vout := range t2s.TxOut {
			if child, _ := spenderOf(&t2s.Hash.Hash, uint32(vout)); add(child) {
				return true
			}
		}
	}
	return false
}

// HasNoChildren returns true if none of the tx's outputs is spent in the mempool.
func (tx *OneTxToSend) HasNoChildren() bool {
	for vout := range tx.TxOut {
		if child, _ := spenderOf(&tx.Hash.Hash, uint32(vout)); child != nil {
			return false
		}
	}
	return true
}

// GetChildren gets all first level children of the tx.
func (tx *OneTxToSend) GetChildren() (result []*OneTxToSend) {
	res := make(map[*OneTxToSend]bool)
	for vout := range tx.TxOut {
		if child, _ := spenderOf(&tx.Hash.Hash, uint32(vout)); child != nil {
			res[child] = true
		}
	}
	result = make([]*OneTxToSend, len(res))
	var idx int
	for ttx := range res {
		result[idx] = ttx
		idx++
	}
	return
}

// GetItWithAllChildren gets all the children (and all of their children...) of the tx.
// If any of the children has other unconfirmed parents, they are also included in the result.
// The result is sorted with the input parent first and always with parents before their children.
func (tx *OneTxToSend) GetItWithAllChildren() (result []*OneTxToSend) {
	already_included := make(map[*OneTxToSend]struct{})

	result = make([]*OneTxToSend, 1, 4) // most of the packages are small and they keep this buffer
	result[0] = tx                      // our starting (parent) tx shall be the first element of the result
	already_included[tx] = struct{}{}

	for idx := 0; idx < len(result); idx++ {
		par := result[idx]
		for _, ch := range par.GetChildren() {
			// do it for each returned child,

			// but only if it has not been included yet ...
			if _, ok := already_included[ch]; !ok {

				// first make sure we have all of its parents...
				for _, prnt := range ch.GetAllParentsExcept(par) {
					if _, ok := already_included[prnt]; !ok {
						// if we dont have a parent, just insert it here into the result
						result = append(result, prnt)
						// ... and mark it as included, for later
						already_included[prnt] = struct{}{}
					}
				}

				// now we can safely insert the child, as all its parent shall be already included
				result = append(result, ch)
				// ... and mark it as included, for later
				already_included[ch] = struct{}{}
			}
		}
	}
	return
}

// GetAllChildren gets all the children (and all of their children...) of the tx.
// The result is sorted by the oldest parent.
func (tx *OneTxToSend) GetAllChildren() (result []*OneTxToSend) {
	already_included := make(map[*OneTxToSend]struct{})
	var idx int
	par := tx
	for {
		chlds := par.GetChildren()
		for _, ch := range chlds {
			if _, ok := already_included[ch]; !ok {
				already_included[ch] = struct{}{}
				result = append(result, ch)
			}
		}
		if idx == len(result) {
			break
		}

		par = result[idx]
		already_included[par] = struct{}{} // TODO: this line is probably not needed
		idx++
	}
	return
}

// GetAllParentsExcept gets all the unconfirmed parents of the given tx, except for the input tx (and its parents).
// The result is sorted by the oldest parent.
func (tx *OneTxToSend) GetAllParentsExcept(except *OneTxToSend) (result []*OneTxToSend) {
	already_in := make(map[*OneTxToSend]bool)
	already_in[tx] = true
	var do_one func(*OneTxToSend)
	do_one = func(tx *OneTxToSend) {
		if tx.MemInputCnt > 0 {
			for idx := range tx.TxIn {
				if tx.MemInputs[idx] {
					if par_tx := TransactionsToSend[btc.BIdx(tx.TxIn[idx].Input.Hash[:])]; par_tx != except {
						if _, ok := already_in[par_tx]; !ok {
							do_one(par_tx)
						}
					}
				}
			}
		}
		if _, ok := already_in[tx]; !ok {
			result = append(result, tx)
			already_in[tx] = true
		}
	}
	do_one(tx)
	return
}

func (tx *OneTxToSend) Id() string {
	return tx.Hash.String()
}

func (tx *OneTxToSend) SPW() float64 {
	return float64(tx.Fee) / float64(tx.Weight())
}

func (tx *OneTxToSend) SPB() float64 {
	return tx.SPW() * 4.0
}

func InitTransactionsToSend() {
	TransactionsToSend = make(map[btc.BIDX]*OneTxToSend)
	WTxIDsToSend = nil
	TransactionsToSendSize = 0
	TransactionsToSendWeight = 0
	SpentOutputs = make(map[uint64]btc.BIDX, 10e3)
	wtxIndex = make(map[btc.BIDX]btc.BIDX, 10e3)
	wtxRejected.clear()
}

func InitMempool() {
	TxMutex.Lock()

	emptyFeePackages()
	InitTransactionsToSend()
	InitTransactionsRejected()

	BestT2S, WorstT2S = nil, nil
	resetSortFingers()
	adjustSortIndexStep()
	SortListDirty = false
	ResortingSinceLastRedoTime = 0
	ResortingSinceLastRedoCount = 0
	ResortingSinceLastRedoWhen = time.Now()

	RepackagingSinceLastRedoTime = 0
	RepackagingSinceLastRedoCount = 0
	RepackagingSinceLastRedoWhen = time.Now()
	FeePackagesDirty = false

	TxMutex.Unlock()
}

func init() {
	chain.TrustedTxChecker = txChecker
}
