package utxo

import (
	"github.com/piotrnar/gocoin/lib/others/memory"
)

// KeyIndex is the same thing as the index of the UTXO records, but for any records starting with a unique key.
// The keys should be well spread also in their first byte. There are no mutexes inside.
type KeyIndex struct {
	recIndex
}

// NewKeyIndex makes an index. The number of records is what to expect (it does not limit anything).
func NewKeyIndex(records int) (x *KeyIndex) {
	x = &KeyIndex{recIndex: *newRecIndex()}
	x.reserve(records)
	return
}

// Get returns the record with the given key or nil if there is no such.
func (x *KeyIndex) Get(key UtxoKeyType) *memory.Rec {
	return x.getByKey(&key)
}

// Add stores the record. There must not be another one with the same key.
func (x *KeyIndex) Add(rec *memory.Rec) {
	t, tag := x.find(recKey(rec))
	x.add(t, makeSlot(tag, rec))
}

// Replace puts the new record (with the same key) in place of the old one, or just removes the old one if rec is nil.
// Returns false if the old record is not there. It does not free the old one.
func (x *KeyIndex) Replace(old, rec *memory.Rec) bool {
	return x.replace(old, rec)
}

// Browse calls cb for each record. The function may free the record, if the index is going to be closed.
func (x *KeyIndex) Browse(cb func(rec *memory.Rec)) {
	for n := 0; n < MapsCnt; n++ {
		x.browse(n, func(rec *memory.Rec) bool {
			cb(rec)
			return true
		})
	}
}

// Count returns the number of the records.
func (x *KeyIndex) Count() (res int) {
	for n := 0; n < MapsCnt; n++ {
		res += x.count(n)
	}
	return
}

// Bytes returns the size of the memory taken by the index (without the records).
func (x *KeyIndex) Bytes() int {
	return int(x.mem.Bytes.Load())
}

// Defrag gives back to the system the memory that was left unused after resizing the tables.
func (x *KeyIndex) Defrag() {
	x.defrag(new([MapsCnt]paddedMutex))
}

// Close frees the memory of the index, but not of the records.
func (x *KeyIndex) Close() {
	x.clear()
	x.mem.Close()
}
