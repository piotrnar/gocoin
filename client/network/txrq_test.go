package network

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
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
	txVariants = make(map[btc.BIDX]btc.BIDX)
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

// wpeer makes a peer that has negotiated BIP339.
func (t *txrqTest) wpeer(incoming bool) (c *OneConnection) {
	c = t.peer(incoming)
	c.Node.Version = WTXID_RELAY_VERSION
	c.wtxidRelayRcvd()
	return
}

func testInv(typ uint32, h *btc.Uint256) []byte {
	return append(binary.LittleEndian.AppendUint32(nil, typ), h.Hash[:]...)
}

// sent returns true if the given data has been sent to the peer since the last call.
func (t *txrqTest) sent(c *OneConnection, what []byte) bool {
	data := c.sendBuf[c.SendBufCons:c.SendBufProd]
	c.SendBufCons = c.SendBufProd
	return bytes.Contains(data, what)
}

func (t *txrqTest) noLeaks() {
	t.Helper()
	if len(txRequests) != 0 || len(txVariants) != 0 {
		t.Fatal("records left", len(txRequests), len(txVariants))
	}
	if txpool.MempoolCheck() {
		t.Fatal("mempool check failed")
	}
}

func TestWtxidRelayNegotiation(t_ *testing.T) {
	t := newTxrqTest(t_)
	c := t.peer(true)
	c.Node.Version = WTXID_RELAY_VERSION - 1
	if c.wtxidRelayRcvd(); c.Node.WtxidRelay {
		t.Fatal("enabled for an old protocol version")
	}
	c.Node.Version = WTXID_RELAY_VERSION
	c.Node.VerackGot = true
	if c.wtxidRelayRcvd(); c.Node.WtxidRelay {
		t.Fatal("enabled after verack")
	}
	c.Node.VerackGot = false
	c.PendingInvs = []*[36]byte{{0: byte(MSG_TX)}, {0: byte(MSG_BLOCK)}}
	if c.wtxidRelayRcvd(); !c.Node.WtxidRelay || len(c.PendingInvs) != 1 {
		t.Fatal("not enabled", len(c.PendingInvs))
	}

	for _, ver := range []uint32{WTXID_RELAY_VERSION - 1, WTXID_RELAY_VERSION} {
		c := t.peer(true)
		c.PeerAddr = &peersdb.PeerAddr{}
		c.X.IsSpecial = true // skip checking the services
		pl := baseVersionPayload()
		binary.LittleEndian.PutUint32(pl, ver)
		pl[72] = byte(ver)
		if er := c.HandleVersion(pl); er != nil {
			t.Fatal(er)
		}
		data := c.sendBuf[c.SendBufCons:c.SendBufProd]
		w, v := bytes.Index(data, []byte("wtxidrelay")), bytes.Index(data, []byte("verack"))
		if v < 0 || (w >= 0) != (ver == WTXID_RELAY_VERSION) || w > v {
			t.Fatal("wrong handshake", ver, w, v)
		}
	}
}

