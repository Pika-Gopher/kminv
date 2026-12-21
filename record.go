package kminv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	OpSet           byte   = 0x01
	OpDelete        byte   = 0x02
	maxKeyLength    uint32 = 1024
	maxRecordLength uint32 = 1049613
)

type Record struct {
	Op    byte
	Key   []byte
	Value []byte
}

func validateRecord(r Record) error {
	switch r.Op {
	case OpSet, OpDelete:
	default:
		return fmt.Errorf("invalid record operation: %d", r.Op)
	}

	if len(r.Key) > int(maxKeyLength) {
		return fmt.Errorf("key is too large: %d bytes", len(r.Key))
	}
	if len(r.Value) > 1<<20 {
		return fmt.Errorf("value is too large: %d bytes", len(r.Value))
	}
	if r.Op == OpDelete && len(r.Value) != 0 {
		return fmt.Errorf("delete record must have an empty value")
	}

	return nil
}

func encodeRecord(r Record) ([]byte, error) {
	if err := validateRecord(r); err != nil {
		return nil, err
	}

	// The 17-byte header includes the length prefix and checksum.
	physicalSize := 17 + len(r.Key) + len(r.Value)
	buf := make([]byte, physicalSize)

	// The length prefix excludes its own four bytes.
	binary.BigEndian.PutUint32(buf[0:4], uint32(physicalSize-4))
	buf[8] = r.Op
	binary.BigEndian.PutUint32(buf[9:13], uint32(len(r.Key)))
	binary.BigEndian.PutUint32(buf[13:17], uint32(len(r.Value)))

	keyEnd := 17 + len(r.Key)
	copy(buf[17:keyEnd], r.Key)
	copy(buf[keyEnd:], r.Value)

	// The checksum covers the operation, lengths, key, and value.
	binary.BigEndian.PutUint32(buf[4:8], crc32.ChecksumIEEE(buf[8:]))
	return buf, nil
}

func decodeRecord(data []byte) (Record, error) {
	if len(data) < 17 {
		return Record{}, fmt.Errorf("record is too short: %d bytes", len(data))
	}

	recordLength := binary.BigEndian.Uint32(data[0:4])
	if uint64(recordLength) != uint64(len(data)-4) {
		return Record{}, fmt.Errorf("record length mismatch: declared %d, got %d", recordLength, len(data)-4)
	}
	if recordLength > maxRecordLength {
		return Record{}, fmt.Errorf("record is too large: %d bytes", recordLength)
	}

	op := data[8]
	keyLength := binary.BigEndian.Uint32(data[9:13])
	valueLength := binary.BigEndian.Uint32(data[13:17])

	switch op {
	case OpSet, OpDelete:
	default:
		return Record{}, fmt.Errorf("invalid record operation: %d", op)
	}
	if keyLength > maxKeyLength {
		return Record{}, fmt.Errorf("key is too large: %d bytes", keyLength)
	}
	if valueLength > 1<<20 {
		return Record{}, fmt.Errorf("value is too large: %d bytes", valueLength)
	}
	if op == OpDelete && valueLength != 0 {
		return Record{}, fmt.Errorf("delete record must have an empty value")
	}

	if uint64(keyLength)+uint64(valueLength) != uint64(len(data)-17) {
		return Record{}, fmt.Errorf("record payload length mismatch")
	}

	if binary.BigEndian.Uint32(data[4:8]) != crc32.ChecksumIEEE(data[8:]) {
		return Record{}, fmt.Errorf("record checksum mismatch")
	}

	keyEnd := 17 + int(keyLength)
	return Record{
		Op:    op,
		Key:   append([]byte(nil), data[17:keyEnd]...),
		Value: append([]byte(nil), data[keyEnd:]...),
	}, nil
}

// A frame bounds a single atomic unit. The header checksum protects the
// length and count before recovery uses either. Individual records retain the
// existing encoding and can be indexed at their offsets inside the frame.
const (
	batchFrameMagic      = "KMB2"
	batchFrameHeaderSize = 16
	batchFrameFooterSize = 8
	batchFrameEndMagic   = "END2"
	maxBatchFrameBytes   = 16 << 20
	maxBatchFrameOps     = 65536
)

var errIncompleteBatchFrame = errors.New("incomplete batch frame")

