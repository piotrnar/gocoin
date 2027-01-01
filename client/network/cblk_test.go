package network

import (
	"encoding/binary"
	"testing"

	"github.com/piotrnar/gocoin/client/txpool"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/siphash"
)

func TestMatchShortIDs(t *testing.T) {
	const k0, k1 = 123, 456
	old := txpool.WTxIDsToSend
	defer func() { txpool.WTxIDsToSend = old }()
	for _, cnt := range []int{0, 1, 2047, 10000} {
		shortids := make(map[uint64][]byte)
		expected := make(map[uint64]*txpool.OneTxToSend)
		txpool.WTxIDsToSend = nil
		for i := 0; i < cnt; i++ {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], uint32(i))
			rec := txpool.WTxIDToSend{WTxID: btc.Sha2Sum(b[:]), OneTxToSend: new(txpool.OneTxToSend)}
			txpool.WTxIDsToSend = append(txpool.WTxIDsToSend, rec)
			if i%3 == 0 {
				sid := siphash.Hash(k0, k1, rec.WTxID[:]) & 0xffffffffffff
				shortids[sid] = nil
				expected[sid] = rec.OneTxToSend
			}
		}
		shortids[1] = nil // not in the mempool
		if cnt > 1 {
			// two txs with the same short ID must be both returned, so the caller can see it
			txpool.WTxIDsToSend = append(txpool.WTxIDsToSend, txpool.WTxIDsToSend[0])
		}

		got := make(map[uint64]int)
		for _, m := range matchShortIDs(k0, k1, shortids) {
			if expected[m.sid] != m.tx {
				t.Fatal("wrong tx returned for a short ID")
			}
			got[m.sid]++
		}
		if len(got) != len(expected) {
			t.Fatal("found", len(got), "of", len(expected))
		}
		if cnt > 1 {
			if sid := siphash.Hash(k0, k1, txpool.WTxIDsToSend[0].WTxID[:]) & 0xffffffffffff; got[sid] != 2 {
				t.Fatal("same short ID not reported")
			}
		}
	}
}
