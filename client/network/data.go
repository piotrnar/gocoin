package network

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
)

func (c *OneConnection) ProcessGetData(pl []byte) {
	//fmt.Println(c.PeerAddr.Ip(), "getdata")
	b := bytes.NewReader(pl)
	cnt, e := btc.ReadVLen(b)
	if e != nil {
		fmt.Println("ProcessGetData:", e.Error(), c.PeerAddr.Ip())
		return
	}

	if b.Len() != int(cnt)*36 {
		fmt.Println(c.ConnID, "Inconsistent getdata message:", b.Len(), "!=", cnt*36)
		c.DoS("GetDataLenERR")
		return
	}

	if c.unfinished_getdata != nil {
		//fmt.Println(c.ConnID, "appending pending getdata with", cnt, "more invs")
		if c.unfinished_getdata.Len()+b.Len() > 36*50000 {
			c.DoS("GetDataTooBigA")
		} else {
			io.Copy(c.unfinished_getdata, b)
			common.CountSafe("GetDataPauseExt")
		}
		return
	}
	c.processGetData(b)
}

func (c *OneConnection) processGetData(b *bytes.Reader) {
	var typ uint32
	var h [36]byte
	var notfound []byte // the txs that we were asked for, but do not have
	defer func() {
		if cnt := len(notfound) / 36; cnt > 0 {
			var b [9]byte
			c.SendRawMsg("notfound", append(b[:btc.PutVlen(b[:], cnt)], notfound...), false)
			common.CountSafeAdd("GetdataTxNotFound", uint64(cnt))
		}
	}()
	for b.Len() > 0 {
		if c.SendingPaused() {
			// note that this function should not be called when c.unfinished_getdata is not nil
			c.unfinished_getdata = new(bytes.Buffer)
			//fmt.Println(c.ConnID, "postpone getdata for", b.Len()/36, "invs")
			io.Copy(c.unfinished_getdata, b)
			common.CountSafe("GetDataPaused")
			break
		}

		b.Read(h[:])

		typ = binary.LittleEndian.Uint32(h[:4])
		c.Mutex.Lock()
		c.InvStore(typ, h[4:36])
		c.Mutex.Unlock()

		if typ == MSG_WITNESS_BLOCK { // Note: MSG_BLOCK is not longer supported
			common.CountSafe("GetdataBlockSw")
			hash := btc.NewUint256(h[4:])
			crec, trusted, er := common.BlockChain.Blocks.BlockGetExt(hash)
			if er == nil {
				bl := crec.Data
				c.SendRawMsg("block", bl, c.X.AuthAckGot && trusted)
			} else {
				//fmt.Println("BlockGetExt-2 failed for", hash.String(), er.Error())
				//notfound = append(notfound, h[:]...)
			}
		} else if typ == MSG_WITNESS_TX { // Note: MSG_TX is no longer supported
			common.CountSafe("GetdataTxSw")
			// ransaction
			txpool.TxMutex.Lock()
			if tx, ok := txpool.TransactionsToSend[btc.NewUint256(h[4:]).BIdx()]; ok && tx.Blocked == 0 {
				tx.SentCnt++
				tx.Lastsent = time.Now()
				txpool.TxMutex.Unlock()
				c.SendRawMsg("tx", tx.Raw, c.X.AuthAckGot)
			} else {
				txpool.TxMutex.Unlock()
				notfound = append(notfound, h[:]...)
			}
		} else if typ == MSG_CMPCT_BLOCK {
			common.CountSafe("GetdataCmpctBlk")
			if !c.SendCmpctBlk(btc.NewUint256(h[4:])) {
				fmt.Println(c.ConnID, c.PeerAddr.Ip(), c.Node.Agent, "asked for CmpctBlk we don't have", btc.NewUint256(h[4:]).String())
				if c.Misbehave("GetCmpctBlk", 100) {
					break
				}
			}
		} else {
			common.CountSafe("GetdataTypeInvalid")
			if typ == MSG_TX {
				notfound = append(notfound, h[:]...) // we only serve txs with the witness data
			}
		}
	}
}

