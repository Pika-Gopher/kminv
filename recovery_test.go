package kminv

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenEmptyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if len(db.index) != 0 {
		t.Fatalf("index length = %d, want 0", len(db.index))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Size() != logHeaderSize {
		t.Fatalf("file size = %d, want %d", info.Size(), logHeaderSize)
	}
}

func TestOpenRecoversMultipleSetRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	records := []Record{
		{Op: OpSet, Key: []byte("one"), Value: []byte("1")},
		{Op: OpSet, Key: []byte("two"), Value: []byte("2")},
	}
	offsets := writeRecoveryRecords(t, path, records)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close()

	if got, _ := unpackIndexEntry(db.index["one"]); got != offsets[0] {
		t.Fatalf("index[one] offset = %d, want %d", got, offsets[0])
	}
	if got, _ := unpackIndexEntry(db.index["two"]); got != offsets[1] {
		t.Fatalf("index[two] offset = %d, want %d", got, offsets[1])
	}
}

func TestOpenRecoveryLatestSetWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	records := []Record{
		{Op: OpSet, Key: []byte("key"), Value: []byte("old")},
		{Op: OpSet, Key: []byte("key"), Value: []byte("new")},
	}
	offsets := writeRecoveryRecords(t, path, records)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close()

	if got, _ := unpackIndexEntry(db.index["key"]); got != offsets[1] {
		t.Fatalf("index[key] offset = %d, want latest offset %d", got, offsets[1])
	}
}

func TestOpenRecoveryDeleteRemovesKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	writeRecoveryRecords(t, path, []Record{
		{Op: OpSet, Key: []byte("key"), Value: []byte("value")},
		{Op: OpDelete, Key: []byte("key")},
	})

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close()

	if _, ok := db.index["key"]; ok {
		t.Fatal("deleted key is present in index")
	}
}

func TestOpenRecoveryTruncatesIncompleteLengthPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	offsets := writeRecoveryRecords(t, path, []Record{{Op: OpSet, Key: []byte("key"), Value: []byte("value")}})
	appendRecoveryBytes(t, path, []byte{0x00, 0x00, 0x00})

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	assertFileSize(t, path, offsets[0]+int64(len(record)))
	assertRecoveryRecordReadable(t, path, offsets[0], record)
}

func TestOpenRecoveryTruncatesIncompleteRecordPayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	offsets := writeRecoveryRecords(t, path, []Record{{Op: OpSet, Key: []byte("key"), Value: []byte("value")}})

	tail := make([]byte, 4+5)
	binary.BigEndian.PutUint32(tail[:4], 13)
	copy(tail[4:], []byte{0x01, 0x00, 0x00, 0x00, 0x00})
	appendRecoveryBytes(t, path, tail)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	assertFileSize(t, path, offsets[0]+int64(len(record)))
	assertRecoveryRecordReadable(t, path, offsets[0], record)
}

func TestOpenRejectsInvalidChecksumDuringRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	record[4] ^= 0xff
	createRecoveryLog(t, path)
	appendRecoveryBytes(t, path, record)

	if db, err := Open(path); err == nil {
		_ = db.Close()
		t.Fatal("Open() error = nil, want checksum error")
	}
}

func TestOpenRejectsInvalidOperationDuringRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	record[8] = 0xff
	binary.BigEndian.PutUint32(record[4:8], crc32.ChecksumIEEE(record[8:]))
	createRecoveryLog(t, path)
	appendRecoveryBytes(t, path, record)

	if db, err := Open(path); err == nil {
		_ = db.Close()
		t.Fatal("Open() error = nil, want invalid operation error")
	}
}

func TestOpenRejectsImpossibleRecordLengthDuringRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := make([]byte, 4)
	binary.BigEndian.PutUint32(record, 12)
	createRecoveryLog(t, path)
	appendRecoveryBytes(t, path, record)

	if db, err := Open(path); err == nil {
		_ = db.Close()
		t.Fatal("Open() error = nil, want invalid length error")
	}
}

func TestOpenDoesNotSkipCompleteCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	record := encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	record[4] ^= 0xff
	createRecoveryLog(t, path)
	appendRecoveryBytes(t, path, record)
	appendRecoveryBytes(t, path, encodedRecoveryRecord(t, Record{Op: OpSet, Key: []byte("other"), Value: []byte("value")}))

	if db, err := Open(path); err == nil {
		_ = db.Close()
		t.Fatal("Open() error = nil, want corruption error")
	}
}

