package network

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

const testAvgBlock = 1600e3

func resetB2G() {
	clear(BlocksToGet)
	clear(IndexToBlocksToGet)
	clear(ReceivedBlocks)
	clear(DiscardedBlocks)
	LowestIndexToBlocksToGet.Store(0)
	avgBlockDlTime = 0
	syncSpeed.best_peer = nil
	syncSpeed.best_at = time.Time{}
	common.AverageBlockSize.Store(testAvgBlock)
	common.SyncMaxCacheBytes.Store(2000 << 20)
	common.CFG.Net.MaxBlockAtOnce = 3
	common.CFG.Net.MaxOutCons = 20
}

// fakeB2G makes cnt blocks to get, on top of the height 1000.
func fakeB2G(cnt uint32) {
	resetB2G()
	common.Last.SetBlock(&chain.BlockTreeNode{Height: 1000})
	for h := uint32(1001); h <= 1000+cnt; h++ {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], h)
		hash := btc.NewSha2Hash(b[:])
		LastCommitedHeader = &chain.BlockTreeNode{Height: h, BlockHash: hash}
		AddB2G(&OneBlockToGet{Block: &btc.Block{Hash: hash}, BlockTreeNode: LastCommitedHeader})
	}
}

func testPeer() *OneConnection {
	c := NewConnection(&peersdb.PeerAddr{})
	c.Node.Services = btc.SERVICE_NETWORK
	c.Node.Height = 1e6
	return c
}

func (c *OneConnection) testGotBlock(idx btc.BIDX) {
	delete(c.GetBlockInProgress, idx)
	DelB2G(idx)
}

// TestGetBlockDataRefill checks that a peer never runs out of the blocks to send.
func TestGetBlockDataRefill(t *testing.T) {
	fakeB2G(1000)
	c := testPeer()
	c.GetBlockData()
	for i := 0; i < 10; i++ {
		if len(c.GetBlockInProgress) != 2 {
			t.Fatal("blocks in progress:", len(c.GetBlockInProgress))
		}
		for idx := range c.GetBlockInProgress {
			c.testGotBlock(idx)
			break
		}
		if len(c.GetBlockInProgress) > c.keepBlocksOver || !c.GetBlockData() {
			t.Fatal("no new block requested after receiving one")
		}
	}

	// a fast peer gets more at once, but only up to the limit
	for i := 0; i < 100; i++ {
		c.updateGetDataWindow(testAvgBlock, 100*time.Millisecond)
	}
	if c.getDataWindow != MAX_GETDATA_FORWARD_FAST {
		t.Fatal("window of a fast peer:", c.getDataWindow)
	}
	c.GetBlockData()
	if cnt := len(c.GetBlockInProgress); cnt != MAX_GETDATA_FORWARD_FAST/testAvgBlock+1 {
		t.Fatal("blocks in progress for a fast peer:", cnt)
	}
	for i := 0; i < 100; i++ {
		c.updateGetDataWindow(testAvgBlock, 10*time.Second)
	}
	if c.getDataWindow != MAX_GETDATA_FORWARD {
		t.Fatal("window of a slow peer:", c.getDataWindow)
	}
}

// testSpeed makes the peer to have been sending us that many bytes per second.
func (c *OneConnection) testSpeed(speed int) {
	c.blockDlBytes, c.blockDlTime, c.blockDlFrom = 5*speed, 5*time.Second, time.Now()
}