// netBlockReceived is called from a net conn thread.
func (c *OneConnection) netBlockReceived(cmd *BCmsg) {
	b := cmd.pl
	if len(b) < 100 {
		c.DoS("ShortBlock")
		return
	}

	hash := btc.NewSha2Hash(b[:80])
	//fmt.Println("got block data", hash.String())

	c.Mutex.Lock()
	if _, ok := c.GetBlockInProgress[hash.BIdx()]; ok {
		c.blockDataGot(len(b), time.Now())
	}
	c.Mutex.Unlock()

	bl := c.netBlockPrepare(cmd, hash)
	if bl == nil {
		return
	}

	// This takes a while, so never do it with MutexRcv locked
	er := common.BlockChain.PostCheckBlock(bl)

	b2g, orb, pack := c.netBlockCheckIn(bl, er)
	if b2g == nil {
		return
	}

	newbl := &BlockRcvd{Conn: c, Block: b2g.Block, BlockTreeNode: b2g.BlockTreeNode,
		OneReceivedBlock: orb, Size: len(b2g.Block.Raw)}
	if pack {
		newbl.Packed = PackBlock(b2g.Block)
		newbl.Block = nil
		b2g.Block = nil
	}
	queueNewBlock(newbl)
}

// PackedBlock holds a block without its parsed transactions, which would take more
// than twice as much memory as the raw data.
type PackedBlock struct {
	raw    []byte
	hashes []byte // the transactions' hashes, so we do not need to calculate them again
	btc.BlockExtraInfo
}

func PackBlock(bl *btc.Block) *PackedBlock {
	hashes := make([]byte, 0, 64*len(bl.Txs))
	for _, tx := range bl.Txs {
		hashes = append(hashes, tx.WTxID().Hash[:]...)
		if tx.SegWit != nil { // if segwit was nil, the previous append already did this hash
			hashes = append(hashes, tx.Hash.Hash[:]...)
		}
	}
	return &PackedBlock{raw: bl.Raw, hashes: hashes, BlockExtraInfo: bl.BlockExtraInfo}
}

// Unpack re-creates the block. Since it had been parsed before, it cannot fail.
func (p *PackedBlock) Unpack() *btc.Block {
	bl, e := btc.NewBlock(p.raw)
	if e == nil {
		e = bl.BuildTxListExt(false) // do not calculate the hashes
	}
	if e != nil {
		panic(e.Error())
	}
	hashes := p.hashes
	for _, tx := range bl.Txs {
		hashes = hashes[copy(tx.WTxID().Hash[:], hashes):]
		if tx.SegWit != nil {
			hashes = hashes[copy(tx.Hash.Hash[:], hashes):]
		}
	}
	bl.BlockExtraInfo = p.BlockExtraInfo
	return bl
}

// netBlockPrepare finds out whether we want the received block.
// If so, it returns a new object with the block's data, ready for PostCheckBlock().
// The object is not shared with the other threads, so it can be used without MutexRcv.
func (c *OneConnection) netBlockPrepare(cmd *BCmsg, hash *btc.Uint256) (bl *btc.Block) {
	b := cmd.pl
	idx := hash.BIdx()

	MutexRcv.Lock()
	defer MutexRcv.Unlock()

	if c.blockAlreadyReceived(idx, len(b)) {
		return
	}

	b2g := BlocksToGet[idx]
	if b2g == nil {
		//fmt.Println("Block", hash.String(), " from", conn.PeerAddr.Ip(), conn.Node.Agent, " was not expected")

		var sta int
		sta, b2g = c.ProcessNewHeader(b[:80])
		if b2g == nil {
			if sta == PH_STATUS_FATAL {
				fmt.Println("Unrequested Block: FAIL - Ban", c.PeerAddr.Ip(), c.Node.Agent)
				c.DoS("BadUnreqBlock")
			} else {
				common.CountSafe("ErrUnreqBlock")
			}
			//conn.Disconnect()
			return
		}
		if sta == PH_STATUS_NEW {
			b2g.SendInvs = true
		}
		//fmt.Println(c.ConnID, " - taking this new block")
		common.CountSafe("UnxpectedBlockNEW")
	}

	//fmt.Println("block", b2g.BlockTreeNode.Height," len", len(b), " got from", conn.PeerAddr.Ip(), b2g.InProgress)

	bl, _ = btc.NewBlockX(b, hash) // if it returned an error, PostCheckBlock() will fail as well
	bl.Height = b2g.Block.Height
	bl.MedianPastTime = b2g.Block.MedianPastTime
	// b2g.Block does not know if it became trusted after we had received its header
	bl.Trusted.Store(b2g.BlockTreeNode.Trusted.Get() && !NeverTrustBlocks)
	if cmd.trusted {
		bl.Trusted.Set()
		common.CountSafe("TrustedMsg-Block")
	}
	return
}

