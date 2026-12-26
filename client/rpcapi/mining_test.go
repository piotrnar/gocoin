package rpcapi

import (
	"encoding/binary"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/script"
	"github.com/piotrnar/gocoin/lib/utxo"
)

// The block template must have the best paying txs first, with parents before their children,
// and must not have children of the txs that cannot be mined yet.
func TestGetTransactions(t *testing.T) {
	db := new(utxo.UnspentDB)
	for i := range db.HashMap {
		db.HashMap[i] = make(map[utxo.UtxoKeyType]*[]byte)
	}
	common.BlockChain = &chain.Chain{Unspent: db}
	common.CFG.TXPool.RejectRecCnt = 100
	common.CFG.TXPool.MaxTxWeight = 400e3
	common.CFG.TXPool.AllowMemInputs = true
	common.MaxRejectedSizeBytes = 100e6
	common.MaxNoUtxoSizeBytes = 100e6
	txpool.InitMempool()

	const value = 100000
	utxo_out := func(id byte) (txid [32]byte) {
		txid[0], txid[24], txid[31] = id, id, 0xaa
		rec := &utxo.UtxoRec{TxID: txid, InBlock: 1, Outs: []*utxo.UtxoTxOut{{PKScr: []byte{0x51}, Value: value}}}
		var k utxo.UtxoKeyType
		copy(k[:], txid[:])
		db.HashMap[k[0]][k] = utxo.Serialize(rec, nil)
		return
	}
	add := func(prev [32]byte, outval uint64, locktime uint32) *btc.Tx {
		x := &btc.Tx{Version: 2, Lock_time: locktime}
		x.TxIn = []*btc.TxIn{{Input: btc.TxPrevOut{Hash: prev}, Sequence: 0xfffffffd}}
		x.TxOut = []*btc.TxOut{{Value: outval, Pk_script: []byte{0x51}}}
		raw := x.Serialize()
		tx, _ := btc.NewTx(raw)
		tx.SetHash(raw)
		if !txpool.SubmitLocalTx(tx, raw) {
			t.Fatal("tx rejected")
		}
		return tx
	}

	parent := add(utxo_out(1), value-10, 0) // almost no fee, but the child pays for it
	child := add(parent.Hash.Hash, value-10-20000, 0)
	mid := add(utxo_out(2), value-5000, 0)
	low := add(utxo_out(3), value-1000, 0)
	locked := add(utxo_out(4), value-30000, 1000) // not final yet
	add(locked.Hash.Hash, value-60000, 0)

	for round := 0; round < 3; round++ {
		res, fees := GetTransactions(100, 0)
		if len(res) != 4 || fees != 10+20000+5000+1000 {
			t.Fatal("wrong txs in the template:", len(res), fees)
		}
		for i, tx := range []*btc.Tx{parent, child, mid, low} {
			if res[i].Hash != tx.Hash.String() {
				t.Fatal("wrong tx at", i)
			}
		}
		if len(res[0].Depends) != 0 || len(res[1].Depends) != 1 || res[1].Depends[0] != 1 {
			t.Fatal("wrong dependencies")
		}
	}
}

// TestTemplateLockTimes checks that txs which are not final yet do not get into the new block: their lock-times must be
// compared with the median time of the last blocks (BIP113) and with the age of the outputs being spent (BIP68).
func TestTemplateLockTimes(t *testing.T) {
	const top, start_time = 20, 1600000000
	ch := chain.NewChainExt(t.TempDir()+"/", btc.NewUint256FromString("000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"),
		false, nil, nil)
	defer ch.Close()
	common.BlockChain = ch
	for i := uint32(1); i <= top; i++ {
		raw := make([]byte, 80)
		copy(raw[4:36], ch.LastBlock().BlockHash.Hash[:])
		binary.LittleEndian.PutUint32(raw[68:72], start_time+600*i)
		binary.LittleEndian.PutUint32(raw[72:76], 0x1d00ffff)
		bl, er := btc.NewBlock(raw)
		if er != nil {
			t.Fatal(er)
		}
		ch.SetLast(ch.AcceptHeader(bl))
	}
	common.Last.SetBlock(ch.LastBlock())
	mediantime := ch.LastBlock().GetMedianTimePast()
	old_flags := common.CurrentScriptFlags()
	common.UpdateScriptFlags(script.VER_CSV)
	defer common.UpdateScriptFlags(old_flags)

	common.CFG.TXPool.RejectRecCnt = 100
	common.CFG.TXPool.MaxTxWeight = 400e3
	common.CFG.TXPool.AllowMemInputs = true
	common.MaxRejectedSizeBytes = 100e6
	common.MaxNoUtxoSizeBytes = 100e6

	for i, x := range []struct {
		name          string
		locktime, seq uint32
		ok            bool
	}{
		{"no locks", 0, 0xfffffffd, true},
		{"height reached", top, 0xfffffffd, true},
		{"height not reached", top + 1, 0xfffffffd, false},
		{"time reached", mediantime - 1, 0xfffffffd, true},
		{"time equal to the median", mediantime, 0xfffffffd, false},
		{"time between the median and now", mediantime + 1000, 0xfffffffd, false},
		{"relative height reached", 0, top - 4, true},
		{"relative height not reached", 0, top - 3, false},
		{"relative time reached", 0, 1<<22 | 5, true},
		{"relative time not reached", 0, 1<<22 | 1000, false},
	} {
		txpool.InitMempool()
		txid := [32]byte{byte(i + 1), 24: byte(i + 1)}
		var k utxo.UtxoKeyType
		copy(k[:], txid[:])
		ch.Unspent.HashMap[k[0]][k] = utxo.Serialize(&utxo.UtxoRec{TxID: txid, InBlock: 5,
			Outs: []*utxo.UtxoTxOut{{PKScr: []byte{0x51}, Value: 100000}}}, nil)
		tx := &btc.Tx{Version: 2, Lock_time: x.locktime}
		tx.TxIn = []*btc.TxIn{{Input: btc.TxPrevOut{Hash: txid}, Sequence: x.seq}}
		tx.TxOut = []*btc.TxOut{{Value: 90000, Pk_script: []byte{0x51}}}
		raw := tx.Serialize()
		tx, _ = btc.NewTx(raw)
		tx.SetHash(raw)
		if !txpool.SubmitLocalTx(tx, raw) {
			t.Fatal(x.name, "- tx rejected")
		}
		var templ GetBlockTemplateResp
		GetNextBlockTemplate(&templ)
		if (len(templ.Transactions) == 1) != x.ok {
			t.Error("getblocktemplate:", x.name)
		}
		var work RpcGetWorkResp
		GetWork(&work)
		if (len(currently_worked_block.Txs) == 2) != x.ok {
			t.Error("getwork:", x.name)
		}
	}
}

func TestCoinbaseReward(t *testing.T) {
	for height, value := range map[uint32]uint64{1: 50e8, 209999: 50e8, 210000: 25e8, 840000: 3.125e8} {
		if got := make_coinbase_tx(height).TxOut[0].Value; got != value {
			t.Error("wrong reward at", height, got)
		}
	}
}
