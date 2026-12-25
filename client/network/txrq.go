package network

import (
	"encoding/binary"
	"slices"
	"sync"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
)

// When several peers announce the same transaction, we ask only the first one for
// it. The others are remembered and get asked (one by one) only if the tx does not
// arrive within TxRequestTimeout.
//
// We also ask them if the tx that we have received turns out to be bad, but only because of its witness data.
// The witness data does not affect the txid, so anyone can send us a tx altered this way, and we cannot tell it
// until we know all the tx's inputs. This is why the peers are remembered also when the tx is already here,
// but it has not been decided yet what to do with it (e.g. it waits for its parent).

const (
	TxRequestTimeout    = 10 * time.Second // ask the next peer if the tx did not come within this time
	MaxTxRequests       = 20000            // above this many pending requests, we just ask everyone
	MaxTxRequestSources = 8                // how many other peers that have the tx we remember
	TxRequestCheckEvery = time.Minute      // how often to forget the received txs that txpool does not have anymore
)

type txRequestSource struct {
	conid    uint32
	incoming bool
}

type txRequest struct {
	asked    time.Time
	others   []txRequestSource // the other peers that announced this tx
	from     txRequestSource   // the peer we have asked, or that has sent us the tx
	hash     [32]byte
	bad_wtx  *[32]byte // wtxid of the last tx rejected because of its size or fee
	received bool      // we have the tx, but it may still turn out to be bad
}

var (
	txRequestsMutex sync.Mutex
	txRequests      map[btc.BIDX]*txRequest = make(map[btc.BIDX]*txRequest)

	txRequestsNextCheck time.Time
)

func (c *OneConnection) txSource() txRequestSource {
	return txRequestSource{conid: c.ConnID, incoming: c.X.Incomming}
}

func (r *txRequest) removeSource(conid uint32) {
	r.others = slices.DeleteFunc(r.others, func(s txRequestSource) bool { return s.conid == conid })
}

// addSource remembers another peer that has the tx.
// If there are too many of them, a peer that we have connected to can take the place of one that has connected to us,
// as it is easy for an attacker to make many connections to us.
func (r *txRequest) addSource(src txRequestSource) {
	if src.conid == r.from.conid || slices.ContainsFunc(r.others, func(s txRequestSource) bool { return s.conid == src.conid }) {
		return
	}
	if len(r.others) < MaxTxRequestSources {
		r.others = append(r.others, src)
	} else if !src.incoming {
		if idx := slices.IndexFunc(r.others, func(s txRequestSource) bool { return s.incoming }); idx >= 0 {
			r.others[idx] = src
		}
	}
}

// askNext asks the next peer for the tx. Returns false if there is no one left to ask.
func (r *txRequest) askNext(now time.Time) bool {
	for len(r.others) > 0 {
		src := r.others[0]
		r.others = r.others[1:]
		if c := GetConnFromID(src.conid); c != nil && !c.IsBroken() {
			c.sendGetTxs(r.hash[:])
			r.from = src
			r.asked = now
			r.received = false
			return true
		}
	}
	return false
}

// txRequestWanted is called when the peer announces a tx that we do not have.
// It returns true if we shall ask this peer for the tx now.
func (c *OneConnection) txRequestWanted(hash []byte) bool {
	idx := btc.NewUint256(hash).BIdx()
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	if r := txRequests[idx]; r != nil {
		if r.received {
			// we had this tx, but not anymore
			r.received = false
			r.removeSource(c.ConnID)
			r.from = c.txSource()
			r.asked = time.Now()
			return true
		}
		if r.from.conid == c.ConnID {
			return true // he announces it again, so just ask him again
		}
		r.addSource(c.txSource())
		common.CountSafe("TxInvAskedOther")
		return false
	}
	if len(txRequests) < MaxTxRequests {
		r := &txRequest{asked: time.Now(), from: c.txSource()}
		copy(r.hash[:], hash)
		txRequests[idx] = r
	} else {
		common.CountSafe("TxRequestsFull")
	}
	return true
}

// txRequestAnnounced is called when the peer announces a tx that we already have, but is not in the mempool.
func (c *OneConnection) txRequestAnnounced(hash []byte) {
	txRequestsMutex.Lock()
	if r := txRequests[btc.NewUint256(hash).BIdx()]; r != nil {
		r.addSource(c.txSource())
	}
	txRequestsMutex.Unlock()
}

