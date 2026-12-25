package network

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/script"
	"github.com/piotrnar/gocoin/lib/utxo"
)

type txrqTest struct {
	*testing.T
	db *utxo.UnspentDB
}

func newTxrqTest(t *testing.T) *txrqTest {
	db := new(utxo.UnspentDB)
	for i := range db.HashMap {
		db.HashMap[i] = make(map[utxo.UtxoKeyType]*[]byte)
	}
	common.BlockChain = &chain.Chain{Unspent: db}
	common.CFG.TXPool.RejectRecCnt = 100
	common.CFG.TXPool.MaxTxWeight = 400e3
	common.CFG.TXPool.AllowMemInputs = true
	common.MaxRejectedSizeBytes = 100e6
	common.MaxNoUtxoSizeBytes = 100e6
	common.Last.ScriptFlags = script.VER_P2SH | script.VER_WITNESS
	txpool.InitMempool()
	txpool.GetMPInProgressTicket <- true // the mempool's size limit is not configured, so keep it off
	txRequests = make(map[btc.BIDX]*txRequest)
	txRequestsNextCheck = time.Time{}
	t.Cleanup(func() {
		<-txpool.GetMPInProgressTicket
		common.Last.ScriptFlags = 0
		txRequests = make(map[btc.BIDX]*txRequest)
	})
	return &txrqTest{T: t, db: db}
}

func (t *txrqTest) peer(incoming bool) (c *OneConnection) {
	c = NewConnection(nil)
	c.X.Incomming = incoming
	openConsByID[c.ConnID] = c
	t.Cleanup(func() { delete(openConsByID, c.ConnID) })
	return
}

// the output can be spent only with the witness made by tx()
var txrqScript = func() []byte {
	h := sha256.Sum256([]byte{0x51})
	return append([]byte{0x00, 0x20}, h[:]...)
}()

func (t *txrqTest) utxo(id byte) (txid [32]byte) {
	txid[0], txid[24], txid[31] = id, id, 0xaa
	rec := &utxo.UtxoRec{TxID: txid, InBlock: 1, Outs: []*utxo.UtxoTxOut{{PKScr: txrqScript, Value: 100000}}}
	var k utxo.UtxoKeyType
	copy(k[:], txid[:])
	t.db.HashMap[k[0]][k] = utxo.Serialize(rec, nil)
	return
}

func (t *txrqTest) tx(prev [32]byte, outval uint64, witness ...[]byte) *btc.Tx {
	x := &btc.Tx{Version: 2}
	x.TxIn = []*btc.TxIn{{Input: btc.TxPrevOut{Hash: prev}, Sequence: 0xfffffffd}}
	x.TxOut = []*btc.TxOut{{Value: outval, Pk_script: txrqScript}}
	raw := x.Serialize()
	if len(witness) > 0 {
		x.SegWit = [][][]byte{witness}
		raw = x.SerializeNew()
	}
	tx, _ := btc.NewTx(raw)
	tx.SetHash(raw)
	return tx
}

// send makes the peer send us the tx and processes it, like the main thread would do.
func (t *txrqTest) send(c *OneConnection, tx *btc.Tx) {
	c.ParseTxNet(&BCmsg{cmd: "tx", pl: tx.Raw})
	for len(NetTxs) > 0 {
		txpool.HandleNetTx(<-NetTxs)
	}
}

// asked returns true if we have asked the peer for the given tx since the last call.
func (t *txrqTest) asked(c *OneConnection, tx *btc.Tx) bool {
	data := c.sendBuf[c.SendBufCons:c.SendBufProd]
	c.SendBufCons = c.SendBufProd
	return bytes.Contains(data, []byte("getdata")) && bytes.Contains(data, tx.Hash.Hash[:])
}

func (t *txrqTest) inPool(tx *btc.Tx) bool {
	_, ok := txpool.TransactionsToSend[tx.Hash.BIdx()]
	return ok
}

// If an orphan turns out to have its witness altered when its parent comes, we must get the original one.
func TestTxAlteredOrphan(t *testing.T) {
	for name, bad_witness := range map[string][][]byte{"altered": {{0x01}, {0x51}}, "wrong": {{0x52}}, "stripped": nil} {
		t.Run(name, func(t *testing.T) { testTxAlteredOrphan(newTxrqTest(t), bad_witness) })
	}
}

