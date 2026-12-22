package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/piotrnar/gocoin"
	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/network"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/client/rpcapi"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/client/usif"
	"github.com/piotrnar/gocoin/client/usif/textui"
	"github.com/piotrnar/gocoin/client/usif/vcon"
	"github.com/piotrnar/gocoin/client/usif/webui"
	"github.com/piotrnar/gocoin/client/wallet"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/memsize"
	"github.com/piotrnar/gocoin/lib/others/qdb"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

var (
	SaveBlockChain *time.Timer = time.NewTimer(1<<63 - 1)
	DefragPeriod               = 5 * time.Minute

	NetBlocksSize sys.SyncInt

	exitat      *int  = flag.Int("exitat", 0, "Auto exit node after comitting block with the given height (-1 for current last)")
	saveonexit  *bool = flag.Bool("save", true, "Save UTXO.db before exiting (use with -exitat)")
	neverstrust *bool = flag.Bool("ntrust", false, "Never trust any blocks, ever during rebuild (forces script revalidation)")

	highestAcceptedBlock uint32
	retryCachedBlocks    bool
	syncDoneAnnounced    bool

	lastDefragDone    time.Time
	lastMapDefragDone time.Time

	clean_function func() // closes the log file, if there is one
)

// close_console flushes the pending console output (also to the log file).
// Call it before any os.Exit(), as it does not execute the deferred functions.
func close_console() {
	if clean_function != nil {
		clean_function()
		clean_function = nil
	}
	vcon.Close() // flush whatever is still in the stdout/stderr pipes
}

const (
	SaveBlockChainAfter       = 2 * time.Second
	SaveBlockChainAfterNoSync = 10 * time.Minute
	ReenableMempoolSorting    = 2 * time.Second

	// ResyncAfterBlocksBehind is how many blocks behind the best known header
	// the node must fall (e.g. after a long network stall) for it to clear
	// BlockChainSynchronized and get back into the chain-sync mode.
	ResyncAfterBlocksBehind = 6 // around one hour worth of blocks
)

func reset_save_timer() {
	SaveBlockChain.Stop()
	for len(SaveBlockChain.C) > 0 {
		<-SaveBlockChain.C
	}
	if common.BlockChainSynchronized.Load() {
		SaveBlockChain.Reset(SaveBlockChainAfter)
	} else {
		SaveBlockChain.Reset(SaveBlockChainAfterNoSync)
	}
}

func blockMined(bl *btc.Block) {
	txpool.BlockMined(bl)
	if int(bl.LastKnownHeight)-int(bl.Height) < 144 { // do not run it when syncing chain
		usif.ProcessBlockFees(bl.Height, bl)
	}
}

func blockUndone(bl *btc.Block) {
	txpool.BlockUndone(bl)
}

func print_sync_stats() {
	blocksincache := network.LowestIndexToBlocksToGet.Load() - common.Last.Block.Height - 1
	fmt.Printf("Sync to %d took %s,  Que:%d/%d/%d,  Avg:%dKB,  Cache:%d/%d - Emp:%d/%s Stuck:%d/%s\n",
		common.Last.Block.Height, time.Since(common.StartTime).String(),
		len(network.NetBlocks), blocksincache, network.CachedBlocksLen(),
		common.AverageBlockSize.Get()>>10,
		network.CachedBlocksBytes.Get()>>20, common.SyncMaxCacheBytes.Get()>>20,
		network.Fetch.CacheEmpty, network.Fetch.WastedCacheEmpty.String(),
		network.Fetch.CacheStuck, network.Fetch.WastedCacheStuck.String())
}

func exit_now() {
	common.Last.Mutex.Lock()
	print_sync_stats()
	common.Last.Mutex.Unlock()
	if tot, _ := common.BytesTotal(); tot > 0 {
		wst := network.Fetch.BlockBytesWasted
		fmt.Printf("Wasted %d blocks carrying %d / %dMB, which was %.2f%% of total DL bandwidth\n",
			network.Fetch.BlockSameRcvd, wst>>20, tot>>20, 100*float64(wst)/float64(tot))
	}
	common.PrintBWStats()
	fmt.Println("Executing exitat", *exitat, "  save:", *saveonexit)
	if !*saveonexit {
		fmt.Print("\n\n\n\n")
		close_console()
		os.Exit(0)
	}
	usif.Exit_now.Set()
}