// Announce, request and serve by the proper kind of id.
func TestWtxidRelay(t_ *testing.T) {
	t := newTxrqTest(t_)
	old, src, dst := t.peer(false), t.wpeer(false), t.wpeer(false)
	OpenCons = map[uint64]*OneConnection{1: old, 2: src, 3: dst}
	common.CFG.TXRoute.Enabled = true
	common.CFG.TXRoute.MaxTxWeight = 400e3
	defer func() {
		OpenCons = make(map[uint64]*OneConnection)
		common.CFG.TXRoute.Enabled = false
	}()

	tx := t.tx(t.utxo(1), 90000, []byte{0x51})
	if !src.WTxInvNotify(tx.WTxID().Hash[:]) || dst.WTxInvNotify(tx.WTxID().Hash[:]) {
		t.Fatal("wrong peer asked")
	}
	// the first one does not answer
	txRequestsTick(time.Now().Add(2 * TxRequestTimeout))
	if !t.sent(dst, testInv(MSG_WTX, tx.WTxID())) {
		t.Fatal("not requested by wtxid")
	}
	t.send(src, tx)
	if !t.inPool(tx) {
		t.Fatal("not accepted")
	}
	t.noLeaks()
	if dst.WTxInvNotify(tx.WTxID().Hash[:]) || old.TxInvNotify(tx.Hash.Hash[:]) {
		t.Fatal("requested again")
	}

	old.PendingInvs, src.PendingInvs, dst.PendingInvs = nil, nil, nil
	NetRouteInv(MSG_TX, &tx.Hash, src)
	if len(src.PendingInvs) != 0 || len(old.PendingInvs) != 1 || len(dst.PendingInvs) != 1 ||
		!bytes.Equal(old.PendingInvs[0][:], testInv(MSG_TX, &tx.Hash)) ||
		!bytes.Equal(dst.PendingInvs[0][:], testInv(MSG_WTX, tx.WTxID())) {
		t.Fatal("wrong announcements")
	}

	dst.SendInvs()
	dst.processGetData(bytes.NewReader(testInv(MSG_WTX, tx.WTxID())))
	if !t.sent(dst, tx.Raw) {
		t.Fatal("not served by wtxid")
	}
	dst.processGetData(bytes.NewReader(testInv(MSG_WITNESS_TX, &tx.Hash)))
	if !t.sent(dst, tx.Raw) {
		t.Fatal("not served by txid")
	}
	dst.processGetData(bytes.NewReader(testInv(MSG_WTX, &tx.Hash)))
	if t.sent(dst, tx.Raw) {
		t.Fatal("served by txid given as wtxid")
	}
}

// The original must be fetched, no matter if the altered copy came first.
func TestWtxidAlteredOrphan(t_ *testing.T) {
	t := newTxrqTest(t_)
	bad, honest, same, late := t.wpeer(true), t.wpeer(true), t.wpeer(true), t.wpeer(false)
	p := t.tx(t.utxo(1), 90000, []byte{0x51})
	good := t.tx(p.Hash.Hash, 80000, []byte{0x51})
	altered := t.tx(p.Hash.Hash, 80000, []byte{0x01}, []byte{0x51})

	if !bad.WTxInvNotify(altered.WTxID().Hash[:]) {
		t.Fatal("altered not requested")
	}
	t.send(bad, altered)
	if same.WTxInvNotify(altered.WTxID().Hash[:]) {
		t.Fatal("the same tx requested again")
	}
	if !honest.WTxInvNotify(good.WTxID().Hash[:]) {
		t.Fatal("original not requested")
	}
	t.send(honest, good)
	if late.WTxInvNotify(good.WTxID().Hash[:]) {
		t.Fatal("original requested over again")
	}
	t.sent(honest, nil)
	t.send(honest, p)
	if t.sent(same, testInv(MSG_WTX, altered.WTxID())) || !t.sent(honest, testInv(MSG_WTX, good.WTxID())) {
		t.Fatal("wrong peer asked for the original")
	}
	t.send(honest, good)
	if !t.inPool(good) {
		t.Fatal("original not accepted")
	}
	t.noLeaks()
	if same.WTxInvNotify(altered.WTxID().Hash[:]) {
		t.Fatal("bad tx requested again")
	}
}

// For txs without witness data both the ids are the same.
func TestWtxidNoWitness(t_ *testing.T) {
	t := newTxrqTest(t_)
	w, old, w2 := t.wpeer(true), t.peer(true), t.wpeer(true)
	orphan := t.tx([32]byte{1, 2, 3}, 1000)
	if !w.WTxInvNotify(orphan.WTxID().Hash[:]) || old.TxInvNotify(orphan.Hash.Hash[:]) {
		t.Fatal("wrong peer asked")
	}
	t.send(w, orphan)
	r := txRequests[orphan.Hash.BIdx()]
	if r == nil || r.is_wtxid || !r.received || len(r.others) != 1 {
		t.Fatal("wrong record", r)
	}
	if w2.WTxInvNotify(orphan.WTxID().Hash[:]) || len(r.others) != 2 {
		t.Fatal("requested again")
	}
}