// blockAlreadyReceived returns true (and does the bookkeeping) if we have this block already.
// Make sure to call it with MutexRcv locked.
func (c *OneConnection) blockAlreadyReceived(idx btc.BIDX, size int) bool {
	rb, got := ReceivedBlocks[idx]
	if got {
		rb.DownloadCnt++
		Fetch.BlockBytesWasted += uint64(size)
		Fetch.BlockSameRcvd++
		c.Mutex.Lock()
		delete(c.GetBlockInProgress, idx)
		c.Mutex.Unlock()
	}
	return got
}

// netBlockCheckIn takes the block that went through PostCheckBlock(), which returned er.
// It returns nil b2g, if the block is not to be queued.
// MutexRcv is released with defer, because the block's data comes from the peer and
// Run() recovers from panics - MutexRcv left locked would hang the entire node.
func (c *OneConnection) netBlockCheckIn(bl *btc.Block, er error) (b2g *OneBlockToGet, orb *OneReceivedBlock, pack bool) {
	hash := bl.Hash
	idx := hash.BIdx()

	MutexRcv.Lock()
	defer MutexRcv.Unlock()

	// MutexRcv was not locked while we were checking the block, so things may have changed
	b2g = BlocksToGet[idx]

	if er != nil {
		fmt.Println("Corrupt block", hash.String(), bl.Height)
		fmt.Println(" ... received from", c.PeerAddr.Ip(), er.Error())
		//ioutil.WriteFile(hash.String()+"-"+conn.PeerAddr.Ip()+".bin", b, 0700)
		c.DoS("BadBlock")

		// We don't need to remove from conn.GetBlockInProgress as we're disconnecting
		// ... decreasing of b2g.InProgress will also be done then.

		if common.BlockChain.DataAuthentic(bl) {
			fmt.Println(" <- It was a wrongly mined one - give it up")
			if b2g != nil { // otherwise it is already discarded (or received from another peer)
				DiscardBranch(b2g.BlockTreeNode)
			}
		} else {
			// We just recived a corrupt copy from the peer. We will ask another peer for it.
			fmt.Println(" <- Merkle Root or witness not matching - discard the data:", len(bl.Txs), bl.TxCount,
				bl.TxOffset, bl.BlockWeight, bl.TotalInputs)
		}

		return nil, nil, false
	}

	if c.blockAlreadyReceived(idx, len(bl.Raw)) {
		return nil, nil, false // another peer was faster
	}

	if b2g == nil {
		// discarded in the meantime
		common.CountSafe("BlockRcvdDiscarded")
		c.Mutex.Lock()
		delete(c.GetBlockInProgress, idx)
		c.Mutex.Unlock()
		return nil, nil, false
	}
	b2g.Block = bl

	orb = &OneReceivedBlock{TmStart: b2g.Started, TmPreproc: b2g.TmPreproc,
		TmDownload: c.LastMsgTime, FromConID: c.ConnID, DoInvs: b2g.SendInvs}

	c.Mutex.Lock()
	bip := c.GetBlockInProgress[idx]
	if bip == nil {
		//fmt.Println(conn.ConnID, "received unrequested block", hash.String())
		common.CountSafe("UnreqBlockRcvd")
		c.cntInc("NewBlock!")
		orb.TxMissing = -2
	} else {
		took := time.Since(bip.start)
		c.X.BlockDowloadTime = took
		c.updateGetDataWindow(len(bl.Raw), took)
		if avgBlockDlTime == 0 {
			avgBlockDlTime = took
		} else {
			avgBlockDlTime += (took - avgBlockDlTime) / 32
		}
		delete(c.GetBlockInProgress, idx)
		c.cntInc("NewBlock")
		orb.TxMissing = -1
	}
	c.blocksreceived = append(c.blocksreceived, time.Now())
	c.Mutex.Unlock()

	ReceivedBlocks[idx] = orb
	DelB2G(idx) //remove it from BlocksToGet if no more pending downloads

	// we can afford downloading 2% of the data twice - more only makes it worse, if we are limited by the bandwidth
	syncSpeed.spare = min(syncSpeed.spare+len(bl.Raw)/50, MAX_GETDATA_FORWARD_FAST)

	pack = len(BlocksToGet) > 10 && len(b2g.Block.Raw) > 16*1024 &&
		LastCommitedHeader.Height > b2g.BlockTreeNode.Height+10 &&
		b2g.BlockTreeNode.Height > common.Last.BlockHeight()+PreloadBlocks // no point if we need it right away
	return
}