func defrag_utxo() {
	if common.Memory != nil {
		if time.Since(lastDefragDone) > DefragPeriod {
			common.DefragUTXOMem()
			lastDefragDone = time.Now()
		}
		common.LockCfg()
		common.UpdateMemoryLimit()
		common.UnlockCfg()
	}
	if time.Since(lastMapDefragDone) > DefragPeriod/256 {
		common.BlockChain.Unspent.DefragMap(false)
		lastMapDefragDone = time.Now()
	}
}

func LocalAcceptBlock(newbl *network.BlockRcvd) (e error) {
	bl := newbl.Block
	if *neverstrust {
		bl.Trusted.Clr()
	} else if common.FLAG.TrustAll || newbl.BlockTreeNode.Trusted.Get() {
		bl.Trusted.Set()
	}

	network.CacheEmptyEnd()

	common.BlockChain.Unspent.AbortWriting() // abort saving of UTXO.db
	common.BlockChain.Blocks.BlockAdd(newbl.BlockTreeNode.Height, bl)
	newbl.TmQueue = time.Now()

	if newbl.DoInvs && bl.Bits() != common.BlockChain.Consensus.MaxPOWBits {
		common.Busy()
		network.NetRouteInv(network.MSG_BLOCK, bl.Hash, newbl.Conn)
		newbl.DoInvs = false // to  not do it later, in this function
	}

	common.Busy()
	network.MutexRcv.Lock()
	bl.LastKnownHeight = network.LastCommitedHeader.Height
	network.MutexRcv.Unlock()

	txpool.BlockCommitInProgress(true)
	e = common.BlockChain.CommitBlock(bl, newbl.BlockTreeNode)
	txpool.BlockCommitInProgress(false)
	if bl.LastKnownHeight-bl.Height > common.Get(&common.CFG.Memory.MaxCachedBlks) {
		bl.Txs = nil // we won't be needing bl.Txs anymore, so might as well mark the memory as unused
	}

	if e == nil {
		if bl.Height > highestAcceptedBlock {
			highestAcceptedBlock = bl.Height
		}
		// new block accepted
		newbl.TmAccepted = time.Now()

		common.RecalcAverageBlockSize()

		// Lock order: MutexRcv must never be taken while holding Last.Mutex
		network.MutexRcv.Lock()
		lch := network.LastCommitedHeader
		network.MutexRcv.Unlock()

		common.Busy()
		common.Last.Mutex.Lock()
		if new_last := common.BlockChain.LastBlock(); new_last != common.Last.Block {
			common.Last.SetBlock(new_last)
			common.Last.Time = time.Now()
		}
		common.UpdateScriptFlags(bl.VerifyFlags)

		divAtHeigh := func(height uint32) uint32 {
			if height > 400e3 {
				return 50e3
			}
			return 100e3
		}
		if common.Last.ParseTill != nil {
			if div := divAtHeigh(common.Last.Block.Height); (common.Last.Block.Height % div) == 0 {
				var utxs string
				if common.Memory != nil {
					b, _, _ := common.MemUsed()
					db, tt := common.DefragBytes, common.DefragTotime
					utxs = fmt.Sprintf(" / UTX: %d MB, DEF %d MB in %.2f s",
						b>>20, db>>20, float64(tt)/float64(time.Second))
				}
				al, sy := sys.MemUsed()
				fmt.Printf("Parsing to %d took %.2f min (%d) / Al:%d Sy:%d Re:%d MB%s\n",
					common.Last.Block.Height, float64(time.Since(newbl.TmStart))/float64(time.Minute),
					len(network.NetBlocks), al>>20, sy>>20, memsize.MustResidentMemory()>>20, utxs)
			}
		}

		if common.Last.ParseTill != nil && common.Last.Block == common.Last.ParseTill {
			fmt.Println("Initial parsing finished in", time.Since(newbl.TmStart).String())
			common.Last.ParseTill = nil
		}
		if !syncDoneAnnounced && common.Last.ParseTill == nil && !common.BlockChainSynchronized.Load() {
			if (common.Last.Block.Height%50e3) == 0 || common.Last.Block.Height == lch.Height ||
				common.Last.Block.Height == 930e3 || common.Last.Block.Height == 940e3 { // <-- TODO: remove this after testing
				print_sync_stats()
				if common.Last.Block.Height <= 200e3 {
					// Cache underflow counters are not reliable at the beginning of chain sync, so reset them here
					network.Fetch.CacheEmpty = 0
					network.Fetch.CacheStuck = 0
				}
				if common.Last.Block.Height == lch.Height {
					syncDoneAnnounced = true
				}
			}
		}
		do_exit := *exitat != 0 && int(common.Last.Block.Height) == *exitat
		new_top := common.Last.Block == newbl.BlockTreeNode
		common.Last.Mutex.Unlock()

		if do_exit {
			exit_now()
		}

		if newbl.DoInvs && new_top {
			// we will end up here for new blosks with minimal POW (testnet)
			// we want to hold invs for those with timestamps too much ahead
			const SAFETY_MARGIN = 5 // seconds
			common.Busy()
			seconds_ahead := int64(bl.BlockTime()) - time.Now().Unix()
			if seconds_ahead > 7200-SAFETY_MARGIN {
				go func(h *btc.Uint256, con *network.OneConnection) {
					delay_sec := seconds_ahead - (7200 - SAFETY_MARGIN)
					time.Sleep(time.Duration(delay_sec) * time.Second)
					network.NetRouteInv(network.MSG_BLOCK, h, con)
					//fmt.Println("Invs for", bl.Height, bl.Hash.String(), "delayed by", delay_sec, "seconds")
					common.CountSafe("BlockInvHeld")
				}(bl.Hash, newbl.Conn)
			} else {
				network.NetRouteInv(network.MSG_BLOCK, bl.Hash, newbl.Conn)
			}
		}
		defrag_utxo()
	} else {
		//fmt.Println("Warning: AcceptBlock failed. If the block was valid, you may need to rebuild the unspent DB (-r)")
		new_end := common.BlockChain.LastBlock()
		common.Last.Mutex.Lock()
		common.Last.SetBlock(new_end)
		common.UpdateScriptFlags(bl.VerifyFlags)
		common.Last.Mutex.Unlock()
		// update network.LastCommitedHeader
		network.MutexRcv.Lock()
		prev_last_header := network.LastCommitedHeader
		// the block has failed verification, so it is invalid for real
		network.DiscardBlock(newbl.BlockTreeNode, true) // this function can also modify network.LastCommitedHeader
		if common.Last.Block.Height > network.LastCommitedHeader.Height {
			network.LastCommitedHeader, _ = common.Last.Block.FindFarthestNode()
		}
		need_more_headers := prev_last_header != network.LastCommitedHeader
		network.MutexRcv.Unlock()
		if need_more_headers {
			//fmt.Println("LastCommitedHeader moved to", network.LastCommitedHeader.Height)
			network.GetMoreHeaders()
		}
	}
	reset_save_timer()
	return
}

