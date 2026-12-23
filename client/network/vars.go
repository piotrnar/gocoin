package network

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"slices"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/sys"
)

type OneReceivedBlock struct {
	TmStart    time.Time // when we received message telling us about this block
	TmPreproc  time.Time // when we added this block to BlocksToGet
	TmDownload time.Time // when we finished downloading this block
	TmQueue    time.Time // when we started committing this block
	TmAccepted time.Time // when the block was committed to blockchain
	*btc.BlockUserInfo
	TxMissing   int
	FromConID   uint32
	DownloadCnt uint16
	DoInvs      bool
}

type BlockRcvd struct {
	Conn *OneConnection
	*btc.Block
	*chain.BlockTreeNode
	*OneReceivedBlock
	Size    int
	Packed  *PackedBlock    // used instead of Block, to save memory when the block is waiting in the cache
	Preload chan *btc.Block // if not nil, Packed is being unpacked (only used by the main thread)
}

const (
	// UnpinBlockAfter is how long we keep fetching a block only from the peers that
	// announced it. After that time any peer can serve it to us.
	UnpinBlockAfter = 5 * time.Minute

	// GiveUpOnBlockAfter is how long we keep trying to fetch a block before dropping it.
	// Such a block is not marked as invalid, so we will fetch it again (and not ban
	// anyone) if its header gets announced to us once more.
	GiveUpOnBlockAfter = 60 * time.Minute

	// BlockOverdueAfter is the shortest time after which, during the chain sync, we ask
	// another peer for a block that is already being downloaded (see blockOverdueTime).
	BlockOverdueAfter = 5 * time.Second

	// PeerStalledAfter is the shortest time without getting any block from a peer, after which
	// its blocks may be asked from another one (during the chain sync).
	PeerStalledAfter = 750 * time.Millisecond

	// PreloadBlocks is how many of the next blocks we want to have unpacked, so the main thread does not wait for them.
	PreloadBlocks = 8
)

type OneBlockToGet struct {
	Started   time.Time
	TmPreproc time.Time
	LastAsked time.Time // when we have last sent "getdata" for this block
	Expected  time.Time // when we expect the block to arrive (only used during the chain sync)
	*btc.Block
	*chain.BlockTreeNode
	// OnlyFetchFrom holds peersdb.PeerAddr.UniqID() of the peers that announced this
	// block to us. While it is not empty, we only fetch the block from those peers.
	// Note: it must not be ConnID, as the same peer reconnecting gets a new ConnID.
	OnlyFetchFrom []uint64
	InProgress    uint32
	SendInvs      bool
}

var (
	ReceivedBlocks           map[btc.BIDX]*OneReceivedBlock = make(map[btc.BIDX]*OneReceivedBlock, 950e3)
	BlocksToGet              map[btc.BIDX]*OneBlockToGet    = make(map[btc.BIDX]*OneBlockToGet)
	BlocksToGetFailed        map[btc.BIDX]struct{}          = make(map[btc.BIDX]struct{})
	BlocksToGetFailedCheck   time.Time                      // set to zero to check ASAP
	IndexToBlocksToGet       map[uint32][]btc.BIDX          = make(map[uint32][]btc.BIDX)
	LowestIndexToBlocksToGet atomic.Uint32
	LastCommitedHeader       *chain.BlockTreeNode
	avgBlockDlTime           time.Duration // moving average of how long it takes to get a block we asked for
	HeadersSyncDone          sys.SyncBool  // set when our header chain reaches the network's tip
	MutexRcv                 sync.Mutex

	NetBlocks chan *BlockRcvd     = make(chan *BlockRcvd, 512)
	NetTxs    chan *txpool.TxRcvd = make(chan *txpool.TxRcvd, 2048)

	CachedBlocksMutex   sync.Mutex
	CachedBlocksIdx     map[uint32][]*BlockRcvd = make(map[uint32][]*BlockRcvd, MAX_BLOCKS_FORWARD_CNT)
	CachedMinHeight     uint32
	CachedMaxHeight     uint32
	CachedBlocksBytes   sys.SyncInt
	MaxCachedBlocksSize sys.SyncInt

	// DiscardedBlocks are the blocks we do not want to fetch anymore.
	// The value tells whether we know the block to be invalid:
	//   true  - the block (or one of its ancestors) failed verification. A peer
	//           announcing it is misbehaving, so we ban it.
	//   false - we only gave up on downloading it. Nobody is to blame and the block
	//           may well be valid, so if a peer announces its header again, we undo
	//           the discard and fetch it once more.
	DiscardedBlocks map[btc.BIDX]bool = make(map[btc.BIDX]bool)

	HeadersReceived sys.SyncInt

	NeverTrustBlocks bool // set by "-ntrust" switch
)

/*
func check_cache() {
	var lowest_h uint32
	for h, idxs := range CachedBlocksIdx {
		if lowest_h == 0 || h < lowest_h {
			lowest_h = h
		}
		if h < CachedMinHeight {
			fmt.Println(h, CachedMinHeight)
			panic("h < CachedMinHeight")
		}
		for _, bl := range idxs {
			if bl.BlockTreeNode.Height != h {
				panic("bl.BlockTreeNode.Height != h")
			}
		}
	}
	if lowest_h != CachedMinHeight {
		fmt.Println(lowest_h, CachedMinHeight)
		panic("lowest_h != CachedMinHeight")
	}
}
*/

