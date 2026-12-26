package network

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
)

// TestGetMPPrivateTxs checks that a friend asking for our mempool does not get the txs that were loaded locally,
// until they are broadcast.
func TestGetMPPrivateTxs(tt *testing.T) {
	t := newTxrqTest(tt)
	c := t.peer(false)
	c.X.Authorized = true

	wit := []byte{0x51}
	public := t.tx(t.utxo(1), 90000, wit)
	public_child := t.tx(public.Hash.Hash, 80000, wit)
	private := t.tx(t.utxo(2), 90000, wit)
	private_child := t.tx(private.Hash.Hash, 50000, wit) // pays much more, so they are at the top of the mempool
	grandchild := t.tx(private_child.Hash.Hash, 10000, wit)
	mixed := t.tx(public_child.Hash.Hash, 70000, wit) // local, but with a public parent
	names := map[string]*btc.Tx{"public": public, "public_child": public_child, "private": private,
		"private_child": private_child, "grandchild": grandchild, "mixed": mixed}

	sender := t.peer(false)
	t.send(sender, public)
	t.send(sender, public_child)
	for _, tx := range []*btc.Tx{private, private_child, mixed} {
		if !txpool.SubmitLocalTx(tx, tx.Raw) {
			t.Fatal("local tx not accepted")
		}
	}
	t.send(sender, grandchild)
	for name, tx := range names {
		if !t.inPool(tx) {
			t.Fatal(name, "not in the mempool")
		}
	}

	check := func(when string, has []*btc.Tx, want ...string) {
		t.Helper()
		pl := btc.AppendVlen(nil, uint64(len(has)))
		for _, tx := range has {
			bidx := tx.Hash.BIdx()
			pl = append(pl, bidx[:]...)
		}
		c.SendBufCons = c.SendBufProd
		c.ProcessGetMP(pl)
		var got []string
		var done bool
		for data := c.sendBuf[c.SendBufCons:c.SendBufProd]; len(data) > 0; {
			le := 24 + int(binary.LittleEndian.Uint32(data[16:20]))
			switch string(bytes.TrimRight(data[4:16], "\000")) {
			case "tx":
				for name, tx := range names {
					if bytes.Equal(data[24:le], tx.Raw) {
						got = append(got, name)
					}
				}
			case "getmpdone":
				done = data[24] == 0
			}
			data = data[le:]
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) || !done {
			t.Error(when, "- sent", got, "expected", want, "done:", done)
		}
	}
	rec := func(tx *btc.Tx) *txpool.OneTxToSend { return txpool.TransactionsToSend[tx.Hash.BIdx()] }

	check("nothing broadcast", nil, "public", "public_child")
	check("friend has one", []*btc.Tx{public}, "public_child")
	rec(mixed).Invsentcnt = 1
	check("one broadcast", nil, "public", "public_child", "mixed")
	rec(private_child).Invsentcnt = 1
	check("child broadcast without its parent", nil, "public", "public_child", "mixed")
	rec(private).SentCnt = 1 // someone has already got it from us
	check("all broadcast", nil, "public", "public_child", "mixed", "private", "private_child", "grandchild")
}
