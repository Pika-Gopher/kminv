package kminv

import "fmt"

const (
	indexSizeBits  = 21
	indexSizeMask  = (uint64(1) << indexSizeBits) - 1
	maxIndexSize   = uint32(1) << indexSizeBits        // 2,097,152 bytes (> max physical record size 1,049,617)
	maxIndexOffset = int64(1) << (64 - indexSizeBits)  // 8 TiB
)

func packIndexEntry(offset int64, size uint32) (uint64, error) {
	if offset < 0 || offset >= maxIndexOffset {
		return 0, fmt.Errorf("index offset %d out of bounds [0, %d)", offset, maxIndexOffset)
	}
	if size >= maxIndexSize {
		return 0, fmt.Errorf("index record size %d out of bounds [0, %d)", size, maxIndexSize)
	}
	return (uint64(offset) << indexSizeBits) | uint64(size), nil
}

func unpackIndexEntry(v uint64) (offset int64, size uint32) {
	return int64(v >> indexSizeBits), uint32(v & indexSizeMask)
}