package utxo

import (
	"crypto/rand"
	"encoding/binary"
	"math/bits"
	"unsafe"

	"github.com/piotrnar/gocoin/lib/others/memory"
)

/*
recIndex finds UTXO records by their TxID.

It consists of 65536 small hash tables (open addressing with linear probing). A slot takes only 8 bytes:
19 bits of the TxID's hash (the tag) and 45 bits of the record's address. The TxID itself does not need
to be here, as each record starts with it, so all its 32 bytes get compared when the tag matches.

The position in the table depends only on the tag, so growing a table or removing from it does not need
to look at the records (which would be slow). Removing leaves no garbage behind.

Neither the tables nor the records are visible to Go's garbage collector, so the records must not be
allocated from Go's heap (see Memory_Malloc).

There are no mutexes inside: accessing the tables of map n is protected by UnspentDB.MapMutex[n]
*/
type recIndex struct {
	tables [MapsCnt][tablesPerMap]recTable
	mem    *memory.Allocator // only for the tables
	seed   uint64            // so nobody can prepare TxIDs that would all go to the same place
	expect int               // expected number of records in one table
}

type recTable struct {
	slots []uint64 // zero is an empty slot
	cnt   int      // number of the records
}

const (
	MapsCnt      = 256 // the first byte of TxID tells which map the record is in
	tablesPerMap = 256

	addrShift = 2 + ^uintptr(0)>>63 // the records are aligned to 8 bytes (4 on 32-bit systems)
	addrBits  = 45                  // enough for 48-bit addresses
	addrMask  = 1<<addrBits - 1
	tagBits   = 64 - addrBits

	// At least one slot must always be empty. The smallest slot of the allocator has the room for more than 2 of them.
	maxLoadNum = 7
	maxLoadDen = 8
)

func newRecIndex() (x *recIndex) {
	var seed [8]byte
	rand.Read(seed[:])
	x = &recIndex{mem: memory.NewAllocator(), seed: binary.LittleEndian.Uint64(seed[:])}
	x.mem.DefragFromPages, x.mem.DefragToPages = 0, 0 // the defaults are for much more data than we have here
	return
}

// reserve makes the new tables big enough for the given total number of records.
func (x *recIndex) reserve(records int) {
	// Some tables will get more than the average, but growing just these takes less memory than making all of them bigger
	x.expect = records / (MapsCnt * tablesPerMap)
}

func (x *recIndex) find(txid *UtxoKeyType) (tab *recTable, tag uint64) {
	hi, lo := bits.Mul64(binary.LittleEndian.Uint64(txid[:])^x.seed, 0x9E3779B97F4A7C15)
	h := hi ^ lo
	return &x.tables[txid[0]][h>>56], h >> 30 & (1<<tagBits - 1)
}

func makeSlot(tag uint64, rec *memory.Rec) uint64 {
	addr := uint64(uintptr(unsafe.Pointer(rec)))
	if addr>>addrShift > addrMask || addr&(1<<addrShift-1) != 0 {
		panic("UTXO record at unsupported address")
	}
	return tag<<addrBits | addr>>addrShift
}

func slotRec(slot uint64) *memory.Rec {
	addr := uintptr(slot&addrMask) << addrShift
	return *(**memory.Rec)(unsafe.Pointer(&addr))
}

func recKey(rec *memory.Rec) *UtxoKeyType {
	return (*UtxoKeyType)(rec.Bytes()[:UtxoIdxLen])
}

// first returns the slot where searching for the given tag starts.
func (t *recTable) first(tag uint64) int {
	return int(tag * uint64(len(t.slots)) >> tagBits)
}

func (t *recTable) next(i int) int {
	if i++; i == len(t.slots) {
		return 0
	}
	return i
}

// put stores the slot in the first empty place.
func (t *recTable) put(slot uint64) {
	i := t.first(slot >> addrBits)
	for t.slots[i] != 0 {
		i = t.next(i)
	}
	t.slots[i] = slot
}

// position returns the index of the given slot or -1 if it is not there.
func (t *recTable) position(slot uint64) int {
	if t.cnt != 0 {
		for i := t.first(slot >> addrBits); t.slots[i] != 0; i = t.next(i) {
			if t.slots[i] == slot {
				return i
			}
		}
	}
	return -1
}

// remove empties the slot, moving the following ones back, so they can still be found.
func (t *recTable) remove(i int) {
	size := len(t.slots)
	for j := t.next(i); t.slots[j] != 0; j = t.next(j) {
		// the slot can be moved to i, unless its search starts somewhere after i
		if (j+size-t.first(t.slots[j]>>addrBits))%size >= (j+size-i)%size {
			t.slots[i] = t.slots[j]
			i = j
		}
	}
	t.slots[i] = 0
	t.cnt--
}

// get returns the record with the given TxID or nil if there is no such.
func (x *recIndex) get(txid *[32]byte) *memory.Rec {
	t, tag := x.find((*UtxoKeyType)(txid[:]))
	_, rec := t.get(tag, txid)
	return rec
}

func (t *recTable) get(tag uint64, txid *[32]byte) (int, *memory.Rec) {
	if t.cnt != 0 {
		for i := t.first(tag); t.slots[i] != 0; i = t.next(i) {
			if t.slots[i]>>addrBits == tag {
				if rec := slotRec(t.slots[i]); *(*[32]byte)(rec.Bytes()) == *txid {
					return i, rec
				}
			}
		}
	}
	return -1, nil
}

// getByKey returns the first found record that has TxID starting with the given bytes.
func (x *recIndex) getByKey(key *UtxoKeyType) *memory.Rec {
	if t, tag := x.find(key); t.cnt != 0 {
		for i := t.first(tag); t.slots[i] != 0; i = t.next(i) {
			if t.slots[i]>>addrBits == tag {
				if rec := slotRec(t.slots[i]); *recKey(rec) == *key {
					return rec
				}
			}
		}
	}
	return nil
}

