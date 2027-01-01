package wallet

import (
	"encoding/binary"
	"slices"
	"sync"
	"unsafe"

	"github.com/piotrnar/gocoin/client/common"
	"github.com/piotrnar/gocoin/lib/others/memory"
	"github.com/piotrnar/gocoin/lib/utxo"
)

/*
addrMap holds the balances of all the addresses of one type.

There are tens of millions of them and most have just one unspent output, so to save memory each address is
a single record, allocated outside of Go's heap:

	[0:8]  - address index (OneAddrIndex)
	[8:16] - value
	[16:]  - the outputs, 12 bytes each (OneAllAddrInp)

Only the few addresses with a really big number of outputs (UseMapCnt) use Go's maps, which are much faster then.
*/
type addrMap struct {
	mem   *memory.Allocator // shared between all the types
	index *utxo.KeyIndex
	big   map[OneAddrIndex]*OneAllAddrBal // these have unspMap

	// When a block is being accepted, many goroutines change the balances at once (with accessMutex locked for
	// reading), so each one must lock the mutex of its address. Having accessMutex locked for writing is enough otherwise.
	mutex    [utxo.MapsCnt]paddedMutex // index is the first byte of the key, same as for the tables of KeyIndex
	bigMutex sync.Mutex                // only for accessing the big map, but not the records from it
}

type paddedMutex struct {
	sync.Mutex
	_ [56]byte // keep each mutex in a different line of the CPU's cache
}

const (
	recOuts = 16 // where the outputs start
	outSize = len(OneAllAddrInp{})
)

func newAddrAllocator() *memory.Allocator {
	var sizes []int
	for n := 1; n < 6000; n += max(1, n/6) {
		sizes = append(sizes, recOuts+n*outSize)
	}
	return memory.NewAllocatorForSizes(sizes)
}

// newAddrMap makes an empty map. The number of addresses is what to expect (it does not limit anything).
func newAddrMap(mem *memory.Allocator, addrs int) *addrMap {
	return &addrMap{mem: mem, index: utxo.NewKeyIndex(addrs), big: make(map[OneAddrIndex]*OneAllAddrBal)}
}

func keyBytes(key OneAddrIndex) (res utxo.UtxoKeyType) {
	binary.LittleEndian.PutUint64(res[:], uint64(key))
	return
}

func recValue(rec *memory.Rec) uint64 {
	return binary.LittleEndian.Uint64(rec.Bytes()[8:])
}

func setRecValue(rec *memory.Rec, value uint64) {
	binary.LittleEndian.PutUint64(rec.Bytes()[8:], value)
}

// recUnsp returns the outputs of the record, without copying them.
func recUnsp(rec *memory.Rec) []OneAllAddrInp {
	b := rec.Bytes()[recOuts:]
	return unsafe.Slice((*OneAllAddrInp)(unsafe.Pointer(unsafe.SliceData(b))), len(b)/outSize)
}

// newRec allocates a record with room for the given number of outputs.
func newRec(mem *memory.Allocator, key OneAddrIndex, value uint64, outs int) *memory.Rec {
	rec := mem.Malloc(recOuts + outs*outSize)
	if rec == nil {
		panic("Not enough memory for the wallet")
	}
	binary.LittleEndian.PutUint64(rec.Bytes(), uint64(key))
	setRecValue(rec, value)
	return rec
}

// resized returns the record with room for a different number of outputs. If it is a new one, the old one gets freed.
func (m *addrMap) resized(rec *memory.Rec, outs int) *memory.Rec {
	size := recOuts + outs*outSize
	if m.mem.Resize(rec, size) {
		return rec
	}
	res := newRec(m.mem, 0, 0, outs)
	copy(res.Bytes(), rec.Bytes())
	m.index.Replace(rec, res)
	m.mem.Free(rec)
	return res
}

func (m *addrMap) remove(rec *memory.Rec) {
	m.index.Replace(rec, nil)
	m.mem.Free(rec)
}

// addrMutex returns the mutex that protects the given address.
func (m *addrMap) addrMutex(key OneAddrIndex) *sync.Mutex {
	return &m.mutex[byte(key)].Mutex
}

func (m *addrMap) getBig(key OneAddrIndex) (b *OneAllAddrBal) {
	m.bigMutex.Lock()
	b = m.big[key]
	m.bigMutex.Unlock()
	return
}

// setBig removes the address if b is nil.
func (m *addrMap) setBig(key OneAddrIndex, b *OneAllAddrBal) {
	m.bigMutex.Lock()
	if b != nil {
		m.big[key] = b
	} else {
		delete(m.big, key)
	}
	m.bigMutex.Unlock()
}

