package wallet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/btc"
	"github.com/piotrnar/gocoin/lib/others/siphash"
	"github.com/piotrnar/gocoin/lib/script"
	"github.com/piotrnar/gocoin/lib/utxo"
)

const (
	IDX_P2KH  = 0
	IDX_P2SH  = 1
	IDX_P2WKH = 2
	IDX_P2WSH = 3
	IDX_P2TAP = 4
	IDX_CNT   = 5
)

var (
	IDX2SYMB [IDX_CNT]string = [IDX_CNT]string{"P2KH", "P2SH", "P2WKH", "P2WSH", "P2TAP"}
	IDX2SIZE [IDX_CNT]int    = [IDX_CNT]int{20, 20, 20, 32, 32}
)

type OneAllAddrInp [utxo.UtxoIdxLen + 4]byte

type OneAddrIndex uint64

// OneAllAddrBal is the balance of one address. The outputs are either in unspMap or in unsp, which
// usually points to a memory that is only valid until the balances change.
type OneAllAddrBal struct {
	unspMap map[OneAllAddrInp]struct{}
	unsp    []OneAllAddrInp
	Value   uint64 // Highest bit of it means P2SH
}

var (
	allBalances [IDX_CNT]*addrMap // all nil when the wallet is off
	accessMutex sync.RWMutex // locked for reading only to change the balances - see addrMap.mutex
	useMapCnt   int

	errNoAddress = errors.New("balance rec not found")
	errNoOutput  = errors.New("unspent rec not found")
)

func (ur *OneAllAddrInp) GetRec() (rec *utxo.UtxoRec, vout uint32) {
	if v := common.BlockChain.Unspent.GetRecord(utxo.UtxoKeyType(ur[:utxo.UtxoIdxLen])); v != nil {
		vout = binary.LittleEndian.Uint32(ur[utxo.UtxoIdxLen:])
		rec = utxo.NewUtxoRec(v.Bytes())
	}
	return
}

func ourHash(dat []byte) OneAddrIndex {
	return OneAddrIndex(siphash.Hash(0, 0, dat))
	/*var ou [32]byte
	btc.ShaHash(dat, ou[:])
	return OneAddrIndex(binary.LittleEndian.Uint64(ou[:8]))*/
}

func Script2Idx(pkscr []byte) (idx int, uidx OneAddrIndex) {
	if script.IsP2KH(pkscr) {
		uidx = ourHash(pkscr[3:23])
		idx = IDX_P2KH
	} else if script.IsP2SH(pkscr) {
		uidx = ourHash(pkscr[2:22])
		idx = IDX_P2SH
	} else if script.IsP2WPKH(pkscr) {
		uidx = ourHash(pkscr[2:22])
		idx = IDX_P2WKH
	} else if script.IsP2WSH(pkscr) {
		uidx = ourHash(pkscr[2:34])
		idx = IDX_P2WSH
	} else if script.IsP2TAP(pkscr) {
		uidx = ourHash(pkscr[2:34])
		idx = IDX_P2TAP
	} else {
		idx = -1
	}
	return
}

// for_each_out calls cb for each output of the given record, that counts into the balances.
func for_each_out(tx *utxo.UtxoRec, cb func(idx int, uidx OneAddrIndex, value uint64, inp OneAllAddrInp)) {
	var nr OneAllAddrInp
	copy(nr[:utxo.UtxoIdxLen], tx.TxID[:]) //RecIdx
	minval := common.AllBalMinVal()
	for vout, out := range tx.Outs {
		if out == nil || out.Value < minval {
			continue
		}
		if idx, uidx := Script2Idx(out.PKScr); idx >= 0 {
			binary.LittleEndian.PutUint32(nr[utxo.UtxoIdxLen:], uint32(vout))
			cb(idx, uidx, out.Value, nr)
		}
	}
}

func NewUTXO(tx *utxo.UtxoRec) {
	for_each_out(tx, func(idx int, uidx OneAddrIndex, value uint64, inp OneAllAddrInp) {
		m := allBalances[idx]
		mut := m.addrMutex(uidx)
		mut.Lock()
		m.add(uidx, value, inp)
		mut.Unlock()
	})
}

func all_del_utxos(tx *utxo.UtxoRec, outs []bool) {
	var nr OneAllAddrInp
	copy(nr[:utxo.UtxoIdxLen], tx.TxID[:]) //RecIdx
	for vout, out := range tx.Outs {
		if !outs[vout] || out == nil || out.Value < common.AllBalMinVal() {
			continue
		}
		idx, uidx := Script2Idx(out.PKScr)
		if idx < 0 {
			continue
		}
		binary.LittleEndian.PutUint32(nr[utxo.UtxoIdxLen:], uint32(vout))
		m := allBalances[idx]
		mut := m.addrMutex(uidx)
		mut.Lock()
		er := m.del(uidx, out.Value, nr)
		mut.Unlock()
		if er != nil {
			fmt.Println("ERROR:", er.Error(), "for", btc.NewAddrFromPkScript(out.PKScr, common.CFG.Testnet).String(),
				btc.NewUint256(tx.TxID[:]).String(), vout, btc.UintToBtc(out.Value))
		}
	}
}

// TxNotifyAdd is called while accepting the block (from many goroutines at once).
func TxNotifyAdd(tx *utxo.UtxoRec) {
	accessMutex.RLock()
	NewUTXO(tx)
	accessMutex.RUnlock()
}

