package rpcapi

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/script"
)

var (
	DO_SEGWIT        = false   // set to false for old miners that use "getblocktemplate" but dont support segwit (e.gg. bfgminer 5.5.0)
	DO_NOT_SUBMIT    = false   // set it to true if you dont want to commit newly mined blocks to the blockchian/network
	WAIT_FOR_SECONDS = 19 * 60 // it will allow diff 1 one minute before the others
	COINBASE_ADDRESS = "tb1petwqkk8wnk4lgweyy4xvgxk0c7f572mrval39mwaxl34scex8zsqlpfgdd"
	COINBASE_STRING  = "/cipa/"

	currently_worked_block *btc.Block
	mining_info            GetMiningInfoResp
)

type OneTransaction struct {
	Data    string `json:"data"`
	Hash    string `json:"hash"`
	Depends []uint `json:"depends"`
	Fee     uint64 `json:"fee"`
	Sigops  uint64 `json:"sigops"`
}

type GetBlockTemplateResp struct {
	Bits              string `json:"bits"`
	PreviousBlockHash string `json:"previousblockhash"`
	Coinbaseaux       struct {
		Flags string `json:"flags"`
	} `json:"coinbaseaux"`
	Noncerange    string           `json:"noncerange"`
	Longpollid    string           `json:"longpollid"`
	Target        string           `json:"target"`
	Mutable       []string         `json:"mutable"`
	Transactions  []OneTransaction `json:"transactions"`
	Capabilities  []string         `json:"capabilities"`
	Mintime       uint             `json:"mintime"`
	Coinbasevalue uint64           `json:"coinbasevalue"`
	Sigoplimit    uint             `json:"sigoplimit"`
	Sizelimit     uint             `json:"sizelimit"`
	Curtime       uint             `json:"curtime"`
	Height        uint             `json:"height"`
	Version       uint32           `json:"version"`
}

type GetWorkTemplateResp struct {
	Data   string `json:"data"`
	Target string `json:"target"`
}

type GetMiningInfoResp struct {
	Blocks     uint    `json:"blocks"`
	Difficulty float64 `json:"difficulty"`
}

type RpcGetBlockTemplateResp struct {
	Id     interface{}          `json:"id"`
	Error  interface{}          `json:"error"`
	Result GetBlockTemplateResp `json:"result"`
}

type RpcGetWorkResp struct {
	Id     interface{}         `json:"id"`
	Error  interface{}         `json:"error"`
	Result GetWorkTemplateResp `json:"result"`
}

type RpcGetMiningInfoResp struct {
	Id     interface{}       `json:"id"`
	Error  interface{}       `json:"error"`
	Result GetMiningInfoResp `json:"result"`
}

func swap256(d []byte) {
	if len(d) != 32 {
		panic("swap256 call with wrong length")
	}
	for i := 0; i < 16; i++ {
		d[i], d[31-i] = d[31-i], d[i]
	}
}

func swap32(d []byte) {
	for i := 0; i < len(d); i += 4 {
		binary.BigEndian.PutUint32(d[i:i+4], binary.LittleEndian.Uint32(d[i:i+4]))
	}
}

func make_coinbase_tx(height uint32) (tx *btc.Tx) {
	tx = new(btc.Tx)
	tx.TxIn = make([]*btc.TxIn, 1)
	tx.TxIn[0] = new(btc.TxIn)
	tx.TxIn[0].Input.Vout = 0xffffffff

	// make the coinbase tx segwit type
	tx.SegWit = make([][][]byte, 1)
	tx.SegWit[0] = make([][]byte, 1)
	tx.SegWit[0][0] = make([]byte, 32)
	rand.Read(tx.SegWit[0][0])

	wr := bytes.NewBuffer(script.UintToScript(height))
	wr.Write([]byte{byte(len(COINBASE_STRING))})
	wr.Write([]byte(COINBASE_STRING))

	tx.TxIn[0].ScriptSig = wr.Bytes()
	tx.TxIn[0].Sequence = 0xffffffff

	the_addr, _ := btc.NewAddrFromString(COINBASE_ADDRESS)

	// add first output (for the reward)
	tx.TxOut = make([]*btc.TxOut, 2)
	tx.TxOut[0] = new(btc.TxOut)
	tx.TxOut[0].Value = btc.GetBlockReward(height)
	tx.TxOut[0].Pk_script = the_addr.OutScript()

	// add second output - witness merkle, null for now (to be updated after adding txs to the block)
	tx.TxOut[1] = new(btc.TxOut)
	tx.TxOut[1].Pk_script = make([]byte, 6+32)
	copy(tx.TxOut[1].Pk_script[0:6], []byte{0x6a, 0x24, 0xaa, 0x21, 0xa9, 0xed})
	return
}

