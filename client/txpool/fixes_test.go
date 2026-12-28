package txpool

import (
	"bytes"
	"crypto/sha256"
	"math/rand"
	"os"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/utxo"
)

func testOut(txid [32]byte, vout uint32) btc.TxPrevOut { return btc.TxPrevOut{Hash: txid, Vout: vout} }

func testBlock(txs ...*btc.Tx) *btc.Block {
	return &btc.Block{Txs: append([]*btc.Tx{testTx(1, 1, btc.TxPrevOut{})}, txs...)}
}

func testAddUtxoTxid(db *utxo.UnspentDB, txid [32]byte, value uint64) {
	rec := &utxo.UtxoRec{TxID: txid, InBlock: 100, Outs: []*utxo.UtxoTxOut{{PKScr: []byte{0x51}, Value: value}}}
	db.AddRecord(utxo.Serialize(rec, nil))
}

// Two different outputs may have the same index in SpentOutputs - it used to crash the node when one was mined.
func TestSpentOutputsCollision(t *testing.T) {
	db := testSetup()
	p := testTx(90000, 1, testOut(testAddUtxo(db, 1, 100000), 0))
	q := [32]byte{0x77}
	copy(q[24:], p.Hash.Hash[24:])
	testAddUtxoTxid(db, q, 100000)
	a := testTx(99000, 1, testOut(q, 0))
	c := testTx(80000, 1, testOut(p.Hash.Hash, 0))
	if testSubmit(a) != 0 || testSubmit(p) != 0 {
		t.Fatal("setup txs rejected")
	}
	if chld := TransactionsToSend[p.Hash.BIdx()].GetAllChildren(); len(chld) != 0 {
		t.Fatal("a tx spending a different output taken as a child")
	}
	if res := testSubmit(c); res != TX_REJECTED_BAD_INPUT || !testInPool(a) {
		t.Fatal("colliding input: expected BAD_INPUT, got", ReasonToString(res))
	}
	BlockMined(testBlock(p))
	if !testInPool(a) || testInPool(p) {
		t.Fatal("wrong txs in the mempool after the block")
	}
	testMempoolOK(t)
}

// An input must not be taken as unconfirmed because of a different tx with the same index in TransactionsToSend.
func TestTxidCollision(t *testing.T) {
	db := testSetup()
	p := testTx(90000, 1, testOut(testAddUtxo(db, 1, 100000), 0))
	if testSubmit(p) != 0 {
		t.Fatal("setup tx rejected")
	}
	q := p.Hash.Hash
	q[20] ^= 1
	if res := testSubmit(testTx(1000, 1, testOut(q, 0))); res != TX_REJECTED_NO_TXOU {
		t.Fatal("expected NO_TXOU, got", ReasonToString(res))
	}
}

func TestInvalidTxs(t *testing.T) {
	db := testSetup()
	x := testTx(0, 0, testOut(testAddUtxo(db, 1, 100000), 0))
	if res := testSubmit(x); res != TX_REJECTED_FORMAT || testInPool(x) {
		t.Fatal("tx without outputs: expected FORMAT, got", ReasonToString(res))
	}
	if res := testSubmit(testTx(1000, 1, btc.TxPrevOut{Vout: 0xffffffff})); res != TX_REJECTED_FORMAT {
		t.Fatal("coinbase tx: expected FORMAT, got", ReasonToString(res))
	}
}

func testAddWitness(tx *btc.Tx, size int) *btc.Tx {
	x, _ := btc.NewTx(tx.Serialize())
	x.SegWit = [][][]byte{{make([]byte, size)}}
	raw := x.SerializeNew()
	res, _ := btc.NewTx(raw)
	res.SetHash(raw)
	return res
}

