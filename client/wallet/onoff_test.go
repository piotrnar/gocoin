package wallet

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/utxo"
)

// randomScript returns one of the scripts supported by the wallet (or not), using a limited number of addresses.
func randomScript(rnd *rand.Rand) []byte {
	var h [32]byte
	n := rnd.Intn(3000)
	if n > 2000 {
		n = 0 // an address with many outputs
	}
	binary.LittleEndian.PutUint32(h[:], uint32(n))
	switch rnd.Intn(6) {
	case 0:
		return append(append([]byte{0x76, 0xa9, 20}, h[:20]...), 0x88, 0xac)
	case 1:
		return append(append([]byte{0xa9, 20}, h[:20]...), 0x87)
	case 2:
		return append([]byte{0, 20}, h[:20]...)
	case 3:
		return append([]byte{0, 32}, h[:]...)
	case 4:
		return append([]byte{0x51, 32}, h[:]...)
	}
	return []byte{0x51}
}

func TestLoadBalancesFromUtxo(t *testing.T) {
	dir := setupTest(t)
	oldHome, oldChain, oldCfg := common.GocoinHomeDir, common.BlockChain, common.CFG.AllBalances
	defer func() {
		common.GocoinHomeDir, common.BlockChain, common.CFG.AllBalances = oldHome, oldChain, oldCfg
		common.ApplyBalMinVal()
		common.Set(&common.WalletON, false)
	}()
	common.GocoinHomeDir = dir
	common.CFG.AllBalances.UseMapCnt = uint32(useMapCnt)
	common.CFG.AllBalances.MinValue = 1000
	common.ApplyBalMinVal()
	common.Set(&common.WalletON, false)

	db := new(utxo.UnspentDB)
	for i := range db.HashMap {
		db.HashMap[i] = make(map[utxo.UtxoKeyType]*[]byte)
	}
	common.BlockChain = &chain.Chain{Unspent: db}
	for i := range allBalances {
		allBalances[i] = make(map[OneAddrIndex]*OneAllAddrBal)
	}
	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 30000; i++ {
		rec := &utxo.UtxoRec{InBlock: uint32(i), Outs: make([]*utxo.UtxoTxOut, 1+rnd.Intn(5))}
		rnd.Read(rec.TxID[:])
		for j := range rec.Outs {
			if j == 0 || rnd.Intn(4) != 0 {
				rec.Outs[j] = &utxo.UtxoTxOut{Value: uint64(rnd.Intn(10000)), PKScr: randomScript(rnd)}
			}
		}
		k := utxo.UtxoKeyType(rec.TxID[:])
		db.HashMap[k[0]][k] = utxo.Serialize(rec, nil)
		NewUTXO(rec) // this is how the records get added when a block is accepted
	}
	expected := allBalances

	var abort atomic.Bool
	abort.Store(true)
	allBalances = [IDX_CNT]map[OneAddrIndex]*OneAllAddrBal{}
	LoadBalancesFromUtxo(&abort)
	if common.Get(&common.WalletON) || common.Get(&common.WalletProgress) != 0 || db.CB.NotifyTxAdd != nil {
		t.Fatal("wallet enabled after an abort")
	}

	abort.Store(false)
	LoadBalancesFromUtxo(&abort)
	if !common.Get(&common.WalletON) || common.Get(&common.WalletProgress) != 0 || db.CB.NotifyTxAdd == nil {
		t.Fatal("wallet not enabled")
	}
	var maps int
	for i := range expected {
		for _, m := range []map[OneAddrIndex]*OneAllAddrBal{expected[i], allBalances[i]} {
			for _, r := range m {
				slices.SortFunc(r.unsp, func(a, b OneAllAddrInp) int { return bytes.Compare(a[:], b[:]) })
				if r.unspMap != nil {
					maps++
				}
			}
		}
		if len(expected[i]) == 0 || !reflect.DeepEqual(expected[i], allBalances[i]) {
			t.Error(IDX2SYMB[i], "balances are different")
		}
	}
	if maps == 0 {
		t.Error("no address with a map tested")
	}

	Disable()
	if common.Get(&common.WalletON) || db.CB.NotifyTxAdd != nil || allBalances[0] != nil {
		t.Error("wallet not disabled")
	}
}
