package utxo

import (
	"fmt"

	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/memory"
	"github.com/piotrnar/gocoin/lib/script"
)

/*
Each unspent key is 8 bytes long - these are the first 8 bytes of TXID
Eech value is variable length:
  [0:24] - remainig 24 bytes of TxID
  var_int: BlochHeight
  var_int: 2*out_cnt + is_coinbase
  And now set of records:
   var_int: Output index
   var_int: Value
   var_int: PKscrpt_length
   PKscript
  ...
*/

type UtxoRec struct {
	Outs     []*UtxoTxOut
	TxID     [32]byte
	Coinbase bool
	InBlock  uint32
	outs_buf []UtxoTxOut // used by SetOut()
}

// Reset prepares the record for being filled (again) with up to the given number of outputs.
func (r *UtxoRec) Reset(outs_cnt int) {
	if cap(r.outs_buf) < outs_cnt {
		r.outs_buf = make([]UtxoTxOut, outs_cnt)
		r.Outs = make([]*UtxoTxOut, outs_cnt)
	}
	r.outs_buf = r.outs_buf[:outs_cnt]
	r.Outs = r.Outs[:outs_cnt]
	clear(r.Outs)
}

// SetOut sets one of the outputs. Call Reset() before using it.
func (r *UtxoRec) SetOut(idx int, value uint64, script []byte) {
	r.outs_buf[idx] = UtxoTxOut{Value: value, PKScr: script}
	r.Outs[idx] = &r.outs_buf[idx]
}

type UtxoTxOut struct {
	PKScr []byte
	Value uint64
}

type NewUtxoOutAllocCbs struct {
	OutsList func(cnt int) []*UtxoTxOut
	OneOut   func() *UtxoTxOut
}

/*
So far the highest number of tx outpts on BTC chain is 13107, tx
dd9f6bbf80ab36b722ca95d93268667a3ea6938288e0d4cf0e7d2e28a7a91ab3
from block number 391204.

For testnet4 it is 32223, from block number 69603, in tx
fefdc13fdb2e5e53d31549491cf133bee359c60b8d3d7fad97c971834b1ee6cc
but we will use the mainnet's constant and adjust for testnet in
runtime.
*/
const MAX_OUTS_SEEN = 13107

var (
	sta_rec  UtxoRec
	rec_outs = make([]*UtxoTxOut, MAX_OUTS_SEEN)
	rec_pool = make([]UtxoTxOut, MAX_OUTS_SEEN)
	rec_idx  int
	sta_cbs  = NewUtxoOutAllocCbs{
		OutsList: func(cnt int) (res []*UtxoTxOut) {
			if len(rec_outs) < cnt {
				fmt.Println("utxo.MAX_OUTS_SEEN", len(rec_outs), "->", cnt)
				rec_outs = make([]*UtxoTxOut, cnt)
				rec_pool = make([]UtxoTxOut, cnt)
			}
			rec_idx = 0
			res = rec_outs[:cnt]
			for i := range res {
				res[i] = nil
			}
			return
		},
		OneOut: func() (res *UtxoTxOut) {
			res = &rec_pool[rec_idx]
			rec_idx++
			return
		},
	}
)

var (
	NewUtxoRecOwn func([]byte, *UtxoRec, *NewUtxoOutAllocCbs)          = NewUtxoRecOwnU
	OneUtxoRec    func([]byte, uint32, *btc.TxOut) bool                = OneUtxoRecU
	Serialize     func(rec *UtxoRec, use_buf []byte) (res *memory.Rec) = SerializeU
	nextOut       func([]byte, int) (uint32, uint64, []byte, int)      = nextOutU
)

// removeOuts returns a copy of the given serialized record, but without the outputs marked
// in outs (and without the unspendable ones, if they are to be purged).
// It works on the serialized data, which is much faster than decoding and encoding it again.
// Returns nil if there are no outputs left.
func removeOuts(dat []byte, outs []bool) (res *memory.Rec) {
	var chunks_buf [32][2]int
	chunks := chunks_buf[:0] // parts of the record to be copied

	off := 32
	_, n := btc.VULe(dat[off:]) // block height
	off += n
	_, n = btc.VULe(dat[off:]) // number of outputs and the coinbase flag
	off += n

	hdr_len := off
	le := hdr_len
	chunks = append(chunks, [2]int{0, off})
	for off < len(dat) {
		vout, _, scr, next := nextOut(dat, off)
		if int(vout) >= len(outs) || !outs[vout] && !(UTXO_PURGE_UNSPENDABLE && script.IsUnspendable(scr)) {
			le += next - off
			if last := &chunks[len(chunks)-1]; last[1] == off {
				last[1] = next
			} else {
				chunks = append(chunks, [2]int{off, next})
			}
		}
		off = next
	}
	if le == hdr_len {
		return nil
	}

	res = Memory_Malloc(le)
	buf := res.Bytes()[:0]
	for _, c := range chunks {
		buf = append(buf, dat[c[0]:c[1]]...)
	}
	return
}

func NewUtxoRecStatic(dat []byte) *UtxoRec {
	NewUtxoRecOwn(dat, &sta_rec, &sta_cbs)
	return &sta_rec
}

// NewUtxoRecReader returns a function that works like NewUtxoRecStatic, but has its own buffers,
// so each goroutine can use a separate one.
func NewUtxoRecReader() func(dat []byte) *UtxoRec {
	var rec UtxoRec
	outs := make([]*UtxoTxOut, MAX_OUTS_SEEN)
	pool := make([]UtxoTxOut, MAX_OUTS_SEEN)
	var idx int
	cbs := NewUtxoOutAllocCbs{
		OutsList: func(cnt int) []*UtxoTxOut {
			if len(outs) < cnt {
				outs = make([]*UtxoTxOut, cnt)
				pool = make([]UtxoTxOut, cnt)
			}
			idx = 0
			clear(outs[:cnt])
			return outs[:cnt]
		},
		OneOut: func() (res *UtxoTxOut) {
			res = &pool[idx]
			idx++
			return
		},
	}
	return func(dat []byte) *UtxoRec {
		NewUtxoRecOwn(dat, &rec, &cbs)
		return &rec
	}
}

func NewUtxoRec(dat []byte) *UtxoRec {
	var rec UtxoRec
	NewUtxoRecOwn(dat, &rec, nil)
	return &rec
}

func FullUtxoRec(dat []byte) *UtxoRec {
	var rec UtxoRec
	NewUtxoRecOwn(dat, &rec, nil)
	return &rec
}

func (r *UtxoRec) ToUnspent(idx uint32, ad *btc.BtcAddr) (nr *OneUnspentTx) {
	nr = new(OneUnspentTx)
	nr.TxPrevOut.Hash = r.TxID
	nr.TxPrevOut.Vout = idx
	nr.Value = r.Outs[idx].Value
	nr.Coinbase = r.Coinbase
	nr.MinedAt = r.InBlock
	nr.BtcAddr = ad
	nr.destString = ad.String()
	return
}