func del_block_from_disk_cache(hash *btc.Uint256) {
	tmpfn := common.TempBlocksDir() + hash.String()
	os.Remove(tmpfn)
	os.Remove(tmpfn + ".hashes")
}

func get_block_from_disk_cache(hash *btc.Uint256) (bl *btc.Block, e error) {
	tmpfn := common.TempBlocksDir() + hash.String()
	dat, e := os.ReadFile(tmpfn)
	os.Remove(tmpfn)
	if e != nil {
		return
	}
	if bl, e = btc.NewBlock(dat); e != nil {
		return
	}
	hashes, er := os.ReadFile(tmpfn + ".hashes")
	os.Remove(tmpfn + ".hashes")
	if er != nil {
		fmt.Println("Error reading block data", er.Error())
		// hashes not stored - calculate them in BuildTxList()
		e = bl.BuildTxList()
	} else {
		// hashes stored - do not calculate them in BuildTxList()
		if e = bl.BuildTxListExt(false); e != nil {
			return
		}
		var expected_len int
		for _, tx := range bl.Txs {
			expected_len += 32
			if tx.SegWit != nil {
				expected_len += 32
			}
		}
		if len(hashes) != expected_len {
			// the file is incomplete (e.g. disk was full) - calculate the hashes after all
			fmt.Println("Incorrect length of block's hashes file:", len(hashes), "/", expected_len)
			bl.TotalInputs = 0 // BuildTxListExt() has already counted them
			e = bl.BuildTxList()
			return
		}
		// now restore hashes:
		var offs int
		for _, tx := range bl.Txs {
			copy(tx.WTxID().Hash[:], hashes[offs:])
			offs += 32
			if tx.SegWit != nil {
				copy(tx.Hash.Hash[:], hashes[offs:])
				offs += 32
			}
		}
	}
	return
}

