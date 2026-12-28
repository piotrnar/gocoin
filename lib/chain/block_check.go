package chain

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/script"
)

// Make sure to call this function with ch.BlockIndexAccess locked
func (ch *Chain) PreCheckBlock(bl *btc.Block) (dos bool, maybelater bool, er error) {
	// Size limits
	if len(bl.Raw) < 80 {
		er = errors.New("CheckBlock() : size limits failed - RPC_Result:bad-blk-length")
		dos = true
		return
	}

	ver := bl.Version()
	if ver == 0 {
		er = errors.New("CheckBlock() : Block version 0 not allowed - RPC_Result:bad-version")
		dos = true
		return
	}

	// Check proof-of-work
	if !btc.CheckProofOfWork(bl.Hash, bl.Bits()) {
		er = errors.New("CheckBlock() : proof of work failed - RPC_Result:high-hash")
		dos = true
		return
	}

	// Check timestamp (must not be higher than now +2 hours)
	if int64(bl.BlockTime()) > time.Now().Unix()+2*60*60 {
		er = errors.New("CheckBlock() : block timestamp too far in the future - RPC_Result:time-too-new")
		dos = int64(bl.BlockTime()) > time.Now().Unix()+2*60*60+5*60 // mark it as DOS if more than 5 minutes over
		return
	}

	if prv, pres := ch.BlockIndex[bl.Hash.BIdx()]; pres {
		if prv.Parent == nil {
			// This is genesis block
			er = errors.New("Genesis")
			return
		} else {
			er = errors.New("CheckBlock: " + bl.Hash.String() + " already in - RPC_Result:duplicate")
			return
		}
	}

	prevblk, ok := ch.BlockIndex[btc.NewUint256(bl.ParentHash()).BIdx()]
	if !ok {
		er = errors.New("CheckBlock: " + bl.Hash.String() + " parent not found - RPC_Result:bad-prevblk")
		maybelater = true
		return
	}

	bl.Height = prevblk.Height + 1

	// Reject the block if it reaches into the chain deeper than our unwind buffer
	lst_now := ch.LastBlock()
	if prevblk != lst_now && int(lst_now.Height)-int(bl.Height) >= MovingCheckopintDepth {
		er = errors.New(fmt.Sprint("CheckBlock: btc.Block ", bl.Hash.String(),
			" hooks too deep into the chain: ", bl.Height, "/", lst_now.Height, " ",
			btc.NewUint256(bl.ParentHash()).String(), " - RPC_Result:bad-prevblk"))
		return
	}

	// Check proof of work
	gnwr := ch.GetNextWorkRequired(prevblk, bl.BlockTime())
	if bl.Bits() != gnwr {
		er = errors.New("CheckBlock: incorrect proof of work - RPC_Result:bad-diffbits")
		dos = true
		return
	}

	// Check timestamp against prev
	bl.MedianPastTime = prevblk.GetMedianTimePast()
	if bl.BlockTime() <= bl.MedianPastTime {
		er = errors.New("CheckBlock: block's timestamp is too early - RPC_Result:time-too-old")
		dos = true
		return
	}

	// BIP94 (testnet4): check the timestamp of the first block of each difficulty
	// adjustment interval against its parent, to prevent timewarp attacks.
	if ch.Consensus.Enforce_BIP94 && bl.Height%targetInterval == 0 &&
		int64(bl.BlockTime()) < int64(prevblk.Timestamp())-MaxTimewarp {
		er = errors.New("CheckBlock: block's timestamp is too early on diff adjustment block - RPC_Result:time-timewarp-attack")
		dos = true
		return
	}

	if ver < 2 && bl.Height >= ch.Consensus.BIP34Height ||
		ver < 3 && bl.Height >= ch.Consensus.BIP66Height ||
		ver < 4 && bl.Height >= ch.Consensus.BIP65Height {
		// bad block version
		erstr := fmt.Sprintf("0x%08x", ver)
		er = errors.New("CheckBlock() : Rejected Version=" + erstr + " block - RPC_Result:bad-version(" + erstr + ")")
		dos = true
		return
	}

	return
}

func (ch *Chain) GetBlockFlags(block_height uint32, block_time uint32) (flags uint32) {
	if block_time == 0 || block_time >= BIP16SwitchTime {
		flags = script.VER_P2SH
	}

	if block_height >= ch.Consensus.BIP66Height {
		flags |= script.VER_DERSIG
	}

	if block_height >= ch.Consensus.BIP65Height {
		flags |= script.VER_CLTV
	}

	if ch.Consensus.Enforce_CSV != 0 && block_height >= ch.Consensus.Enforce_CSV {
		flags |= script.VER_CSV
	}

	if ch.Consensus.Enforce_SEGWIT != 0 && block_height >= ch.Consensus.Enforce_SEGWIT {
		flags |= script.VER_WITNESS | script.VER_NULLDUMMY
	}

	if ch.Consensus.Enforce_Taproot != 0 && block_height >= ch.Consensus.Enforce_Taproot {
		flags |= script.VER_TAPROOT
	}

	return
}

func (ch *Chain) ApplyBlockFlags(bl *btc.Block) {
	bl.VerifyFlags = ch.GetBlockFlags(bl.Height, bl.BlockTime())
}