func TestPeerSpeed(t *testing.T) {
	c := testPeer()
	now := time.Now()
	if c.nextBlockTime(now) != 0 {
		t.Fatal("speed of a new peer shall not be known")
	}
	c.blockDlFrom = now
	for i := 0; i < 100; i++ { // slow at the beginning
		now = now.Add(time.Second)
		c.blockDataGot(testAvgBlock/10, now)
	}
	if took := c.nextBlockTime(now); took.Round(time.Millisecond) != 10*time.Second {
		t.Fatal("wrong time for a slow peer:", took)
	}
	for i := 0; i < 100; i++ { // ... and then fast
		now = now.Add(time.Second)
		c.blockDataGot(testAvgBlock, now)
	}
	if took := c.nextBlockTime(now); took < time.Second || took > 1100*time.Millisecond {
		t.Fatal("wrong time after speeding up:", took)
	}
	// it has to deliver the previous blocks first
	c.GetBlockInProgress[btc.BIDX{1}] = &oneBlockDl{}
	if took := c.nextBlockTime(now); took < 2*time.Second || took > 2200*time.Millisecond {
		t.Fatal("wrong time with a block in progress:", took)
	}
	// ... and nothing has been coming for a while
	if took := c.nextBlockTime(now.Add(10 * time.Second)); took < 10*time.Second {
		t.Fatal("wrong time for a stalled peer:", took)
	}
}