// load_block makes sure that the data of the given block is in memory. It also starts
// loading the blocks that we will need next, so they are ready when we get to them.
func load_block(newbl *network.BlockRcvd) {
	if newbl.Block == nil {
		var bl *btc.Block
		if newbl.Preload != nil {
			bl = <-newbl.Preload
			newbl.Preload = nil
		} else {
			var e error
			if bl, e = get_block_from_disk_cache(newbl.BlockTreeNode.BlockHash); e != nil {
				panic(e.Error())
			}
		}
		if bl == nil {
			panic("Cannot load block " + newbl.BlockTreeNode.BlockHash.String() + " from the disk cache")
		}
		bl.BlockExtraInfo = *newbl.BlockExtraInfo
		newbl.Block = bl
	}

	network.CachedBlocksMutex.Lock()
	for h := newbl.BlockTreeNode.Height + 1; h <= newbl.BlockTreeNode.Height+network.PreloadBlocks; h++ {
		for _, rec := range network.CachedBlocksIdx[h] {
			if rec.Block == nil && rec.Preload == nil {
				rec.Preload = make(chan *btc.Block, 1)
				go func(res chan *btc.Block, hash *btc.Uint256) {
					bl, e := get_block_from_disk_cache(hash)
					if e != nil {
						// this is fine if the block has just been discarded
						common.CountSafe("BlockPreloadError")
						bl = nil
					}
					res <- bl // it never blocks
				}(rec.Preload, rec.BlockTreeNode.BlockHash)
			}
		}
	}
	network.CachedBlocksMutex.Unlock()
}

func retry_cached_blocks() bool {
	var newbl *network.BlockRcvd
	var lowest_cached_blocks []*network.BlockRcvd
	var lowest_cached_block_idx int

	common.CountSafe("RedoCachedBlks")

	var cached_min_height uint32
	var height_initiated bool

try_next_one:
	network.CachedBlocksMutex.Lock()
	newbl = nil
	if len(network.CachedBlocksIdx) > 0 {
		if !height_initiated {
			// read it under the mutex, not to race with CachedBlocksAdd/Del
			cached_min_height = network.CachedMinHeight
			height_initiated = true
		} else if lowest_cached_blocks != nil {
			if lowest_cached_block_idx > 0 {
				lowest_cached_block_idx--
			} else {
				lowest_cached_blocks = nil
				cached_min_height++
			}
		}
		if lowest_cached_blocks == nil {
			// the cache does not have to hold blocks at every height between
			// CachedMinHeight and CachedMaxHeight (e.g. after giving up on some
			// blocks discarded the cached descendants), so skip the empty heights
			for {
				if cached_min_height > network.CachedMaxHeight {
					goto not_found
				}
				if lowest_cached_blocks = network.CachedBlocksIdx[cached_min_height]; lowest_cached_blocks != nil {
					break
				}
				cached_min_height++
			}
			lowest_cached_block_idx = len(lowest_cached_blocks) - 1 // start from the last one, which will make it quicker to delete it later
		}
		newbl = lowest_cached_blocks[lowest_cached_block_idx]
	}
not_found:
	network.CachedBlocksMutex.Unlock()

	if newbl == nil {
		return false
	}

	if int(newbl.BlockTreeNode.Height)-int(highestAcceptedBlock) > 1 {
		return false
	}

	if CheckParentDiscarded(newbl.BlockTreeNode) {
		common.CountSafe("DiscardCachedBlock")
		if newbl.Block == nil {
			del_block_from_disk_cache(newbl.BlockTreeNode.BlockHash)
		}
		network.CachedBlocksDel(newbl)
		return network.CachedBlocksLen() > 0
	}

	if !common.BlockChain.HasAllParents(newbl.BlockTreeNode) {
		//fmt.Println("Cached", newbl.BlockTreeNode.Height, cached_min_height, newbl.BlockTreeNode.BlockHash.String(), "has no parent. Try next one.")
		goto try_next_one
	}

	// found a suitable block
	common.Busy()

	load_block(newbl)

	// Remove it from the cache before accepting, because if the block is invalid,
	// LocalAcceptBlock() discards it, along with all its descendants that we have cached.
	network.CachedBlocksDel(newbl)

	e := LocalAcceptBlock(newbl)
	if e != nil {
		fmt.Println("AcceptBlock2", newbl.BlockTreeNode.BlockHash.String(), "-", e.Error())
		if newbl.Conn != nil { // nil for the blocks loaded from disk (do_the_blocks)
			newbl.Conn.Misbehave("LocalAcceptBl2", 250)
		}
	}
	if usif.Exit_now.Get() {
		return false
	}

	// about retry_cached_blocks() now, to give the main task time for doing other things
	return network.CachedBlocksLen() > 0
}

// CheckParentDiscarded returns true if the block's parent is on the DiscardedBlocks list.
// Add it to DiscardedBlocks, if returning true.
func CheckParentDiscarded(n *chain.BlockTreeNode) bool {
	network.MutexRcv.Lock()
	defer network.MutexRcv.Unlock()
	if invalid, ok := network.DiscardedBlocks[n.Parent.BlockHash.BIdx()]; ok {
		// a child of an invalid block is invalid, but a child of a block that we only
		// gave up on fetching is not - inherit the parent's status
		network.DiscardedBlocks[n.BlockHash.BIdx()] = invalid
		return true
	}
	return false
}

