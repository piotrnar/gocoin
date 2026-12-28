package txpool

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
)

var (
	// Transactions that we downloaded, but rejected:
	TransactionsRejected     map[btc.BIDX]*OneTxRejected = make(map[btc.BIDX]*OneTxRejected)
	TransactionsRejectedSize uint64                      // only include those that have *Tx pointer set

	TRIdxArray []btc.BIDX
	TRIdxHead  int
	TRIdxTail  int

	// Transactions that are waiting for inputs:
	// Each record points to a list of transactions that are waiting for the transaction from the index of the map
	// This way when a new tx is received, we can quickly find all the txs that have been waiting for it
	WaitingForInputs     map[btc.BIDX]*OneWaitingList = make(map[btc.BIDX]*OneWaitingList)
	WaitingForInputsSize uint64

	// Inputs that are being used by TransactionsRejected
	// Each record points to one TransactionsRejected with Reason of 200 or more
	RejectedSpentOutputs map[uint64][]btc.BIDX = make(map[uint64][]btc.BIDX)

	lastBlockMined time.Time // when the last block was added to the chain
)

type OneTxRejected struct {
	time.Time
	Waiting4 *btc.Uint256
	*btc.Tx
	Id        btc.Uint256
	Size      uint32
	Footprint uint32
	ArrIndex  uint16
	Reason    byte
	Local     bool // loaded locally, so it must not be announced to the peers, nor assumed to have valid scripts
}

type OneWaitingList struct {
	TxID *btc.Uint256
	Ids  []btc.BIDX // List of pending tx ids
}

const (
	TX_REJECTED_DISABLED    = 1 // Only used for transactions in TransactionsToSend for Blocked field
	TX_REJECTED_NOT_PENDING = 2

	TX_REJECTED_TOO_BIG      = 101
	TX_REJECTED_FORMAT       = 102
	TX_REJECTED_LEN_MISMATCH = 103
	TX_REJECTED_EMPTY_INPUT  = 104
	TX_REJECTED_MANY_SIGOPS  = 105

	TX_REJECTED_OVERSPEND   = 154
	TX_REJECTED_BAD_VALUE   = 155
	TX_REJECTED_BAD_INPUT   = 157
	TX_REJECTED_SCRIPT_FAIL = 158

	TX_REJECTED_DATA_PURGED = 200

	// Anything from the list below might eventually get mined
	TX_REJECTED_NO_TXOU     = 202
	TX_REJECTED_BAD_PARENT  = 203
	TX_REJECTED_LOW_FEE     = 205
	TX_REJECTED_NOT_FINAL   = 206
	TX_REJECTED_NOT_MINED   = 208
	TX_REJECTED_CB_INMATURE = 209
	TX_REJECTED_RBF_LOWFEE  = 210
	TX_REJECTED_RBF_FINAL   = 211
	TX_REJECTED_RBF_100     = 212
	TX_REJECTED_REPLACED    = 213
	TX_REJECTED_CLUSTER_BIG = 214
)

func TRIdxNext(idx int) int {
	if idx == len(TRIdxArray)-1 {
		return 0
	}
	return idx + 1
}

func TRIdxPrev(idx int) int {
	if idx == 0 {
		return len(TRIdxArray) - 1
	}
	return idx - 1
}

func TRIdZeroArrayRec(idx int) {
	for i := range TRIdxArray[0] {
		TRIdxArray[idx][i] = 0
	}
}

func TRIdIsZeroArrayRec(idx int) bool {
	for i := range TRIdxArray[0] {
		if TRIdxArray[idx][i] != 0 {
			return false
		}
	}
	return true
}

// outdated returns true if the tx was rejected because of the state of the mempool (or the chain) from before
// the last block. It may be fine now, so we do not refuse to take it again.
func (txr *OneTxRejected) outdated() bool {
	switch txr.Reason {
	case TX_REJECTED_BAD_PARENT, TX_REJECTED_NOT_MINED, TX_REJECTED_CB_INMATURE, TX_REJECTED_RBF_LOWFEE,
		TX_REJECTED_RBF_FINAL, TX_REJECTED_RBF_100, TX_REJECTED_CLUSTER_BIG:
		return txr.Time.Before(lastBlockMined)
	}
	return false
}

// markRejectedLocal sets the Local flag of the given tx, if it is on the rejected list.
// Make sure to call it with locked TxMutex.
func markRejectedLocal(bidx btc.BIDX) {
	if txr := TransactionsRejected[bidx]; txr != nil {
		txr.Local = true
	}
}

