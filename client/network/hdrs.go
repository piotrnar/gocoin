package network

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

const (
	// If the newest header we have is not older than this, our header chain is at the network's tip.
	HeadersSyncDoneMargin = 6 * 3600

	PH_STATUS_NEW   = 1
	PH_STATUS_FRESH = 2
	PH_STATUS_OLD   = 3
	PH_STATUS_ERROR = 4
	PH_STATUS_FATAL = 5
	PH_STATUS_UNCON = 6 // the header does not connect to any block that we know
)

func (c *OneConnection) ProcessNewHeader(hdr []byte) (int, *OneBlockToGet) {
	var ok bool
	var b2g *OneBlockToGet
	bl, _ := btc.NewBlock(hdr)

	c.Mutex.Lock()
	c.InvStore(MSG_BLOCK, bl.Hash.Hash[:])
	c.Mutex.Unlock()

	bidx := bl.Hash.BIdx()

	if invalid, ok := DiscardedBlocks[bidx]; ok {
		if invalid {
			common.CountSafe("HdrRejected")
			//fmt.Println("", bl.Hash.String(), "-header for already rejected block")
			return PH_STATUS_FATAL, nil
		}
		// We only gave up on downloading this one - it was never proven invalid.
		// Somebody is announcing it again, so give it another chance.
		common.CountSafe("HdrUndiscarded")
		delete(DiscardedBlocks, bidx)
	}

	if _, ok = ReceivedBlocks[bidx]; ok {
		common.CountSafe("HeaderOld")
		//fmt.Println("", i, bl.Hash.String(), "-already received")
		return PH_STATUS_OLD, nil
	}

	if b2g, ok = BlocksToGet[bidx]; ok {
		common.CountSafe("HeaderFresh")
		//fmt.Println(c.PeerAddr.Ip(), "block", bl.Hash.String(), " not new but get it")
		b2g.addFetchSource(c)
		return PH_STATUS_FRESH, b2g
	}

	common.CountSafe("HeaderNew")
	//fmt.Println("", i, bl.Hash.String(), " - NEW!")

	// Lock order: never take the config mutex (common.Get/Set, LastTrustedBlockMatch)
	// while holding BlockIndexAccess, as common.ApplyLTB() locks them the other way
	// around. So hold BlockIndexAccess only for the part that needs the block index.
	var node *chain.BlockTreeNode
	var dos, unconnected bool
	var er error
	func() {
		common.BlockChain.BlockIndexAccess.Lock()
		defer common.BlockChain.BlockIndexAccess.Unlock()
		// The node may still be in the tree - when we are reviving a block that we had
		// previously given up on (DiscardBlock() leaves the tree nodes in place).
		// Such a node has only the header (BlockSize is zero) and we got here because
		// the block is neither received nor being fetched. Its header has passed
		// PreCheckBlock() already, when we were creating the node. Do not call it
		// again, as it rejects (as a duplicate) any block that is present in the tree,
		// which would make us unable to ever fetch this block (nor any of its
		// descendants), while punishing each peer that announces it.
		if n, have_node := common.BlockChain.BlockIndex[bidx]; have_node && n.BlockSize == 0 && n.Parent != nil {
			node = n
			bl.Height = n.Height
			bl.MedianPastTime = n.Parent.GetMedianTimePast()
			common.CountSafe("HeaderRevived")
			return
		}
		if dos, unconnected, er = common.BlockChain.PreCheckBlock(bl); er != nil {
			return
		}
		node = common.BlockChain.AcceptHeader(bl)
	}()

	if er != nil {
		common.CountSafe("PreCheckBlockFail")
		if c.X.Authorized {
			fmt.Println("Error from PreCheckBlock", bl.Height, bl.Hash.String(), "\n  ", er.Error(), "  dos:", dos, "  ts:", bl.BlockTime(), "/", time.Now().Unix())
		}
		if dos {
			return PH_STATUS_FATAL, nil
		} else if unconnected {
			return PH_STATUS_UNCON, nil
		} else {
			return PH_STATUS_ERROR, nil
		}
	}

	b2g = &OneBlockToGet{Started: c.LastMsgTime, Block: bl, BlockTreeNode: node, InProgress: 0}
	AddB2G(b2g)
	if node.Height > LastCommitedHeader.Height {
		LastCommitedHeader = node
		if !HeadersSyncDone.Get() && node.Timestamp()+HeadersSyncDoneMargin > uint32(time.Now().Unix()) {
			HeadersSyncDone.Set()
			fmt.Println("All headers fetched up to", node.Height, "after", time.Since(common.StartTime).String(),
				"- block chain at", common.Last.BlockHeight())
		}
		//fmt.Println("LastCommitedHeader:", LastCommitedHeader.Height, "-change to", LastCommitedHeader.BlockHash.String())
	} else {
		//fmt.Println("LastCommitedHeader:", LastCommitedHeader.Height, "new:", node.Height, "-keep!")
	}

	if common.LastTrustedBlockMatch(node.BlockHash) {
		fmt.Println("Found LastTrustedBlock at height", node.Height, "after",
			time.Since(common.StartTime).String(), common.Last.BlockHeight(), btc.EcdsaVerifyCnt())
		common.Set(&common.LastTrustedBlockHeight, node.Height)
		for node != nil {
			node.Trusted.Set()
			node = node.Parent
		}
	}
	b2g.Block.Trusted.Store(b2g.BlockTreeNode.Trusted.Get())

	if !doingChainSync() {
		b2g.OnlyFetchFrom = []uint64{c.PeerAddr.UniqID()}
	}
	return PH_STATUS_NEW, b2g
}

