package memory

import (
	"reflect"
	"unsafe"
)

// it the size is 0, it will allocate pageSize bytes aligned to pageSize
// otherwise it will allocate size bytes allignd to OS page size
func (a *Allocator) mmap(size int) (uintptr /* *page */, error) {
	p, size, err := mmap(size)
	if err != nil {
		return 0, err
	}
	a.Bytes.Add(int64(size))
	return p, nil
}

// newPrivatePage creates a dedicated page for a single large allocation
// the size must be ronded up to OS page size
func (a *Allocator) newPrivatePage(size int) (uintptr /* *page */, error) {
	p, err := a.mmap(size)
	if err != nil {
		return 0, err
	}
	a.PrivateMmaps.Add(1)
	return p, nil
}

// mmapSharedPage gets a page for shared use.
// Tries the page cache first (fast, no syscall), falls back to mmap.
func (a *Allocator) mmapSharedPage() (uintptr, error) {
	if p := a.pageCacheGet(); p != 0 {
		a.SharedMmaps.Add(1)
		return p, nil
	}
	p, err := a.mmap(0)
	if err != nil {
		return 0, err
	}
	a.SharedMmaps.Add(1)
	return p, nil
}

// linkSharedPage initializes the page header and links it into the class's page list.
// Must be called while holding classMu[class].
func (a *Allocator) linkSharedPage(class int, p uintptr) {
	header := (*page_header)(unsafe.Pointer(p))
	header.class = byte(class)
	header.free = uint16(a.cap[class])

	// Link into page list
	header.prev = a.lastPage[class]
	header.next = 0

	if a.lastPage[class] != 0 {
		(*page_header)(unsafe.Pointer(a.lastPage[class])).next = p
	}
	if a.firstPage[class] == 0 {
		a.firstPage[class] = p
	}
	a.lastPage[class] = p

	// Update counters
	a.pageCount[class]++
	a.freeSlots[class] += a.cap[class]

	a.pages[class] = p
}

// uintptrMallocPrivate handles large allocations that get their own dedicated page.
// No class mutex needed - only touches atomic counters.
func (a *Allocator) uintptrMallocPrivate(size int) (uintptr, error) {
	size = roundup(size, osPageSize)
	p, err := a.newPrivatePage(size)
	if err != nil {
		return 0, err
	}
	(*reflect.SliceHeader)(unsafe.Pointer(p)).Cap = size - sliceHdrLen
	return p, nil
}

// uintptrMallocShared handles small allocations from shared pages.
// Must be called while holding classMu[class].
func (a *Allocator) uintptrMallocShared(class int) (r uintptr, err error) {
	// Try to allocate from current page
	if p := a.pages[class]; p != 0 {
		header := (*page_header)(unsafe.Pointer(p))
		header.used++
		header.brk++
		header.free--
		a.freeSlots[class]--

		if int(header.brk) == int(a.cap[class]) {
			a.pages[class] = 0
		}
		slotSize := int(sizeClassSlotSize[class])
		ptr := p + headerSize + uintptr(header.brk-1)*uintptr(slotSize)
		(*reflect.SliceHeader)(unsafe.Pointer(ptr)).Cap = int(slotSize) - sliceHdrLen
		return ptr, nil
	}

	// Allocate from free list
	n := a.lists[class]
	pg := n &^ uintptr(pageMask)
	header := (*page_header)(unsafe.Pointer(pg))

	// Remove from global free list
	a.lists[class] = (*node)(unsafe.Pointer(n)).next
	if next := (*node)(unsafe.Pointer(n)).next; next != 0 {
		(*node)(unsafe.Pointer(next)).prev = 0
	}

	// Remove from per-page free list
	nextInPage := (*node)(unsafe.Pointer(n)).nextInPage
	prevInPage := (*node)(unsafe.Pointer(n)).prevInPage

	if prevInPage == 0 {
		// We're removing the head of the per-page list
		header.freeList = nextInPage
		if nextInPage != 0 {
			(*node)(unsafe.Pointer(nextInPage)).prevInPage = 0
		}
	} else {
		// We're in the middle or end of the per-page list
		(*node)(unsafe.Pointer(prevInPage)).nextInPage = nextInPage
		if nextInPage != 0 {
			(*node)(unsafe.Pointer(nextInPage)).prevInPage = prevInPage
		}
	}

	header.used++
	header.free--
	a.freeSlots[class]--
	(*reflect.SliceHeader)(unsafe.Pointer(n)).Cap = int(sizeClassSlotSize[class]) - sliceHdrLen
	return n, nil
}

// Malloc allocates size bytes and returns a byte slice.
func (a *Allocator) Malloc(size int) (r *[]byte) {
	alloc_cnt := a.Allocs.Add(1)

	class := a.getSizeClass(size + sliceHdrLen)

	// Large allocation - no class mutex needed
	if class < 0 {
		p, err := a.uintptrMallocPrivate(size + sliceHdrLen)
		if p == 0 || err != nil {
			return nil
		}
		sh := (*reflect.SliceHeader)(unsafe.Pointer(p))
		sh.Data = p + uintptr(sliceHdrLen)
		sh.Len = size
		return (*[]byte)(unsafe.Pointer(sh))
	}

	// Small allocation - spread them between the sets
	class += a.ClassCont * int(uint64(alloc_cnt)%classSets)
	a.classMu[class].Lock()
	r = a.mallocShared(class, size)
	a.classMu[class].Unlock()
	return
}

// MallocMany does the same as calling Malloc for each of the sizes, storing the results in res.
// It is much faster when used by parallel tasks, as it locks each mutex only once.
func (a *Allocator) MallocMany(sizes []int, res []*[]byte) {
	var first [256]int32 // for each class: index of its first size, plus one
	next := make([]int32, len(sizes))
	set := a.ClassCont * int(uint64(a.Allocs.Add(int64(len(sizes))))%classSets)
	for i, size := range sizes {
		if class := a.getSizeClass(size + sliceHdrLen); class >= 0 {
			next[i] = first[class+set]
			first[class+set] = int32(i + 1)
		} else {
			a.Allocs.Add(-1) // Malloc will count it again
			res[i] = a.Malloc(size)
		}
	}
	for class, idx := range first {
		if idx != 0 {
			a.classMu[class].Lock()
			for ; idx != 0; idx = next[idx-1] {
				res[idx-1] = a.mallocShared(class, sizes[idx-1])
			}
			a.classMu[class].Unlock()
		}
	}
}

// mallocShared allocates size bytes from the given class.
// Must be called while holding classMu[class].
func (a *Allocator) mallocShared(class, size int) *[]byte {
	if a.lists[class] == 0 && a.pages[class] == 0 {
		// Need a new page - mmap is expensive but this path is infrequent
		// (only when a class runs completely dry)
		p, err := a.mmapSharedPage()
		if err != nil {
			return nil
		}
		a.linkSharedPage(class, p)
	}

	p, err := a.uintptrMallocShared(class)
	if p == 0 || err != nil {
		return nil
	}

	sh := (*reflect.SliceHeader)(unsafe.Pointer(p))
	sh.Data = p + uintptr(sliceHdrLen)
	sh.Len = size
	return (*[]byte)(unsafe.Pointer(sh))
}