// TestGetLateBlocks checks when a block in progress gets asked from another peer.
func TestGetLateBlocks(t *testing.T) {
	fakeB2G(1000)
	slow, fast := testPeer(), testPeer()
	slow.testSpeed(500e3)
	fast.testSpeed(testAvgBlock) // one block per second
	slow.GetBlockData()
	idx := IndexToBlocksToGet[1001][0]
	b2g := BlocksToGet[idx]
	if exp := time.Until(b2g.Expected); exp < 3*time.Second || exp > 3300*time.Millisecond {
		t.Fatal("wrong expected time:", exp)
	}

	spare := int(testAvgBlock)
	// ask tells if the block at the given height gets asked from the fast peer
	ask := func(last uint32, expected time.Duration) (yes bool) {
		common.Last.SetBlock(&chain.BlockTreeNode{Height: last})
		clear(fast.GetBlockInProgress)
		fast.blockDlFrom = time.Now()
		b2g.InProgress = 1
		b2g.Expected = time.Now().Add(expected)
		syncSpeed.rate, syncSpeed.since, syncSpeed.spare = 100, time.Now(), spare
		for _, v := range BlocksToGet { // only test this one
			if v != b2g {
				v.InProgress = 3
			}
		}
		fast.GetLateBlocks(time.Now())
		_, yes = fast.GetBlockInProgress[idx]
		if yes != (b2g.InProgress == 2) || len(fast.GetBlockInProgress) > 1 {
			t.Fatal("incorrect state of the block", b2g.InProgress, len(fast.GetBlockInProgress))
		}
		return
	}
	if !ask(1000, 3*time.Second) {
		t.Fatal("the next block not asked from a faster peer")
	}
	if took := time.Until(b2g.Expected); took > time.Second || took < 900*time.Millisecond {
		t.Fatal("expected time not updated:", took)
	}
	if ask(1000, 1100*time.Millisecond) {
		t.Fatal("asked from a peer that is not going to be faster")
	}
	if !ask(1000, -2*time.Second) {
		t.Fatal("overdue block not asked from another peer")
	}
	if ask(1000, -100*time.Millisecond) {
		t.Fatal("asked again, though it should be here any moment")
	}
	if ask(850, 1400*time.Millisecond) { // needed in 1.5 second
		t.Fatal("asked again, though it will make it on time")
	}
	if !ask(850, 3*time.Second) {
		t.Fatal("block that will be late not asked from a faster peer")
	}
	if ask(700, 5*time.Second) { // needed in 3 seconds
		t.Fatal("asked again too early")
	}
	if !ask(850, -300*time.Millisecond) {
		t.Fatal("block that is already late not asked, though there is time for it")
	}
	// the slow peer stops sending
	b2g.InProgress = 1
	b2g.Expected = time.Now().Add(time.Second)
	slow.blockDlFrom = time.Now().Add(-6 * time.Second)
	slow.GetLateBlocks(time.Now())
	if exp := time.Until(b2g.Expected); exp < 3*time.Second {
		t.Fatal("block of a stalled peer still expected in", exp)
	}
	spare = 0
	if ask(850, 3*time.Second) {
		t.Fatal("too much data downloaded twice")
	}
	if !ask(1000, 3*time.Second) {
		t.Fatal("the next block must always be asked")
	}
	faster := testPeer()
	faster.testSpeed(10 * testAvgBlock)
	faster.GetLateBlocks(time.Now())
	if b2g.InProgress = 1; len(faster.GetBlockInProgress) != 0 && ask(1000, 3*time.Second) {
		t.Fatal("asked from a peer that is not the fastest one")
	}
	syncSpeed.best_at = time.Time{}
	b2g.OnlyFetchFrom = []uint64{1}
	if ask(1000, 3*time.Second) {
		t.Fatal("asked from a peer that has not announced it")
	}
	b2g.OnlyFetchFrom = nil
	fast.X.BlocksExpired = 1
	if ask(1000, 3*time.Second) {
		t.Fatal("asked from a peer that had failed to deliver")
	}
	common.Last.SetBlock(&chain.BlockTreeNode{Height: 1000})

	// All the blocks are late, but the peer cannot get more than it is able to deliver soon
	fakeB2G(1000)
	for i := 0; i < 5; i++ {
		slow = testPeer()
		slow.testSpeed(500e3)
		slow.GetBlockData()
	}
	for _, v := range BlocksToGet {
		v.InProgress = 1
		v.Expected = time.Now().Add(-time.Minute)
	}
	fast = testPeer()
	fast.testSpeed(2 * testAvgBlock) // half a second for each
	syncSpeed.spare = 1e9
	for i := 0; i < 100; i++ {
		fast.GetLateBlocks(time.Now())
	}
	if cnt := len(fast.GetBlockInProgress); cnt != 5 {
		t.Fatal("late blocks asked from one peer:", cnt)
	}

	// Do not bother with a peer that would not make it on time, if there is a much faster one
	fakeB2G(1000)
	common.SyncMaxCacheBytes.Store(1e9)
	syncSpeed.rate, syncSpeed.since = 100, time.Now()
	fast = testPeer()
	fast.updateBestPeer(100*time.Millisecond, time.Now())
	slow = testPeer()
	slow.testSpeed(testAvgBlock / 5) // needs 5 seconds, while we have 6 seconds of blocks
	if !slow.GetBlockData() {
		t.Fatal("block not asked from a slow peer")
	}
	slow = testPeer()
	slow.testSpeed(testAvgBlock / 20) // needs 20 seconds
	if slow.GetBlockData() {
		t.Fatal("block asked from a peer that is too slow")
	}
	syncSpeed.best_at = time.Time{} // the fast one is gone
	if !slow.GetBlockData() {
		t.Fatal("block not asked from the only peer")
	}
	common.SyncMaxCacheBytes.Store(2000 << 20)

	// nothing left except for the blocks in progress
	fakeB2G(2)
	slow = testPeer()
	slow.testSpeed(testAvgBlock)
	slow.GetBlockData()
	if fast = testPeer(); fast.GetBlockData() {
		t.Fatal("block downloaded twice for no reason")
	}
	if time.Until(fast.nextGetData) > time.Second {
		t.Fatal("peer sleeps for too long")
	}
	for _, v := range BlocksToGet {
		v.LastAsked = time.Now().Add(-BlockOverdueAfter - time.Second)
	}
	if !fast.GetBlockData() {
		t.Fatal("overdue blocks not asked from an idle peer")
	}
	common.BlockChainSynchronized.Store(true)
	defer common.BlockChainSynchronized.Store(false)
	if !testPeer().GetBlockData() {
		t.Fatal("when synchronized, a new block shall be asked from more peers at once")
	}
}