// add adds an unspent output to the address.
func (m *addrMap) add(key OneAddrIndex, value uint64, inp OneAllAddrInp) {
	rec := m.index.Get(keyBytes(key))
	if rec == nil {
		if b := m.getBig(key); b != nil {
			b.Value += value
			b.unspMap[inp] = struct{}{}
			return
		}
		rec = newRec(m.mem, key, value, 1)
		recUnsp(rec)[0] = inp
		m.index.Add(rec)
		return
	}

	value += recValue(rec)
	unsp := recUnsp(rec)
	if len(unsp) >= useMapCnt-1 { // Switch to using map
		b := &OneAllAddrBal{Value: value, unspMap: make(map[OneAllAddrInp]struct{}, 2*useMapCnt)}
		for _, v := range unsp {
			b.unspMap[v] = struct{}{}
		}
		b.unspMap[inp] = struct{}{}
		m.setBig(key, b)
		m.remove(rec)
		return
	}
	rec = m.resized(rec, len(unsp)+1)
	recUnsp(rec)[len(unsp)] = inp
	setRecValue(rec, value)
}

// del removes an unspent output from the address, along with the address itself if there are no more of them.
func (m *addrMap) del(key OneAddrIndex, value uint64, inp OneAllAddrInp) error {
	rec := m.index.Get(keyBytes(key))
	if rec == nil {
		b := m.getBig(key)
		if b == nil {
			return errNoAddress
		}
		if _, ok := b.unspMap[inp]; !ok {
			return errNoOutput
		}
		delete(b.unspMap, inp)
		if len(b.unspMap) == 0 {
			m.setBig(key, nil)
		} else {
			b.Value -= value
		}
		return nil
	}

	unsp := recUnsp(rec)
	i := slices.Index(unsp, inp)
	if i < 0 {
		return errNoOutput
	}
	if len(unsp) == 1 {
		m.remove(rec)
		return nil
	}
	copy(unsp[i:], unsp[i+1:])
	setRecValue(rec, recValue(rec)-value)
	m.resized(rec, len(unsp)-1)
	return nil
}

// get returns nil if there is no such address. The result must not be used after the balances have changed.
func (m *addrMap) get(key OneAddrIndex) *OneAllAddrBal {
	if m == nil {
		return nil
	}
	if rec := m.index.Get(keyBytes(key)); rec != nil {
		return &OneAllAddrBal{Value: recValue(rec), unsp: recUnsp(rec)}
	}
	return m.big[key]
}

// browse calls cb for each address. The balance given to it is only valid until cb returns.
func (m *addrMap) browse(cb func(key OneAddrIndex, b *OneAllAddrBal)) {
	if m == nil {
		return
	}
	var b OneAllAddrBal
	m.index.Browse(func(rec *memory.Rec) {
		b = OneAllAddrBal{Value: recValue(rec), unsp: recUnsp(rec)}
		cb(OneAddrIndex(binary.LittleEndian.Uint64(rec.Bytes())), &b)
	})
	for key, rec := range m.big {
		cb(key, rec)
	}
}

func (m *addrMap) count() int {
	if m == nil {
		return 0
	}
	return m.index.Count() + len(m.big)
}

// free gives back the memory of the index and lets the allocator reuse the records. The map must not be used anymore.
func (m *addrMap) free() {
	m.index.Browse(m.mem.Free)
	m.index.Close()
}

// freeMaps gives back all the memory of the maps (some may be nil) and of their allocator.
func freeMaps(mem *memory.Allocator, maps [IDX_CNT]*addrMap) {
	var wg sync.WaitGroup
	for _, m := range maps {
		if m != nil {
			wg.Add(1)
			go func(m *addrMap) {
				m.free()
				wg.Done()
			}(m)
		}
	}
	wg.Wait()
	mem.Close()
}

// defragMaps gives back to the system the memory left unused by the records and their indexes.
func defragMaps(maps [IDX_CNT]*addrMap) {
	if maps[0] == nil {
		return
	}
	var mu sync.Mutex
	maps[0].mem.DefragAllImproved(func(old, moved *memory.Rec) {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range maps { // it is not known which one it belongs to
			if m.index.Replace(old, moved) {
				return
			}
		}
		panic("wallet record not in any index")
	})
	for _, m := range maps {
		m.index.Defrag()
	}
}

// Defrag gives back to the system the memory left unused after the balances have been changing.
// Only call it from the main thread.
func Defrag() {
	accessMutex.Lock()
	defragMaps(allBalances)
	accessMutex.Unlock()
}

// memUsed returns the memory taken by the balances outside of Go's heap.
func memUsed() (bytes int) {
	accessMutex.Lock()
	defer accessMutex.Unlock()
	if allBalances[0] != nil {
		bytes = int(allBalances[0].mem.Bytes.Load())
		for _, m := range allBalances {
			bytes += m.index.Bytes()
		}
	}
	return
}

func init() {
	common.WalletMemUsed = memUsed
}