// txRequestReceived must be called when a tx has been received from the peer (no matter if we asked for it).
// It returns true if we have not known about this tx before.
func (c *OneConnection) txRequestReceived(txid *btc.Uint256) (is_new bool) {
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	r := txRequests[txid.BIdx()]
	if r == nil {
		if len(txRequests) < MaxTxRequests {
			is_new = true
			txRequests[txid.BIdx()] = &txRequest{asked: time.Now(), from: c.txSource(), hash: txid.Hash, received: true}
		} else {
			common.CountSafe("TxRequestsFull")
		}
		return
	}
	if r.received {
		r.addSource(c.txSource()) // we had it already, so just remember that he also has it
		return
	}
	r.received = true
	if r.from.conid != c.ConnID {
		// someone else was faster than the peer that we asked
		asked := r.from
		r.removeSource(c.ConnID)
		r.from = c.txSource()
		r.addSource(asked)
	}
	return
}

// txRequestResult is called when txpool has decided what to do with the received tx.
func txRequestResult(ntx *txpool.TxRcvd) {
	idx := ntx.Hash.BIdx()
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	r := txRequests[idx]
	if r == nil || !r.received {
		return
	}

	if ntx.BadWitness {
		r.removeSource(ntx.FromCID)
		if ntx.Result != txpool.TX_REJECTED_SCRIPT_FAIL {
			// We do not know if the witness was altered. If another peer has sent us the same one, assume that
			// it was not, so we do not keep on downloading each tx with too low fee from all the peers.
			wtxid := ntx.WTxID().Hash
			if r.bad_wtx != nil && *r.bad_wtx == wtxid {
				delete(txRequests, idx)
				return
			}
			r.bad_wtx = &wtxid
		}
		if r.askNext(time.Now()) {
			common.CountSafe("TxRequestBadWitness")
			return
		}
	} else {
		switch ntx.Result {
		case txpool.TX_REJECTED_NO_TXOU, txpool.TX_REJECTED_BAD_PARENT, txpool.TX_REJECTED_NOT_MINED,
			txpool.TX_REJECTED_CLUSTER_BIG:
			return // txpool will try it again later, so remember who else has it
		}
	}
	delete(txRequests, idx)
}

// txRequestDone must be called when we do not want the given tx anymore.
func txRequestDone(idx btc.BIDX) {
	txRequestsMutex.Lock()
	delete(txRequests, idx)
	txRequestsMutex.Unlock()
}

// txRequestsTick asks the next peer for each tx that has not arrived on time.
func txRequestsTick(now time.Time) {
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	check_received := now.After(txRequestsNextCheck)
	if check_received {
		txRequestsNextCheck = now.Add(TxRequestCheckEvery)
	}
	for idx, r := range txRequests {
		if r.received {
			if check_received && now.Sub(r.asked) > TxRequestCheckEvery {
				if why := txpool.NeedThisTxExt(btc.NewUint256(r.hash[:]), nil); why != 2 && why != 3 {
					delete(txRequests, idx)
				}
			}
			continue
		}
		if now.Sub(r.asked) < TxRequestTimeout {
			continue
		}
		var asked bool
		if txpool.NeedThisTxExt(btc.NewUint256(r.hash[:]), nil) == 0 {
			if asked = r.askNext(now); asked {
				common.CountSafe("TxRequestRetry")
			}
		}
		if !asked {
			delete(txRequests, idx)
		}
	}
}

// sendGetTxs sends "getdata" for the given transactions (txids, 32 bytes each).
func (c *OneConnection) sendGetTxs(hashes []byte) {
	cnt := len(hashes) / 32
	if cnt == 0 {
		return
	}
	msg := make([]byte, 9, 9+36*cnt)
	msg = msg[:btc.PutVlen(msg, cnt)]
	for i := 0; i < cnt; i++ {
		msg = binary.LittleEndian.AppendUint32(msg, MSG_WITNESS_TX) // SegWit Tx
		msg = append(msg, hashes[32*i:32*i+32]...)
	}
	c.SendRawMsg("getdata", msg, false)
}