// A tx with too low fee is not kept, but must not be downloaded from each peer.
func TestWtxidLowFee(t_ *testing.T) {
	t := newTxrqTest(t_)
	a, b := t.wpeer(true), t.wpeer(true)
	low := t.tx(t.utxo(1), 100000-1, []byte{0x51})
	common.SetMinFeePerKB(1000)
	defer common.SetMinFeePerKB(0)
	if !a.WTxInvNotify(low.WTxID().Hash[:]) {
		t.Fatal("not requested")
	}
	t.send(a, low)
	if t.inPool(low) || b.WTxInvNotify(low.WTxID().Hash[:]) {
		t.Fatal("requested again")
	}
	t.noLeaks()
}

func TestInvWrongTxType(t_ *testing.T) {
	t := newTxrqTest(t_)
	common.CFG.TXPool.Enabled = true
	common.BlockChainSynchronized.Store(true)
	defer func() {
		common.CFG.TXPool.Enabled = false
		common.BlockChainSynchronized.Store(false)
	}()
	old, w := t.peer(true), t.wpeer(true)
	tx := t.tx(t.utxo(1), 90000, []byte{0x51})
	old.ProcessInv(append([]byte{1}, testInv(MSG_WTX, tx.WTxID())...))
	w.ProcessInv(append([]byte{1}, testInv(MSG_TX, &tx.Hash)...))
	if len(txRequests) != 0 {
		t.Fatal("wrong inv type accepted")
	}
	w.ProcessInv(append([]byte{1}, testInv(MSG_WTX, tx.WTxID())...))
	if !t.sent(w, testInv(MSG_WTX, tx.WTxID())) {
		t.Fatal("not requested by wtxid")
	}
	other := t.tx(t.utxo(2), 90000, []byte{0x51})
	old.ProcessInv(append([]byte{1}, testInv(MSG_TX, &other.Hash)...))
	if !t.sent(old, testInv(MSG_WITNESS_TX, &other.Hash)) {
		t.Fatal("not requested by txid")
	}
}

// Nodes that claim to be Bitcoin Core, but do not follow its handshake, must get banned.
func TestFakeCore(t_ *testing.T) {
	t := newTxrqTest(t_)
	for _, x := range []struct {
		agent            string
		version          uint32
		wtxidrelay, spec bool
		banned           bool
	}{
		{"/Satoshi:25.1.0/", 70016, false, false, true},
		{"/Satoshi:32.1.0/", 70017, false, false, true},
		{"/Satoshi:25.1.0/", 70016, true, false, false},
		{"/Satoshi:25.1.0/", 70016, false, true, false},
		{"/Satoshi:0.20.1/", 70015, false, false, false},
		{"/other:1.0/", 70016, false, false, false},
	} {
		c := t.peer(false)
		c.Node.Agent, c.Node.Version, c.X.IsSpecial = x.agent, x.version, x.spec
		if x.wtxidrelay {
			c.wtxidRelayRcvd()
		}
		c.verackRcvd()
		c.verackRcvd()
		if c.banit != x.banned || c.IsBroken() != x.banned {
			t.Fatal("wrong decision", x, c.banit)
		}
	}
}

// If the peer does not have the tx that we have asked him for, we must ask the next one without waiting.
func TestTxNotFound(t_ *testing.T) {
	t := newTxrqTest(t_)
	notfound := func(c *OneConnection, invs ...[]byte) {
		c.txRequestsNotFound(append([]byte{byte(len(invs))}, bytes.Join(invs, nil)...))
	}
	tx := t.tx(t.utxo(1), 90000, []byte{0x51})
	old_inv, inv := testInv(MSG_WITNESS_TX, &tx.Hash), testInv(MSG_WTX, tx.WTxID())

	// announced by txid
	a, b, c := t.peer(true), t.peer(true), t.peer(true)
	a.TxInvNotify(tx.Hash.Hash[:])
	b.TxInvNotify(tx.Hash.Hash[:])
	c.TxInvNotify(tx.Hash.Hash[:])
	notfound(b, old_inv) // we have not asked this one
	if t.asked(b, tx) || t.asked(c, tx) {
		t.Fatal("asked after a message from a wrong peer")
	}
	notfound(a, testInv(MSG_BLOCK, &tx.Hash), old_inv)
	if !t.asked(b, tx) || t.asked(c, tx) {
		t.Fatal("the second peer not asked")
	}
	notfound(a, old_inv) // he has already said it
	if t.asked(c, tx) {
		t.Fatal("the third peer asked too early")
	}
	notfound(b, old_inv)
	if !t.asked(c, tx) {
		t.Fatal("the third peer not asked")
	}
	notfound(c, old_inv)
	t.noLeaks()

	// announced by wtxid
	w1, w2 := t.wpeer(true), t.wpeer(true)
	w1.WTxInvNotify(tx.WTxID().Hash[:])
	w2.WTxInvNotify(tx.WTxID().Hash[:])
	notfound(w1, inv)
	if !t.sent(w2, inv) {
		t.Fatal("the second peer not asked by wtxid")
	}
	t.send(w2, tx)
	if !t.inPool(tx) {
		t.Fatal("tx not accepted")
	}
	notfound(w2, inv)

	for _, pl := range [][]byte{nil, {1}, append([]byte{2}, inv...), bytes.Repeat([]byte{0xff}, 9)} {
		p := t.peer(true)
		p.PeerAddr = peersdb.NewPeer(nil)
		if p.txRequestsNotFound(pl); p.misbehave == 0 {
			t.Error("incorrect message ignored", pl)
		}
	}
}