func queueNewBlock(newbl *BlockRcvd) {
	// TODO: try to figure out a more elegant solution/condition here:
	if int(newbl.BlockTreeNode.Height)-int(common.BlockChain.LastBlock().Height) < cap(NetBlocks)/2 {
		NetBlocks <- newbl
		common.CountSafe("NetBlock-Queued")
	} else {
		CachedBlocksAdd(newbl)
		common.CountSafe("NetBlock-CachedA")
	}
}

// parseLocatorsPayload parses the payload of "getblocks" or "getheaders" messages.
// It reads Version and VLen followed by the number of locators.
// Return zero-ed stop_hash is not present in the payload.
func parseLocatorsPayload(pl []byte) (h2get []*btc.Uint256, hashstop *btc.Uint256, er error) {
	var cnt uint64
	var ver uint32

	b := bytes.NewReader(pl)

	// version
	if er = binary.Read(b, binary.LittleEndian, &ver); er != nil {
		return
	}

	// hash count
	if cnt, er = btc.ReadVLen(b); er != nil {
		return
	}
	if cnt > MAX_LOCATOR_SZ {
		fmt.Println("parseLocatorsPayload: limit allocator size form", cnt, "to", MAX_LOCATOR_SZ)
		cnt = MAX_LOCATOR_SZ
	}

	// block locator hashes
	if cnt > 0 {
		if b.Len() < int(cnt)*32 {
			fmt.Println("parseLocatorsPayload: message too short", b.Len(), int(cnt)*32)
			er = errors.New("parseLocatorsPayload: message too short")
			return
		}
		h2get = make([]*btc.Uint256, cnt)
		for i := 0; i < int(cnt); i++ {
			h2get[i] = new(btc.Uint256)
			if _, er = b.Read(h2get[i].Hash[:]); er != nil {
				return
			}
		}
	}

	// hash_stop
	hashstop = new(btc.Uint256)
	b.Read(hashstop.Hash[:]) // if not there, don't make a big deal about it

	return
}

var Fetc struct {
	HeightA uint64
	HeightB uint64
	HeightC uint64
	HeightD uint64
	B2G     uint64
	C       []uint32
}

var Fetch struct {
	LastCacheEmpty     time.Time
	WastedCacheEmpty   time.Duration
	NoBlocksToGet      uint64
	HasBlocksExpired   uint64
	MaxCountInProgress uint64
	MaxBytesInProgress uint64
	NoWitness          uint64
	Nothing            uint64
	BlksCntMax         []uint32
	ReachEndOfLoop     uint64
	ReachMaxCnt        uint64
	ReachMaxData       uint64

	BlockBytesWasted uint64
	BlockSameRcvd    uint64

	CacheEmpty uint64

	// As above, but when we have some further blocks and only the next one is missing
	WastedCacheStuck time.Duration
	CacheStuck       uint64
	lastStuck        bool // whether LastCacheEmpty is about CacheStuck
}

// CacheEmptyStart is called from the main thread, when it has no block to process.
func CacheEmptyStart() {
	if !Fetch.LastCacheEmpty.IsZero() {
		return
	}
	Fetch.LastCacheEmpty = time.Now()
	if Fetch.lastStuck = CachedBlocksLen() > 0 || len(NetBlocks) > 0; Fetch.lastStuck {
		Fetch.CacheStuck++
	} else {
		Fetch.CacheEmpty++
	}
}

// CacheEmptyEnd is called from the main thread, when it gets a block to process.
func CacheEmptyEnd() {
	if Fetch.LastCacheEmpty.IsZero() {
		return
	}
	if took := time.Since(Fetch.LastCacheEmpty); Fetch.lastStuck {
		Fetch.WastedCacheStuck += took
	} else {
		Fetch.WastedCacheEmpty += took
	}
	Fetch.LastCacheEmpty = time.Time{}
}

