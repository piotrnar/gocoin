package network

import (
	"encoding/binary"
	"fmt"
	"net"
	"testing"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
)

// TestUnknownCommands checks that a peer cannot make us remember all the message names that it comes up with.
func TestUnknownCommands(t *testing.T) {
	ours, his := net.Pipe()
	defer ours.Close()
	c := testPeer()
	c.Conn = ours
	c.X.VersionReceived = true
	common.CounterMutex.Lock()
	before := len(common.Counter)
	common.CounterMutex.Unlock()
	const cnt = 1000
	go func() {
		his.Write(rawMsg("ping", make([]byte, 8)))
		for i := 0; i < cnt; i++ {
			his.Write(rawMsg(fmt.Sprint("<b>", i), nil))
		}
		his.Close()
	}()
	got := make(map[string]int)
	for !c.IsBroken() {
		if msg, _ := c.FetchMessage(); msg != nil {
			got[msg.cmd]++
		}
	}
	if len(got) != 2 || got["ping"] != 1 || got[unknownCmd] != cnt {
		t.Error("unexpected messages:", len(got), got["ping"], got[unknownCmd])
	}
	common.CounterMutex.Lock()
	added := len(common.Counter) - before
	common.CounterMutex.Unlock()
	if added > 4 || len(c.counters) > 4 {
		t.Error("too many counters added:", added, len(c.counters))
	}
}

// TestSendTxInvToRandomPeer checks that the tx is only announced to a peer that would take it, using the proper inv.
func TestSendTxInvToRandomPeer(t *testing.T) {
	old_cons, old_txs := OpenCons, txpool.TransactionsToSend
	defer func() { OpenCons, txpool.TransactionsToSend = old_cons, old_txs }()

	tx := testSegwitCoinbase(false, []byte{1, 2, 3}) // we need any tx having txid different from wtxid
	tx, _ = btc.NewTx(tx.SerializeNew())
	tx.SetHash(tx.SerializeNew())
	txpool.TransactionsToSend = map[btc.BIDX]*txpool.OneTxToSend{tx.Hash.BIdx(): {Tx: tx, Fee: uint64(tx.Weight())}} // 4000 SPKB

	peer := func(setup func(*OneConnection)) *OneConnection {
		c := testPeer()
		c.Node.VerackGot = true
		setup(c)
		return c
	}
	connecting := peer(func(c *OneConnection) { c.Node.VerackGot = false })
	broken := peer(func(c *OneConnection) { c.broken = true })
	blocks_only := peer(func(c *OneConnection) { c.Node.DoNotRelayTxs = true })
	high_fee := peer(func(c *OneConnection) { c.X.MinFeeSPKB = 4001 })
	by_wtxid := peer(func(c *OneConnection) { c.Node.WtxidRelay = true })
	by_txid := peer(func(c *OneConnection) { c.X.MinFeeSPKB = 4000 })

	send := func(want *OneConnection, typ uint32, id *btc.Uint256, peers ...*OneConnection) {
		t.Helper()
		OpenCons = make(map[uint64]*OneConnection)
		for i, c := range peers {
			c.PendingInvs = nil
			OpenCons[uint64(i)] = c
		}
		for i := 0; i < 20; i++ {
			if sent := SendTxInvToRandomPeer(&tx.Hash); sent != (want != nil) {
				t.Fatal("sent:", sent)
			}
		}
		for i, c := range peers {
			if c != want {
				if len(c.PendingInvs) != 0 {
					t.Error("sent to a wrong peer", i)
				}
				continue
			}
			for _, inv := range c.PendingInvs {
				if binary.LittleEndian.Uint32(inv[:4]) != typ || [32]byte(inv[4:]) != id.Hash {
					t.Fatal("wrong inv")
				}
			}
			if len(c.PendingInvs) != 20 {
				t.Error("invs sent:", len(c.PendingInvs))
			}
		}
	}
	send(by_wtxid, MSG_WTX, tx.WTxID(), connecting, broken, blocks_only, high_fee, by_wtxid)
	send(by_txid, MSG_TX, &tx.Hash, connecting, broken, blocks_only, high_fee, by_txid)
	send(high_fee, MSG_TX, &tx.Hash, connecting, broken, blocks_only, high_fee)
	send(nil, 0, nil, connecting, broken, blocks_only)
	if SendTxInvToRandomPeer(btc.NewSha2Hash([]byte("unknown"))) {
		t.Error("unknown tx sent")
	}
}

// TestUnknownTypes checks that a peer cannot make us remember all the inv types or
// versions of compact blocks that it comes up with, as separate counters.
func TestUnknownTypes(t *testing.T) {
	old_cons := OpenCons
	defer func() { OpenCons = old_cons }()

	const cnt = 1000
	c := testPeer()
	c.InvDone.Map = make(map[uint64]uint32)
	common.CounterMutex.Lock()
	before := len(common.Counter)
	common.CounterMutex.Unlock()

	pl := btc.AppendVlen(nil, cnt)
	for i := uint32(0); i < cnt; i++ {
		var h btc.Uint256
		binary.LittleEndian.PutUint32(h.Hash[4:8], i)
		pl = append(pl, testInv(1000+i, &h)...)
	}
	c.ProcessInv(pl)

	OpenCons = map[uint64]*OneConnection{1: c}
	for i := uint32(cnt - MAX_INV_HISTORY); i < cnt; i++ { // the older ones are already forgotten
		var h btc.Uint256
		binary.LittleEndian.PutUint32(h.Hash[4:8], i)
		if NetRouteInvExt(MSG_BLOCK, &h, nil, nil, 0) != 0 {
			t.Fatal("inv that the peer already has was sent")
		}
	}

	common.CounterMutex.Lock()
	added := len(common.Counter) - before
	common.CounterMutex.Unlock()
	if added > 4 {
		t.Error("too many counters added:", added)
	}
}

func TestHexHead(t *testing.T) {
	if s := hexHead([]byte{1, 2, 3}); s != "010203" {
		t.Error(s)
	}
	if s := hexHead(make([]byte, 1e6)); len(s) > 300 {
		t.Error("too long:", len(s))
	}
}