// HandleNetBlock is called from the blockchain thread.
func HandleNetBlock(newbl *network.BlockRcvd) {
	if common.Last.ParseTill != nil {
		NetBlocksSize.Add(-len(newbl.Block.Raw))
	}

	defer func() {
		common.CountSafe("MainNetBlock")
		if common.Get(&common.WalletOnIn) > 0 {
			common.Set(&common.WalletOnIn, 5) // snooze the timer to 5 seconds from now
		}
	}()

	if CheckParentDiscarded(newbl.BlockTreeNode) {
		common.CountSafe("DiscardFreshBlockA")
		if newbl.Block == nil {
			del_block_from_disk_cache(newbl.BlockTreeNode.BlockHash)
		}
		retryCachedBlocks = network.CachedBlocksLen() > 0
		return
	}

	if !common.BlockChain.HasAllParents(newbl.BlockTreeNode) {
		// it's not linking - keep it for later
		network.CachedBlocksAdd(newbl)
		common.CountSafe("NetBlock-CachedB")
		return
	}

	load_block(newbl)

	common.Busy()
	if e := LocalAcceptBlock(newbl); e != nil {
		common.CountSafe("DiscardFreshBlockB")
		fmt.Println("AcceptBlock1", newbl.Block.Hash.String(), "-", e.Error())
		if newbl.Conn != nil { // nil for the blocks loaded from disk (do_the_blocks)
			newbl.Conn.Misbehave("LocalAcceptBl1", 250)
		}
	}
	retryCachedBlocks = retry_cached_blocks()
	if !retryCachedBlocks && network.BlocksToGetCnt() != 0 {
		network.CacheEmptyStart()
	}
}

func HandleRpcBlock(msg *rpcapi.BlockSubmited) {
	common.CountSafe("RPCNewBlock")

	network.MutexRcv.Lock()
	rb := network.ReceivedBlocks[msg.Block.Hash.BIdx()]
	network.MutexRcv.Unlock()
	if rb == nil {
		panic("Block " + msg.Block.Hash.String() + " not in ReceivedBlocks map")
	}

	common.BlockChain.Unspent.AbortWriting()
	rb.TmQueue = time.Now()

	_, _, e := common.BlockChain.CheckBlock(msg.Block)
	if e == nil {
		e = common.BlockChain.AcceptBlock(msg.Block)
		rb.TmAccepted = time.Now()
	}
	if e != nil {
		common.CountSafe("RPCBlockError")
		msg.Error = e.Error()
		msg.Done.Done()
		return
	}

	network.NetRouteInv(network.MSG_BLOCK, msg.Block.Hash, nil)
	common.RecalcAverageBlockSize()

	common.CountSafe("RPCBlockOK")
	fmt.Println("New mined block", msg.Block.Height, "accepted OK in", rb.TmAccepted.Sub(rb.TmQueue).String())

	common.Last.Mutex.Lock()
	common.Last.Time = time.Now()
	common.Last.SetBlock(common.BlockChain.LastBlock())
	common.UpdateScriptFlags(msg.VerifyFlags)
	last_block := common.Last.Block
	common.Last.Mutex.Unlock()

	network.MutexRcv.Lock()
	if last_block.Height > network.LastCommitedHeader.Height {
		network.LastCommitedHeader = last_block
	}
	network.MutexRcv.Unlock()

	msg.Done.Done()
}