// set stores the record. If there was another one with the same TxID, it gets replaced and returned.
func (x *recIndex) set(rec *memory.Rec) (old *memory.Rec) {
	var i int
	t, tag := x.find(recKey(rec))
	slot := makeSlot(tag, rec)
	if i, old = t.get(tag, (*[32]byte)(rec.Bytes())); old != nil {
		t.slots[i] = slot
		return
	}
	x.add(t, slot)
	return
}

// add puts a new slot in the given table.
func (x *recIndex) add(t *recTable, slot uint64) {
	if (t.cnt+1)*maxLoadDen > len(t.slots)*maxLoadNum {
		x.resize(t, max(t.cnt+1, x.expect))
	}
	t.put(slot)
	t.cnt++
}

// replace puts the new record (with the same TxID) in place of the old one, or just removes the old one if rec is nil.
// Returns false if this very old record (not just any with this TxID) is not there.
func (x *recIndex) replace(old, rec *memory.Rec) bool {
	t, tag := x.find(recKey(old))
	i := t.position(makeSlot(tag, old))
	if i < 0 {
		return false
	}
	if rec != nil {
		t.slots[i] = makeSlot(tag, rec)
	} else {
		t.remove(i)
		x.shrink(t)
	}
	return true
}

// shrink gives back the memory if most of it is not used anymore.
func (x *recIndex) shrink(t *recTable) {
	if t.cnt == 0 {
		x.free(t.slots)
		t.slots = nil
	} else if len(t.slots) > 16 && t.cnt*3 < len(t.slots) {
		x.resize(t, t.cnt)
	}
}

// resize makes a new table for (at least) the given number of records.
func (x *recIndex) resize(t *recTable, records int) {
	size := records*maxLoadDen/maxLoadNum + 2
	if 8*size > x.mem.MaxSharedSize/2 {
		size += size / 8 // the allocator does not round the biggest ones up so much
	}
	old := t.slots
	t.slots = x.alloc(t, size)
	for _, slot := range old {
		if slot != 0 {
			t.put(slot)
		}
	}
	x.free(old)
}

// Each table is preceded by 4 bytes with its number, so it can be found when defragmenting the memory.
// Together with the record's header it makes 8 bytes, so the slots are properly aligned.
const tableHdr = 4

func tableNumber(b *memory.Rec) int {
	return int(*(*uint32)(unsafe.Pointer(&b.Bytes()[0])))
}

func tableSlots(b *memory.Rec) []uint64 {
	return unsafe.Slice((*uint64)(unsafe.Pointer(&b.Bytes()[tableHdr])), (b.Len()-tableHdr)/8)
}

func (x *recIndex) alloc(t *recTable, size int) []uint64 {
	b := x.mem.Malloc(tableHdr + 8*size)
	if b == nil {
		panic("Not enough memory for the UTXO index")
	}
	x.mem.Extend(b) // the allocator rounds the size up, so use all of it
	clear(b.Bytes())
	*(*uint32)(unsafe.Pointer(&b.Bytes()[0])) = uint32((uintptr(unsafe.Pointer(t)) - uintptr(unsafe.Pointer(&x.tables))) / unsafe.Sizeof(*t))
	return tableSlots(b)
}

func (x *recIndex) free(slots []uint64) {
	if len(slots) != 0 {
		hdr := memory.RecHeaderSize + tableHdr
		x.mem.Free((*memory.Rec)(unsafe.Add(unsafe.Pointer(&slots[0]), -hdr)))
	}
}

// defrag gives back to the system the memory that was left unused after resizing the tables.
// No other goroutine can be changing the index in the meantime. Returns the number of the moved tables.
func (x *recIndex) defrag(mutex *[MapsCnt]paddedMutex) int {
	return x.mem.DefragAllImproved(func(old, moved *memory.Rec) {
		n := tableNumber(old)
		mutex[n/tablesPerMap].Lock()
		x.tables[n/tablesPerMap][n%tablesPerMap].slots = tableSlots(moved)
		mutex[n/tablesPerMap].Unlock()
	})
}

// count returns the number of records in the given map.
func (x *recIndex) count(n int) (res int) {
	for i := range x.tables[n] {
		res += x.tables[n][i].cnt
	}
	return
}

// browse calls cb for each record in the given map, until it returns false.
func (x *recIndex) browse(n int, cb func(rec *memory.Rec) bool) bool {
	for i := range x.tables[n] {
		for _, slot := range x.tables[n][i].slots {
			if slot != 0 && !cb(slotRec(slot)) {
				return false
			}
		}
	}
	return true
}

// update calls cb for each record in the given map. The function returns the same record, a new one
// (with the same TxID) to replace it, or nil to remove it. It may get called twice for a record that stays.
func (x *recIndex) update(n int, cb func(rec *memory.Rec) *memory.Rec) {
	for ti := range x.tables[n] {
		t := &x.tables[n][ti]
		for i := 0; i < len(t.slots); {
			if t.slots[i] != 0 {
				old := slotRec(t.slots[i])
				if rec := cb(old); rec == nil {
					t.remove(i)
					continue // a different record may be here now
				} else if rec != old {
					t.slots[i] = makeSlot(t.slots[i]>>addrBits, rec)
				}
			}
			i++
		}
		if t.slots != nil {
			x.shrink(t)
		}
	}
}

// clear removes all the records from the index. It does not free their memory.
func (x *recIndex) clear() {
	for n := range x.tables {
		for i := range x.tables[n] {
			x.free(x.tables[n][i].slots)
			x.tables[n][i] = recTable{}
		}
	}
	x.expect = 0
}