// easyChain opens a new chain, with the proof of work that takes no time.
func easyChain(t testing.TB) {
	resetB2G()
	common.BlockChain = chain.NewChainExt(t.TempDir()+"/",
		btc.NewUint256FromString("000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"), false, nil, nil)
	t.Cleanup(common.BlockChain.Close)
	common.BlockChain.Consensus.MaxPOWBits = 0x207fffff
	LastCommitedHeader = common.BlockChain.LastBlock()
	common.Last.SetBlock(LastCommitedHeader)
}

// easyBlock makes a valid block at height 1, with the given coinbase.
func easyBlock(cb *btc.Tx) []byte {
	raw := make([]byte, 80)
	raw[0] = 1
	copy(raw[4:36], common.BlockChain.LastBlock().BlockHash.Hash[:])
	copy(raw[36:68], cb.Hash.Hash[:])
	binary.LittleEndian.PutUint32(raw[68:72], 1300000000)
	binary.LittleEndian.PutUint32(raw[72:76], 0x207fffff)
	for !btc.CheckProofOfWork(btc.NewSha2Hash(raw), 0x207fffff) {
		raw[76]++
	}
	return append(append(raw, 1), cb.SerializeNew()...)
}

func testCoinbase(vout uint32) *btc.Tx {
	tx := &btc.Tx{Version: 1, TxIn: []*btc.TxIn{{ScriptSig: []byte{1, 1}}}}
	tx.TxIn[0].Input.Vout = vout
	tx.TxOut = []*btc.TxOut{{Value: 50e8, Pk_script: []byte{0x51}}}
	tx.SetHash(tx.SerializeNew())
	return tx
}

// TestNetBlockReceived checks receiving the same block from different peers.
func TestNetBlockReceived(t *testing.T) {
	easyChain(t)
	raw := easyBlock(testCoinbase(0xffffffff))
	hash := btc.NewSha2Hash(raw[:80])
	if sta, _ := testPeer().ProcessNewHeader(raw[:80]); sta != PH_STATUS_NEW {
		t.Fatal("header not accepted", sta)
	}

	// a corrupt copy: only its sender is punished
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)-10]++
	bad := testPeer()
	bad.netBlockReceived(&BCmsg{pl: corrupt})
	if !bad.banit || len(NetBlocks) != 0 || BlocksToGet[hash.BIdx()] == nil {
		t.Fatal("corrupt block not handled properly")
	}

	// two peers deliver it at the same time
	c1, c2 := testPeer(), testPeer()
	bl1, bl2 := c1.netBlockPrepare(&BCmsg{pl: raw}, hash), c2.netBlockPrepare(&BCmsg{pl: raw}, hash)
	er1, er2 := common.BlockChain.PostCheckBlock(bl1), common.BlockChain.PostCheckBlock(bl2)
	if b2g, _, _ := c1.netBlockCheckIn(bl1, er1); er1 != nil || b2g == nil || b2g.Block != bl1 {
		t.Fatal("the first copy not accepted", er1)
	}
	if b2g, _, _ := c2.netBlockCheckIn(bl2, er2); er2 != nil || b2g != nil || c2.banit {
		t.Fatal("the second copy shall be ignored", er2)
	}
	if len(BlocksToGet) != 0 || ReceivedBlocks[hash.BIdx()].DownloadCnt != 1 {
		t.Fatal("incorrect state after receiving the block")
	}
}

