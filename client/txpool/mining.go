package txpool

import (
	"fmt"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
)

// IIdx returns the index of the input that spends the given output, or -1 if there is no such.
func (rec *OneTxToSend) IIdx(po *btc.TxPrevOut) int {
	for i, o := range rec.TxIn {
		if o.Input == *po {
			return i
		}
	}
	return -1
}

// mined clears the MemInput flag of all the children (used when a tx is mined).
func (tx *OneTxToSend) mined() {
	// Go through all the tx's outputs and unmark MemInputs in txs that have been spending it
	for vout := range tx.TxOut {
		if rec, idx := spenderOf(&tx.Hash.Hash, uint32(vout)); rec != nil {
			if rec.MemInputs == nil || !rec.MemInputs[idx] {
				common.CountSafe("TxMinedMeminERR")
				fmt.Println("ERROR: out just mined in", rec.Hash.String(), "- input", idx, "not marked as mem")
				continue
			}
			rec.MemInputs[idx] = false
			rec.MemInputCnt--
			common.CountSafe("TxMinedMeminCnt")
			if rec.MemInputCnt == 0 {
				common.CountSafe("TxMinedMeminTx")
				rec.memInputsSet(nil)
			}
			if curBatch == nil {
				SortListDirty = true // will need to resort after
			} else if rec.MemInputCnt == 0 {
				curBatch.resort = append(curBatch.resort, rec)
			}
		}
	}
}

// unmined sets the MemInput flag of all the children (used when a tx is unmined / block undone).
func (tx *OneTxToSend) unmined() {
	// Go through all the tx's outputs and mark MemInputs in txs that have been spending it
	for vout := range tx.TxOut {
		if rec, idx := spenderOf(&tx.Hash.Hash, uint32(vout)); rec != nil {
			if rec.MemInputs == nil {
				rec.memInputsSet(make([]bool, len(rec.TxIn)))
			}
			if rec.MemInputs[idx] {
				fmt.Println("ERROR: out", btc.NewUint256(tx.Hash.Hash[:]).String(), "-", idx, "already marked as MI")
			} else {
				rec.MemInputs[idx] = true
				rec.MemInputCnt++
				SortListDirty = true // will need to resort after
				common.CountSafe("TxPutBackMemIn")
			}
			if CheckForErrors() && rec.Footprint != uint32(rec.SysSize()) {
				fmt.Println("ERROR: MarkChildrenForMem footprint mismatch", rec.Footprint, uint32(rec.SysSize()))
			}
		}
	}
}

// txMined is called for each tx mined in a new block.
func txMined(tx *btc.Tx) {
	bidx := tx.Hash.BIdx()

	var was_rejected, was_inpool bool

	if rec, ok := TransactionsToSend[bidx]; ok && rec.Hash.Hash != tx.Hash.Hash {
		// a different tx with the same index - we cannot tell them apart later, so get rid of it
		common.CountSafe("TxMinedCollision")
		rec.Delete(true, 0)
	} else if ok {
		// if we have this tx in mempool, remove it and it should clean everything up nicely
		common.CountSafe("TxMinedAccepted")
		rec.mined()
		rec.Delete(false, 0) // NOTE: this does not take care of the RejectedSpentOutputs stuff
		// we will continue to check RejectedSpentOutputs and remove any rejected txs that are waiting for just-spent UTXOs ...
		was_inpool = true
	}

	for _, inp := range tx.TxIn {
		idx := inp.Input.UIdx()

		// if this tx was not in mempool, maybe another one is, that is spending the just-spent output(s)...
		// NOTE: if the tx was in mempool all relevant SpentOutputs records were purged by rec.Delete() above
		if !was_inpool {
			if rec, _ := spenderOf(&inp.Input.Hash, inp.Input.Vout); rec != nil {
				// ... in such case, make sure to discard it, along with all its children
				common.CountSafePar("TxMinedUTXO-", rec.Local)
				rec.Delete(true, 0) // NOTE: this does not remove relevant RejectedSpentOutputs record(s)
				if CheckForErrors() {
					if _, ok := SpentOutputs[idx]; ok {
						fmt.Println("ERROR: SpentOutput was supposed to be deleted, but still here\n  ", inp.Input.String())
					}
				}
			}
		}

		// check for the spent input in RejectedSpentOutputs
		if lst, ok := RejectedSpentOutputs[idx]; ok {
			// it is - remove all rejected tx that would use any of just mined inputs
			for _, rbidx := range lst {
				if txr, ok := TransactionsRejected[rbidx]; ok {
					txr.Delete()
					if rbidx == bidx {
						if was_inpool {
							common.CountSafePar("TxMinedAcptdA-", txr.Reason)
						} else {
							common.CountSafePar("TxMinedRjctdA-", txr.Reason)
						}
						was_rejected = true
					} else {
						if was_inpool {
							common.CountSafePar("TxMinedAcptdUTXO-", txr.Reason)
						} else {
							common.CountSafePar("TxMinedRjctdUTXO-", txr.Reason)

						}
					}
				} else {
					fmt.Println("ERROR: UTXO present in RejectedSpentOutputs, not in TransactionsRejected\n  ", inp.Input.String())
				}
			}
			delete(RejectedSpentOutputs, idx) // this record will not be needed anymore
		}
	}

	if was_rejected || was_inpool {
		return
	}

	if mr, ok := TransactionsRejected[bidx]; ok {
		common.CountSafePar("TxMinedRjctd-", mr.Reason)
		mr.Delete()
		return
	}

	if TransactionsPending[bidx] {
		common.CountSafe("TxMinedPending")
		delete(TransactionsPending, bidx)
		wtxForget(tx)
	}
}

