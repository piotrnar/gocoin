package network

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
)

func (c *OneConnection) SendGetMP() error {
	if len(c.GetMP) == 0 {
		fmt.Println("ERROR: SendGetMP() called with no GetMP lock")
		return nil
	}
	b := new(bytes.Buffer)
	txpool.TxMutex.Lock()
	if int(common.MaxMempoolSize()-txpool.TransactionsToSendSize) < 5e6 {
		// Don't send "getmp" messages, if we have less than 5MB of free space in mempool
		txpool.TxMutex.Unlock()
		c.cntLockInc("GetMPHold")
		return errors.New("SendGetMP: Mempool almost full")
	}
	tcnt := len(txpool.TransactionsToSend) + len(txpool.TransactionsRejected)
	if tcnt > MAX_GETMP_TXS {
		fmt.Println("Too many transactions in the current pool", tcnt, "/", MAX_GETMP_TXS)
		tcnt = MAX_GETMP_TXS
	}
	btc.WriteVlen(b, uint64(tcnt))
	var cnt int
	for k := range txpool.TransactionsToSend {
		b.Write(k[:])
		cnt++
		if cnt == MAX_GETMP_TXS {
			break
		}
	}
	for k := range txpool.TransactionsRejected {
		if cnt == MAX_GETMP_TXS {
			break
		}
		b.Write(k[:])
		cnt++
	}
	txpool.CurrentFeeAdjustedSPKB = 0
	common.SetMinFeePerKB(0)
	txpool.TxMutex.Unlock()
	return c.SendRawMsg("getmp", b.Bytes(), false)
}

// TxInvNotify handles tx-inv notifications.
// It returns true if we want the peer to send us this tx (see sendGetTxs).
func (c *OneConnection) TxInvNotify(hash []byte) bool {
	switch txpool.NeedThisTxExt(btc.NewUint256(hash), nil) {
	case 0:
		return c.txRequestWanted(hash)
	case 2, 3: // rejected or pending
		c.txRequestAnnounced(btc.BIdx(hash), nil)
	}
	return false
}

// WTxInvNotify is like TxInvNotify, but for the peers that announce txs by wtxid.
func (c *OneConnection) WTxInvNotify(hash []byte) bool {
	wtxid := btc.NewUint256(hash)
	switch why_not, bidx := txpool.NeedThisWTx(wtxid); why_not {
	case 0:
		return c.wtxRequestWanted(wtxid)
	case 2, 3: // rejected or pending
		c.txRequestAnnounced(bidx, wtxid)
	}
	return false
}

func isRoutable(rec *txpool.OneTxToSend) (yes bool, spkb uint64) {
	txpool.TxMutex.Lock()
	defer txpool.TxMutex.Unlock()

	if !common.CFG.TXRoute.Enabled {
		common.CountSafe("TxRouteDisabled")
		rec.Blocked = txpool.TX_REJECTED_DISABLED
		return
	}
	if rec.Local {
		common.CountSafe("TxRouteLocal")
		return
	}
	if rec.MemInputCnt > 0 && !common.Get(&common.CFG.TXRoute.MemInputs) {
		common.CountSafe("TxRouteNotMined")
		rec.Blocked = txpool.TX_REJECTED_NOT_MINED
		return
	}

	if rec.Weight() > int(common.Get(&common.CFG.TXRoute.MaxTxWeight)) {
		common.CountSafe("TxRouteTooBig")
		rec.Blocked = txpool.TX_REJECTED_TOO_BIG
		return
	}
	spkb = 4000 * rec.Fee / uint64(rec.Weight())
	if spkb < common.RouteMinFeePerKB() {
		common.CountSafe("TxRouteLowFee")
		rec.Blocked = txpool.TX_REJECTED_LOW_FEE
		return
	}
	yes = true
	return
}

func txPoolCB(ntx *txpool.TxRcvd, t2s *txpool.OneTxToSend) {
	txRequestResult(ntx)
	c := GetConnFromID(ntx.FromCID)
	if c == nil {
		// the connection has been closed since
		return
	}

	if result := ntx.Result; result != 0 {
		switch result {
		case txpool.TX_REJECTED_NO_TXOU:
			alreadyin := make(map[[32]byte]struct{}, len(ntx.TxIn))
			missing_inputs := make([]int, 0, len(ntx.TxIn))
			for txinidx, txin := range ntx.TxIn {
				if _, ok := alreadyin[txin.Input.Hash]; !ok {
					alreadyin[txin.Input.Hash] = struct{}{}
					if txpool.NeedThisTxExt(btc.NewUint256(txin.Input.Hash[:]), nil) == 0 {
						missing_inputs = append(missing_inputs, txinidx)
					}
				}
			}
			if len(missing_inputs) > 0 {
				cnt := len(missing_inputs)
				msg := bytes.NewBuffer(make([]byte, 0, 5+36*cnt))
				btc.WriteVlen(msg, uint64(cnt))
				for _, idx := range missing_inputs {
					binary.Write(msg, binary.LittleEndian, uint32(MSG_WITNESS_TX))
					msg.Write(ntx.TxIn[idx].Input.Hash[:])
				}
				c.SendRawMsg("getdata", msg.Bytes(), false)
				common.CountSafeAdd("TxMissingGetData", uint64(cnt))
			} else {
				common.CountSafe("TxMissingIgnore")
			}
		case txpool.TX_REJECTED_OVERSPEND:
			c.DoS("TxOversend")
		case txpool.TX_REJECTED_SCRIPT_FAIL:
			c.DoS("TxScriptFail")
		default:
			c.Mutex.Lock()
			c.cntInc(fmt.Sprint("TxRej", result))
			c.Mutex.Unlock()
		}
		return
	}

	c.Mutex.Lock()
	c.txsCha[c.txsCurIdx]++
	c.X.TxsReceived++
	c.Mutex.Unlock()

	if yes, spkb := isRoutable(t2s); yes {
		if cnt := NetRouteInvExt(MSG_TX, &t2s.Hash, t2s.WTxID(), c, spkb); cnt > 0 {
			atomic.AddUint32(&t2s.Invsentcnt, 1)
		}
	}
}