// TestNetBlockDiscarded checks receiving a block that gets discarded while we check it.
func TestNetBlockDiscarded(t *testing.T) {
	easyChain(t)
	raw := easyBlock(testCoinbase(0)) // the first tx is not a coinbase
	hash := btc.NewSha2Hash(raw[:80])
	c1, c2 := testPeer(), testPeer()
	bl1, bl2 := c1.netBlockPrepare(&BCmsg{pl: raw}, hash), c2.netBlockPrepare(&BCmsg{pl: raw}, hash)
	er1, er2 := common.BlockChain.PostCheckBlock(bl1), common.BlockChain.PostCheckBlock(bl2)
	if er1 == nil || er2 == nil {
		t.Fatal("the block shall be invalid")
	}
	c1.netBlockCheckIn(bl1, er1)
	c2.netBlockCheckIn(bl2, er2) // the block's node is already gone
	if !c1.banit || !c2.banit || !DiscardedBlocks[hash.BIdx()] || len(BlocksToGet) != 0 {
		t.Fatal("invalid block not handled properly")
	}
	if b2g, _, _ := testPeer().netBlockCheckIn(bl1, nil); b2g != nil {
		t.Fatal("discarded block shall not be queued")
	}
}

// testSegwitCoinbase makes a coinbase with the given witness. Unless told not to, it adds
// the commitment that is correct for the witness being a single, zeroed nonce.
func testSegwitCoinbase(commitment bool, witness ...[]byte) *btc.Tx {
	tx := testCoinbase(0xffffffff)
	if commitment {
		h := btc.Sha2Sum(make([]byte, 64))
		tx.TxOut = append(tx.TxOut, &btc.TxOut{Pk_script: append([]byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}, h[:]...)})
	}
	if len(witness) > 0 {
		tx.SegWit = [][][]byte{witness}
	}
	tx.SetHash(tx.SerializeNew())
	return tx
}

// TestAlteredWitness checks that a peer cannot make us give up on a valid block, by
// sending it with altered witness data (which are not covered by the block's hash).
func TestAlteredWitness(t *testing.T) {
	// corrupt compact blocks are stored in the current folder
	cwd, _ := os.Getwd()
	defer os.Chdir(cwd)
	if er := os.Chdir(t.TempDir()); er != nil {
		t.Fatal(er)
	}
	nonce := make([]byte, 32)
	for _, tc := range []struct {
		name      string
		good, bad *btc.Tx
	}{
		{"commitment mismatch", testSegwitCoinbase(true, nonce), testSegwitCoinbase(true, append([]byte{1}, nonce[1:]...))},
		{"nonce size", testSegwitCoinbase(true, nonce), testSegwitCoinbase(true, nonce[1:])},
		{"unexpected witness", testSegwitCoinbase(false), testSegwitCoinbase(false, nonce)},
		{"too heavy", testSegwitCoinbase(true, nonce), testSegwitCoinbase(true, make([]byte, btc.MAX_BLOCK_WEIGHT))},
	} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, "/compact=", compact), func(t *testing.T) {
				easyChain(t)
				common.BlockChain.Consensus.Enforce_SEGWIT = 1
				good, bad := easyBlock(tc.good), easyBlock(tc.bad)
				hash := btc.NewSha2Hash(good[:80])
				if !hash.Equal(btc.NewSha2Hash(bad[:80])) {
					t.Fatal("altered witness shall not change the block's hash")
				}
				c := testPeer()
				if compact {
					c.Node.SendCmpctVer = 2
					pl := append(append([]byte(nil), bad[:80]...), make([]byte, 8)...)
					pl = append(pl, 0, 1, 0) // no short IDs, one prefilled tx: the coinbase
					c.ProcessCmpctBlock(&BCmsg{pl: append(pl, bad[81:]...)})
				} else {
					c.netBlockReceived(&BCmsg{pl: bad})
					if !c.banit {
						t.Error("sender of the altered block not banned")
					}
				}
				if _, ok := DiscardedBlocks[hash.BIdx()]; ok || BlocksToGet[hash.BIdx()] == nil {
					t.Fatal("valid block discarded")
				}
				c = testPeer()
				c.netBlockReceived(&BCmsg{pl: good})
				if c.banit || ReceivedBlocks[hash.BIdx()] == nil {
					t.Fatal("valid block not accepted")
				}
				<-NetBlocks
			})
		}
	}
}