// checkWitness verifies the witness data against the commitment from the coinbase.
// bl.VerifyFlags must be set and the merkle root of the transactions already checked.
func checkWitness(bl *btc.Block) (er error) {
	var had_witness bool

	// Verify merkle root of witness data
	if (bl.VerifyFlags & script.VER_WITNESS) != 0 {
		var i int
		for i = len(bl.Txs[0].TxOut) - 1; i >= 0; i-- {
			o := bl.Txs[0].TxOut[i]
			if len(o.Pk_script) >= 38 && bytes.Equal(o.Pk_script[:6], []byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed}) {
				if len(bl.Txs[0].SegWit) != 1 || len(bl.Txs[0].SegWit[0]) != 1 || len(bl.Txs[0].SegWit[0][0]) != 32 {
					er = errors.New("CheckBlock() : invalid witness nonce size - RPC_Result:bad-witness-nonce-size")
					fmt.Println(er.Error())
					fmt.Println(bl.Hash.String(), len(bl.Txs[0].SegWit))
					return
				}

				// The malleation check is ignored; as the transaction tree itself
				// already does not permit it, it is impossible to trigger in the
				// witness tree.
				merkle, _ := btc.GetWitnessMerkle(bl.Txs)
				with_nonce := btc.Sha2Sum(append(merkle, bl.Txs[0].SegWit[0][0]...))

				if !bytes.Equal(with_nonce[:], o.Pk_script[6:38]) {
					er = errors.New("CheckBlock(): Witness Merkle mismatch - RPC_Result:bad-witness-merkle-match")
					return
				}

				had_witness = true
				break
			}
		}
	}

	if !had_witness {
		for _, t := range bl.Txs {
			if t.SegWit != nil {
				er = errors.New("CheckBlock(): unexpected witness data found - RPC_Result:unexpected-witness")
				return
			}
		}
	}

	return
}

// DataAuthentic returns true if the block's data (including the witness) is exactly what
// has been mined. If such a block fails PostCheckBlock(), it is invalid for real. Otherwise
// the data was altered (the witness is not covered by the block's hash) and the block may
// still be valid.
func (ch *Chain) DataAuthentic(bl *btc.Block) bool {
	if !bl.MerkleRootMatch() {
		return false
	}
	if !bl.Txs[0].IsCoinBase() {
		// A node of the merkle tree is a hash of 64 bytes. If these bytes happen to look like a transaction, then
		// someone could send us only a part of a valid block's tree as its transactions, with the root still matching.
		// Such a "block" can never have a proper coinbase (Bitcoin Core does the same check in IsBlockMutated).
		for _, tx := range bl.Txs {
			if tx.NoWitSize == 64 {
				return false
			}
		}
	}
	ch.ApplyBlockFlags(bl)
	return checkWitness(bl) == nil
}

func (ch *Chain) PostCheckBlock(bl *btc.Block) (er error) {
	// Size limits
	if len(bl.Raw) < 81 {
		er = errors.New("CheckBlock() : size limits failed low - RPC_Result:bad-blk-length")
		return
	}

	if bl.Txs == nil {
		er = bl.BuildTxList()
		if er != nil {
			return
		}
		if bl.BlockWeight > btc.MAX_BLOCK_WEIGHT {
			er = errors.New("CheckBlock() : weight limits failed - RPC_Result:bad-blk-weight")
			return
		}
		//fmt.Println("New block", bl.Height, " Weight:", bl.BlockWeight, " Raw:", len(bl.Raw))
	}

	// We need to be satoshi compatible.
	// Check it even for trusted blocks, as the rest of the code assumes that the first tx has an input
	if len(bl.Txs) == 0 || bl.Txs[0] == nil || !bl.Txs[0].IsCoinBase() {
		er = errors.New("CheckBlock() : first tx is not coinbase: " + bl.Hash.String() + " - RPC_Result:bad-cb-missing")
		return
	}

	if !bl.Trusted.Get() {
		// Enforce rule that the coinbase starts with serialized block height
		if bl.Height >= ch.Consensus.BIP34Height {
			if !bytes.HasPrefix(bl.Txs[0].TxIn[0].ScriptSig, script.UintToScript(bl.Height)) {
				er = errors.New("CheckBlock() : Unexpected block number in coinbase: " + bl.Hash.String() + " - RPC_Result:bad-cb-height")
				return
			}
		}

		// And again...
		for i := 1; i < len(bl.Txs); i++ {
			if bl.Txs[i].IsCoinBase() {
				er = errors.New("CheckBlock() : more than one coinbase: " + bl.Hash.String() + " - RPC_Result:bad-cb-multiple")
				return
			}
		}
	}

	// Check Merkle Root, even for trusted blocks - that's important, as they may come from untrusted peers
	merkle, mutated := bl.GetMerkle()
	if mutated {
		er = errors.New("CheckBlock(): duplicate transaction - RPC_Result:bad-txns-duplicate")
		return
	}

	if !bytes.Equal(merkle, bl.MerkleRoot()) {
		er = errors.New("CheckBlock() : Merkle Root mismatch - RPC_Result:bad-txnmrklroot")
		return
	}

	ch.ApplyBlockFlags(bl)

	// Same with the witness data, as we are going to store it and serve it to other peers
	if er = checkWitness(bl); er != nil {
		return
	}

	if !bl.Trusted.Get() {
		var blockTime uint32

		if (bl.VerifyFlags & script.VER_CSV) != 0 {
			blockTime = bl.MedianPastTime
		} else {
			blockTime = bl.BlockTime()
		}

		// Check transactions - this is the most time consuming task
		er = CheckTransactions(bl.Txs, bl.Height, blockTime)
	}
	return
}

func (ch *Chain) CheckBlock(bl *btc.Block) (dos bool, maybelater bool, er error) {
	dos, maybelater, er = ch.PreCheckBlock(bl)
	if er == nil {
		er = ch.PostCheckBlock(bl)
		if er != nil { // all post-check errors are DoS kind
			dos = true
		}
	}
	return
}