func CachedBlocksLen() (l int) {
	CachedBlocksMutex.Lock()
	l = len(CachedBlocksIdx)
	CachedBlocksMutex.Unlock()
	return
}

func CachedBlocksAdd(newbl *BlockRcvd) {
	CachedBlocksMutex.Lock()
	//check_cache()
	height := newbl.BlockTreeNode.Height
	idxrec, ok := CachedBlocksIdx[height]
	if !ok {
		if len(CachedBlocksIdx) == 0 || height < CachedMinHeight {
			CachedMinHeight = height
		}
		if height > CachedMaxHeight {
			CachedMaxHeight = height
		}
		CachedBlocksIdx[height] = []*BlockRcvd{newbl}
	} else {
		CachedBlocksIdx[height] = append(idxrec, newbl)
		//fmt.Println(len(idxrec)+1, "blocks at height", height)
	}
	CachedBlocksBytes.Add(newbl.Size)
	if CachedBlocksBytes.Get() > MaxCachedBlocksSize.Get() {
		MaxCachedBlocksSize.Store(CachedBlocksBytes.Get())
	}
	CachedBlocksMutex.Unlock()
}

// caller must hold CachedBlocksMutex
func cachedBlocksDel(oldbl *BlockRcvd) {
	height := oldbl.BlockTreeNode.Height
	if idxrec, ok := CachedBlocksIdx[height]; ok {
		if len(idxrec) == 1 {
			delete(CachedBlocksIdx, height)
			if CachedMinHeight == height && len(CachedBlocksIdx) > 0 {
				for {
					CachedMinHeight++
					if _, ok := CachedBlocksIdx[uint32(CachedMinHeight)]; ok {
						break
					}
				}
			}
		} else {
			if i := slices.Index(idxrec, oldbl); i >= 0 {
				CachedBlocksIdx[height] = slices.Delete(idxrec, i, i+1)
			} else {
				panic("CachedBlocksDel called on block that is in CachedBlocksIdx but does not point back to it")
			}
		}
	} else {
		panic("CachedBlocksDel called on block that is not in CachedBlocksIdx")
	}
	CachedBlocksBytes.Add(-oldbl.Size)
}

func CachedBlocksDel(oldbl *BlockRcvd) {
	CachedBlocksMutex.Lock()
	cachedBlocksDel(oldbl)
	CachedBlocksMutex.Unlock()
}

// resetLastCommitedHeaderBelow moves LastCommitedHeader to root.Parent if
// LastCommitedHeader is root itself or any of root's descendants - i.e. if it
// sits inside the branch that is about to be removed by DeleteBranch().
// Call with MutexRcv locked. Returns true if it was moved.
func resetLastCommitedHeaderBelow(root *chain.BlockTreeNode) bool {
	for n := LastCommitedHeader; n != nil && n.Height >= root.Height; n = n.Parent {
		if n == root {
			LastCommitedHeader = root.Parent
			return true
		}
	}
	return false
}

// raiseLastCommitedHeader moves LastCommitedHeader to the highest of the blocks that we
// still want to get, if any is higher. Otherwise we would not fetch the blocks of the other
// branches, as the peers announcing their headers again do not move LastCommitedHeader.
// Make sure to call it with MutexRcv locked and BlockIndexAccess unlocked.
func raiseLastCommitedHeader() {
	common.BlockChain.BlockIndexAccess.Lock()
	for idx, b2g := range BlocksToGet {
		// make sure that the node is still in the tree
		if n := b2g.BlockTreeNode; n.Height > LastCommitedHeader.Height && common.BlockChain.BlockIndex[idx] == n {
			LastCommitedHeader = n
		}
	}
	common.BlockChain.BlockIndexAccess.Unlock()
}

// CachedBlocksAvgSize returns the average size of the cached blocks or zero if there
// are too few of them to tell.
func CachedBlocksAvgSize() (size int) {
	CachedBlocksMutex.Lock()
	if cnt := len(CachedBlocksIdx); cnt >= 100 {
		size = CachedBlocksBytes.Get() / cnt
	}
	CachedBlocksMutex.Unlock()
	return
}

// BlocksReady returns how many blocks above the given height we have, before the first missing one.
func BlocksReady(height uint32) uint32 {
	lowest := LowestIndexToBlocksToGet.Load()
	if lowest == 0 {
		return uint32(CachedBlocksLen()) // nothing more to get
	}
	if lowest <= height {
		return 0
	}
	return lowest - height - 1
}

