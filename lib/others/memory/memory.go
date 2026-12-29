// Copyright 2017 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package memory implements a memory allocator.

package memory // import "modernc.org/memory"

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	headerSize   = unsafe.Sizeof(page_header{})
	pageAvail    = pageSize - headerSize
	pageMask     = pageSize - 1
	pageSize     = 1 << pageSizeLog
	recHdrLen    = RecHeaderSize
	sizeIncrease = recHdrLen

	// Each size class is split into this many independent ones (with their own mutex, pages
	// and free slots), so the parallel tasks do not have to wait for each other so much.
	// A class index is a byte, so mind the limit of 255 classes in total.
	classSets = 4

	pageCacheLow  = 2 // refill trigger: launch goroutine when cache falls below this
	pageCacheHigh = 5 // capacity of the channel / max cached pages
)

// Rec is a piece of memory given by the allocator. The data is stored just after this header.
// It must never be copied, only used through the pointer.
// The records are aligned to 8 bytes (4 on 32-bit systems), so their data is aligned only to 4.
type Rec struct {
	size uint32 // length of the data
}

// RecHeaderSize is how much memory each record takes, on top of its data
const RecHeaderSize = int(unsafe.Sizeof(Rec{}))

// Bytes returns the data of the record.
func (r *Rec) Bytes() []byte {
	return unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(r), RecHeaderSize)), int(r.size))
}

// Len returns the length of the data.
func (r *Rec) Len() int {
	return int(r.size)
}

// isPrivate tells if the record has its own mmap. The biggest slots are also for the biggest
// shared records, so the length is enough to know it (see also Extend).
func (a *Allocator) isPrivate(r *Rec) bool {
	return int(r.size)+recHdrLen > a.MaxSharedSize
}

// Extend makes the data as long as possible without allocating more memory.
// The end of the data is then aligned to 8 bytes (4 on 32-bit systems).
func (a *Allocator) Extend(r *Rec) {
	if a.isPrivate(r) {
		r.size = uint32(roundup(int(r.size)+recHdrLen, osPageSize) - recHdrLen)
	} else {
		pg := uintptr(unsafe.Pointer(r)) &^ uintptr(pageMask)
		r.size = a.slotSize[(*page_header)(unsafe.Pointer(pg)).class] - uint32(recHdrLen)
	}
}

// Resize changes the length of the data, if the record would still belong to the same slot.
// Otherwise it returns false, and then a new record is needed.
func (a *Allocator) Resize(r *Rec, size int) bool {
	class := a.getSizeClass(size + recHdrLen)
	if class < 0 || class != a.getSizeClass(int(r.size)+recHdrLen) {
		return false
	}
	r.size = uint32(size)
	return true
}

// Close gives all the memory back to the system, except for the records bigger than MaxSharedSize, which have to
// be freed before. Neither the allocator nor its records can be used anymore. Just freeing all the records is
// not enough, as the pages stay reserved for the new ones.
func (a *Allocator) Close() {
	for class := range a.slotSize {
		a.classMu[class].Lock()
		for pg := a.firstPage[class]; pg != 0; {
			next := (*page_header)(unsafe.Pointer(pg)).next
			unmap(pg, pageSize)
			a.Bytes.Add(-pageSize)
			a.SharedMmaps.Add(-1)
			pg = next
		}
		a.firstPage[class], a.lastPage[class], a.pageCount[class] = 0, 0, 0
		a.lists[class], a.pages[class], a.freeSlots[class] = 0, 0, 0
		a.classMu[class].Unlock()
	}
	for {
		select {
		case p := <-a.pageCache:
			a.Bytes.Add(-pageSize)
			unmap(p, pageSize)
		default:
			return
		}
	}
}

// RecInBuffer makes a record of the given size inside buf, which must be at least RecBufferExtra bytes longer.
// Such a record must not be freed nor extended.
func RecInBuffer(buf []byte, size int) *Rec {
	pad := int(-uintptr(unsafe.Pointer(unsafe.SliceData(buf))) & 3)
	buf = buf[pad : pad+RecHeaderSize+size]
	r := (*Rec)(unsafe.Pointer(unsafe.SliceData(buf)))
	r.size = uint32(size)
	return r
}

// RecBufferExtra is the room needed by RecInBuffer for the header and its alignment
const RecBufferExtra = RecHeaderSize + 3

