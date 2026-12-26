package textui

import (
	"testing"
	"time"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/network"
	"github.com/piotrnar/gocoin/client/peersdb"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/chain"
	"github.com/piotrnar/gocoin/lib/others/qdb"
)

func run(t *testing.T, cmd, par string) {
	t.Helper()
	for _, c := range uiCmds {
		for _, name := range c.cmds {
			if name == cmd {
				c.handler(par)
				return
			}
		}
	}
	t.Fatal("no such command", cmd)
}

// TestSyncStats checks "ss" on a node that has not asked for any block yet. A panic there would stop the node.
func TestSyncStats(t *testing.T) {
	common.Last.SetBlock(&chain.BlockTreeNode{Height: 1000})
	common.CFG.Net.MaxBlockAtOnce = 3
	common.SyncMaxCacheBytes.Store(1 << 30)
	run(t, "ss", "")
	network.Fetc.C = []uint32{5} // the config value has been increased since
	run(t, "ss", "x")
}

func TestBan(t *testing.T) {
	var er error
	if peersdb.PeerDB, er = qdb.NewDB(t.TempDir()+"/peers3", true); er != nil {
		t.Fatal(er)
	}
	defer func() {
		peersdb.PeerDB.Close()
		peersdb.PeerDB = nil
	}()
	ad, _ := peersdb.NewAddrFromString("1.2.3.4:1234", false)
	conn := network.NewConnection(ad)
	network.OpenCons[ad.UniqID()] = conn
	defer delete(network.OpenCons, ad.UniqID())

	banned := func(addr string) bool {
		ad, _ := peersdb.NewAddrFromString(addr, false)
		return ad.Banned != 0 && ad.BanReason == "FromUI"
	}
	run(t, "ban", "")
	run(t, "ban", "1.2.3.5")
	if !banned("1.2.3.5") || banned("1.2.3.4:1234") || conn.IsBroken() {
		t.Error("wrong peer banned")
	}
	run(t, "ban", "1.2.3.4:1234")
	if !banned("1.2.3.4:1234") || !conn.IsBroken() {
		t.Error("connected peer not banned")
	}
}

func TestTxrPurge(t *testing.T) {
	common.CFG.TXPool.RejectRecCnt = 100
	common.MaxRejectedSizeBytes, common.MaxNoUtxoSizeBytes = 1e6, 1e6
	for _, x := range []struct {
		par  string
		left int
	}{{"", 2}, {"5", 2}, {"5 commit", 0}, {"commit 5", 0}, {"commit", 1}, {"5 bad", 2}, {"bad commit", 2}} {
		txpool.InitMempool()
		for i, age := range []time.Duration{10 * time.Minute, 2 * time.Hour} {
			tx := &btc.Tx{TxIn: []*btc.TxIn{{Sequence: uint32(i)}}, TxOut: []*btc.TxOut{{}}}
			tx.SetHash(tx.Serialize())
			(&txpool.OneTxRejected{Id: tx.Hash, Tx: tx, Time: time.Now().Add(-age), Reason: txpool.TX_REJECTED_REPLACED}).Add()
		}
		if run(t, "txrpurge", x.par); len(txpool.TransactionsRejected) != x.left {
			t.Errorf("'%s' - txs left: %d", x.par, len(txpool.TransactionsRejected))
		}
	}
	txpool.InitMempool()
}