// addFetchSource remembers that the given peer also has this block, so we are allowed
// to fetch it from him. It does nothing for the blocks that are not pinned to any peer.
// Make sure to call it with MutexRcv locked.
func (b2g *OneBlockToGet) addFetchSource(c *OneConnection) {
	if len(b2g.OnlyFetchFrom) == 0 {
		return // it can be fetched from anyone anyway
	}
	if uid := c.PeerAddr.UniqID(); !slices.Contains(b2g.OnlyFetchFrom, uid) {
		b2g.OnlyFetchFrom = append(b2g.OnlyFetchFrom, uid)
	}
}

func (c *OneConnection) HandleHeaders(pl []byte) (new_headers_got int) {
	var highest_block_found uint32
	var unconnected bool

	c.MutexSetBool(&c.X.GetHeadersInProgress, false)

	b := bytes.NewReader(pl)
	cnt, e := btc.ReadVLen(b)
	if e != nil {
		fmt.Println("HandleHeaders:", e.Error(), c.PeerAddr.Ip())
		return
	}

	if cnt > 2000 {
		fmt.Println("HandleHeaders: too many headers", cnt, c.PeerAddr.Ip(), c.Node.Agent)
		c.DoS("HdrErrX")
		return
	}

	HeadersReceived.Add(1)

	if cnt > 0 {
		MutexRcv.Lock()
		defer MutexRcv.Unlock()

		for i := 0; i < int(cnt) && !unconnected; i++ {
			hdr := make([]byte, 80)

			if n, _ := b.Read(hdr); n != 80 {
				fmt.Println("HandleHeaders: pl too short 1", c.PeerAddr.Ip(), c.Node.Agent)
				c.DoS("HdrErr1")
				return
			}

			if _, e = btc.ReadVLen(b); e != nil {
				fmt.Println("HandleHeaders: pl too short 2", c.PeerAddr.Ip(), c.Node.Agent)
				c.DoS("HdrErr2")
				return
			}

			sta, b2g := c.ProcessNewHeader(hdr)
			if b2g == nil {
				switch sta {
				case PH_STATUS_FATAL:
					//fmt.Println("c.DoS(BadHeader)")
					c.DoS("BadHeader")
					return
				case PH_STATUS_ERROR:
					//fmt.Println("c.Misbehave(BadHeader)")
					c.Misbehave("BadHeader", 50) // do it 20 times and you are banned
				case PH_STATUS_UNCON:
					// We do not know the parent of this header, so we are missing some
					// blocks that the peer has. Ask him for the headers (see below).
					// The remaining headers of this message would not connect either,
					// so skip them - not to punish the peer for each one of them.
					common.CountSafe("HdrUnconnected")
					c.Misbehave("HdrUnconnected", 50)
					unconnected = true
				}
			} else {
				if sta == PH_STATUS_NEW {
					if cnt == 1 {
						b2g.SendInvs = true
					}
					new_headers_got++
				}
				if b2g.Block.Height > highest_block_found {
					highest_block_found = b2g.Block.Height
				}
				if c.Node.Height < b2g.Block.Height {
					c.Mutex.Lock()
					c.Node.Height = b2g.Block.Height
					c.Mutex.Unlock()
				}
				c.MutexSetBool(&c.X.GetBlocksDataNow, true)
				if b2g.TmPreproc.IsZero() { // do not overwrite TmPreproc (in case of PH_STATUS_FRESH)
					b2g.TmPreproc = time.Now()
				}
			}
		}
	} else {
		common.CountSafe("EmptyHeadersRcvd")
		HeadersReceived.Add(4)
	}

	c.Mutex.Lock()
	c.X.LastHeadersEmpty = highest_block_found <= c.X.LastHeadersHeightAsk
	c.X.TotalNewHeadersCount += new_headers_got
	if unconnected {
		c.X.AllHeadersReceived = false // this makes Tick() to send "getheaders"
	} else if new_headers_got == 0 {
		c.X.AllHeadersReceived = true
	}
	c.Mutex.Unlock()

	return
}

func (c *OneConnection) ReceiveHeadersNow() {
	c.Mutex.Lock()
	if c.X.Debug {
		fmt.Println(c.ConnID, "- ReceiveHeadersNow()")
	}
	c.X.AllHeadersReceived = false
	c.Mutex.Unlock()
}

