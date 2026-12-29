package utxo

import (
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/memory"
)

/*
These are functions for dealing with uncompressed UTXO records
*/

func NewUtxoRecOwnU(dat []byte, rec *UtxoRec, cbs *NewUtxoOutAllocCbs) {
	var off, n, i int
	var u64, idx uint64

	off = 32
	copy(rec.TxID[:], dat[:])

	u64, n = btc.VULe(dat[off:])
	off += n
	rec.InBlock = uint32(u64)

	u64, n = btc.VULe(dat[off:])
	off += n

	rec.Coinbase = (u64 & 1) != 0
	if cbs != nil {
		rec.Outs = cbs.OutsList(int(u64 >> 1))
	} else {
		rec.Outs = make([]*UtxoTxOut, u64>>1)
	}

	for off < len(dat) {
		idx, n = btc.VULe(dat[off:])
		off += n
		if cbs != nil {
			rec.Outs[idx] = cbs.OneOut()
		} else {
			rec.Outs[idx] = new(UtxoTxOut)
		}

		u64, n = btc.VULe(dat[off:])
		off += n
		rec.Outs[idx].Value = uint64(u64)

		i, n = btc.VLen(dat[off:])
		off += n

		rec.Outs[idx].PKScr = dat[off : off+i]
		off += i
	}
}

func NewUtxoRecStaticU(dat []byte) *UtxoRec {
	NewUtxoRecOwnU(dat, &sta_rec, &sta_cbs)
	return &sta_rec
}

func NewUtxoRecU(dat []byte) *UtxoRec {
	var rec UtxoRec
	NewUtxoRecOwnU(dat, &rec, nil)
	return &rec
}

// OneUtxoRecU decodes a single output of the given record into res.
// Returns false if there is no such output.
func OneUtxoRecU(dat []byte, vout uint32, res *btc.TxOut) bool {
	var off, n, i int
	var u64, idx uint64

	off = 32

	u64, n = btc.VULe(dat[off:])
	off += n
	res.BlockHeight = uint32(u64)

	u64, n = btc.VULe(dat[off:])
	off += n

	res.VoutCount = uint32(u64 >> 1)
	if res.VoutCount <= vout {
		return false
	}
	res.WasCoinbase = (u64 & 1) != 0

	for off < len(dat) {
		idx, n = btc.VULe(dat[off:])
		if uint32(idx) > vout {
			return false
		}
		off += n

		u64, n = btc.VULe(dat[off:])
		off += n

		i, n = btc.VLen(dat[off:])
		off += n

		if uint32(idx) == vout {
			res.Value = uint64(u64)
			res.Pk_script = dat[off : off+i]
			return true
		}
		off += i
	}
	return false
}

// Serialize() returns UTXO-heap pointer to the freshly allocated serialized record.
//
//	rec - UTXO record to serialize
//	use_buf - the data will be serialized into this memory (see memory.RecInBuffer). if nil, it will be allocated by Memory_Malloc().
func SerializeU(rec *UtxoRec, use_buf []byte) (res *memory.Rec) {
	var le, of int
	var any_out bool

	outcnt := uint64(len(rec.Outs) << 1)
	if rec.Coinbase {
		outcnt |= 1
	}

	le = 32 + btc.VLenSize(uint64(rec.InBlock)) // block length
	le += btc.VLenSize(outcnt)                  // out count

	for i, r := range rec.Outs {
		if rec.Outs[i] != nil {
			le += btc.VLenSize(uint64(i))
			le += btc.VLenSize(r.Value)
			le += btc.VLenSize(uint64(len(r.PKScr)))
			le += len(r.PKScr)
			any_out = true
		}
	}
	if !any_out {
		return
	}

	if use_buf == nil {
		res = Memory_Malloc(le)
	} else {
		res = memory.RecInBuffer(use_buf, le)
	}
	buf := res.Bytes()
	copy(buf[:32], rec.TxID[:])
	of = 32

	of += btc.PutULe(buf[of:], uint64(rec.InBlock))
	of += btc.PutULe(buf[of:], outcnt)
	for i, r := range rec.Outs {
		if rec.Outs[i] != nil {
			of += btc.PutULe(buf[of:], uint64(i))
			of += btc.PutULe(buf[of:], r.Value)
			of += btc.PutULe(buf[of:], uint64(len(r.PKScr)))
			copy(buf[of:], r.PKScr)
			of += len(r.PKScr)
		}
	}
	return
}

// nextOutU decodes the output at the given offset of a serialized record.
// Returns also the offset of the next one.
func nextOutU(dat []byte, off int) (vout uint32, value uint64, script []byte, next int) {
	idx, n := btc.VULe(dat[off:])
	off += n
	value, n = btc.VULe(dat[off:])
	off += n
	le, n := btc.VLen(dat[off:])
	off += n
	return uint32(idx), value, dat[off : off+le], off + le
}