// Someone else's tx with garbage added to its witness must not stop us from accepting the original one.
func TestWitnessStuffing(t *testing.T) {
	db := testSetup()
	u := testOut(testAddUtxo(db, 1, 100000), 0)
	good := testTx(90000, 1, u)
	if res := testSubmit(testAddWitness(good, 400001)); res != TX_REJECTED_TOO_BIG {
		t.Fatal("expected TOO_BIG, got", ReasonToString(res))
	}
	if NeedThisTxExt(&good.Hash, nil) != 0 || testSubmit(good) != 0 {
		t.Fatal("original tx not wanted after TOO_BIG")
	}

	repl := testTx(70000, 1, u)
	if res := testSubmit(testAddWitness(repl, 100000)); res != TX_REJECTED_RBF_LOWFEE {
		t.Fatal("expected RBF_LOWFEE, got", ReasonToString(res))
	}
	if NeedThisTxExt(&repl.Hash, nil) != 0 || testSubmit(repl) != 0 {
		t.Fatal("original replacement not wanted after RBF_LOWFEE")
	}
	// ... but the ones that are too big on their own must be remembered
	big := testTx(1, 12000, testOut(testAddUtxo(db, 2, 100000), 0))
	if testSubmit(big) != TX_REJECTED_TOO_BIG || NeedThisTxExt(&big.Hash, nil) == 0 {
		t.Fatal("big tx not remembered")
	}
	testMempoolOK(t)
}

// Txs rejected because of the state of the mempool must get another chance after a new block.
func TestRejectedAfterBlock(t *testing.T) {
	db := testSetup()
	common.CFG.TXPool.MaxClusterTxs = 3
	defer func() { common.CFG.TXPool.MaxClusterTxs = 0 }()
	prev := testOut(testAddUtxo(db, 1, 1000000), 0)
	var chain []*btc.Tx
	for i := 0; i < 5; i++ {
		tx := testTx(uint64(1000000-1000*(i+1)), 1, prev)
		res := testSubmit(tx)
		if i < 3 && res != 0 || i == 3 && res != TX_REJECTED_CLUSTER_BIG || i == 4 && res != TX_REJECTED_BAD_PARENT {
			t.Fatal("tx", i, "unexpected result", ReasonToString(res))
		}
		chain = append(chain, tx)
		prev = testOut(tx.Hash.Hash, 0)
	}
	u := testOut(testAddUtxo(db, 2, 100000), 0)
	low := testTx(95000, 1, u)
	if testSubmit(testTx(90000, 1, u)) != 0 || testSubmit(low) != TX_REJECTED_RBF_LOWFEE {
		t.Fatal("RBF setup failed")
	}
	if NeedThisTxExt(&low.Hash, nil) != 2 {
		t.Fatal("rejected tx wanted before the block")
	}

	testAddUtxoTxid(db, chain[2].Hash.Hash, 997000)
	time.Sleep(20 * time.Millisecond) // the system clock may not be very precise
	BlockMined(testBlock(chain[:3]...))
	time.Sleep(20 * time.Millisecond)
	if !testInPool(chain[3]) || !testInPool(chain[4]) {
		t.Fatal("rejected children not accepted after their parent got mined")
	}
	if NeedThisTxExt(&low.Hash, nil) != 0 {
		t.Fatal("outdated rejection still in force")
	}
	if testSubmit(low) != TX_REJECTED_RBF_LOWFEE || NeedThisTxExt(&low.Hash, nil) != 2 {
		t.Fatal("tx not rejected again")
	}
	testMempoolOK(t)
}

// A local tx that waits for its parent must stay local when it finally gets accepted - also after a restart.
func TestLocalOrphan(t *testing.T) {
	for _, reload := range []bool{false, true} {
		db := testSetup()
		p := testTx(90000, 1, testOut(testAddUtxo(db, 1, 100000), 0))
		p2 := testTx(90000, 1, testOut(testAddUtxo(db, 2, 100000), 0))
		c := testTx(80000, 1, testOut(p.Hash.Hash, 0), testOut(p2.Hash.Hash, 0))
		if SubmitLocalTx(c, c.Raw) {
			t.Fatal("orphan accepted")
		}
		if reload {
			common.GocoinHomeDir = t.TempDir() + string(os.PathSeparator)
			common.Last.Block = &chain.BlockTreeNode{BlockHash: btc.NewUint256(make([]byte, 32))}
			MempoolSave(true)
			ok := MempoolLoad()
			common.Last.Block = nil
			if !ok {
				t.Fatal("MempoolLoad failed")
			}
		}
		if testSubmit(p) != 0 || testSubmit(p2) != 0 { // the child waits for one parent at a time
			t.Fatal("parent rejected")
		}
		if t2s := TransactionsToSend[c.Hash.BIdx()]; t2s == nil || !t2s.Local {
			t.Fatal("orphan not accepted, or not local anymore")
		}
		testMempoolOK(t)
	}
}