func update_witness_merkle(bl *btc.Block) {
	tx := bl.Txs[0]
	merkle, _ := btc.GetWitnessMerkle(bl.Txs)
	with_nonce := btc.Sha2Sum(append(merkle, tx.SegWit[0][0]...))
	copy(tx.TxOut[1].Pk_script[6:], with_nonce[:])
}

func get_testnet_timestamp() (curtime uint32) {
	now := time.Now().Unix()
	prv := int64(common.Last.Block.Timestamp())
	if now-prv > int64(WAIT_FOR_SECONDS) {
		curtime = uint32(prv + 20*60 + 1)
		if uint32(now) > curtime {
			curtime = uint32(now)
		}
	} else {
		curtime = uint32(now)
	}
	return
}

func GetWork(r *RpcGetWorkResp) {
	bl := new(btc.Block)

	common.Last.Mutex.Lock()
	last := common.Last.Block
	height := last.Height + 1
	mediantime := last.GetMedianTimePast()
	curtime := max(get_testnet_timestamp(), mediantime+1)
	bits := common.BlockChain.GetNextWorkRequired(last, uint32(curtime))
	common.Last.Mutex.Unlock()

	bl.Txs = make([]*btc.Tx, 1)
	bl.Txs[0] = make_coinbase_tx(height)

	bl.Txs[0].SetHash(bl.Txs[0].SerializeNew()) // this will not be the final hash, but to get a propoer weight in the next line

	txpool.TxMutex.Lock()
	picked, _ := pickTxs(height, mediantime, btc.MAX_BLOCK_WEIGHT-bl.Txs[0].Weight(), true)
	txpool.TxMutex.Unlock()
	for _, v := range picked {
		bl.Txs = append(bl.Txs, v.Tx)
		bl.Txs[0].TxOut[0].Value += v.Fee
	}
	update_witness_merkle(bl)

	bl.Txs[0].SetHash(bl.Txs[0].SerializeNew())
	merkle, _ := bl.GetMerkle()

	var zer [32]byte
	var data [128]byte

	mining_info.Blocks = uint(height)
	mining_info.Difficulty = btc.GetDifficulty(bits)

	target_ := btc.SetCompact(bits).Bytes()
	target := append(zer[:32-len(target_)], target_...)
	swap256(target) // getwork is expected to return the target as little endian
	r.Result.Target = hex.EncodeToString(target)
	binary.LittleEndian.PutUint32(data[0:4], 0x20000000)
	copy(data[4:36], last.BlockHash.Hash[:])
	copy(data[36:36+32], merkle)
	binary.LittleEndian.PutUint32(data[68:72], uint32(curtime))
	binary.LittleEndian.PutUint32(data[72:76], bits)
	// data[76:80]  - nonce

	bl.Raw = make([]byte, 80)
	copy(bl.Raw, data[:80])

	swap32(data[:80]) // getwork is expected to return the block header in a fucked up way
	r.Result.Data = hex.EncodeToString(data[:])

	currently_worked_block = bl
	fmt.Printf("getwork  time_off:%d  =>  #%d / dif:%.0f / txs:%d / val:%d / ts:%s\n",
		WAIT_FOR_SECONDS, height, btc.GetDifficulty(bits), len(bl.Txs), bl.Txs[0].TxOut[0].Value,
		time.Unix(int64(curtime), 0).Format("15:04:05"))
}

