package btc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/piotrnar/gocoin/lib/others/sys"
)

type Block struct {
	Raw               []byte
	Hash              *Uint256
	Txs               []*Tx
	TxCount, TxOffset int // Number of transactions and byte offset to the first one
	TotalInputs       int
	BlockWeight       uint
	Trusted           sys.SyncBool // if the block is trusted, we do not check signatures and some other things...
	BlockExtraInfo                 // If we cache block packed (between downloading and comitting), this data has to be preserved
	LastKnownHeight   uint32
	TxIndex           *BlockTxIndex // Set by BuildTxIndex()
	MedianPastTime    uint32        // Set in PreCheckBlock() .. last used in PostCheckBlock()
}

// BlockTxIndex allows to find things inside the block, without going through all its transactions
type BlockTxIndex struct {
	ByHash map[[32]byte]int // index of the transaction in Block.Txs

	// How many inputs (not counting the coinbase's one) and outputs there are before the given
	// transaction. The last element (one after the last transaction) has the total numbers.
	InsBefore, OutsBefore []int
}

type BlockUserInfo struct {
	// These flags are set in BuildTxList() used later (e.g. by script.VerifyTxScript):
	NoWitnessSize int
	PaidTxsWeight uint

	NMonTxCnt    uint
	NMonTxSize   uint
	NMonTxWeight uint
}

type BlockExtraInfo struct {
	VerifyFlags uint32
	Height      uint32
}

func NewBlockX(data []byte, hash *Uint256) (bl *Block, er error) {
	bl = new(Block)
	bl.Hash = hash
	er = bl.UpdateContent(data)
	return
}

// tha data may contain only the header (80 bytes)
func NewBlock(data []byte) (bl *Block, er error) {
	if len(data) < 80 {
		er = errors.New("Block too short")
		return
	}
	return NewBlockX(data, NewSha2Hash(data[:80]))
}

// clean all the transactions
func (bl *Block) Clean() {
	if bl.TxIndex != nil {
		txIndexPool.Put(bl.TxIndex)
		bl.TxIndex = nil
	}
	for _, t := range bl.Txs[1:] {
		t.Clean()
	}
}

// tha data may contain only the header (80 bytes)
func (bl *Block) UpdateContent(data []byte) error {
	if len(data) < 80 {
		return errors.New("Block too short")
	}
	bl.Raw = data
	if len(data) > 80 {
		bl.TxCount, bl.TxOffset = txVLen(data[80:])
		if bl.TxOffset == 0 {
			return errors.New("block's txn_count field corrupt - RPC_Result:bad-blk-length")
		}
		bl.TxOffset += 80
	}
	return nil
}

func (bl *Block) Version() uint32 {
	return binary.LittleEndian.Uint32(bl.Raw[0:4])
}

func (bl *Block) ParentHash() []byte {
	return bl.Raw[4:36]
}

func (bl *Block) MerkleRoot() []byte {
	return bl.Raw[36:68]
}

func (bl *Block) BlockTime() uint32 {
	return binary.LittleEndian.Uint32(bl.Raw[68:72])
}

func (bl *Block) Bits() uint32 {
	return binary.LittleEndian.Uint32(bl.Raw[72:76])
}

// BuildTxListExt parses a block's transactions and adds them to the structure.
//
//	dohash - set it to false if you do not ened TxIDs (it is much faster then)
//
// returns error if block data inconsistent
func (bl *Block) BuildTxListExt(dohash bool) (e error) {
	if bl.TxCount == 0 {
		bl.TxCount, bl.TxOffset = txVLen(bl.Raw[80:])
		if bl.TxCount == 0 || bl.TxOffset == 0 {
			e = errors.New("block's txn_count field corrupt - RPC_Result:bad-blk-length")
			return
		}
		bl.TxOffset += 80
	}
	if bl.TxCount < 0 || bl.TxCount > len(bl.Raw)-bl.TxOffset {
		return errors.New("block's txn_count field too large - RPC_Result:bad-blk-length")
	}
	bl.Txs = make([]*Tx, bl.TxCount)
	bl.TxIndex = nil

	offs := bl.TxOffset
	if !dohash {
		bl.BlockWeight = 4 * (80 + uint(VLenSize(uint64(bl.TxCount))))
		for i := 0; i < bl.TxCount; i++ {
			tx, n := NewTx(bl.Raw[offs:])
			if tx == nil || n == 0 {
				e = errors.New("NewTx failed")
				bl.Txs = bl.Txs[:i] // make sure we don't leave any nil pointers in bl.Txs
				break
			}
			tx.Raw = bl.Raw[offs : offs+n]
			tx.Size = uint32(len(tx.Raw))
			bl.TotalInputs += len(tx.TxIn)
			if i == 0 {
				for _, ou := range tx.TxOut {
					ou.WasCoinbase = true
				}
			}
			bl.BlockWeight += uint(3*tx.NoWitSize + tx.Size)
			bl.Txs[i] = tx
			offs += n
		}
		if e == nil {
			bl.cutTrailingData(offs)
		}
		return
	}

	var wg sync.WaitGroup
	block_weight := 4 * (80 + uint64(VLenSize(uint64(bl.TxCount))))
	do_txs := func(txlist []*Tx) {
		var buf []byte // re-used for each segwit tx
		for _, tx := range txlist {
			coinbase := tx == bl.Txs[0]
			tx.Size = uint32(len(tx.Raw))
			if coinbase {
				for _, ou := range tx.TxOut {
					ou.WasCoinbase = true
				}
			}
			if tx.SegWit != nil {
				if cap(buf) < int(tx.NoWitSize) {
					buf = make([]byte, 0, max(4096, tx.NoWitSize))
				}
				buf = tx.appendSerialized(buf[:0], false)
				tx.Hash.Calc(buf)
				if !coinbase {
					tx.wTxID.Calc(tx.Raw)
				}
			} else {
				tx.Hash.Calc(tx.Raw)
				if tx.NoWitSize != tx.Size {
					panic("tx.NoWitSize != tx.Size")
				}
			}
			weight := uint64(3*tx.NoWitSize + tx.Size)
			atomic.AddUint64(&block_weight, weight)
		}
		wg.Done()
	}

	const TXS_PACK_SIZE = 32 * 1024
	var pack_start_idx int
	pack_start_offs := offs
	for i := 0; i < bl.TxCount; i++ {
		tx, n := NewTx(bl.Raw[offs:])
		if tx == nil || n == 0 {
			e = errors.New("NewTx failed")
			bl.Txs = bl.Txs[:i] // make sure we don't leave any nil pointers in bl.Txs
			break
		}
		tx.Raw = bl.Raw[offs : offs+n]
		bl.TotalInputs += len(tx.TxIn)
		bl.Txs[i] = tx
		offs += n
		if offs-pack_start_offs >= TXS_PACK_SIZE {
			wg.Add(1)
			go do_txs(bl.Txs[pack_start_idx : i+1])
			pack_start_offs = offs
			pack_start_idx = i + 1
		}
	}
	if offs > pack_start_offs {
		wg.Add(1)
		go do_txs(bl.Txs[pack_start_idx:])
	}
	wg.Wait()
	bl.BlockWeight = uint(block_weight)
	if e == nil {
		bl.cutTrailingData(offs)
	}
	return
}

