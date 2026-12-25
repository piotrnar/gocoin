package rpcapi

import (
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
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