// BlockMined removes all the block's tx from the mempool.
func BlockMined(bl *btc.Block) {
	TxMutex.Lock()
	lastBlockMined = time.Now() // see OneTxRejected.outdated()
	wtxRejected.clear()
	if len(bl.Txs) < 2 {
		TxMutex.Unlock()
		return
	}
	in_use, was_disabled := sortingInUse(), SortingDisabled
	if !in_use {
		FeePackagesDirty = true
	}
	if len(TransactionsToSend) == 0 && len(TransactionsRejected) == 0 && len(TransactionsPending) == 0 &&
		len(SpentOutputs) == 0 && len(RejectedSpentOutputs) == 0 && len(WaitingForInputs) == 0 {
		TxMutex.Unlock()
		return // nothing to do, which is always the case during the chain sync
	}
	if in_use {
		// Keep the sorting and packaging up to date, as it is much faster than making them from scratch later
		common.CountSafe("TxMinedBatch")
		SortingDisabled = false
		startBatch()
	}
	for i := len(bl.Txs) - 1; i > 0; i-- { // we go in reversed order to remove children before parents
		tx := bl.Txs[i]
		txMined(tx)
		if tx.SegWit != nil {
			wtxMined.add(tx.WTxID())
		}
	}
	if in_use {
		finishBatch()
	}
	// now check if any mempool txs are waiting for inputs which were just mined
	for _, tx := range bl.Txs[1:] {
		txAccepted(tx)
	}
	orphans := takeOrphansDone()
	SortingDisabled = was_disabled
	TxMutex.Unlock()
	notifyOrphansDone(orphans)
}

func BlockUndone(bl *btc.Block) {
	common.CountSafe("TxPkgsBlockUndo")
	if len(bl.Txs) < 2 {
		return
	}

	TxMutex.Lock()
	// this will spare us all the struggle with trying to re-package each tx
	// .. plus repackaging and resorting of unmined txs is not implemented :)
	FeePackagesDirty = true
	wtxMined.clear()
	for _, tx := range bl.Txs[1:] {
		if tr, ok := TransactionsRejected[tx.Hash.BIdx()]; ok {
			tr.Delete()
			common.CountSafePar("TxUnmineRejected-", tr.Reason)
		}

		ntx := &TxRcvd{Tx: tx, Trusted: true, Unmined: true}
		if res, t2s := processTx(ntx); res == 0 {
			t2s.unmined()
			common.CountSafe("TxUnmineOK")
		} else {
			// SpentOutputs has only 64-bit indexes, so if someone has made two outputs with the same one and got both
			// of them spent in this block, then one of the spending txs cannot be put back (and so its children).
			// Drop it, along with all the mempool's txs that spend it, as it is not in the UTXO db anymore.
			common.CountSafePar("TxUnmineFail-", res)
			fmt.Println("Tx from the undone block not put back to the mempool:", ntx.Hash.String(), ReasonToString(res))
			for vout := range tx.TxOut {
				if rec, _ := spenderOf(&tx.Hash.Hash, uint32(vout)); rec != nil {
					rec.Delete(true, 0)
				}
			}
			DeleteRejectedByIdx(tx.Hash.BIdx(), false) // it is valid, so let it be downloaded again
		}
	}
	removeExcessiveTxs() // now we can limit the mempool size, if it went too far
	TxMutex.Unlock()
}
