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
//
// Peers supporting BIP339 announce the txs by wtxid. We only get to know the txid when the tx arrives, so until
// then such a request is stored in txRequests under the wtxid. After that it is always the txid.

const (
	TxRequestTimeout    = 10 * time.Second // ask the next peer if the tx did not come within this time
	MaxTxRequests       = 20000            // above this many pending requests, we just ask everyone
	MaxTxRequestSources = 8                // how many other peers that have the tx we remember
	TxRequestCheckEvery = time.Minute      // how often to forget the received txs that txpool does not have anymore
)

type txRequestSource struct {
	wtxid    *btc.Uint256 // ask him for this wtxid, or for the txid if nil
	conid    uint32
	incoming bool
}

type txRequest struct {
	asked    time.Time
	others   []txRequestSource // the other peers that announced this tx
	from     txRequestSource   // the peer we have asked, or that has sent us the tx
	hash     btc.Uint256       // txid, or wtxid if is_wtxid is set
	bad_wtx  *btc.Uint256      // wtxid of the last tx rejected because of its size or fee
	variants []btc.BIDX        // records in txVariants that point to this one
	is_wtxid bool
	received bool // we have the tx, but it may still turn out to be bad
}

var (
	txRequestsMutex sync.Mutex
	txRequests      map[btc.BIDX]*txRequest = make(map[btc.BIDX]*txRequest)

	// If we get a tx that we already have, but with different witness data, we do not keep it. This one points from
	// its wtxid to the record in txRequests, so we do not download it again each time when someone announces it.
	txVariants map[btc.BIDX]btc.BIDX = make(map[btc.BIDX]btc.BIDX)

	txRequestsNextCheck time.Time
)

// txSource returns the record to ask this peer for the tx. Set wtxid to nil, if he has announced it by txid.
func (c *OneConnection) txSource(wtxid *btc.Uint256) txRequestSource {
	return txRequestSource{conid: c.ConnID, incoming: c.X.Incomming, wtxid: wtxid}
}

func (r *txRequest) removeSources(cb func(*txRequestSource) bool) {
	r.others = slices.DeleteFunc(r.others, func(s txRequestSource) bool { return cb(&s) })
}

func (r *txRequest) removeConn(conid uint32) {
	r.removeSources(func(s *txRequestSource) bool { return s.conid == conid })
}

func (r *txRequest) addVariant(wtxid *btc.Uint256) {
	if _, ok := txVariants[wtxid.BIdx()]; !ok && len(r.variants) < MaxTxRequestSources {
		txVariants[wtxid.BIdx()] = r.hash.BIdx()
		r.variants = append(r.variants, wtxid.BIdx())
	}
}

// Make sure to call it with locked txRequestsMutex.
func txRequestDelete(idx btc.BIDX) {
	if r := txRequests[idx]; r != nil {
		for _, v := range r.variants {
			delete(txVariants, v)
		}
		delete(txRequests, idx)
	}
}