func writeRecoveryRecords(t *testing.T, path string, records []Record) []int64 {
	t.Helper()

	log, err := openLog(path)
	if err != nil {
		t.Fatalf("openLog() error = %v", err)
	}
	defer log.close()

	offsets := make([]int64, 0, len(records))
	for _, record := range records {
		data := encodedRecoveryRecord(t, record)
		offset, err := log.appendRecord(data)
		if err != nil {
			t.Fatalf("appendRecord() error = %v", err)
		}
		offsets = append(offsets, offset)
	}
	return offsets
}

func encodedRecoveryRecord(t *testing.T, record Record) []byte {
	t.Helper()
	data, err := encodeRecord(record)
	if err != nil {
		t.Fatalf("encodeRecord() error = %v", err)
	}
	return data
}

func createRecoveryLog(t *testing.T, path string) {
	t.Helper()

	log, err := openLog(path)
	if err != nil {
		t.Fatalf("openLog() error = %v", err)
	}
	if err := log.close(); err != nil {
		t.Fatalf("close() error = %v", err)
	}
}

func appendRecoveryBytes(t *testing.T, path string, data []byte) {
	t.Helper()

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		t.Fatalf("Write() error = %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func assertFileSize(t *testing.T, path string, want int64) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Size() != want {
		t.Fatalf("file size = %d, want %d", info.Size(), want)
	}
}

func assertRecoveryRecordReadable(t *testing.T, path string, offset int64, want []byte) {
	t.Helper()

	log, err := openLog(path)
	if err != nil {
		t.Fatalf("openLog() error = %v", err)
	}
	defer log.close()

	got, err := log.readRecord(offset)
	if err != nil {
		t.Fatalf("readRecord() error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("record = %v, want %v", got, want)
	}
}

// Exercise batch recovery against torn and corrupt on-disk frames.
func TestBatchRecoveryTornTail(t *testing.T) {
	complete, _, err := encodeBatchFrame([]Record{{Op: OpSet, Key: []byte("stable"), Value: []byte("yes")}})
	if err != nil {
		t.Fatal(err)
	}
	pending, _, err := encodeBatchFrame([]Record{{Op: OpSet, Key: []byte("a"), Value: []byte("one")}, {Op: OpSet, Key: []byte("b"), Value: []byte("two")}})
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(pending); cut++ {
		path := filepath.Join(t.TempDir(), "db")
		log, err := openLog(path)
		if err != nil {
			t.Fatal(err)
		}
		payload := append(append([]byte(nil), complete...), pending[:cut]...)
		if _, err := log.file.WriteAt(payload, logHeaderSize); err != nil {
			t.Fatal(err)
		}
		db := &DB{log: log, index: make(map[string]uint64)}
		if err := db.recover(); err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		if len(db.index) != 1 {
			t.Fatalf("cut %d: partial batch visible", cut)
		}
		entry, ok := db.index["stable"]
		if !ok {
			t.Fatalf("cut %d: stable record missing", cut)
		}
		off, size := unpackIndexEntry(entry)
		data, err := log.readRecordAt(off, size)
		if err != nil {
			t.Fatal(err)
		}
		record, err := decodeRecord(data)
		if err != nil || string(record.Value) != "yes" {
			t.Fatalf("cut %d: %v, %v", cut, record, err)
		}
		stat, err := log.file.Stat()
		if err != nil || stat.Size() != int64(logHeaderSize+len(complete)) {
			t.Fatalf("cut %d: file size %v, %v", cut, stat, err)
		}
		if err := log.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBatchRecoveryRejectsCompleteCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	log, err := openLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	frame, _, err := encodeBatchFrame([]Record{{Op: OpSet, Key: []byte("a"), Value: []byte("v")}})
	if err != nil {
		t.Fatal(err)
	}
	frame[len(frame)-1] ^= 1
	if _, err := log.file.WriteAt(frame, logHeaderSize); err != nil {
		t.Fatal(err)
	}
	db := &DB{log: log, index: make(map[string]uint64)}
	if err := db.recover(); err == nil {
		t.Fatal("expected corruption error")
	}
	stat, err := log.file.Stat()
	if err != nil || stat.Size() != int64(logHeaderSize+len(frame)) {
		t.Fatalf("corrupt data changed: %v, %v", stat, err)
	}
}