// DiscardBlock marks the given block, and all of its descendants, as not to be
// fetched. Set invalid to true only if the block has actually failed verification -
// see the comment at DiscardedBlocks. The tree nodes are left in place - see
// DiscardBranch() if you also need them gone.
// Make sure to call it with MutexRcv locked and BlockIndexAccess unlocked.
func DiscardBlock(n *chain.BlockTreeNode, invalid bool) {
	moved := resetLastCommitedHeaderBelow(n)
	nodes := common.BlockChain.BranchNodesLocked(n)
	CachedBlocksMutex.Lock()
	for _, nd := range nodes {
		discardBlock(nd, invalid)
	}
	CachedBlocksMutex.Unlock()
	if moved {
		raiseLastCommitedHeader()
	}
}

// DiscardBranch does what DiscardBlock() does, but additionally removes the given
// block and all of its descendants from the chain's tree. Use it for the blocks that
// we know are invalid, so their hashes are remembered in DiscardedBlocks and we do
// not fetch them again when a peer re-announces the header.
// Make sure to call it with MutexRcv locked and BlockIndexAccess unlocked.
func DiscardBranch(n *chain.BlockTreeNode) {
	// do the bookkeeping first - after DeleteBranch() the child links are gone
	DiscardBlock(n, true)
	common.BlockChain.DeleteBranch(n, nil)
	common.CountSafe("BlockBranchDiscrd")
}

// discardBlock does the bookkeeping for the given node only (not its children).
// caller must hold both MutexRcv and CachedBlocksMutex
func discardBlock(n *chain.BlockTreeNode, invalid bool) {
	bidx := n.BlockHash.BIdx()
	// never downgrade a block that we already know to be invalid
	DiscardedBlocks[bidx] = invalid || DiscardedBlocks[bidx]
	delete(ReceivedBlocks, bidx)
	delete(BlocksToGetFailed, bidx)
	if _, ok := BlocksToGet[bidx]; ok {
		DelB2G(bidx) // no point in fetching it anymore
		common.CountSafe("BlockDiscardB2G")
	}
	if cl, ok := CachedBlocksIdx[n.Height]; ok {
		for _, clb := range cl {
			if clb.BlockTreeNode == n {
				cachedBlocksDel(clb)
				common.CountSafe("BlockDiscardCach")
				break
			}
		}
	}
}

// blockDlAborted must be called whenever a peer stops downloading a block without
// completing it (i.e. when its record gets removed from c.GetBlockInProgress, while
// the block stays in BlocksToGet). Otherwise the block's InProgress counter leaks and
// after MaxBlockAtOnce of such events nobody is ever asked for this block again.
// Make sure to call it with MutexRcv locked.
func blockDlAborted(idx btc.BIDX) {
	// The record may be a new one (re-created after we had given up on the block),
	// so make sure to never go below zero.
	if b2g := BlocksToGet[idx]; b2g != nil && b2g.InProgress > 0 {
		b2g.InProgress--
	}
}

// dropBlockData must be called when the block's data that we have just received (or
// assembled from a compact block) turned out to be corrupt, while the block stays in
// BlocksToGet. It puts back the previous raw data and removes everything extracted
// from the corrupt copy. Otherwise PostCheckBlock() would use the left-over tx list
// for verifying the next copy we receive - failing it and getting its sender banned.
func (b2g *OneBlockToGet) dropBlockData(prev_raw []byte) {
	b2g.Block.Raw = prev_raw
	b2g.Block.BlockWeight, b2g.TotalInputs = 0, 0
	b2g.Block.TxCount, b2g.Block.TxOffset = 0, 0
	b2g.Block.Txs = nil
}

func AddB2G(b2g *OneBlockToGet) {
	bidx := b2g.Block.Hash.BIdx()
	BlocksToGet[bidx] = b2g
	bh := b2g.BlockTreeNode.Height
	IndexToBlocksToGet[bh] = append(IndexToBlocksToGet[bh], bidx)
	if LowestIndexToBlocksToGet.Load() == 0 || bh < LowestIndexToBlocksToGet.Load() {
		LowestIndexToBlocksToGet.Store(bh)
	}
}

func DelB2G(idx btc.BIDX) {
	b2g := BlocksToGet[idx]
	if b2g == nil {
		fmt.Println("DelB2G - not found")
		return
	}

	bh := b2g.BlockTreeNode.Height
	iii := IndexToBlocksToGet[bh]
	if len(iii) > 1 {
		var n []btc.BIDX
		for _, cidx := range iii {
			if cidx != idx {
				n = append(n, cidx)
			}
		}
		if len(n)+1 != len(iii) {
			fmt.Println("DelB2G - index not found")
		}
		IndexToBlocksToGet[bh] = n
	} else {
		if iii[0] != idx {
			fmt.Println("DelB2G - index not matching")
		}
		delete(IndexToBlocksToGet, bh)
		if bh == LowestIndexToBlocksToGet.Load() {
			if len(IndexToBlocksToGet) > 0 {
				for LowestIndexToBlocksToGet.Add(1); ; LowestIndexToBlocksToGet.Add(1) {
					if _, ok := IndexToBlocksToGet[LowestIndexToBlocksToGet.Load()]; ok {
						break
					}
				}
			} else {
				LowestIndexToBlocksToGet.Store(0)
			}
		}
	}

	delete(BlocksToGet, idx)
}