// The scripts of a replaced tx do not need to be verified again - unless we have never done it.
func TestCheckerReplaced(t *testing.T) {
	db := testSetup()
	for i, local := range []bool{false, true} {
		u := testOut(testAddUtxo(db, 1+i, 100000), 0)
		a := testTx(99000, 1, u)
		if local {
			SubmitLocalTx(a, a.Raw)
		} else {
			testSubmit(a)
		}
		if testSubmit(testTx(90000, 1, u)) != 0 {
			t.Fatal("replacement rejected")
		}
		if txChecker(a) == local {
			t.Fatal("wrong result for a replaced tx, local:", local)
		}
		if txChecker(testAddWitness(a, 10)) {
			t.Fatal("a tx with different witness data trusted")
		}
	}
}

// A tx waiting to be processed may get to the mempool from an undone block.
func TestPendingTxFromUndoneBlock(t *testing.T) {
	db := testSetup()
	a := testTx(90000, 1, testOut(testAddUtxo(db, 1, 100000), 0))
	BlockUndone(testBlock(a))
	if res := testSubmit(a); res != TX_REJECTED_NOT_PENDING || !testInPool(a) {
		t.Fatal("expected NOT_PENDING, got", ReasonToString(res))
	}
	testMempoolOK(t)
}

// A replacement must be better than the best part of what it replaces.
func TestRBFBestPart(t *testing.T) {
	db := testSetup()
	u := testOut(testAddUtxo(db, 1, 10000000), 0)
	a := testTx(4990000, 2, u)                          // fee 20000, high rate
	junk := testTx(4975, 1000, testOut(a.Hash.Hash, 0)) // big, with a low rate
	if testSubmit(a) != 0 || testSubmit(junk) != 0 {
		t.Fatal("setup txs rejected")
	}
	if res := testSubmit(testTx(11066, 900, u)); res != TX_REJECTED_RBF_LOWFEE { // fee 40600, average rate is better
		t.Fatal("expected RBF_LOWFEE, got", ReasonToString(res))
	}
	good := testTx(9950000, 1, u) // fee 50000
	if res := testSubmit(good); res != 0 || len(TransactionsToSend) != 1 {
		t.Fatal("good replacement rejected:", ReasonToString(res))
	}

	// a new unconfirmed parent with a low fee makes the replacement worth less
	par := testTx(9998, 1000, testOut(testAddUtxo(db, 2, 10000000), 0)) // fee 2000
	if testSubmit(par) != 0 {
		t.Fatal("parent rejected")
	}
	if res := testSubmit(testTx(9908000, 1, u, testOut(par.Hash.Hash, 0))); res != TX_REJECTED_RBF_LOWFEE {
		t.Fatal("replacement with a bad parent: expected RBF_LOWFEE, got", ReasonToString(res))
	}
	testMempoolOK(t)
}

// A big sibling with a low fee must not stop a child from paying for its parent.
func TestCPFPWithSibling(t *testing.T) {
	db := testSetup()
	p := testTx(4999950, 2, testOut(testAddUtxo(db, 1, 10000000), 0))
	good := testTx(4979950, 1, testOut(p.Hash.Hash, 0))
	junk := testTx(4995, 1000, testOut(p.Hash.Hash, 1))
	mid := testTx(999500, 1, testOut(testAddUtxo(db, 2, 1000000), 0))
	want := []*btc.Tx{p, good, mid, junk}
	for _, x := range []*btc.Tx{p, junk, good, mid} {
		if testSubmit(x) != 0 {
			t.Fatal("tx rejected")
		}
	}
	TxMutex.Lock()
	defer TxMutex.Unlock()
	for i, t2s := range GetSortedMempoolRBF() {
		if t2s.Tx != want[i] {
			t.Fatal("wrong tx at", i)
		}
	}
}