// TxNotifyDel is called while accepting the block (from many goroutines at once).
func TxNotifyDel(tx *utxo.UtxoRec, outs []bool) {
	accessMutex.RLock()
	all_del_utxos(tx, outs)
	accessMutex.RUnlock()
}

// Call the cb function for each unspent record
func (r *OneAllAddrBal) Browse(cb func(*OneAllAddrInp)) {
	if r.unspMap != nil {
		for v := range r.unspMap {
			cb(&v)
		}
	} else {
		for _, v := range r.unsp {
			cb(&v)
		}
	}
}

func (r *OneAllAddrBal) Count() int {
	if r.unspMap != nil {
		return len(r.unspMap)
	} else {
		return len(r.unsp)
	}
}

// all the records should point to the same BTC address
func (r *OneAllAddrBal) BtcAddr() (ad *btc.BtcAddr) {
	var inp OneAllAddrInp
	if r.unspMap != nil {
		for v := range r.unspMap {
			inp = v
			break
		}
	} else if len(r.unsp) > 0 {
		inp = r.unsp[0]
	} else {
		return
	}
	if rec, vout := inp.GetRec(); rec != nil {
		ad = btc.NewAddrFromPkScript(rec.Outs[vout].PKScr, common.Testnet)
	}
	return
}

func GetAllUnspent(aa *btc.BtcAddr) (thisbal utxo.AllUnspentTx) {
	var rec *OneAllAddrBal
	var uidx OneAddrIndex

	accessMutex.Lock() // in case this function was not called from the main thread
	defer accessMutex.Unlock()

	if aa.SegwitProg != nil {
		if aa.SegwitProg.Version == 1 && len(aa.SegwitProg.Program) == 32 {
			uidx = ourHash(aa.SegwitProg.Program)
			rec = allBalances[IDX_P2TAP].get(uidx)
		} else {
			if aa.SegwitProg.Version != 0 {
				return
			}
			switch len(aa.SegwitProg.Program) {
			case 20:
				copy(aa.Hash160[:], aa.SegwitProg.Program)
				uidx = ourHash(aa.Hash160[:])
				rec = allBalances[IDX_P2WKH].get(uidx)
			case 32:
				uidx = ourHash(aa.SegwitProg.Program)
				rec = allBalances[IDX_P2WSH].get(uidx)
			default:
				return
			}
		}
	} else if aa.Version == btc.AddrVerPubkey(common.Testnet) {
		uidx = ourHash(aa.Hash160[:])
		rec = allBalances[IDX_P2KH].get(uidx)
	} else if aa.Version == btc.AddrVerScript(common.Testnet) {
		uidx = ourHash(aa.Hash160[:])
		rec = allBalances[IDX_P2SH].get(uidx)
	} else {
		return
	}
	if rec != nil {
		rec.Browse(func(v *OneAllAddrInp) {
			if qr, vout := v.GetRec(); qr != nil {
				if oo := qr.Outs[vout]; oo != nil {
					unsp := &utxo.OneUnspentTx{TxPrevOut: btc.TxPrevOut{Hash: qr.TxID, Vout: vout},
						Value: oo.Value, MinedAt: qr.InBlock, Coinbase: qr.Coinbase, BtcAddr: aa}

					if !qr.Coinbase && int(vout+1) < len(qr.Outs) {
						var msg []byte
						if qr.Outs[vout+1] != nil && len(qr.Outs[vout+1].PKScr) > 1 && qr.Outs[vout+1].PKScr[0] == 0x6a {
							msg = qr.Outs[vout+1].PKScr[1:]
						} else if int(vout+1) != len(qr.Outs) && qr.Outs[len(qr.Outs)-1] != nil &&
							len(qr.Outs[len(qr.Outs)-1].PKScr) > 1 && qr.Outs[len(qr.Outs)-1].PKScr[0] == 0x6a {
							msg = qr.Outs[len(qr.Outs)-1].PKScr[1:]
						}
						if msg != nil {
							_, unsp.Message, _, _ = btc.GetOpcode(msg)
						}
					}
					thisbal = append(thisbal, unsp)
				}
			}
		})
	}
	return
}

func browse(cb func(addr_type int, addr_hash OneAddrIndex, coins *OneAllAddrBal)) {
	for idx := range allBalances {
		allBalances[idx].browse(func(k OneAddrIndex, r *OneAllAddrBal) {
			cb(idx, k, r)
		})
	}
}

// Browse calls cb for each address. The coins are only valid until it returns.
func Browse(cb func(addr_type int, addr_hash OneAddrIndex, coins *OneAllAddrBal)) {
	accessMutex.Lock()
	browse(cb)
	accessMutex.Unlock()
}

func PrintStat() {
	var maps, outs, vals [IDX_CNT]uint64

	accessMutex.Lock()
	fmt.Println("AllBalMinVal:", btc.UintToBtc(common.AllBalMinVal()),
		"  UseMapCnt:", useMapCnt, "  Saved As:", LAST_SAVED_FNAME)

	browse(func(idx int, k OneAddrIndex, r *OneAllAddrBal) {
		vals[idx] += r.Value
		if r.unspMap != nil {
			maps[idx]++
			outs[idx] += uint64(len(r.unspMap))
		} else {
			outs[idx] += uint64(len(r.unsp))
		}
	})
	for idx := range outs {
		fmt.Println("AllBalances", IDX2SYMB[idx], ":", allBalances[idx].count(), "records,",
			outs[idx], "outputs,", btc.UintToBtc(vals[idx]), "BTC,", maps[idx], "maps")
	}
	accessMutex.Unlock()
	fmt.Println("Memory used:", memUsed()>>20, "MB")
}