// TestWronglyMined checks that a block being invalid for real gets discarded,
// also when it has a proper witness commitment.
func TestWronglyMined(t *testing.T) {
	easyChain(t)
	common.BlockChain.Consensus.Enforce_SEGWIT = 1
	cb := testSegwitCoinbase(true, make([]byte, 32))
	cb.TxOut[0].Value = btc.MAX_MONEY + 1
	cb.SetHash(cb.SerializeNew())
	raw := easyBlock(cb)
	testPeer().netBlockReceived(&BCmsg{pl: raw})
	if !DiscardedBlocks[btc.NewSha2Hash(raw[:80]).BIdx()] || len(BlocksToGet) != 0 {
		t.Fatal("invalid block not discarded")
	}
}

// easyHeaders makes cnt headers on top of the genesis block; salt makes them unique.
func easyHeaders(cnt, salt uint32) (res [][]byte) {
	parent := common.BlockChain.LastBlock().BlockHash
	for i := uint32(1); i <= cnt; i++ {
		raw := make([]byte, 80)
		raw[0] = 1
		copy(raw[4:36], parent.Hash[:])
		binary.LittleEndian.PutUint32(raw[36:40], salt)
		binary.LittleEndian.PutUint32(raw[68:72], 1300000000+600*i)
		binary.LittleEndian.PutUint32(raw[72:76], 0x207fffff)
		for !btc.CheckProofOfWork(btc.NewSha2Hash(raw), 0x207fffff) {
			raw[76]++
		}
		res = append(res, raw)
		parent = btc.NewSha2Hash(raw)
	}
	return
}

// TestHeaderAfterDiscard checks that after discarding an invalid branch, we fetch the other one.
func TestHeaderAfterDiscard(t *testing.T) {
	easyChain(t)
	bad, good := easyHeaders(5, 1), easyHeaders(4, 2)
	c := testPeer()
	for _, h := range append(append([][]byte{}, bad...), good...) {
		if sta, _ := c.ProcessNewHeader(h); sta != PH_STATUS_NEW {
			t.Fatal("header not accepted", sta)
		}
	}
	DiscardBlock(BlocksToGet[btc.NewSha2Hash(bad[0]).BIdx()].BlockTreeNode, true)
	if !LastCommitedHeader.BlockHash.Equal(btc.NewSha2Hash(good[3])) {
		t.Fatal("LastCommitedHeader not at the end of the other branch, but at", LastCommitedHeader.Height)
	}
	if !c.GetBlockData() {
		t.Fatal("no blocks requested")
	}
}

// TestTrustedAfterHeaders checks that the blocks below the last trusted one get trusted,
// even though their headers were received first. Their witness still must be verified.
func TestTrustedAfterHeaders(t *testing.T) {
	easyChain(t)
	common.BlockChain.Consensus.Enforce_SEGWIT = 1
	raw := easyBlock(testSegwitCoinbase(true, append([]byte{1}, make([]byte, 31)...)))
	hash := btc.NewSha2Hash(raw[:80])
	c := testPeer()
	c.ProcessNewHeader(raw[:80])
	b2g := BlocksToGet[hash.BIdx()]
	b2g.BlockTreeNode.Trusted.Set() // this is what finding LastTrustedBlock does

	bl := c.netBlockPrepare(&BCmsg{pl: raw}, hash)
	if !bl.Trusted.Get() {
		t.Fatal("block not trusted")
	}
	if er := common.BlockChain.PostCheckBlock(bl); er == nil {
		t.Fatal("altered witness of a trusted block not detected")
	}

	NeverTrustBlocks = true
	defer func() { NeverTrustBlocks = false }()
	if c.netBlockPrepare(&BCmsg{pl: raw}, hash).Trusted.Get() {
		t.Fatal("block trusted despite of NeverTrustBlocks")
	}
}