type node struct {
	prev, next             uintptr // *node - global free list (across all pages in class)
	prevInPage, nextInPage uintptr // *node - per-page free list (only slots from same page)
}

type page_header struct {
	class      byte
	evacuating bool    // true during defragmentation to prevent freed slots from re-entering free list
	brk        uint16  // high water mark of allocated slots
	used       uint16  // number of currently used slots
	free       uint16  // number of free slots in this page (for quick defrag decisions)
	prev       uintptr // previous page in class (linked list of all pages)
	next       uintptr // next page in class (linked list of all pages)
	freeList   uintptr // head of per-page free list (using nextInPage/prevInPage pointers)
}

// classMutex takes an entire line of the CPU's cache, so using it does not slow down using its neighbors
type classMutex struct {
	sync.Mutex
	_ [64 - unsafe.Sizeof(sync.Mutex{})]byte
}

// Lock tries many times before putting the goroutine to sleep. The mutex is held only for a moment,
// while sleeping and waking up takes hundreds of times longer.
func (m *classMutex) Lock() {
	for i := 0; i < 1000; i++ {
		if m.TryLock() {
			return
		}
	}
	m.Mutex.Lock()
}

// Allocator allocates and frees memory. Its zero value is ready for use.
type Allocator struct {
	Allocs        atomic.Int64 // # of allocs.
	Bytes         atomic.Int64 // Asked from OS.
	PrivateMmaps  atomic.Int64 // Asked from OS.
	SharedMmaps   atomic.Int64
	MaxSharedSize int
	ClassCont     int
	slotSize      []uint32     // class index -> size of the slot, including the header (repeated classSets times)
	classMu       []classMutex // per-class mutexes for Malloc/Free parallelism
	cap           []uint32
	lists         []uintptr // *node - free lists per size class
	pages         []uintptr // *page - current page per size class
	classIdx      []byte

	// Page cache - buffered channel of pre-mmapped empty pages.
	// Avoids mmap/munmap syscalls in the Malloc/Free hot paths.
	// Kept between pageCacheLow and pageCacheHigh pages.
	pageCache chan uintptr

	// Defragmentation optimization fields
	firstPage []uintptr // first page in linked list per class
	lastPage  []uintptr // last page in linked list per class
	pageCount []uint32  // number of pages per class
	freeSlots []uint32  // total free slots per class

	// A class gets defragmented when its free slots would make more pages than DefragFromPages,
	// until they would make no more than DefragToPages.
	DefragFromPages, DefragToPages int
}

// if n%m != 0 { n += m-n%m }. m must be a power of 2.
func roundup(n, m int) int { return (n + m - 1) &^ (m - 1) }

// getSizeClass returns the size class index for a given allocation size.
// This is the core routing function that determines which slot size to use.
func (a *Allocator) getSizeClass(size int) int {
	if size > a.MaxSharedSize {
		return -1
	}
	return int(a.classIdx[size])
}

// getSlotSize returns the actual slot size for a size class index
func (a *Allocator) getSlotSize(class int) uint32 {
	if class >= 0 && class < len(a.slotSize) {
		return a.slotSize[class]
	}
	return 0
}

func (a *Allocator) GetInfo(verbose bool) string {
	for i := range a.classMu {
		a.classMu[i].Lock()
	}
	defer func() {
		for i := range a.classMu {
			a.classMu[i].Unlock()
		}
	}()
	var pcnt, scnt, fcnt int
	w := new(bytes.Buffer)
	for class := 0; class < a.ClassCont; class++ {
		siz := int(a.slotSize[class])
		var pages, free int
		for i := class; i < len(a.slotSize); i += a.ClassCont {
			pages += int(a.pageCount[i])
			free += int(a.freeSlots[i])
		}
		if verbose {
			fmt.Fprintf(w, "%3d)  siz: %-5d   cap: %-5d  pagCnt: %-6d   freeSl: %-6d   waste: %2.1f pages\n",
				class, siz, a.cap[class], pages, free, float64(free)/float64(a.cap[class]))
		}
		pcnt += pages
		scnt += pages * int(a.cap[class]) * siz
		fcnt += free * siz
	}
	fmt.Fprintf(w, "Bytes: %d,  Allocs: %d,  Maps: %d sh + %d pr  MaxSize: %d\n",
		a.Bytes.Load(), a.Allocs.Load(), a.SharedMmaps.Load(), a.PrivateMmaps.Load(), a.MaxSharedSize)
	fmt.Fprintf(w, "Page Header Size: %d,   Slot Extra Size: %d,   Page Size: %d\n",
		headerSize, sizeIncrease, pageSize)
	fmt.Fprintf(w, "Classes: %d,  Total slots: %d MB,  pages: %d,   free slots: %d MB,  page cache: %d\n",
		a.ClassCont, scnt>>20, pcnt, fcnt>>20, len(a.pageCache))
	return w.String()
}