func resize_fetch_arrays(mbatonce int) {
	if mbatonce > len(Fetc.C) {
		add_cnt := mbatonce - len(Fetc.C)
		Fetc.C = append(Fetc.C, make([]uint32, add_cnt)...)
		Fetch.BlksCntMax = append(Fetch.BlksCntMax, make([]uint32, add_cnt)...)
	}
}

// blockDataGot updates the peer's speed, after we have received a block from it.
// Make sure to call it with c.Mutex locked.
func (c *OneConnection) blockDataGot(size int, now time.Time) {
	c.blockDlBytes += size
	c.blockDlTime += now.Sub(c.blockDlFrom)
	c.blockDlFrom = now
	if c.blockDlTime > 10*time.Second { // the older the data, the less it counts
		c.blockDlBytes /= 2
		c.blockDlTime /= 2
	}
}

// updateGetDataWindow adjusts how much block data we want to have in progress for this
// peer. During the chain sync, the faster it delivers the blocks, the more we ask for.
func (c *OneConnection) updateGetDataWindow(size int, took time.Duration) {
	if !doingChainSync() {
		c.getDataWindow = MAX_GETDATA_FORWARD
		return
	}
	if took < time.Second {
		c.getDataWindow += size
	} else if took > 3*time.Second {
		c.getDataWindow -= size
	}
	// all the peers together shall not take more than half of the cache
	max_window := common.SyncMaxCacheBytes.Get() / (2 * int(max(1, common.Get(&common.CFG.Net.MaxOutCons))))
	c.getDataWindow = max(MAX_GETDATA_FORWARD, min(c.getDataWindow, max_window, MAX_GETDATA_FORWARD_FAST))
}

// nextBlockTime returns how long it should take to get one more block from this peer,
// or zero if we do not know it yet.
// Make sure to call it with c.Mutex locked.
func (c *OneConnection) nextBlockTime(now time.Time) (res time.Duration) {
	if c.blockDlBytes <= 0 || c.blockDlTime <= 0 {
		return
	}
	one_block := time.Duration(float64(common.AverageBlockSize.Get()) * float64(c.blockDlTime) / float64(c.blockDlBytes))
	res = time.Duration(len(c.GetBlockInProgress)+1) * one_block
	if len(c.GetBlockInProgress) > 0 {
		res += max(0, now.Sub(c.blockDlFrom)-one_block) // it has slowed down
	}
	return
}

// askForBlock adds the block to the "getdata" message that is about to be sent to the peer.
// Make sure to call it with MutexRcv locked.
func (c *OneConnection) askForBlock(b2g *OneBlockToGet, invs *bytes.Buffer, now time.Time) (in_progress int) {
	binary.Write(invs, binary.LittleEndian, MSG_WITNESS_BLOCK)
	invs.Write(b2g.BlockHash.Hash[:])
	b2g.InProgress++
	b2g.LastAsked = now

	c.Mutex.Lock()
	took := c.nextBlockTime(now)
	if took == 0 {
		took = max(2*time.Second, avgBlockDlTime)
	}
	b2g.Expected = now.Add(took)
	if len(c.GetBlockInProgress) == 0 {
		c.blockDlFrom = now
	}
	c.GetBlockInProgress[b2g.BlockHash.BIdx()] =
		&oneBlockDl{hash: b2g.BlockHash, start: now, SentAtPingCnt: c.X.PingSentCnt}
	in_progress = len(c.GetBlockInProgress)
	c.Mutex.Unlock()
	return
}

func (c *OneConnection) sendGetBlocks(cnt uint64, invs *bytes.Buffer) {
	bu := new(bytes.Buffer)
	btc.WriteVlen(bu, cnt)
	c.SendRawMsg("getdata", append(bu.Bytes(), invs.Bytes()...), false)
}

// syncSpeed tells how fast the blocks are being processed. It is protected by MutexRcv.
var syncSpeed struct {
	since  time.Time
	height uint32
	rate   float64 // blocks per second

	// how many more bytes we can afford downloading twice, not to be late
	spare int

	// the peer that would deliver one more block the soonest
	best_peer *OneConnection
	best_time time.Duration
	best_at   time.Time
}

// blockNeededIn estimates how much time is left until we get to the block at the given height.
// Make sure to call it with MutexRcv locked.
func blockNeededIn(height, last_height uint32) time.Duration {
	if height <= last_height+1 {
		return 0
	}
	return time.Duration(float64(height-last_height-1) / max(1, syncSpeed.rate) * float64(time.Second))
}

