package memory

// sizeClassSlotSize maps class index -> the biggest record (without its header) that fits in the slot.
// With the header added, each of them must be a multiple of 8 bytes.
var sizeClassSlotSize = []uint32{
	/*51 slots up to 128KB*/ 68, 76, 84, 100, 108, 116, 124, 132, 140, 156, 164, 188, 204, 220, 244, 268, 292, 316, 372, 436, 516, 628, 748, 844, 1020, 1220, 1396, 1604, 1876, 2108, 2468, 2900, 3276, 3996, 4996, 5732, 6812, 8044, 9340, 10540, 12740, 16036, 20092, 24340, 29932, 34836, 41524, 49660, 65116, 86964, 131044,
}