// Make sure to call it with locked TxMutex.
func (txr *OneTxRejected) Add() {
	bidx := txr.Id.BIdx()
	if CheckForErrors() {
		if _, ok := TransactionsRejected[bidx]; ok {
			fmt.Println("ERROR: AddRejectedTx: TxR", txr.Id.String(), "is already on the list")
			return
		}
	}
	txr.ArrIndex = uint16(TRIdxHead)
	TRIdxArray[TRIdxHead] = bidx
	TransactionsRejected[bidx] = txr
	TRIdxHead = TRIdxNext(TRIdxHead)
	if TRIdxHead == TRIdxTail {
		// we're touching the tail
		if !TRIdIsZeroArrayRec(TRIdxTail) { // remove the oldest record
			if txr, ok := TransactionsRejected[TRIdxArray[TRIdxTail]]; ok {
				if int(txr.ArrIndex) != TRIdxTail {
					fmt.Println("ERROR: txr.ArrIndex != TRIdxTail", int(txr.ArrIndex), TRIdxTail)
				}
				common.CountSafe("TxRLimNumberCount")
				common.CountSafeAdd("TxRLimNumberBytes", uint64(txr.Footprint))
				txr.Delete() // this should zero the record and advance the tail to the 1st non-empty slot
			} else {
				panic(fmt.Sprint("TRIdxArray[", TRIdxTail, "] not found in TransactionsRejected"))
			}
		} else {
			for {
				TRIdxTail = TRIdxNext(TRIdxTail) // advance the tail to the 1st non-empty slot
				if !TRIdIsZeroArrayRec(TRIdxTail) {
					break
				}
			}
		}
	}
	if txr.Tx != nil {
		wtxRemember(txr.Tx)
		for _, inp := range txr.TxIn {
			uidx := inp.Input.UIdx()
			RejectedSpentOutputs[uidx] = append(RejectedSpentOutputs[uidx], bidx)
		}
		if txr.Waiting4 != nil {
			var rec *OneWaitingList
			if rec = WaitingForInputs[txr.Waiting4.BIdx()]; rec == nil {
				rec = new(OneWaitingList)
				rec.TxID = txr.Waiting4
			}
			rec.Ids = append(rec.Ids, txr.Id.BIdx())
			WaitingForInputs[txr.Waiting4.BIdx()] = rec
			WaitingForInputsSize += uint64(txr.Footprint)
		}
	}
	TransactionsRejectedSize += uint64(txr.Footprint)
	limitRejectedSizeIfNeeded()
}

// Make sure to call it with locked TxMutex
func (txr *OneTxRejected) Delete() {
	common.CountSafePar("TxRejectedDel-", txr.Reason)
	TransactionsRejectedSize -= uint64(txr.Footprint)
	if txr.Tx != nil {
		txr.cleanup()
	}
	TRIdZeroArrayRec(int(txr.ArrIndex))
	if TRIdxTail == int(txr.ArrIndex) {
		for { // advance tail to the nearest non-zero index or to the head
			TRIdxTail = TRIdxNext(TRIdxTail)
			if TRIdxTail == TRIdxHead || !TRIdIsZeroArrayRec(TRIdxTail) {
				break
			}
		}

	}
	delete(TransactionsRejected, txr.Id.BIdx())
	if txr.Tx != nil {
		wtxForget(txr.Tx)
	}
}

// Make sure to call it with locked TxMutex
func DeleteRejectedByIdx(bidx btc.BIDX, musthave bool) {
	if txr, ok := TransactionsRejected[bidx]; ok {
		txr.Delete()
	} else if musthave {
		panic("DeleteRejectedByIdx " + btc.BIdxString(bidx) + " not found in TransactionsRejected")
	}
}