// updateBestPeer returns how long it takes for the best peer to deliver one more block.
// Make sure to call it with MutexRcv locked.
func (c *OneConnection) updateBestPeer(took time.Duration, now time.Time) time.Duration {
	if c == syncSpeed.best_peer || took <= syncSpeed.best_time || now.Sub(syncSpeed.best_at) > 3*PeerTickPeriod {
		syncSpeed.best_peer, syncSpeed.best_time, syncSpeed.best_at = c, took, now
	}
	return syncSpeed.best_time
}

func updateSyncSpeed(height uint32, now time.Time) {
	took := now.Sub(syncSpeed.since)
	if took < time.Second {
		return
	}
	if !syncSpeed.since.IsZero() && height >= syncSpeed.height {
		rate := float64(height-syncSpeed.height) / took.Seconds()
		// go down slowly, as it may be just waiting for a block
		syncSpeed.rate = max(rate, 0.9*syncSpeed.rate+0.1*rate)
	}
	syncSpeed.since, syncSpeed.height = now, height
}

// GetLateBlocks asks the peer for the blocks that we are going to need soon, but which will
// not make it on time from the peers that have been asked for them - if this one is faster.
// A single missing block holds up all the others.
func (c *OneConnection) GetLateBlocks(now time.Time) {
	MutexRcv.Lock()
	defer MutexRcv.Unlock()

	last_height := common.Last.BlockHeight()
	updateSyncSpeed(last_height, now)

	lowest_height := LowestIndexToBlocksToGet.Load()
	if lowest_height == 0 || len(BlocksToGet) == 0 {
		return
	}

	c.Mutex.Lock()
	in_progress := len(c.GetBlockInProgress)
	took := c.nextBlockTime(now)
	// a busy peer would not deliver it soon, and it would only delay the other blocks
	max_took := 2500 * time.Millisecond
	not_now := took == 0 || took > max_took || c.X.BlocksExpired > 0
	if in_progress > 0 && c.blockDlTime > 0 && now.Sub(c.blockDlFrom) > max(PeerStalledAfter, took/time.Duration(in_progress+1)) {
		// It has stopped sending, so let the others know that its blocks are going to be late
		for idx := range c.GetBlockInProgress {
			if v := BlocksToGet[idx]; v != nil && v.InProgress == 1 {
				v.Expected = now.Add(max(took, v.Expected.Sub(now)))
			}
		}
		not_now = true
	}
	c.Mutex.Unlock()
	if not_now {
		return
	}
	if took > c.updateBestPeer(took, now)*3/2+100*time.Millisecond {
		return // leave it for the faster ones
	}
	one_block := took / time.Duration(in_progress+1)
	look_ahead := took + took/2 + 500*time.Millisecond
	avg_block_size := common.AverageBlockSize.Get()

	if (c.Node.Services&btc.SERVICE_NETWORK) == 0 && c.Node.Height > LIMITED_PEER_BLOCKS {
		lowest_height = max(lowest_height, c.Node.Height-LIMITED_PEER_BLOCKS)
	}
	max_height := min(c.Node.Height, LastCommitedHeader.Height, last_height+MAX_BLOCKS_FORWARD_CNT)
	max_blocks_at_once := max(1, common.Get(&common.CFG.Net.MaxBlockAtOnce))

	var cnt uint64
	invs := new(bytes.Buffer)
	for bh := lowest_height; bh <= max_height; bh++ {
		needed_in := blockNeededIn(bh, last_height)
		if needed_in > look_ahead {
			break // there is still time to ask for it later
		}
		is_next := bh == last_height+1
		for _, idx := range IndexToBlocksToGet[bh] {
			v := BlocksToGet[idx]
			if v.InProgress >= max_blocks_at_once || len(v.OnlyFetchFrom) != 0 {
				continue
			}
			if took > max_took || in_progress >= MAX_PEERS_BLOCKS_IN_PROGRESS {
				break
			}
			if v.InProgress == 0 && !is_next {
				continue // GetBlockData() will take care of it
			}
			if v.InProgress > 0 {
				if !is_next && (v.InProgress > 1 || syncSpeed.spare < avg_block_size) {
					continue
				}
				if expected_in := v.Expected.Sub(now); expected_in < -250*time.Millisecond {
					// it is late already, so there is no telling when it comes
					if v.InProgress > 1 && -expected_in < took {
						continue
					}
				} else if expected_in <= needed_in || expected_in <= took+took/4 {
					continue
				}
			}
			c.Mutex.Lock()
			_, ok := c.GetBlockInProgress[idx]
			c.Mutex.Unlock()
			if ok {
				continue
			}
			if v.InProgress > 0 {
				common.CountSafe("BlockLateAsk")
				syncSpeed.spare = max(0, syncSpeed.spare-avg_block_size)
			}
			in_progress = c.askForBlock(v, invs, now)
			took += one_block
			cnt++
		}
	}
	if cnt > 0 {
		c.sendGetBlocks(cnt, invs)
	}
}