// GetHeaders handles getheaders protocol command.
// https://en.bitcoin.it/wiki/Protocol_specification#getheaders
func (c *OneConnection) GetHeaders(pl []byte) {
	h2get, hashstop, e := parseLocatorsPayload(pl)

	if e != nil {
		//fmt.Println(time.Now().Format("2006-01-02 15:04:05"), c.ConnID, "GetHeaders: error parsing payload from", c.PeerAddr.Ip(), c.Node.Agent, e.Error())
		c.DoS("BadGetHdrsA")
		return
	}

	if len(h2get) > 101 || hashstop == nil {
		//fmt.Println("GetHeaders: too many locators", len(h2get), "or missing hashstop", hashstop, "from", c.PeerAddr.Ip(), c.Node.Agent, e.Error())
		c.DoS("BadGetHdrsB")
		return
	}

	if len(h2get) == 0 {
		h2get = append(h2get, hashstop) // no locator, so the peer wants to start from this block
	}

	// Only serve the headers of the blocks that we have, as the peer may then ask us
	// for these blocks. LastCommitedHeader may be far ahead of what we have fetched.
	// Never lock Last.Mutex while holding BlockIndexAccess (see GetBlocks)
	common.Last.Mutex.Lock()
	last_block := common.Last.Block
	common.Last.Mutex.Unlock()

	common.BlockChain.BlockIndexAccess.Lock()
	active := activeChainNodes(last_block)
	from := findLocator(active, h2get)
	if from < 0 {
		common.CountSafe("GetHeadersBadBlock")
		from = 0 // nothing in common, so start from the genesis block
	}
	nodes := active[from+1:]
	nodes = nodes[:min(len(nodes), 2000)]
	resp := make([]byte, 0, 9+81*len(nodes))
	resp = resp[:btc.PutVlen(resp[:9], len(nodes))]
	for _, n := range nodes {
		resp = append(append(resp, n.BlockHeader[:]...), 0) // 81st byte is always zero
	}
	common.BlockChain.BlockIndexAccess.Unlock()

	c.SendRawMsg("headers", resp, false)
}

// activeChain has the nodes of our main chain, indexed by height. Use activeChainNodes() to get it.
var activeChain []*chain.BlockTreeNode

// activeChainNodes returns all the blocks from the genesis up to the given one, indexed by height.
// It only needs to go through the blocks that have changed since the last call.
// Make sure to call it with BlockIndexAccess locked and do not use the result after unlocking it.
func activeChainNodes(last *chain.BlockTreeNode) []*chain.BlockTreeNode {
	if cnt := int(last.Height) + 1; cnt <= len(activeChain) {
		clear(activeChain[cnt:])
		activeChain = activeChain[:cnt]
	} else {
		activeChain = append(activeChain, make([]*chain.BlockTreeNode, cnt-len(activeChain))...)
	}
	// if a node is already there, then so are all its parents
	for n := last; n != nil && activeChain[n.Height] != n; n = n.Parent {
		activeChain[n.Height] = n
	}
	return activeChain
}

// findLocator returns the height of the first block from the locator that is in our main chain, or -1 if there is none.
// The locator may start with blocks of another branch (e.g. after a reorg), so they must be skipped.
// Make sure to call it with BlockIndexAccess locked.
func findLocator(active []*chain.BlockTreeNode, locator []*btc.Uint256) int {
	for _, h := range locator {
		if n := common.BlockChain.BlockIndex[h.BIdx()]; n != nil && int(n.Height) < len(active) && active[n.Height] == n {
			return int(n.Height)
		}
	}
	return -1
}

func (c *OneConnection) sendGetHeaders() {
	MutexRcv.Lock()
	lb := LastCommitedHeader
	MutexRcv.Unlock()
	top_height := lb.Height
	min_height := int(lb.Height) - chain.MovingCheckopintDepth
	if min_height < 0 {
		min_height = 0
	}

	var cnt uint64
	var step int
	step = 1
	hashes := make([]byte, 0, 50*32)
	for cnt < 50 /*it should never get that far, but just in case...*/ {
		hashes = append(hashes, lb.BlockHash.Hash[:]...)
		cnt++
		//fmt.Println(" geth", cnt, "height", lb.Height, lb.BlockHash.String())
		if int(lb.Height) <= min_height {
			break
		}
		for tmp := 0; tmp < step && lb != nil && int(lb.Height) > min_height; tmp++ {
			lb = lb.Parent
		}
		if lb == nil {
			break
		}
		if cnt >= 10 {
			step = step * 2
		}
	}

	bmsg := bytes.NewBuffer(make([]byte, 0, 4+9+len(hashes)+32))
	binary.Write(bmsg, binary.LittleEndian, common.Version)
	btc.WriteVlen(bmsg, cnt)
	bmsg.Write(hashes)
	bmsg.Write(make([]byte, 32)) // null_stop

	c.SendRawMsg("getheaders", bmsg.Bytes(), false)
	c.X.LastHeadersHeightAsk = top_height
	c.MutexSetBool(&c.X.GetHeadersInProgress, true)
	c.X.GetHeadersTimeOutAt = time.Now().Add(GetHeadersTimeout)
	c.X.GetHeadersSentAtPingCnt = c.X.PingSentCnt

	/*if c.X.Debug {
		fmt.Println(c.ConnID, "- GetHeadersSentAtPingCnt", c.X.GetHeadersSentAtPingCnt)
	}*/
}