// batchFrameSize validates the batch without building its encoded buffer.
func batchFrameSize(records []Record) (int, error) {
	if len(records) == 0 || len(records) > maxBatchFrameOps {
		return 0, fmt.Errorf("invalid batch operation count %d", len(records))
	}
	size := batchFrameHeaderSize + batchFrameFooterSize
	for _, record := range records {
		if err := validateRecord(record); err != nil {
			return 0, err
		}
		size += 17 + len(record.Key) + len(record.Value)
		if size > maxBatchFrameBytes {
			return 0, fmt.Errorf("batch frame exceeds %d bytes", maxBatchFrameBytes)
		}
	}
	return size, nil
}

func encodeBatchFrame(records []Record) ([]byte, []int, error) {
	if len(records) == 0 || len(records) > maxBatchFrameOps {
		return nil, nil, fmt.Errorf("invalid batch operation count %d", len(records))
	}
	data := make([]byte, batchFrameHeaderSize)
	offsets := make([]int, 0, len(records))
	for _, record := range records {
		encoded, err := encodeRecord(record)
		if err != nil {
			return nil, nil, err
		}
		if len(data)+len(encoded)+batchFrameFooterSize > maxBatchFrameBytes {
			return nil, nil, fmt.Errorf("batch frame exceeds %d bytes", maxBatchFrameBytes)
		}
		offsets = append(offsets, len(data))
		data = append(data, encoded...)
	}
	copy(data[:4], batchFrameMagic)
	binary.BigEndian.PutUint32(data[4:8], uint32(len(data)+batchFrameFooterSize))
	binary.BigEndian.PutUint32(data[8:12], uint32(len(records)))
	binary.BigEndian.PutUint32(data[12:16], crc32.ChecksumIEEE(data[:12]))
	checksum := crc32.ChecksumIEEE(data)
	data = binary.BigEndian.AppendUint32(data, checksum)
	data = append(data, batchFrameEndMagic...)
	return data, offsets, nil
}

// decodeBatchFrame only reports incomplete when the available bytes form a
// potentially valid prefix. Invalid complete headers and frames are errors.
func decodeBatchFrame(data []byte) ([]Record, []int, error) {
	if len(data) < batchFrameHeaderSize {
		return nil, nil, errIncompleteBatchFrame
	}
	if string(data[:4]) != batchFrameMagic || binary.BigEndian.Uint32(data[12:16]) != crc32.ChecksumIEEE(data[:12]) {
		return nil, nil, fmt.Errorf("invalid batch frame header")
	}
	size := binary.BigEndian.Uint32(data[4:8])
	count := binary.BigEndian.Uint32(data[8:12])
	if size < batchFrameHeaderSize+batchFrameFooterSize || size > maxBatchFrameBytes || count == 0 || count > maxBatchFrameOps {
		return nil, nil, fmt.Errorf("invalid batch frame size or count")
	}
	if uint64(size) > uint64(len(data)) {
		return nil, nil, errIncompleteBatchFrame
	}
	frame := data[:size]
	end := len(frame) - batchFrameFooterSize
	if string(frame[end+4:]) != batchFrameEndMagic || binary.BigEndian.Uint32(frame[end:end+4]) != crc32.ChecksumIEEE(frame[:end]) {
		return nil, nil, fmt.Errorf("invalid batch frame footer or checksum")
	}
	records := make([]Record, 0, count)
	offsets := make([]int, 0, count)
	for pos := batchFrameHeaderSize; pos < end; {
		if end-pos < 4 {
			return nil, nil, fmt.Errorf("invalid batch record prefix")
		}
		length := uint64(binary.BigEndian.Uint32(frame[pos:pos+4])) + 4
		if length > uint64(end-pos) {
			return nil, nil, fmt.Errorf("invalid batch record length")
		}
		record, err := decodeRecord(frame[pos : pos+int(length)])
		if err != nil {
			return nil, nil, fmt.Errorf("invalid batch record: %w", err)
		}
		offsets = append(offsets, pos)
		records = append(records, record)
		if len(records) > int(count) {
			return nil, nil, fmt.Errorf("batch record count mismatch")
		}
		pos += int(length)
	}
	if len(records) != int(count) {
		return nil, nil, fmt.Errorf("batch record count mismatch")
	}
	return records, offsets, nil
}