func testTxAlteredOrphan(t *txrqTest, bad_witness [][]byte) {
	bad1, bad2, honest, late := t.peer(true), t.peer(true), t.peer(true), t.peer(false)
	p := t.tx(t.utxo(1), 90000, []byte{0x51})
	good := t.tx(p.Hash.Hash, 80000, []byte{0x51})
	altered := t.tx(p.Hash.Hash, 80000, bad_witness...)
	if altered.Hash.Hash != good.Hash.Hash {
		t.Fatal("txids differ")
	}

	// we ask the honest one, but the bad one is faster
	if !honest.TxInvNotify(good.Hash.Hash[:]) || bad2.TxInvNotify(good.Hash.Hash[:]) {
		t.Fatal("wrong peer asked")
	}
	t.send(bad1, altered)
	t.send(honest, good) // too late, as we already have one
	if late.TxInvNotify(good.Hash.Hash[:]) {
		t.Fatal("orphan requested again")
	}
	if t.asked(bad2, good) || t.asked(honest, good) || t.asked(late, good) {
		t.Fatal("someone asked too early")
	}

	t.send(honest, p)
	if !t.inPool(p) || t.inPool(good) {
		t.Fatal("wrong txs in the mempool")
	}
	if !t.asked(bad2, good) || t.asked(bad1, good) || t.asked(late, good) {
		t.Fatal("the next peer not asked")
	}
	t.send(bad2, altered) // now we see it immediately
	if !bad2.IsBroken() || !t.asked(honest, good) {
		t.Fatal("the honest peer not asked after getting another altered copy")
	}
	t.send(honest, good)
	if !t.inPool(good) || len(txRequests) != 0 {
		t.Fatal("original tx not accepted", len(txRequests))
	}
}

// Same when the parent is there, but the added witness data makes the fee rate too low.
func TestTxAlteredLowFee(t_ *testing.T) {
	t := newTxrqTest(t_)
	defer common.SetMinFeePerKB(0)
	common.SetMinFeePerKB(10000)
	bad, honest, other := t.peer(true), t.peer(true), t.peer(true)
	good := t.tx(t.utxo(1), 90000, []byte{0x51})
	bad.TxInvNotify(good.Hash.Hash[:])
	honest.TxInvNotify(good.Hash.Hash[:])
	t.send(bad, t.tx(good.TxIn[0].Input.Hash, 90000, make([]byte, 100000), []byte{0x51}))
	if t.inPool(good) || !t.asked(honest, good) {
		t.Fatal("the honest peer not asked")
	}
	t.send(honest, good)
	if !t.inPool(good) || len(txRequests) != 0 {
		t.Fatal("original tx not accepted")
	}

	// If the fee is just too low, we must not keep on asking everyone
	low := t.tx(t.utxo(2), 100000-945, []byte{0x51}) // 10 sat/vB, but only when not counting the witness
	for _, c := range []*OneConnection{bad, honest, other} {
		c.TxInvNotify(low.Hash.Hash[:])
	}
	t.send(bad, low)
	if !t.asked(honest, low) {
		t.Fatal("the second peer not asked")
	}
	t.send(honest, low)
	if t.asked(other, low) || len(txRequests) != 0 {
		t.Fatal("asking for a tx with too low fee over again")
	}
}

func TestTxRequestSources(t_ *testing.T) {
	t := newTxrqTest(t_)
	first := t.peer(true)
	orphan := t.tx([32]byte{1, 2, 3}, 1000, []byte{0x51})
	t.send(first, orphan)
	for i := 0; i < 2*MaxTxRequestSources; i++ {
		t.peer(true).TxInvNotify(orphan.Hash.Hash[:])
	}
	out := t.peer(false)
	out.TxInvNotify(orphan.Hash.Hash[:])
	out.TxInvNotify(orphan.Hash.Hash[:])
	r := txRequests[orphan.Hash.BIdx()]
	if r == nil || len(r.others) != MaxTxRequestSources {
		t.Fatal("wrong number of sources")
	}
	var cnt int
	for _, s := range r.others {
		if s.conid == out.ConnID {
			cnt++
		}
	}
	if cnt != 1 {
		t.Fatal("outgoing connection not remembered (once)", cnt)
	}

	// it must be kept for as long as txpool has the orphan, but not longer
	now := time.Now().Add(time.Hour)
	txRequestsTick(now)
	if len(txRequests) != 1 {
		t.Fatal("orphan's sources forgotten")
	}
	txpool.InitMempool()
	txRequestsTick(now.Add(2 * TxRequestCheckEvery))
	if len(txRequests) != 0 {
		t.Fatal("sources of a removed orphan still there")
	}
}