// TestLimitedPeer checks that we do not ask pruned peers for the old blocks.
func TestLimitedPeer(t *testing.T) {
	fakeB2G(1000)
	c := testPeer()
	c.Node.Services = btc.SERVICE_NETWORK_LIMITED
	c.Node.Height = 2000
	if !c.GetBlockData() {
		t.Fatal("nothing requested")
	}
	for idx := range c.GetBlockInProgress {
		if h := BlocksToGet[idx].BlockTreeNode.Height; h < 2000-LIMITED_PEER_BLOCKS {
			t.Fatal("old block requested from a pruned peer", h)
		}
	}
}

// TestCacheWindow checks that the size of the cached blocks limits how far we go.
func TestCacheWindow(t *testing.T) {
	fakeB2G(5000)
	defer func() {
		clear(CachedBlocksIdx)
		CachedBlocksBytes.Store(0)
	}()
	common.AverageBlockSize.Store(1000) // the processed blocks were small...
	common.SyncMaxCacheBytes.Store(300 * 1000e3)
	for h := uint32(1001); h <= 1300; h++ { // ... but those in the cache are big
		CachedBlocksAdd(&BlockRcvd{BlockTreeNode: &chain.BlockTreeNode{Height: h}, Size: 1000e3})
		DelB2G(IndexToBlocksToGet[h][0])
	}
	if testPeer().GetBlockData() {
		t.Fatal("block requested with the cache being full")
	}
	common.SyncMaxCacheBytes.Store(301 * 1000e3)
	if c := testPeer(); !c.GetBlockData() || len(c.GetBlockInProgress) != 1 {
		t.Fatal("one more block was expected to be requested")
	}
}

func TestCacheCounters(t *testing.T) {
	Fetch.CacheEmpty, Fetch.CacheStuck = 0, 0
	for len(NetBlocks) > 0 {
		<-NetBlocks
	}
	clear(CachedBlocksIdx)
	CacheEmptyStart()
	CacheEmptyStart() // it shall be counted only once
	CacheEmptyEnd()
	rec := &BlockRcvd{BlockTreeNode: &chain.BlockTreeNode{Height: 5}}
	CachedBlocksAdd(rec)
	CacheEmptyStart()
	CacheEmptyEnd()
	CachedBlocksDel(rec)
	if Fetch.CacheEmpty != 1 || Fetch.CacheStuck != 1 || !Fetch.LastCacheEmpty.IsZero() {
		t.Fatal("wrong counters", Fetch.CacheEmpty, Fetch.CacheStuck)
	}
}

// TestPackBlock checks that unpacking gives the same block, also if it has segwit transactions.
func TestPackBlock(t *testing.T) {
	txs := []*btc.Tx{testSegwitCoinbase(true, make([]byte, 32)), testCoinbase(1), testSegwitCoinbase(false, []byte{1, 2}, []byte{3})}
	raw := append(make([]byte, 80), byte(len(txs)))
	for _, tx := range txs {
		raw = append(raw, tx.SerializeNew()...)
	}
	bl, er := btc.NewBlock(raw)
	if er != nil {
		t.Fatal(er)
	}
	if er = bl.BuildTxList(); er != nil {
		t.Fatal(er)
	}
	bl.BlockExtraInfo = btc.BlockExtraInfo{VerifyFlags: 123, Height: 456}
	if got := PackBlock(bl).Unpack(); !reflect.DeepEqual(got, bl) {
		t.Fatalf("different block after unpacking\n%+v\n%+v", got, bl)
	}
}