// cutTrailingData removes from bl.Raw any data that follows the last transaction.
// Satoshi's client ignores such data when it decodes a block (it is not covered
// by the block's hash), so we must not reject the block either - but neither
// should we store it on disk nor send it to the other peers.
func (bl *Block) cutTrailingData(end int) {
	if end < len(bl.Raw) {
		bl.Raw = bl.Raw[:end:end]
	}
}

func (bl *Block) GetUserInfo() (res *BlockUserInfo) {
	res = new(BlockUserInfo)
	res.NoWitnessSize = 80 + VLenSize(uint64(bl.TxCount))
	for idx, tx := range bl.Txs {
		coinbase := idx == 0
		tx.Size = uint32(len(tx.Raw))
		res.NoWitnessSize += int(tx.NoWitSize)
		if !coinbase {
			weight := uint64(3*tx.NoWitSize + tx.Size)
			res.PaidTxsWeight += uint(weight)
			if tx.IsNonMonetary() {
				res.NMonTxCnt++
				res.NMonTxSize += uint(tx.Size)
				res.NMonTxWeight += uint(weight)
			}
		}
	}
	return
}

// BuildTxList parses a block's transactions and adds them to the structure, always calculating TX IDs.
func (bl *Block) BuildTxList() (e error) {
	return bl.BuildTxListExt(true)
}

var txIndexPool sync.Pool // the indexes get re-used after the block is cleaned

// BuildTxIndex fills bl.TxIndex, which is needed for committing the block. It is done at that time,
// if not before, but it takes a while, so better call it in advance (from a background task).
// The transactions' hashes must be already set.
func (bl *Block) BuildTxIndex() {
	var ins, outs int
	res, _ := txIndexPool.Get().(*BlockTxIndex)
	if res == nil {
		res = &BlockTxIndex{ByHash: make(map[[32]byte]int, len(bl.Txs))}
	}
	clear(res.ByHash)
	res.InsBefore = append(res.InsBefore[:0], 0)
	res.OutsBefore = append(res.OutsBefore[:0], 0)
	for i, tx := range bl.Txs {
		res.ByHash[tx.Hash.Hash] = i
		if i > 0 {
			ins += len(tx.TxIn)
		}
		outs += len(tx.TxOut)
		res.InsBefore = append(res.InsBefore, ins)
		res.OutsBefore = append(res.OutsBefore, outs)
	}
	bl.TxIndex = res
}

func GetBlockReward(height uint32) uint64 {
	return 50e8 >> (height / 210000)
}

func (bl *Block) MerkleRootMatch() bool {
	if bl.TxCount == 0 || len(bl.Txs) != bl.TxCount {
		return false
	}
	merkle, mutated := bl.GetMerkle()
	return !mutated && bytes.Equal(merkle, bl.MerkleRoot())
}

func (bl *Block) GetMerkle() (res []byte, mutated bool) {
	mtr := make([][32]byte, len(bl.Txs), 3*len(bl.Txs)) // make the buffer 3 times longer as we use append() inside CalcMerkle
	for i, tx := range bl.Txs {
		if tx == nil {
			fmt.Println("GetMerkle(): tx missing", i)
			mutated = true
			return
		}
		mtr[i] = tx.Hash.Hash
	}
	res, mutated = CalcMerkle(mtr)
	return
}