// Sorting must return each tx once, parents first, in chunks with descending fee rates - also for updated packages.
func TestFeeChunks(t *testing.T) {
	var chunked int
	for seed := int64(11); seed < 14; seed++ {
		testRandomPool(t, seed, 600, func() {
			TxMutex.Lock()
			defer TxMutex.Unlock()
			txs := GetSortedMempoolRBF()
			seen := make(map[*OneTxToSend]bool, len(txs))
			for _, t2s := range txs {
				seen[t2s] = true
			}
			if len(txs) != len(TransactionsToSend) || len(seen) != len(txs) || VerifyMempoolSort(txs) {
				t.Fatal("bad list of sorted txs", len(txs), len(seen), len(TransactionsToSend))
			}
			var prev *MPFeeRec
			var cnt int
			for _, rec := range GetMempoolFees(TransactionsToSendWeight) {
				var fee, weight uint64
				for _, t2s := range rec.Txs {
					if t2s != txs[cnt] {
						t.Fatal("GetMempoolFees and GetSortedMempoolRBF differ")
					}
					cnt++
					fee += t2s.Fee
					weight += uint64(t2s.Weight())
				}
				if fee != rec.Fee || weight != rec.Weight || prev != nil && rec.betterThan(prev.Fee, prev.Weight) {
					t.Fatal("wrong fee, weight or order of the chunks")
				}
				if len(rec.Txs) > 1 {
					chunked++
				}
				prev = rec
			}
			if cnt != len(txs) {
				t.Fatal("GetMempoolFees returned", cnt, "txs out of", len(txs))
			}
		})
	}
	if chunked == 0 {
		t.Fatal("no chunks with more than one tx")
	}
}

// getFeeChunks must work also with more txs than fit into a single 64-bit bitmap, given in any order.
func TestFeeChunksBigCluster(t *testing.T) {
	db := testSetup()
	prev := testOut(testAddUtxo(db, 1, 100000000), 0)
	rnd := rand.New(rand.NewSource(1))
	value := uint64(100000000)
	var all []*OneTxToSend
	for i := 0; i < 200; i++ {
		value -= uint64(100 + rnd.Intn(5000))
		tx := testTx(value, 1, prev)
		if testSubmit(tx) != 0 {
			t.Fatal("tx rejected")
		}
		prev = testOut(tx.Hash.Hash, 0)
		all = append(all, TransactionsToSend[tx.Hash.BIdx()])
	}
	want := append([]*OneTxToSend{}, all...)
	rnd.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	var got []*OneTxToSend
	for _, ch := range getFeeChunks(all) {
		got = append(got, ch.Txs...)
	}
	if len(got) != len(want) {
		t.Fatal("wrong number of txs", len(got))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatal("wrong order of a chain at", i)
		}
	}
}

// Txs from an undone block, that spend outputs with the same index in SpentOutputs, cannot all be put back.
// It used to exit the node - and again after each restart, as the block would still have to be undone.
func TestUndoneBlockCollision(t *testing.T) {
	db := testSetup()
	u := testAddUtxo(db, 1, 100000)
	v := [32]byte{0x77}
	copy(v[24:], u[24:])
	testAddUtxoTxid(db, v, 100000)

	p := testTx(90000, 1, testOut(u, 0))
	q := testTx(150000, 1, testOut(p.Hash.Hash, 0), testOut(v, 0)) // collides with its own parent
	r := testTx(140000, 1, testOut(q.Hash.Hash, 0))
	BlockUndone(testBlock(p, q, r))
	if !testInPool(p) || testInPool(q) || testInPool(r) {
		t.Fatal("wrong txs in the mempool", testInPool(p), testInPool(q), testInPool(r))
	}
	if len(TransactionsRejected) != 0 {
		t.Fatal("valid txs left on the rejected list")
	}
	testMempoolOK(t)

	testSetup()
	db = common.BlockChain.Unspent
	testAddUtxo(db, 1, 100000)
	testAddUtxoTxid(db, v, 100000)
	x := testTx(80000, 1, testOut(v, 0))           // takes the place of p
	s := testTx(70000, 1, testOut(p.Hash.Hash, 0)) // its input does not exist anymore
	BlockUndone(testBlock(p, x, s))
	if testInPool(p) || !testInPool(x) || testInPool(s) {
		t.Fatal("wrong txs in the mempool", testInPool(p), testInPool(x), testInPool(s))
	}
	testMempoolOK(t)
}

