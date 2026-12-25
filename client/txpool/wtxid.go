package txpool

import (
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
)

// Peers supporting BIP339 announce txs by wtxid, while everything in this package is indexed by txid.

const recentWtxidsMax = 50000

// recentWtxids is a set that forgets the oldest records, so it never has more than 2*recentWtxidsMax of them.
type recentWtxids struct {
	cur, old map[btc.BIDX]struct{}
}

func (r *recentWtxids) add(id *btc.Uint256) {
	if r.cur == nil || len(r.cur) >= recentWtxidsMax {
		r.old = r.cur
		r.cur = make(map[btc.BIDX]struct{})
	}
	r.cur[id.BIdx()] = struct{}{}
}

func (r *recentWtxids) has(id *btc.Uint256) (yes bool) {
	if _, yes = r.cur[id.BIdx()]; !yes {
		_, yes = r.old[id.BIdx()]
	}
	return
}

func (r *recentWtxids) clear() {
	r.cur, r.old = nil, nil
}

var (
	// Points from the wtxid to the txid, for the txs that have witness data and are either in TransactionsToSend,
	// or in TransactionsRejected (if we keep their data), or pending.
	wtxIndex map[btc.BIDX]btc.BIDX = make(map[btc.BIDX]btc.BIDX)

	// Txs that we rejected without keeping their data. It gets cleared with each new block, as they may be fine later.
	wtxRejected recentWtxids

	// Mined txs that have witness data (the ones without it can be found in the UTXO db)
	wtxMined recentWtxids
)

func wtxRemember(tx *btc.Tx) {
	if tx.SegWit != nil {
		wtxIndex[tx.WTxID().BIdx()] = tx.Hash.BIdx()
	}
}

// wtxHeld returns true if we have this tx, with exactly the same witness data.
func wtxHeld(tx *btc.Tx) bool {
	bidx := tx.Hash.BIdx()
	if t2s := TransactionsToSend[bidx]; t2s != nil && t2s.WTxID().Equal(tx.WTxID()) {
		return true
	}
	txr := TransactionsRejected[bidx]
	return txr != nil && txr.Tx != nil && txr.WTxID().Equal(tx.WTxID())
}

// wtxForget must be called after the tx has been removed from any of the places that wtxIndex refers to.
func wtxForget(tx *btc.Tx) {
	if tx.SegWit != nil && !wtxHeld(tx) {
		delete(wtxIndex, tx.WTxID().BIdx())
	}
}

// wtxReject remembers not to download this tx again, unless we already have it.
func wtxReject(tx *btc.Tx) {
	if !wtxHeld(tx) {
		wtxRejected.add(tx.WTxID())
	}
}

// RejectWTx tells not to download the tx with exactly this witness data again (until the next block).
func RejectWTx(tx *btc.Tx) {
	TxMutex.Lock()
	wtxReject(tx)
	TxMutex.Unlock()
}

// AddPending marks the tx as received from the network, but not processed yet.
// Make sure to call it with locked TxMutex.
func AddPending(tx *btc.Tx) {
	TransactionsPending[tx.Hash.BIdx()] = true
	wtxRemember(tx)
}

// GetByWTxID returns the mempool's tx with the given wtxid, or nil if there is no such.
// Make sure to call it with locked TxMutex.
func GetByWTxID(wtxid *btc.Uint256) *OneTxToSend {
	bidx, ok := wtxIndex[wtxid.BIdx()]
	if !ok {
		bidx = wtxid.BIdx() // for txs without witness data it is the same as txid
	}
	if t2s := TransactionsToSend[bidx]; t2s != nil && t2s.WTxID().Equal(wtxid) {
		return t2s
	}
	return nil
}

// NeedThisWTx is like NeedThisTxExt, but for a wtxid. The result may also be:
//
//	5 - a tx with this wtxid has been rejected recently and we do not have it anymore
//
// If the result is 2 or 3, it also returns the index made of the txid.
func NeedThisWTx(wtxid *btc.Uint256) (why_not int, bidx btc.BIDX) {
	TxMutex.Lock()
	defer TxMutex.Unlock()

	if t2s := GetByWTxID(wtxid); t2s != nil {
		t2s.Lastseen = time.Now()
		return 1, t2s.Hash.BIdx()
	}
	var has_witness bool
	if bidx, has_witness = wtxIndex[wtxid.BIdx()]; !has_witness {
		bidx = wtxid.BIdx()
	}
	if txr := TransactionsRejected[bidx]; txr != nil && !txr.outdated() {
		if txr.Tx != nil && txr.WTxID().Equal(wtxid) || txr.Tx == nil && txr.Id.Equal(wtxid) {
			return 2, bidx
		}
	}
	if TransactionsPending[bidx] {
		return 3, bidx
	}
	if wtxRejected.has(wtxid) {
		return 5, bidx
	}
	if wtxMined.has(wtxid) || !has_witness && common.BlockChain.Unspent.TxPresent(wtxid) {
		common.CountSafe("TxAlreadyMined")
		return 4, bidx
	}
	return 0, bidx
}

// WillRetryTx returns true if the final decision about the tx (with this txid) has not been made yet: it is pending,
// or was rejected, but we have its data and will try it again by ourselves.
func WillRetryTx(txid *btc.Uint256) bool {
	TxMutex.Lock()
	defer TxMutex.Unlock()
	if TransactionsPending[txid.BIdx()] {
		return true
	}
	txr := TransactionsRejected[txid.BIdx()]
	return txr != nil && txr.Tx != nil && !txr.outdated() && (txr.Waiting4 != nil || txr.dueToParent())
}