// Remove any references to WaitingForInputs and RejectedSpentOutputs
func (tr *OneTxRejected) cleanup() {
	bidx := tr.Id.BIdx()
	// remove references to this tx from RejectedSpentOutputs
	for _, inp := range tr.TxIn {
		uidx := inp.Input.UIdx()
		if ref := RejectedSpentOutputs[uidx]; ref != nil {
			newref := make([]btc.BIDX, 0, len(ref)-1)
			for _, bi := range ref {
				if bi != bidx {
					newref = append(newref, bi)
				}
			}
			if len(newref) != len(ref) {
				if len(newref) == 0 {
					delete(RejectedSpentOutputs, uidx)
					common.CountSafe("TxUsedUTXOdel")
				} else {
					RejectedSpentOutputs[uidx] = newref
					common.CountSafe("TxUsedUTXOrem")
				}
			} else {
				fmt.Println("ERROR: TxR", tr.Id.String(), "was in RejectedSpentOutputs, but not on the list. PLEASE REPORT!")
			}
		}
	}

	// remove references to this tx from WaitingForInputs
	if tr.Waiting4 != nil {
		w4idx := tr.Waiting4.BIdx()
		if w4i := WaitingForInputs[w4idx]; w4i != nil {
			if len(w4i.Ids) == 1 {
				if w4i.Ids[0] != bidx {
					fmt.Println("ERROR: WaitingForInputs record does not have us at the only txr\n  txr:", tr.Waiting4.String(), tr.Id.String())
				} else {
					delete(WaitingForInputs, w4idx)
					w4i.Ids = nil
				}
			} else {
				idx := slices.Index(w4i.Ids, bidx)
				if idx < 0 {
					fmt.Println("ERROR: WaitingForInputs record len", len(w4i.Ids), "does nnot have us\n  ", tr.Waiting4.String(), tr.Id.String())
				} else {
					w4i.Ids = slices.Delete(w4i.Ids, idx, idx+1)
				}
			}
		} else {
			fmt.Println("ERROR: WaitingForInputs record not found for", tr.Waiting4.String(), "from txr", tr.Id.String())
		}
		WaitingForInputsSize -= uint64(tr.Footprint)
		tr.Waiting4 = nil
		// note that this will affect Footprint
	}
}

// rejectTx adds a transaction to the rejected list or not, if it has been mined already.
// Make sure to call it with locked TxMutex.
// Returns the OneTxRejected or nil if it has not been added.
func rejectTx(tx *btc.Tx, why byte, missingid *btc.Uint256) {
	txr := new(OneTxRejected)
	txr.Id.Hash = tx.Hash.Hash
	txr.Time = time.Now()
	txr.Size = uint32(len(tx.Raw))
	txr.Reason = why
	// only store tx for selected reasons
	if why >= 200 {
		txr.Tx = tx
		txr.Waiting4 = missingid
		// Note: WaitingForInputs and RejectedSpentOutputs will be updated in AddRejectedTx
	}
	tx.Clean()
	txr.Footprint = uint32(txr.SysSize())
	common.CountSafePar("TxRejected-", txr.Reason)
	txr.Add()
	//return rec
}