func GetNextBlockTemplate(r *GetBlockTemplateResp) {
	var zer [32]byte

	common.Last.Mutex.Lock()
	r.Curtime = uint(get_testnet_timestamp())
	r.Mintime = uint(common.Last.Block.GetMedianTimePast()) + 1
	if r.Curtime < r.Mintime {
		r.Curtime = r.Mintime
	}
	height := common.Last.Block.Height + 1
	bits := common.BlockChain.GetNextWorkRequired(common.Last.Block, uint32(r.Curtime))
	r.PreviousBlockHash = common.Last.Block.BlockHash.String()
	common.Last.Mutex.Unlock()
	fmt.Println("getblocktemplate timestamp:", time.Unix(int64(r.Curtime), 0).Format("15:04:05"))

	target := btc.SetCompact(bits).Bytes()

	r.Capabilities = []string{"proposal"}
	r.Version = 0x20000000

	r.Transactions, r.Coinbasevalue = GetTransactions(height, uint32(r.Mintime)-1)
	r.Coinbasevalue += btc.GetBlockReward(height)
	r.Coinbaseaux.Flags = ""
	r.Longpollid = r.PreviousBlockHash
	r.Target = hex.EncodeToString(append(zer[:32-len(target)], target...))
	r.Mutable = []string{"time", "transactions", "prevblock"}
	r.Noncerange = "00000000ffffffff"
	r.Sigoplimit = btc.MAX_BLOCK_SIGOPS_COST / btc.WITNESS_SCALE_FACTOR
	r.Sizelimit = 1e6
	r.Bits = fmt.Sprintf("%08x", bits)
	r.Height = uint(height)

	last_given_time = uint32(r.Curtime)
	last_given_mintime = uint32(r.Mintime)

}

// seqLocksOK checks the relative lock-times (BIP68) of a tx from the mempool. Most of them were checked when accepting
// the tx, but not for the ones that were loaded locally or came from an undone block.
// Make sure to call it with locked TxMutex.
func seqLocksOK(t2s *txpool.OneTxToSend) bool {
	if t2s.Version < 2 || !slices.ContainsFunc(t2s.TxIn, func(in *btc.TxIn) bool {
		return in.Sequence&script.SEQUENCE_LOCKTIME_DISABLE_FLAG == 0 && in.Sequence&0xffff != 0
	}) {
		return true
	}
	heights := make([]uint32, len(t2s.TxIn)) // zero means: not mined yet
	for i, in := range t2s.TxIn {
		if t2s.MemInputs == nil || !t2s.MemInputs[i] {
			out := common.BlockChain.Unspent.UnspentGet(&in.Input)
			if out == nil {
				return false
			}
			heights[i] = out.BlockHeight
		}
	}
	csv := (common.CurrentScriptFlags() & script.VER_CSV) != 0
	return common.BlockChain.CheckTxFinalAtTip(t2s.Tx, heights, csv) == nil
}

// pickTxs returns the mempool's txs for the next block, the ones paying the most first, but parents always before
// their children. For each tx it also returns the list of its parents in the block (the first tx has index 1).
// The lock-times are checked against the median time of the last blocks (BIP113), not against the new block's time.
// Make sure to call it with locked TxMutex.
func pickTxs(height, mediantime uint32, maxweight int, segwit bool) (res []*txpool.OneTxToSend, depends [][]uint) {
	var weight int
	var sigops uint64
	picked := make(map[[32]byte]uint)
next_tx:
	for _, v := range txpool.GetSortedMempoolRBF() {
		if !segwit && v.SegWit != nil || !v.IsFinal(height, mediantime) || !seqLocksOK(v) {
			continue
		}
		// if it does not fit, keep on looking for smaller ones
		if weight+v.Weight() > maxweight || sigops+v.SigopsCost > btc.MAX_BLOCK_SIGOPS_COST {
			continue
		}
		var deps []uint
		for i, meminput := range v.MemInputs {
			if meminput {
				idx, ok := picked[v.TxIn[i].Input.Hash]
				if !ok {
					continue next_tx // the parent was skipped, so the child must be skipped as well
				}
				if !slices.Contains(deps, idx) {
					deps = append(deps, idx)
				}
			}
		}
		res = append(res, v)
		depends = append(depends, deps)
		picked[v.Hash.Hash] = uint(len(res))
		weight += v.Weight()
		sigops += v.SigopsCost
	}
	return
}

func GetTransactions(height, mediantime uint32) (res []OneTransaction, totfees uint64) {
	txpool.TxMutex.Lock()
	defer txpool.TxMutex.Unlock()

	// leave some space for the block header and the coinbase tx
	txs, depends := pickTxs(height, mediantime, btc.MAX_BLOCK_WEIGHT-4000, DO_SEGWIT)
	res = make([]OneTransaction, len(txs))
	for i, v := range txs {
		res[i].Data = hex.EncodeToString(v.Raw)
		res[i].Hash = v.Hash.String()
		res[i].Fee = v.Fee
		res[i].Sigops = v.SigopsCost
		res[i].Depends = depends[i]
		totfees += v.Fee
	}
	return
}