// routeAcceptedOrphan announces a tx that had been waiting for its inputs and has just been accepted.
// We do not know which peer it came from anymore.
func routeAcceptedOrphan(t2s *txpool.OneTxToSend) {
	if yes, spkb := isRoutable(t2s); yes {
		if cnt := NetRouteInvExt(MSG_TX, &t2s.Hash, t2s.WTxID(), nil, spkb); cnt > 0 {
			atomic.AddUint32(&t2s.Invsentcnt, 1)
		}
	}
}

func init() {
	txpool.OrphanAcceptedCB = routeAcceptedOrphan
	txpool.OrphanBadWitnessCB = txRequestResult
}

// ParseTxNet handles incoming "tx" messages.
func (c *OneConnection) ParseTxNet(cmd *BCmsg) {
	tx, le := btc.NewTx(cmd.pl)
	if tx == nil {
		c.DoS("TxRejectedBroken")
		return
	}
	if le != len(cmd.pl) {
		c.DoS("TxRejectedLenMismatch")
		return
	}
	if len(tx.TxIn) < 1 {
		c.Misbehave("TxRejectedNoInputs", 100)
		return
	}

	tx.SetHash(cmd.pl)
	c.txRequestReceived(tx) // do it before the tx may get processed by the other thread

	var queued bool
	why_not := txpool.NeedThisTxExt(&tx.Hash, func() {
		// This body is called with a locked TxMutex
		select {
		case NetTxs <- &txpool.TxRcvd{FeedbackCB: txPoolCB, FromCID: c.ConnID, Tx: tx, Trusted: cmd.trusted}:
			txpool.AddPending(tx)
			queued = true
			if cmd.trusted {
				common.CountSafe("TrustedMsg-Tx")
			}
		default:
			common.CountSafe("TxChannelFULL")
			//fmt.Println("NetTxsFULL")
		}
	})
	if !queued && !txpool.WillRetryTx(&tx.Hash) {
		txRequestDone(tx.Hash.BIdx())
		if why_not != 0 {
			// do not let the peers that announce by wtxid send it to us over and over again
			txpool.RejectWTx(tx)
		}
	}
}

// isPrivateTx returns true if the tx was loaded locally and has not been broadcast yet.
// Make sure to call it with locked TxMutex.
func isPrivateTx(t2s *txpool.OneTxToSend) bool {
	return t2s.Local && atomic.LoadUint32(&t2s.Invsentcnt) == 0 && t2s.SentCnt == 0
}

// ProcessGetMP sends our mempool to an authorized peer, except for the txs that he already has and the private ones.
func (c *OneConnection) ProcessGetMP(pl []byte) {
	br := bytes.NewBuffer(pl)

	cnt, er := btc.ReadVLen(br)
	if er != nil {
		fmt.Println("getmp message does not have the length field")
		c.DoS("GetMPError1")
		return
	}

	// check the count before using it for the allocation
	if cnt > uint64(br.Len()/btc.Uint256IdxLen) {
		fmt.Println("getmp message too short")
		c.DoS("GetMPError2")
		return
	}

	has_this_one := make(map[btc.BIDX]bool, cnt)
	for i := 0; i < int(cnt); i++ {
		var idx btc.BIDX
		br.Read(idx[:])
		has_this_one[idx] = true
	}

	var redo [1]byte

	c.Mutex.Lock()
	bts := c.BytesToSent()
	c.Mutex.Unlock()

	// Only pick the txs while holding TxMutex. Send them (which includes encrypting)
	// after releasing it, so we do not block the mempool for all that time.
	var to_send [][]byte
	var held_back uint64
	private := make(map[[32]byte]bool)
	txpool.TxMutex.Lock()
	txs := txpool.GetSortedMempoolRBF() // we want to send parent txs first, thus the sorting
	for _, v := range txs {
		// The peer would announce it to the others. Also skip all the children, as he would ask us for the parent.
		hold := isPrivateTx(v)
		for i := range v.MemInputs {
			hold = hold || v.MemInputs[i] && private[v.TxIn[i].Input.Hash]
		}
		if hold {
			private[v.Hash.Hash] = true
			held_back++
			continue
		}
		if bts > SendBufSize/4 {
			redo[0] = 1
			break
		}
		if !has_this_one[v.Hash.BIdx()] {
			to_send = append(to_send, v.Raw)
			bts += 24 + len(v.Raw)
		}
	}
	txpool.TxMutex.Unlock()
	if held_back > 0 {
		common.CountSafeAdd("TxGetMPHeldBack", held_back)
	}

	for _, raw := range to_send {
		if c.SendRawMsg("tx", raw, c.X.AuthAckGot) != nil {
			return // the connection is being closed
		}
	}

	c.SendRawMsg("getmpdone", redo[:], false)
}