// addSource remembers another peer that has the tx.
// If there are too many of them, a peer that we have connected to can take the place of one that has connected to us,
// as it is easy for an attacker to make many connections to us.
func (r *txRequest) addSource(src txRequestSource) {
	if src.conid == r.from.conid {
		return
	}
	if idx := slices.IndexFunc(r.others, func(s txRequestSource) bool { return s.conid == src.conid }); idx >= 0 {
		r.others[idx] = src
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
			if src.wtxid != nil {
				c.sendGetTxs(appendTxInv(nil, MSG_WTX, src.wtxid.Hash[:]))
			} else {
				c.sendGetTxs(appendTxInv(nil, MSG_WITNESS_TX, r.hash.Hash[:]))
			}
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
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	return c.requestWanted(btc.NewUint256(hash), c.txSource(nil))
}

// wtxRequestWanted is like txRequestWanted, but for a tx announced by wtxid.
func (c *OneConnection) wtxRequestWanted(wtxid *btc.Uint256) bool {
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	return c.requestWanted(wtxid, c.txSource(wtxid))
}

// Make sure to call it with locked txRequestsMutex.
func (c *OneConnection) requestWanted(hash *btc.Uint256, src txRequestSource) bool {
	idx := hash.BIdx()
	if src.wtxid != nil {
		if txidx, ok := txVariants[idx]; ok {
			idx = txidx
		}
	}
	if r := txRequests[idx]; r != nil {
		if r.received {
			if txpool.WillRetryTx(&r.hash) {
				r.addSource(src) // we have it with different witness data
				return false
			}
			// we had this tx, but not anymore
			r.received = false
			r.removeConn(c.ConnID)
			r.from = src
			r.asked = time.Now()
			return true
		}
		if r.from.conid == c.ConnID {
			return true // he announces it again, so just ask him again
		}
		r.addSource(src)
		common.CountSafe("TxInvAskedOther")
		return false
	}
	if len(txRequests) < MaxTxRequests {
		txRequests[idx] = &txRequest{asked: time.Now(), from: src, hash: *hash, is_wtxid: src.wtxid != nil}
	} else {
		common.CountSafe("TxRequestsFull")
	}
	return true
}

// txRequestAnnounced is called when the peer announces a tx that we already have, but is not in the mempool.
// Set wtxid to nil, if he has announced it by txid.
func (c *OneConnection) txRequestAnnounced(txidx btc.BIDX, wtxid *btc.Uint256) {
	txRequestsMutex.Lock()
	if r := txRequests[txidx]; r != nil {
		r.addSource(c.txSource(wtxid))
	}
	txRequestsMutex.Unlock()
}

// txRequestReceived must be called when a tx has been received from the peer (no matter if we asked for it).
func (c *OneConnection) txRequestReceived(tx *btc.Tx) {
	wtxid := tx.WTxID()
	src := c.txSource(nil)
	if c.Node.WtxidRelay {
		src.wtxid = wtxid
	}

	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	r := txRequests[tx.Hash.BIdx()]

	// If we were asking for it by wtxid, now we know the txid
	if rw := txRequests[wtxid.BIdx()]; rw == r && r != nil {
		r.is_wtxid = false // no witness data, so it is the same hash
	} else if rw != nil && rw.is_wtxid {
		txRequestDelete(wtxid.BIdx())
		if r == nil {
			r = rw
			r.hash = tx.Hash
			r.is_wtxid = false
			txRequests[tx.Hash.BIdx()] = r
		} else {
			r.addSource(rw.from)
			for _, s := range rw.others {
				r.addSource(s)
			}
		}
	}

	if r == nil {
		if len(txRequests) < MaxTxRequests {
			txRequests[tx.Hash.BIdx()] = &txRequest{asked: time.Now(), from: src, hash: tx.Hash, received: true}
		} else {
			common.CountSafe("TxRequestsFull")
		}
		return
	}
	if r.received {
		r.addSource(src) // we had it already, so just remember that he also has it
		r.addVariant(wtxid)
		return
	}
	r.received = true
	if r.from.conid != c.ConnID {
		// someone else was faster than the peer that we asked
		asked := r.from
		r.removeConn(c.ConnID)
		r.from = src
		r.addSource(asked)
	}
}

// txRequestResult is called when txpool has decided what to do with the received tx.
func txRequestResult(ntx *txpool.TxRcvd) {
	if !ntx.BadWitness && txpool.WillRetryTx(&ntx.Hash) {
		return // remember who else has it
	}

	idx := ntx.Hash.BIdx()
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	r := txRequests[idx]
	if r == nil || !r.received {
		return
	}

	if ntx.BadWitness {
		// no point in asking the peers that have announced exactly the same tx
		wtxid := ntx.WTxID()
		r.removeSources(func(s *txRequestSource) bool {
			return s.conid == ntx.FromCID || s.wtxid != nil && s.wtxid.Equal(wtxid)
		})
		if ntx.Result != txpool.TX_REJECTED_SCRIPT_FAIL {
			// We do not know if the witness was altered. If another peer has sent us the same one, assume that
			// it was not, so we do not keep on downloading each tx with too low fee from all the peers.
			// Only ask the ones that for sure have a different one.
			if r.bad_wtx != nil && r.bad_wtx.Equal(wtxid) {
				r.removeSources(func(s *txRequestSource) bool { return s.wtxid == nil })
			}
			r.bad_wtx = btc.NewUint256(wtxid.Hash[:])
		}
		if r.askNext(time.Now()) {
			common.CountSafe("TxRequestBadWitness")
			return
		}
	}
	txRequestDelete(idx)
}

// txRequestDone must be called when we do not want the given tx anymore.
func txRequestDone(idx btc.BIDX) {
	txRequestsMutex.Lock()
	txRequestDelete(idx)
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
			if check_received && now.Sub(r.asked) > TxRequestCheckEvery && !txpool.WillRetryTx(&r.hash) {
				txRequestDelete(idx)
			}
		} else if now.Sub(r.asked) >= TxRequestTimeout && txRequestRetry(idx, r, now) {
			common.CountSafe("TxRequestRetry")
		}
	}
}

// txRequestRetry asks the next peer for a tx that we have not received. If there is no one left to ask (or we do not
// need the tx anymore), it removes the request and returns false.
// Make sure to call it with locked txRequestsMutex.
func txRequestRetry(idx btc.BIDX, r *txRequest, now time.Time) bool {
	var why_not int
	if r.is_wtxid {
		why_not, _ = txpool.NeedThisWTx(&r.hash)
	} else {
		why_not = txpool.NeedThisTxExt(&r.hash, nil)
	}
	if why_not == 0 && r.askNext(now) {
		return true
	}
	txRequestDelete(idx)
	return false
}

// txRequestsNotFound handles "notfound" message. The peer does not have the txs that we have asked him for, so ask the
// next ones right away, instead of waiting for the timeout.
func (c *OneConnection) txRequestsNotFound(pl []byte) {
	cnt, of := btc.VLen(pl)
	if of == 0 || cnt > 50000 || len(pl) != of+36*cnt {
		c.Misbehave("NotFoundErr", 100)
		return
	}
	now := time.Now()
	txRequestsMutex.Lock()
	defer txRequestsMutex.Unlock()
	for ; of < len(pl); of += 36 {
		if typ := binary.LittleEndian.Uint32(pl[of : of+4]); typ != MSG_WTX && typ != MSG_WITNESS_TX {
			continue
		}
		hash := btc.NewUint256(pl[of+4 : of+36])
		idx := hash.BIdx()
		if txidx, ok := txVariants[idx]; ok {
			idx = txidx
		}
		// Only the peer that we are waiting for can cause it
		if r := txRequests[idx]; r != nil && !r.received && r.from.conid == c.ConnID {
			if txRequestRetry(idx, r, now) {
				common.CountSafe("TxRequestNotFound")
			}
		}
	}
}

// appendTxInv adds one record to the data for sendGetTxs().
func appendTxInv(invs []byte, typ uint32, hash []byte) []byte {
	return append(binary.LittleEndian.AppendUint32(invs, typ), hash...)
}

// sendGetTxs sends "getdata" for the given transactions (see appendTxInv).
func (c *OneConnection) sendGetTxs(invs []byte) {
	cnt := len(invs) / 36
	if cnt == 0 {
		return
	}
	msg := make([]byte, 9, 9+len(invs))
	msg = append(msg[:btc.PutVlen(msg, cnt)], invs...)
	c.SendRawMsg("getdata", msg, false)
}