// NewAllocator makes an allocator with the slot sizes optimized for UTXO records.
func NewAllocator() *Allocator {
	return newAllocator(sizeClassSlotSize)
}

// NewAllocatorForSizes makes an allocator optimized for the given (ascending) sizes of data. They get rounded up,
// so together with the header each slot is a multiple of 8 bytes. Bigger data than the last size gets its own mmap.
func NewAllocatorForSizes(sizes []int) *Allocator {
	slots := make([]uint32, len(sizes))
	for i, size := range sizes {
		slots[i] = uint32(max(roundup(size+recHdrLen, 8), int(unsafe.Sizeof(node{}))))
	}
	return newAllocator(repeatSets(slots))
}

func newAllocator(slotSize []uint32) (a *Allocator) {
	a = new(Allocator)
	a.slotSize = slotSize
	a.DefragFromPages, a.DefragToPages = minFreePagesFrom, minFreePagesTo
	a.classMu = make([]classMutex, len(slotSize))
	a.cap = make([]uint32, len(slotSize))
	a.lists = make([]uintptr, len(slotSize))
	a.pages = make([]uintptr, len(slotSize))

	// Initialize defragmentation optimization fields
	a.firstPage = make([]uintptr, len(slotSize))
	a.lastPage = make([]uintptr, len(slotSize))
	a.pageCount = make([]uint32, len(slotSize))
	a.freeSlots = make([]uint32, len(slotSize))

	for i := range a.cap {
		a.cap[i] = uint32(pageAvail) / slotSize[i]
	}

	a.ClassCont = len(slotSize) / classSets
	a.MaxSharedSize = int(slotSize[len(slotSize)-1])
	a.pageCache = make(chan uintptr, pageCacheHigh)
	a.classIdx = make([]byte, a.MaxSharedSize+1)
	for size := range a.classIdx {
		for i, v := range slotSize {
			if size <= int(v) {
				a.classIdx[size] = byte(i)
				break
			}
		}
	}

	// Pre-fill the page cache in the background so it's warm by first Malloc
	go a.pageCacheRefill()

	return
}

// pageCacheGet takes a page from the cache.
// Returns 0 if the cache is empty.
// If the cache level drops below pageCacheLow, triggers a background refill.
func (a *Allocator) pageCacheGet() uintptr {
	select {
	case p := <-a.pageCache:
		if len(a.pageCache) < pageCacheLow {
			go a.pageCacheRefill()
		}
		return p
	default:
		return 0
	}
}

// pageCachePut returns a page to the cache.
// Returns false if the cache is full (caller should unmap the page).
func (a *Allocator) pageCachePut(p uintptr) bool {
	select {
	case a.pageCache <- p:
		return true
	default:
		return false
	}
}

// pageCacheRefill tops up the page cache to pageCacheLow.
// The space between pageCacheLow and pageCacheHigh is reserved
// for absorbing pages recycled by Free.
func (a *Allocator) pageCacheRefill() {
	for len(a.pageCache) < pageCacheLow {
		p, size, err := mmap(0)
		if err != nil {
			return
		}
		a.Bytes.Add(int64(size))
		if !a.pageCachePut(p) {
			// Channel got full while we were mmapping
			a.Bytes.Add(-int64(size))
			unmap(p, size)
			return
		}
	}
}

func init() {
	// add the record header to each slot size
	for i := range sizeClassSlotSize {
		sizeClassSlotSize[i] += uint32(sizeIncrease)
	}
	sizeClassSlotSize = repeatSets(sizeClassSlotSize)
}

func repeatSets(one_set []uint32) (res []uint32) {
	for i := 0; i < classSets; i++ {
		res = append(res, one_set...)
	}
	if len(res) > 255 {
		panic("Too many classes")
	}
	return
}
