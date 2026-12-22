package main

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/network"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
)

func openTestChain(t testing.TB) {
	dir := t.TempDir() + string(os.PathSeparator)
	common.GocoinHomeDir = dir
	os.Mkdir(common.TempBlocksDir(), 0700)
	g := btc.NewUint256FromString("000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f")
	common.BlockChain = chain.NewChainExt(dir, g, false, nil, &chain.BlockDBOpts{MaxCachedBlocks: 10})
	t.Cleanup(common.BlockChain.Close)
	common.Last.SetBlock(common.BlockChain.LastBlock())
	network.LastCommitedHeader = common.BlockChain.LastBlock()
	clear(network.CachedBlocksIdx)
}

func makeTestBlock(t testing.TB, parent *chain.BlockTreeNode, value uint64, tag byte) *btc.Block {
	tx := &btc.Tx{Version: 1}
	ti := &btc.TxIn{Sequence: 0xffffffff, ScriptSig: []byte{1, 1, tag}}
	ti.Input.Vout = 0xffffffff
	tx.TxIn = []*btc.TxIn{ti}
	tx.TxOut = []*btc.TxOut{{Value: value, Pk_script: []byte{0x51}}}
	tx.SetHash(tx.SerializeNew())
	raw := make([]byte, 80)
	raw[0] = 1
	copy(raw[4:36], parent.BlockHash.Hash[:])
	copy(raw[36:68], tx.Hash.Hash[:])
	binary.LittleEndian.PutUint32(raw[68:72], 1300000000)
	binary.LittleEndian.PutUint32(raw[72:76], 0x1d00ffff)
	raw = append(raw, 1)
	raw = append(raw, tx.SerializeNew()...)
	bl, er := btc.NewBlock(raw)
	if er != nil {
		t.Fatal(er)
	}
	bl.Height = parent.Height + 1
	if er = common.BlockChain.PostCheckBlock(bl); er != nil {
		t.Fatal(er)
	}
	return bl
}

func cacheTestBlock(bl *btc.Block) *network.BlockRcvd {
	common.BlockChain.BlockIndexAccess.Lock()
	n := common.BlockChain.AcceptHeader(bl)
	common.BlockChain.BlockIndexAccess.Unlock()
	if n.Height > network.LastCommitedHeader.Height {
		network.LastCommitedHeader = n
	}
	rb := &network.BlockRcvd{Block: bl, BlockTreeNode: n, OneReceivedBlock: &network.OneReceivedBlock{TmStart: time.Now()}, Size: len(bl.Raw)}
	network.CachedBlocksAdd(rb)
	return rb
}

// TestInvalidCachedBlock checks that an invalid block taken from the cache gets removed
// from there exactly once and that it does not affect the other block at the same height.
func TestInvalidCachedBlock(t *testing.T) {
	openTestChain(t)
	parent := common.BlockChain.LastBlock()
	cacheTestBlock(makeTestBlock(t, parent, 51e8, 1)) // the coinbase takes too much
	if retry_cached_blocks() || network.CachedBlocksLen() != 0 || common.BlockChain.LastBlock() != parent {
		t.Fatal("the invalid block was not discarded")
	}

	good := cacheTestBlock(makeTestBlock(t, parent, 50e8, 2))
	cacheTestBlock(makeTestBlock(t, parent, 51e8, 3)) // the last one is tried first
	if !retry_cached_blocks() {
		t.Fatal("the valid block is gone from the cache")
	}
	if retry_cached_blocks() || common.BlockChain.LastBlock() != good.BlockTreeNode {
		t.Fatal("the valid block was not accepted")
	}
}

// TestDiskCache processes blocks that are cached on disk, with one of them being invalid.
func TestDiskCache(t *testing.T) {
	openTestChain(t)
	const cnt, invalid = 30, 25
	parent := common.BlockChain.LastBlock()
	for i := 1; i <= cnt; i++ {
		value := uint64(50e8)
		if i == invalid {
			value++
		}
		bl := makeTestBlock(t, parent, value, byte(i))
		fn := common.TempBlocksDir() + bl.Hash.String()
		if er := os.WriteFile(fn, bl.Raw, 0600); er != nil {
			t.Fatal(er)
		}
		os.WriteFile(fn+".hashes", bl.Txs[0].Hash.Hash[:], 0600)
		rec := cacheTestBlock(bl)
		rec.BlockExtraInfo = &btc.BlockExtraInfo{VerifyFlags: bl.VerifyFlags, Height: bl.Height}
		rec.Block = nil
		parent = rec.BlockTreeNode
	}
	highestAcceptedBlock = 0
	for retry_cached_blocks() {
	}
	if h := common.BlockChain.LastBlock().Height; h != invalid-1 {
		t.Fatal("chain at height", h)
	}
	if network.CachedBlocksLen() != 0 {
		t.Fatal("descendants of the invalid block still in the cache")
	}
	for i := 0; ; i++ { // some of the discarded ones may still be loading
		if fs, _ := os.ReadDir(common.TempBlocksDir()); len(fs) == 0 {
			break
		} else if i == 100 {
			t.Fatal("files left in the disk cache:", len(fs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