func do_the_blocks(end *chain.BlockTreeNode) {
	sta := time.Now()
	last := common.BlockChain.LastBlock()

	if last != end {
		last = last.FindFirstFather(end)
	}

	for last != end {
		if common.StopBlockProcessing.Load() {
			time.Sleep(1e9)
			continue
		}
		nxt := common.BlockChain.FindPathToLocked(last, end)
		if nxt == nil {
			break
		}

		if nxt.BlockSize == 0 {
			fmt.Println("BlockSize is zero - corrupt database")
			break
		}

		pre := time.Now()
		crec, trusted, _ := common.BlockChain.Blocks.BlockGetInternal(nxt.BlockHash, true)
		if crec == nil || crec.Data == nil {
			panic(fmt.Sprint("No data for block #", nxt.Height, " ", nxt.BlockHash.String()))
		}

		bl, er := btc.NewBlock(crec.Data)
		if er != nil {
			fmt.Println("btc.NewBlock() error - corrupt database")
			break
		}
		bl.Height = nxt.Height

		// Recover the flags to be used when verifying scripts for non-trusted blocks (stored orphaned blocks)
		common.BlockChain.ApplyBlockFlags(bl)

		er = bl.BuildTxList()
		if er != nil {
			fmt.Println("bl.BuildTxList() error - corrupt database")
			break
		}

		bl.Trusted.Store(trusted)

		tdl := time.Now()

		rb := &network.OneReceivedBlock{TmStart: sta, TmPreproc: pre, TmDownload: tdl}
		network.MutexRcv.Lock()
		network.ReceivedBlocks[bl.Hash.BIdx()] = rb
		network.MutexRcv.Unlock()

		network.NetBlocks <- &network.BlockRcvd{Block: bl, BlockTreeNode: nxt, OneReceivedBlock: rb}

		NetBlocksSize.Add(len(bl.Raw))
		for NetBlocksSize.Get() > 64*1024*1024 {
			time.Sleep(10 * time.Millisecond)
		}
		last = nxt
	}
	//fmt.Println("all blocks queued", len(network.NetBlocks))
}

func fetch_balances_now() {
	var prev_progress uint32
	var abort atomic.Bool
	const info = "\rFetching all balances (Ctrl+C to skip) - "
	__exit := make(chan bool)
	var done sync.WaitGroup
	done.Add(1)
	go func() {
		for {
			select {
			case s := <-common.KillChan:
				fmt.Println(s)
				abort.Store(true)
			case <-__exit:
				done.Done()
				return
			}
		}
	}()
	wallet.FetchingBalanceTick = func() bool {
		if abort.Load() {
			return true
		}
		if new_progress := common.WalletProgress / 10; new_progress != prev_progress {
			prev_progress = new_progress
			fmt.Print(info, prev_progress, "% complete ... ")
		}
		return false
	}
	sta := time.Now()
	fmt.Print(info)
	wallet.LoadBalancesFromUtxo()
	fmt.Print("\r                                                                 \r")
	__exit <- true
	done.Wait()
	if !abort.Load() {
		fmt.Println("All balances fetched in", time.Since(sta))
		common.Set(&common.WalletON, true)
		common.Set(&common.WalletOnIn, 0)
	}
}