// Txs already in the mempool must go away, if the tx that they spend could not be put back from an undone block.
func TestUndoneBlockCollisionChildren(t *testing.T) {
	db := testSetup()
	u := testAddUtxo(db, 1, 100000)
	v := [32]byte{0x77}
	copy(v[24:], u[24:])
	testAddUtxoTxid(db, v, 100000)
	p := testTx(90000, 1, testOut(u, 0))
	q := testTx(150000, 1, testOut(p.Hash.Hash, 0), testOut(v, 0))

	testAddUtxoTxid(db, q.Hash.Hash, 150000) // q is still mined
	c := testTx(140000, 1, testOut(q.Hash.Hash, 0))
	g := testTx(130000, 1, testOut(c.Hash.Hash, 0))
	if testSubmit(c) != 0 || testSubmit(g) != 0 {
		t.Fatal("setup txs rejected")
	}
	BlockUndone(testBlock(p, q))
	if !testInPool(p) || testInPool(q) || testInPool(c) || testInPool(g) {
		t.Fatal("wrong txs in the mempool", testInPool(p), testInPool(q), testInPool(c), testInPool(g))
	}
	testMempoolOK(t)
}

// A tx with too many signature operations must be refused before executing its scripts.
func TestTooManySigops(t *testing.T) {
	db := testSetup()
	submit := func(tx *btc.Tx) (res byte, bad_witness bool) {
		TxMutex.Lock()
		AddPending(tx)
		TxMutex.Unlock()
		HandleNetTx(&TxRcvd{Tx: tx, FeedbackCB: func(n *TxRcvd, _ *OneTxToSend) { res, bad_witness = n.Result, n.BadWitness }})
		return
	}
	// "0 IF <CHECKSIGs> ENDIF 1" - valid without executing any of them
	scr := func(cnt int) []byte {
		return append(append([]byte{0x00, 0x63}, bytes.Repeat([]byte{0xac}, cnt)...), 0x68, 0x51)
	}
	const max_cnt = MAX_TX_SIGOPS_COST / btc.WITNESS_SCALE_FACTOR
	const per_input = max_cnt / 25 // because there can be only 201 opcodes in a script
	var ins []btc.TxPrevOut
	for i := 1; i <= 26; i++ {
		ins = append(ins, testOut(testAddUtxoExt(db, i, 100000, 100, scr(per_input)), 0))
	}

	// too many in the scripts of the outputs being spent
	x := testTx(1000, 1, ins...)
	if res, bad := submit(x); res != TX_REJECTED_MANY_SIGOPS || bad || TransactionsRejected[x.Hash.BIdx()] == nil {
		t.Fatal("inputs: expected MANY_SIGOPS, got", ReasonToString(res), bad)
	}
	x = testTx(1000, 1, ins[:25]...)
	if res, _ := submit(x); res != 0 {
		t.Fatal("tx within the limit rejected:", ReasonToString(res))
	}

	// too many in the tx itself
	x = testTx(1000, 1, testOut(testAddUtxo(db, 100, 100000), 0))
	x.TxOut[0].Pk_script = scr(max_cnt + 1)
	x.SetHash(x.Serialize())
	if res, bad := submit(x); res != TX_REJECTED_MANY_SIGOPS || bad {
		t.Fatal("outputs: expected MANY_SIGOPS, got", ReasonToString(res), bad)
	}

	// too many in the witness, which could have been altered, so do not remember the txid
	ws := scr(MAX_TX_SIGOPS_COST + 1)
	h := sha256.Sum256(ws)
	x = testTx(1000, 1, testOut(testAddUtxoExt(db, 101, 100000, 100, append([]byte{0, 32}, h[:]...)), 0))
	x.SegWit = [][][]byte{{ws}}
	x.SetHash(x.SerializeNew())
	if res, bad := submit(x); res != TX_REJECTED_MANY_SIGOPS || !bad || TransactionsRejected[x.Hash.BIdx()] != nil {
		t.Fatal("witness: expected MANY_SIGOPS, got", ReasonToString(res), bad)
	}
	testMempoolOK(t)
}