// TestPackReceived checks that only the blocks that will wait in the cache get packed.
func TestPackReceived(t *testing.T) {
	easyChain(t)
	for len(NetBlocks) > 0 {
		<-NetBlocks
	}
	var raws [][]byte
	c := testPeer()
	parent := common.BlockChain.LastBlock().BlockHash
	for i := 0; i < 40; i++ {
		cb := testCoinbase(0xffffffff)
		cb.TxOut[0].Pk_script = make([]byte, 20e3)
		cb.SetHash(cb.SerializeNew())
		raw := easyBlock(cb)
		copy(raw[4:36], parent.Hash[:])
		binary.LittleEndian.PutUint32(raw[68:72], uint32(1300000000+600*i))
		for !btc.CheckProofOfWork(btc.NewSha2Hash(raw[:80]), 0x207fffff) {
			raw[76]++
		}
		if sta, _ := c.ProcessNewHeader(raw[:80]); sta != PH_STATUS_NEW {
			t.Fatal("header not accepted", sta)
		}
		parent = btc.NewSha2Hash(raw[:80])
		raws = append(raws, raw)
	}
	for _, x := range []struct {
		height int
		packed bool
	}{{PreloadBlocks, false}, {PreloadBlocks + 1, true}, {20, true}, {35, false}} {
		c.netBlockReceived(&BCmsg{pl: raws[x.height-1]})
		if len(NetBlocks) != 1 {
			t.Fatal("block not queued", x.height)
		}
		rec := <-NetBlocks
		if (rec.Packed != nil) != x.packed || (rec.Block == nil) != x.packed || rec.Size != len(raws[x.height-1]) {
			t.Fatal("block", x.height, "packed:", rec.Packed != nil, "size:", rec.Size)
		}
		if x.packed {
			if bl := rec.Packed.Unpack(); bl.Height != uint32(x.height) || !bytes.Equal(bl.Raw, raws[x.height-1]) {
				t.Fatal("wrong data in the packed block", x.height)
			}
		}
	}
}

func TestBlocksReady(t *testing.T) {
	clear(CachedBlocksIdx)
	for _, x := range []struct{ lowest, height, ready uint32 }{
		{0, 981180, 0}, // all synced
		{1000, 900, 99},
		{901, 900, 0},
		{900, 900, 0}, // the block has just been accepted
	} {
		LowestIndexToBlocksToGet.Store(x.lowest)
		if got := BlocksReady(x.height); got != x.ready {
			t.Error("lowest", x.lowest, "height", x.height, "ready", got)
		}
	}
	LowestIndexToBlocksToGet.Store(0)
	rec := &BlockRcvd{BlockTreeNode: &chain.BlockTreeNode{Height: 901}}
	CachedBlocksAdd(rec) // the last block is waiting in the cache
	if got := BlocksReady(900); got != 1 {
		t.Error("ready", got, "with one block in the cache")
	}
	CachedBlocksDel(rec)
}

// TestDropSlowPeer checks which peers get replaced when the blocks are not coming fast enough.
func TestDropSlowPeer(t *testing.T) {
	old_cons, old_cnt := OpenCons, OutConsActive
	defer func() {
		OpenCons, OutConsActive = old_cons, old_cnt
	}()
	now := time.Now()
	add := func(blocks int, online time.Duration) *OneConnection {
		c := testPeer()
		c.X.VersionReceived = true
		c.X.ConnectedAt = now.Add(-online)
		c.X.BlockDowloadTime = time.Second
		for i := 0; i < blocks; i++ {
			c.blocksreceived = append(c.blocksreceived, now)
		}
		OpenCons[uint64(len(OpenCons))] = c
		return c
	}

	OpenCons = make(map[uint64]*OneConnection)
	OutConsActive = common.Get(&common.CFG.Net.MaxOutCons)
	add(100, time.Hour)
	add(60, time.Hour)
	fresh := add(0, 30*time.Second)
	slow := add(10, 90*time.Second)
	if !drop_worst_peer(true) || !slow.drop || fresh.drop {
		t.Fatal("the slow peer shall be dropped, but not the one that has just connected")
	}
	if drop_worst_peer(true) {
		t.Fatal("no other peer is slow enough")
	}

	OpenCons = make(map[uint64]*OneConnection)
	add(0, time.Hour)
	add(0, time.Hour)
	if drop_worst_peer(true) {
		t.Fatal("dropped a peer, when nobody was sending blocks")
	}
}