func main() {
	var exit_val int // non-zero to exit the process with this code, after the cleanup

	fmt.Println("Gocoin client version", gocoin.Version, " PID", os.Getpid())
	if unsafe.Sizeof(uintptr(0)) < 8 {
		fmt.Println("WARNING: Gocoin client shall be build for 64-bit arch. It will likely crash now.")
	}

	// Disable Ctrl+C
	signal.Notify(common.KillChan, os.Interrupt, syscall.SIGTERM)
	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				err = fmt.Errorf("pkg: %v", r)
			}
			fmt.Println("main panic recovered:", err.Error())
			fmt.Println(string(debug.Stack()))
			exit_val = 1
		}
		close_console()
		if exit_val != 0 {
			os.Exit(exit_val)
		}
	}()

	common.InitConfig()
	network.NeverTrustBlocks = *neverstrust

	// hook stdout/stderr/stdin, so the WebUI can mirror the text console
	vcon.Init(common.CFG.TextUI_Enabled)

	if common.FLAG.LogFile != "" {
		if cl, er := setupLogging(common.FLAG.LogFile); er == nil {
			clean_function = cl
		} else {
			fmt.Println("ERROR:", er.Error())
		}
	}

	if common.FLAG.SaveConfig {
		if common.SaveConfig() {
			fmt.Println("Configuration file saved")
		} else {
			exit_val = 1
		}
		return
	}

	if common.FLAG.VolatileUTXO {
		fmt.Println("WARNING! Using UTXO database in a volatile mode. Make sure to close the client properly (do not kill it!)")
	}

	if common.FLAG.TrustAll {
		fmt.Println("WARNING! Assuming all scripts inside new blocks to PASS. Verify the last block's hash when finished.")
	}

	host_init() // This will create the DB lock file and keep it open

	os.RemoveAll(common.TempBlocksDir())
	common.MkTempBlocksDir()

	if common.FLAG.UndoBlocks > 0 {
		usif.Exit_now.Set()
	}

	if common.FLAG.Rescan && common.FLAG.VolatileUTXO {

		fmt.Println("UTXO database rebuilt complete in the volatile mode, so flush DB to disk and exit...")

	} else if !usif.Exit_now.Get() {

		common.RecalcAverageBlockSize()

		peersTick := time.Tick(peersdb.ExpirePeersPeriod)
		netTick := time.Tick(time.Second)

		reset_save_timer() // we wil do one save try after loading, in case if ther was a rescan

		peersdb.ConnectOnly = common.CFG.ConnectOnly
		peersdb.Services = common.Services
		peersdb.InitPeers(common.GocoinHomeDir)
		if common.FLAG.UnbanAllPeers {
			var keys []qdb.KeyType
			var vals [][]byte
			peersdb.PeerDB.Browse(func(k qdb.KeyType, v []byte) uint32 {
				peer := peersdb.NewPeer(v)
				if peer.Banned != 0 {
					fmt.Println("Unban", peer.NetAddr.String())
					peer.Banned = 0
					keys = append(keys, k)
					vals = append(vals, peer.Bytes())
				}
				return 0
			})
			for i := range keys {
				peersdb.PeerDB.Put(keys[i], vals[i])
			}

			fmt.Println(len(keys), "peers un-baned")
		}

		for k, v := range common.BlockChain.BlockIndex {
			network.ReceivedBlocks[k] = &network.OneReceivedBlock{TmStart: time.Unix(int64(v.Timestamp()), 0)}
		}

		if common.Last.ParseTill != nil {
			network.LastCommitedHeader = common.Last.ParseTill
			fmt.Println("Hold on network for now as we have",
				common.Last.ParseTill.Height-common.Last.Block.Height, "new blocks on disk.")
			go do_the_blocks(common.Last.ParseTill)
		} else {
			network.LastCommitedHeader = common.Last.Block
		}
		if network.LastCommitedHeader.Timestamp()+network.HeadersSyncDoneMargin > uint32(time.Now().Unix()) {
			network.HeadersSyncDone.Set() // already at the tip, so do not report it later
		}

		if common.CFG.TXPool.SaveOnDisk && !common.FLAG.NoMempoolLoad {
			txpool.MempoolLoad()
		} else {
			txpool.InitMempool()
		}

		usif.LoadBlockFees()

		if !common.FLAG.NoWallet {
			sta := time.Now()
			if er := wallet.LoadBalances(); er == nil {
				fmt.Println("AllBalances loaded from", wallet.LAST_SAVED_FNAME, "in", time.Since(sta).String())
			} else {
				fmt.Println("wallet.LoadBalances:", er.Error())
				if common.CFG.AllBalances.InstantWallet {
					fetch_balances_now()
				}
			}
			if !common.Get(&common.WalletON) {
				// snooze the timer to 10 seconds after startup_ticks goes down
				common.Set(&common.WalletOnIn, 10)
			}
		}

		wallet.FetchingBalanceTick = func() bool {
			select {
			case rec := <-usif.LocksChan:
				common.CountSafe("DoMainLocks")
				rec.In.Done()
				rec.Out.Wait()

			case newtx := <-network.NetTxs:
				common.CountSafe("DoMainNetTx")
				txpool.HandleNetTx(newtx)

			case <-netTick:
				common.CountSafe("DoMainNetTick")
				if common.Last.ParseTill != nil {
					break
				}
				network.NetworkTick()

			case on := <-wallet.OnOff:
				if !on {
					return true
				}

			default:
			}
			return usif.Exit_now.Get()
		}

		if common.CFG.WebUI.Interface != "" {
			go webui.ServerThread()
		}

		if common.CFG.RPC.Enabled {
			go rpcapi.StartServer(common.RPCPort())
		}

		// the command thread is also needed for the WebUI's virtual console
		if common.CFG.TextUI_Enabled || common.CFG.WebUI.Interface != "" {
			go textui.MainThread()
		}

		retry_blocks_now := make(chan struct{}, 1)

		startup_ticks := 5 // give 5 seconds for finding out missing blocks
		for !usif.Exit_now.Get() {
			common.Busy()

			common.CountSafe("MainThreadLoops")
			if retryCachedBlocks {
				if retryCachedBlocks = retry_cached_blocks(); retryCachedBlocks {
					if len(retry_blocks_now) == 0 {
						retry_blocks_now <- struct{}{}
					}
				} else {
					if len(retry_blocks_now) > 0 {
						<-retry_blocks_now
					}
					if network.BlocksToGetCnt() != 0 {
						network.CacheEmptyStart()
					}
				}
			}

			common.Busy()

			select {
			case <-common.KillChan:
				common.Busy()
				usif.Exit_now.Set()
				continue

			case rec := <-usif.LocksChan:
				common.Busy()
				common.CountSafe("MainLocks")
				rec.In.Done()
				rec.Out.Wait()

			case cmd := <-usif.UiChannel:
				common.Busy()
				common.CountSafe("MainUICmd")
				cmd.Handler(cmd.Param)
				cmd.Done.Done()

			case <-netTick:
				common.Busy()
				common.CountSafe("MainNetTick")
				if common.Last.ParseTill != nil {
					break
				}
				network.NetworkTick()

				if common.BlockChainSynchronized.Load() {
					network.MutexRcv.Lock()
					header_height := network.LastCommitedHeader.Height
					network.MutexRcv.Unlock()
					if int(header_height)-int(common.Last.BlockHeight()) >= ResyncAfterBlocksBehind {
						// We have fallen too far behind the header chain (e.g. after
						// a long network stall), so consider the chain not synchronized
						// anymore. Among other things, this stops pinning each block
						// re-learned from headers to the single peer that announced it.
						fmt.Println("Blockchain out of sync again - back to the chain-sync mode, while @",
							common.Last.BlockHeight(), "with headers @", header_height)
						common.BlockChainSynchronized.Store(false)
						common.CountSafe("ChainSyncRestarted")
						network.UnpinAllBlocksToGet() // let any peer serve the blocks pinned so far
						startup_ticks = 1             // so we can quickly re-enter the synchronized state
						reset_save_timer()
						break
					}
					if common.WalletPendingTick() {
						// This thread is the only reader of wallet.OnOff, so never block here.
						// If the channel is full, there is a user's on/off request pending anyway.
						select {
						case wallet.OnOff <- true:
						default:
						}
					}
					break // BlockChainSynchronized so never mind checking it
				}

				// Now check if the chain is synchronized...
				if (network.HeadersReceived.Get() > int(common.Get(&common.CFG.Net.MaxOutCons)/2) ||
					peersdb.ConnectOnly != "" && network.HeadersReceived.Get() >= 1) &&
					network.BlocksToGetCnt() == 0 && len(network.NetBlocks) == 0 &&
					network.CachedBlocksLen() == 0 {
					// only when we have no pending blocks and rteceived header messages, startup_ticks can go down..
					if startup_ticks > 0 {
						startup_ticks--
						break
					}
					common.BlockChainSynchronized.Store(true)
					if *exitat == -1 {
						exit_now()
					}
					reset_save_timer()
				} else {
					startup_ticks = 5 // snooze by 5 seconds each time we're in here
				}

			case rpcbl := <-rpcapi.RpcBlocks:
				common.Busy()
				HandleRpcBlock(rpcbl)

			case newbl := <-network.NetBlocks:
				common.Busy()
				HandleNetBlock(newbl)

			case newtx := <-network.NetTxs:
				common.Busy()
				common.CountSafe("MainNetTx")
				txpool.HandleNetTx(newtx)

			case <-SaveBlockChain.C:
				common.Busy()
				common.CountSafe("SaveBlockChain")
				if common.BlockChain.Idle() {
					common.CountSafe("ChainIdleUsed")
				}

			case <-peersTick:
				common.Busy()
				peersdb.ExpirePeers()
				usif.ExpireBlockFees()

			case on := <-wallet.OnOff:
				common.Busy()
				if on {
					if common.BlockChainSynchronized.Load() {
						usif.FetchingBalances.Set()
						wallet.LoadBalancesFromUtxo()
						usif.FetchingBalances.Clr()
					} else {
						fmt.Println("Cannot enable wallet functionality with blockchain sync in progress")
					}
				} else {
					wallet.Disable()
					common.Set(&common.WalletOnIn, 0)
				}

			case <-retry_blocks_now: // quickly continue to submit next cached block
			}
		}

		common.BlockChain.Unspent.HurryUp()
		wallet.UpdateMapSizes()
		fmt.Println("Shutting down PID", os.Getpid())
		network.NetCloseAll()
	}

	sta := time.Now()
	common.CloseBlockChain()
	fmt.Println("Blockchain closed in", time.Since(sta).String())
	if common.FLAG.UndoBlocks == 0 {
		txpool.MempoolSave(false)
	}
	peersdb.ClosePeerDB()
	usif.SaveBlockFees()

	sta = time.Now()
	if common.Get(&common.WalletON) {
		if er := wallet.SaveBalances(); er != nil {
			fmt.Println("SaveBalances:", er.Error())
		} else {
			fmt.Println(wallet.LAST_SAVED_FNAME, "saved in", time.Since(sta).String())
		}
	}
	sys.UnlockDatabaseDir()
	os.RemoveAll(common.TempBlocksDir())

	if usif.Restart.Get() {
		exit_val = 66 // the deferred function will do the exit, after flushing the console
	}
}