// call this function after the tx has been accepted (or mined),
// to re-submit all txs that had been waiting for it, or were rejected because of it
// The outcome is added to orphans2notify - see takeOrphansDone()
func txAccepted(accepted *btc.Tx) {
	recs2do := []*btc.Tx{accepted}
	for delidx := 0; delidx < len(recs2do); delidx++ {
		parent := recs2do[delidx].Hash.BIdx()

		// Each tx is retried only once, so work on a copy of the list,
		// as the original one changes while the records are removed (and possibly put back).
		var ids []btc.BIDX
		if wtg := WaitingForInputs[parent]; wtg != nil {
			ids = slices.Clone(wtg.Ids)
		}
		// These ones are not waiting for the parent, but could not be accepted because of it
		for vout := range recs2do[delidx].TxOut {
			for _, id := range RejectedSpentOutputs[btc.UIdx(recs2do[delidx].Hash.Hash[:], uint32(vout))] {
				if txr := TransactionsRejected[id]; txr != nil && txr.dueToParent() && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}

		for _, id := range ids {
			txr := TransactionsRejected[id]
			if txr == nil || txr.Tx == nil ||
				!txr.dueToParent() && (txr.Waiting4 == nil || txr.Waiting4.BIdx() != parent) {
				// removed in the meantime (e.g. by limitRejectedSizeIfNeeded)
				common.CountSafe("TxRetryGone")
				continue
			}

			tx := txr.Tx
			local := txr.Local
			txr.Delete()
			ntx := &TxRcvd{Tx: tx, Trusted: local, Local: local} // same as in SubmitLocalTx()
			res, t2s := processTx(ntx)
			if res == 0 {
				// if res was 0, t2s is not nil
				recs2do = append(recs2do, t2s.Tx)
				orphans2notify.accepted = append(orphans2notify.accepted, t2s)
				common.CountSafe("TxRetryAccepted")
				continue
			}

			if res == TX_REJECTED_NO_TXOU {
				if txr = TransactionsRejected[id]; txr != nil && txr.Waiting4 != nil && txr.Waiting4.BIdx() == parent {
					// It is waiting for the same parent again, although we have it now.
					// This means that it wants an output which does not exist (e.g. vout out of range),
					// so it must not go back to the waiting list (it would be retried forever).
					txr.Delete()
					rejectTx(tx, TX_REJECTED_BAD_INPUT, nil)
					res = TX_REJECTED_BAD_INPUT
				}
			}
			if local {
				markRejectedLocal(id)
			}
			if res != TX_REJECTED_NO_TXOU {
				wtxReject(tx)
			}
			if ntx.BadWitness {
				ntx.Result = res
				orphans2notify.badWitness = append(orphans2notify.badWitness, ntx)
				common.CountSafe("TxRetryBadWitness")
			}
			common.CountSafePar("TxRetryRjctd-", res)
		}
	}
}

// dueToParent returns true if the tx was rejected because of its unconfirmed parent(s).
func (txr *OneTxRejected) dueToParent() bool {
	return txr.Reason == TX_REJECTED_BAD_PARENT || txr.Reason == TX_REJECTED_NOT_MINED || txr.Reason == TX_REJECTED_CLUSTER_BIG
}

func ReasonToString(reason byte) string {
	switch reason {
	case 0:
		return ""
	case TX_REJECTED_DISABLED:
		return "RELAY_OFF"
	case TX_REJECTED_NOT_PENDING:
		return "NOT_PENDING"
	case TX_REJECTED_TOO_BIG:
		return "TOO_BIG"
	case TX_REJECTED_FORMAT:
		return "FORMAT"
	case TX_REJECTED_LEN_MISMATCH:
		return "LEN_MISMATCH"
	case TX_REJECTED_EMPTY_INPUT:
		return "EMPTY_INPUT"
	case TX_REJECTED_MANY_SIGOPS:
		return "MANY_SIGOPS"
	case TX_REJECTED_DATA_PURGED:
		return "PURGED"
	case TX_REJECTED_OVERSPEND:
		return "OVERSPEND"
	case TX_REJECTED_BAD_VALUE:
		return "BAD_VALUE"
	case TX_REJECTED_BAD_INPUT:
		return "BAD_INPUT"
	case TX_REJECTED_NO_TXOU:
		return "NO_TXOU"
	case TX_REJECTED_BAD_PARENT:
		return "BAD_PARENT"
	case TX_REJECTED_LOW_FEE:
		return "LOW_FEE"
	case TX_REJECTED_NOT_FINAL:
		return "NOT_FINAL"
	case TX_REJECTED_NOT_MINED:
		return "NOT_MINED"
	case TX_REJECTED_CB_INMATURE:
		return "CB_INMATURE"
	case TX_REJECTED_RBF_LOWFEE:
		return "RBF_LOWFEE"
	case TX_REJECTED_RBF_FINAL:
		return "RBF_FINAL"
	case TX_REJECTED_RBF_100:
		return "RBF_100"
	case TX_REJECTED_REPLACED:
		return "REPLACED"
	case TX_REJECTED_CLUSTER_BIG:
		return "CLUSTER_BIG"
	}
	return fmt.Sprint("UNKNOWN_", reason)
}

func limitRejectedSizeIfNeeded() {
	if len(GetMPInProgressTicket) != 0 {
		return // don't do it during mpget as there may be many short lived NO_TXOU
	}

	max := atomic.LoadUint64(&common.MaxNoUtxoSizeBytes)
	if WaitingForInputsSize > max {
		//fmt.Println("Limiting NoUtxo cached txs from", WaitingForInputsSize, "to", max, TRIdxTail, TRIdxHead)
		start_cnt := len(WaitingForInputs)
		start_siz := WaitingForInputsSize
		for idx := TRIdxTail; idx != TRIdxHead; idx = TRIdxNext(idx) {
			if TRIdIsZeroArrayRec(idx) {
				continue
			}
			if txr, ok := TransactionsRejected[TRIdxArray[idx]]; ok && txr.Waiting4 != nil {
				txr.Delete() // this should do TRIdZeroArrayRec and (may) advance TRIdxTail
				if WaitingForInputsSize <= max {
					break
				}
			}
		}
		common.CountSafeAdd("TxRLimNoUtxoBytes", start_siz-WaitingForInputsSize)
		common.CountSafeAdd("TxRLimNoUtxoCount", uint64(start_cnt-len(WaitingForInputs)))
		//fmt.Println("Deleted", start_cnt-len(WaitingForInputs), "NoUtxo.  New size:", WaitingForInputsSize, "  new_tail:", first_valid_tail)
	}

	max = atomic.LoadUint64(&common.MaxRejectedSizeBytes)
	if TransactionsRejectedSize <= max {
		return
	}
	//fmt.Println("Limiting rejected size from", TransactionsRejectedSize, "to", max)
	start_cnt := len(TransactionsRejected)
	start_siz := TransactionsRejectedSize
	for TRIdxTail != TRIdxHead {
		if !TRIdIsZeroArrayRec(TRIdxTail) {
			if txr, ok := TransactionsRejected[TRIdxArray[TRIdxTail]]; ok {
				if TRIdxTail != int(txr.ArrIndex) {
					panic("txr's ArrIndex does not point to the tail")
				}
				txr.Delete() // this should do TRIdZeroArrayRec and advance TRIdxTail
			} else {
				panic(fmt.Sprint("TRIdxArray[", TRIdxTail, "] not found in TransactionsRejected"))
			}
			if TransactionsRejectedSize <= max {
				break
			}
		} else {
			TRIdxTail = TRIdxNext(TRIdxTail) // advance TRIdxTail manually
		}
	}
	common.CountSafeAdd("TxRLimSizBytes", start_siz-TransactionsRejectedSize)
	common.CountSafeAdd("TxRLimSizCount", uint64(start_cnt-len(TransactionsRejected)))
	//fmt.Println("Deleted", start_cnt-len(TransactionsRejected), "txrs.   New size:", TransactionsRejectedSize, "in", len(TransactionsRejected))
}

func resizeTransactionsRejectedCount(newcnt int) {
	if checkRejectedTxs() > 0 || checkRejectedSpentOutputs() > 0 {
		panic("failed  before resizeTransactionsRejectedCount")
	}
	old_txrs := make([]*OneTxRejected, 0, len(TransactionsRejected))
	for {
		if !TRIdIsZeroArrayRec(TRIdxTail) {
			if txr, ok := TransactionsRejected[TRIdxArray[TRIdxTail]]; ok {
				old_txrs = append(old_txrs, txr)
			} else {
				fmt.Println("ERROR: TRIdxArray cointains bad pointer on non-zero record", TRIdxTail)
			}
		}
		if TRIdxTail == TRIdxHead {
			break
		}
		TRIdxTail = TRIdxNext(TRIdxTail)
	}

	TRIdxArray = make([]btc.BIDX, newcnt)
	TRIdxHead = 0
	TRIdxTail = 0

	var from_idx int
	if (newcnt - 1) < len(old_txrs) { // maximum number of txs we can fit is the array size minus 1
		from_idx = len(old_txrs) - (newcnt - 1)
	}

	for idx, txr := range old_txrs {
		bidx := txr.Id.BIdx()
		if idx < from_idx {
			TransactionsRejectedSize -= uint64(txr.Footprint)
			if txr.Tx != nil {
				txr.cleanup()
			}
			delete(TransactionsRejected, bidx)
			if txr.Tx != nil {
				wtxForget(txr.Tx)
			}
		} else {
			txr.ArrIndex = uint16(TRIdxHead)
			TRIdxArray[TRIdxHead] = bidx
			TransactionsRejected[bidx] = txr
			TRIdxHead = TRIdxNext(TRIdxHead)
			if TRIdxHead == TRIdxTail {
				TRIdxTail = TRIdxNext(TRIdxTail)
			}
		}
	}
	if checkRejectedTxs() > 0 || checkRejectedSpentOutputs() > 0 {
		panic("resizeTransactionsRejectedCount failed")
	}
}

func limitRejected() {
	if cnt := int(common.Get(&common.CFG.TXPool.RejectRecCnt)); cnt != len(TRIdxArray) {
		resizeTransactionsRejectedCount(cnt)
		return
	}
	limitRejectedSizeIfNeeded()
}

// Make sure to call it with locked TxMutex.
func InitTransactionsRejected() {
	cnt := common.Get(&common.CFG.TXPool.RejectRecCnt)
	TransactionsRejected = make(map[btc.BIDX]*OneTxRejected, cnt)
	TransactionsRejectedSize = 0

	TRIdxArray = make([]btc.BIDX, cnt)
	TRIdxHead = 0
	TRIdxTail = 0

	WaitingForInputs = make(map[btc.BIDX]*OneWaitingList)
	WaitingForInputsSize = 0
	RejectedSpentOutputs = make(map[uint64][]btc.BIDX)
}