// A peer can only get the txs that we have announced to him, with their parents. We stay silent about all the others.
func TestGetDataOnlyAnnounced(t_ *testing.T) {
	t := newTxrqTest(t_)
	parent := t.tx(t.utxo(1), 90000, []byte{0x51})
	child := t.tx(parent.Hash.Hash, 80000, []byte{0x51})
	local, missing := t.tx(t.utxo(2), 90000, []byte{0x51}), t.tx(t.utxo(3), 90000, []byte{0x51})
	src := t.peer(true)
	t.send(src, parent)
	t.send(src, child)
	if !txpool.SubmitLocalTx(local, local.Raw) || !t.inPool(child) {
		t.Fatal("txs not accepted")
	}

	for _, wtxid := range []bool{true, false} {
		c := t.peer(true)
		if wtxid {
			c = t.wpeer(true)
		}
		c.SendBufCons = c.SendBufProd
		get := func(tx *btc.Tx) (sent bool) {
			before := c.SendBufProd
			byid, bywid := testInv(MSG_WITNESS_TX, &tx.Hash), testInv(MSG_WTX, tx.WTxID())
			c.ProcessGetData(append(append([]byte{3}, append(byid, bywid...)...), testInv(MSG_TX, &tx.Hash)...))
			if sent = t.sent(c, tx.Raw); !sent && c.SendBufProd != before {
				t.Fatal("got a reply for a tx not served")
			}
			return
		}
		announce := func(tx *btc.Tx) {
			NetRouteInvExt(MSG_TX, &tx.Hash, tx.WTxID(), nil, 1e6)
			c.SendInvs()
			c.SendBufCons = c.SendBufProd
		}
		OpenCons[uint64(c.ConnID)] = c

		for _, tx := range []*btc.Tx{parent, child, local, missing} {
			if get(tx) {
				t.Fatal("sent a tx that was not announced")
			}
		}
		announce(child) // must work even though he has asked for it before
		if get(parent) || !get(child) || !get(parent) {
			t.Fatal("must get the announced tx and only then its parent")
		}
		if get(local) {
			t.Fatal("sent a local tx that was not announced")
		}
		announce(local)
		if !get(local) || get(missing) {
			t.Fatal("wrong txs sent after announcing the local one")
		}
		delete(OpenCons, uint64(c.ConnID))
	}
}

func TestAnnouncedTxsLimit(t *testing.T) {
	var a announcedTxs
	idx := func(i int) (res btc.BIDX) {
		binary.LittleEndian.PutUint32(res[:], uint32(i))
		return
	}
	const cnt = 3*MaxTxsAnnounced + 10
	for i := 0; i < cnt; i++ {
		a.add(idx(i))
	}
	if len(a.cur)+len(a.old) > 2*MaxTxsAnnounced || a.has(idx(0)) {
		t.Error("too many kept:", len(a.cur), len(a.old))
	}
	for i := cnt - MaxTxsAnnounced; i < cnt; i++ {
		if !a.has(idx(i)) {
			t.Fatal("forgotten too early:", i)
		}
	}
}