// blockOverdueTime returns the time after which, during the chain sync, a block that is
// being downloaded should be asked from another peer. It depends on how long it usually
// takes, so we do not download everything twice when the connection is slow.
// Make sure to call it with MutexRcv locked.
func blockOverdueTime() time.Duration {
	return max(BlockOverdueAfter, 2*avgBlockDlTime)
}

func (c *OneConnection) GetBlockData() (yes bool) {
	// Need to send getdata...?
	MutexRcv.Lock()
	defer MutexRcv.Unlock()

	if LowestIndexToBlocksToGet.Load() == 0 || len(BlocksToGet) == 0 {
		Fetch.NoBlocksToGet++
		// wake up in one minute, just in case
		c.nextGetData = time.Now().Add(60 * time.Second)
		return
	}

	c.Mutex.Lock()
	if c.X.BlocksExpired > 0 { // Do not fetch blocks from nodes that had not given us some in the past
		c.Mutex.Unlock()
		Fetch.HasBlocksExpired++
		c.nextGetData = time.Now().Add(60 * time.Second) // do not come back here with every tick
		return
	}
	cbip := len(c.GetBlockInProgress)
	next_block_time := c.nextBlockTime(time.Now())
	c.Mutex.Unlock()

	if cbip >= MAX_PEERS_BLOCKS_IN_PROGRESS {
		Fetch.MaxCountInProgress++
		// wake up in a few seconds, maybe some blocks will complete by then
		c.nextGetData = time.Now().Add(1 * time.Second)
		return
	}

	avg_block_size := common.AverageBlockSize.Get()
	block_data_in_progress := cbip * avg_block_size

	data_window := max(MAX_GETDATA_FORWARD, c.getDataWindow)
	if block_data_in_progress > data_window {
		Fetch.MaxBytesInProgress++
		// wake up in a few seconds, maybe some blocks will complete by then
		c.nextGetData = time.Now().Add(1 * time.Second) // wait for some blocks to complete
		return
	}

	var cnt uint64

	// We can issue getdata for this peer
	// Let's look for the lowest height block in BlocksToGet that isn't being downloaded yet

	last_block_height := common.Last.BlockHeight()
	// The blocks we are downloading may be of a much different size than those already processed
	cached_block_size := CachedBlocksAvgSize()
	if cached_block_size == 0 {
		cached_block_size = avg_block_size
	}
	max_height := last_block_height + uint32(common.SyncMaxCacheBytes.Get()/cached_block_size)

	Fetc.HeightA = uint64(last_block_height)
	Fetc.HeightB = uint64(LowestIndexToBlocksToGet.Load())
	Fetc.HeightC = uint64(max_height)

	if max_height > last_block_height+MAX_BLOCKS_FORWARD_CNT {
		max_height = last_block_height + MAX_BLOCKS_FORWARD_CNT
	}
	max_height_limit := max_height
	if max_height_limit > c.Node.Height {
		max_height_limit = c.Node.Height
	}
	if max_height_limit > LastCommitedHeader.Height {
		max_height_limit = LastCommitedHeader.Height
	}

	Fetc.HeightD = uint64(max_height)

	max_blocks_at_once := common.Get(&common.CFG.Net.MaxBlockAtOnce)
	if max_blocks_at_once < 1 {
		max_blocks_at_once = 1
	}
	max_blocks_forward := max_height - last_block_height
	max_blocks_forward_decrease := (max_blocks_forward / 2) / max_blocks_at_once
	if doingChainSync() && cbip == 0 && next_block_time > 2*syncSpeed.best_time &&
		time.Since(syncSpeed.best_at) < 3*PeerTickPeriod && next_block_time > blockNeededIn(max_height, last_block_height) {
		// This peer is so slow that we would have to get each of its blocks from another one
		Fetch.Nothing++
		common.CountSafe("BlockPeerTooSlow")
		c.nextGetData = time.Now().Add(1 * time.Second)
		return
	}
	invs := new(bytes.Buffer)
	var cnt_in_progress uint32
	var lowest_found *OneBlockToGet

	now := time.Now()
	syncing := doingChainSync()
	overdue_time := blockOverdueTime()
	// While syncing the chain, do not download a block again, unless it takes too long
	can_ask_again := func(v *OneBlockToGet) bool {
		return !syncing || now.Sub(v.LastAsked) > overdue_time
	}
	var any_to_ask_again bool

	resize_fetch_arrays(int(max_blocks_at_once))
	// All the blocks below scan_from have already been checked for the current value of
	// cnt_in_progress (and found not suitable), so we do not need to go through them again.
	lowest_height := LowestIndexToBlocksToGet.Load()
	if (c.Node.Services&btc.SERVICE_NETWORK) == 0 && c.Node.Height > LIMITED_PEER_BLOCKS {
		lowest_height = max(lowest_height, c.Node.Height-LIMITED_PEER_BLOCKS)
	}
	scan_from := lowest_height

	for {
		if max_height > max_height_limit {
			max_height = max_height_limit
		}
		// Find block to fetch:
		if max_height < lowest_height {
			Fetch.BlksCntMax[cnt_in_progress]++
			break
		}
		for bh := scan_from; bh <= max_height; bh++ {
			if idxlst, ok := IndexToBlocksToGet[bh]; ok {
				for _, idx := range idxlst {
					v := BlocksToGet[idx]
					if len(v.OnlyFetchFrom) != 0 && !slices.Contains(v.OnlyFetchFrom, c.PeerAddr.UniqID()) {
						BlocksToGetFailed[idx] = struct{}{}
						BlocksToGetFailedCheck = time.Time{}
						continue
					}
					if v.InProgress != 0 && can_ask_again(v) {
						any_to_ask_again = true
					}
					if v.InProgress == cnt_in_progress && (cnt_in_progress == 0 || can_ask_again(v)) {
						c.Mutex.Lock()
						_, ok := c.GetBlockInProgress[idx]
						c.Mutex.Unlock()
						if !ok {
							lowest_found = v
							scan_from = bh
							goto found_it
						}
					}
				}
			}
		}

		// If we came here, we did not find it.
		if cnt_in_progress++; cnt_in_progress >= max_blocks_at_once || !any_to_ask_again {
			Fetch.ReachEndOfLoop++
			break
		}
		max_blocks_forward -= max_blocks_forward_decrease
		max_height = last_block_height + max_blocks_forward
		scan_from = lowest_height
		continue

	found_it:
		Fetc.C[lowest_found.InProgress]++

		cbip = c.askForBlock(lowest_found, invs, now)
		cnt++

		if cbip >= MAX_PEERS_BLOCKS_IN_PROGRESS {
			Fetch.ReachMaxCnt++
			break // no more than 2000 blocks in progress / peer
		}
		block_data_in_progress += avg_block_size
		if block_data_in_progress > data_window {
			Fetch.ReachMaxData++
			break
		}
	}

	Fetc.B2G = uint64(cnt)

	if cnt == 0 {
		//fmt.Println(c.ConnID, "fetch nothing", cbip, block_data_in_progress, max_height-common.Last.BlockHeight(), cnt_in_progress)
		Fetch.Nothing++
		// try again later, maybe it will be different next time
		if syncing {
			// the window moves with each accepted block, so do not let the cache drain
			c.nextGetData = time.Now().Add(500 * time.Millisecond)
		} else {
			c.nextGetData = time.Now().Add(5 * time.Second)
		}
		return
	}

	//fmt.Println(c.ConnID, "fetching", cnt, "new blocks ->", cbip)
	c.sendGetBlocks(cnt, invs)
	yes = true

	// we don't set c.nextGetData here, as it will be done in tick.go after "block" message
	c.Mutex.Lock()
	// we will come back here only after receiving half of the blocks that we have requested
	c.keepBlocksOver = 3 * len(c.GetBlockInProgress) / 4
	c.Mutex.Unlock()

	return
}
