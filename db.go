package kminv

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const recoveryBufSize = 128 * 1024

var (
	// ErrWriteOutcomeUnknown marks a write whose durable outcome could not be
	// confirmed. Close and reopen the database and inspect state before retrying.
	// A process crash or lost response can also leave an outcome unknown without
	// the caller receiving this error.
	ErrWriteOutcomeUnknown = errors.New("write outcome unknown")
	// ErrDatabaseFailed marks an operation rejected because this instance is in
	// a terminal failed state. The rejected operation itself was not applied.
	ErrDatabaseFailed = errors.New("database has failed")
)

type DB struct {
	fs    storageFS
	log   *logFile
	lock  *fileLock
	index map[string]uint64

	fileSize  int64
	liveBytes int64

	recoveryDuration       time.Duration
	recoveryRecordsScanned int64
	recoveryBytesTruncated int64

	compactionsCompleted   int64
	lastCompactionDuration time.Duration
	lastBytesBeforeCompact int64
	lastBytesAfterCompact  int64

	gets                 atomic.Int64
	heat                 heatSketch
	sets                 int64
	deletes              int64
	lastMutationUnixNano atomic.Int64
	autoCancel           context.CancelFunc
	autoWG               sync.WaitGroup

	commitMu      sync.Mutex
	commitCond    *sync.Cond
	commitQueue   []*commitRequest
	commitBytes   int
	commitOps     int
	commitActive  bool
	commitClosing bool
	commitDone    chan struct{}

	mu         sync.RWMutex
	compacting chan struct{}
	closed     bool
	failed     error

	syncLog     func() error
	truncateLog func(int64) error
	closeLog    func() error
	releaseLock func() error
}

func Open(path string, opts ...Option) (*DB, error) {
	var o options
	for _, opt := range opts {
		if opt == nil {
			return nil, fmt.Errorf("nil database option")
		}
		opt(&o)
	}
	if o.auto != nil {
		if err := o.auto.validate(); err != nil {
			return nil, err
		}
	}
	db, err := openWithFS(osStorageFS{}, path)
	if err != nil {
		return nil, err
	}
	if o.auto != nil {
		ctx, cancel := context.WithCancel(context.Background())
		db.autoCancel = cancel
		db.autoWG.Add(1)
		go db.runAutoCompact(ctx, *o.auto)
	}
	return db, nil
}

func openWithFS(fs storageFS, path string) (*DB, error) {
	lock, err := acquireFileLock(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	if err := fs.Remove(path + ".compact"); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = lock.release()
		return nil, fmt.Errorf("open database: remove orphan compact file: %w", err)
	}

	if err := fs.Remove(path + ".upgrade"); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = lock.release()
		return nil, fmt.Errorf("open database: remove orphan upgrade file: %w", err)
	}

	log, err := openLogWithFS(fs, path)
	if err != nil {
		_ = lock.release()
		return nil, fmt.Errorf("open database: %w", err)
	}

	db := &DB{
		fs:          fs,
		lock:        lock,
		index:       make(map[string]uint64),
		releaseLock: lock.release,
	}
	db.setLog(log)
	db.commitCond = sync.NewCond(&db.commitMu)
	db.lastMutationUnixNano.Store(time.Now().UnixNano())
	if err := db.recover(); err != nil {
		_ = log.close()
		_ = lock.release()
		return nil, fmt.Errorf("recover database: %w", err)
	}
	if db.log.version == legacyLogVersion {
		if err := db.upgradeLog(); err != nil {
			_ = db.log.close()
			_ = lock.release()
			return nil, fmt.Errorf("upgrade database: %w", err)
		}
	}
	return db, nil
}

// upgradeLog copies a fully recovered v1 log into a separate v2 file. Record
// offsets remain unchanged; publication reuses compaction's OS-specific path.
func (db *DB) upgradeLog() error {
	path := db.log.path + ".upgrade"
	file, err := db.fs.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create upgrade file: %w", err)
	}
	cleanup := func() { _ = file.Close(); _ = db.fs.Remove(path) }
	header := make([]byte, logHeaderSize)
	copy(header, logMagic)
	binary.BigEndian.PutUint32(header[8:], logVersion)
	if n, err := file.WriteAt(header, 0); err != nil || n != len(header) {
		cleanup()
		if err == nil {
			err = io.ErrShortWrite
		}
		return fmt.Errorf("write upgrade header: %w", err)
	}
	writer := &offsetWriter{file: file, offset: logHeaderSize}
	if _, err := io.Copy(writer, io.NewSectionReader(db.log.file, logHeaderSize, db.fileSize-logHeaderSize)); err != nil {
		cleanup()
		return fmt.Errorf("copy upgrade records: %w", err)
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync upgrade file: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = db.fs.Remove(path)
		return fmt.Errorf("close upgrade file: %w", err)
	}
	if err := db.publishCompactedLog(path); err != nil {
		_ = db.fs.Remove(path)
		return fmt.Errorf("publish upgrade: %w", err)
	}
	return nil
}

func (db *DB) setLog(log *logFile) {
	db.log = log
	db.syncLog = log.sync
	db.truncateLog = log.truncate
	db.closeLog = log.close
}

func (db *DB) Close() error {
	db.commitMu.Lock()
	db.commitClosing = true
	db.commitCond.Broadcast()
	commitDone := db.commitDone
	db.commitMu.Unlock()
	if commitDone != nil {
		<-commitDone
	}
	if db.autoCancel != nil {
		db.autoCancel()
		db.autoWG.Wait()
	}
	db.mu.Lock()
	for db.compacting != nil {
		done := db.compacting
		db.mu.Unlock()
		<-done
		db.mu.Lock()
	}
	defer db.mu.Unlock()

	if db.closed {
		return nil
	}
	db.closed = true
	closeErr := db.closeLog()
	var unlockErr error
	if db.releaseLock != nil {
		unlockErr = db.releaseLock()
	}
	return errors.Join(closeErr, unlockErr)
}

func (db *DB) Get(key []byte) ([]byte, bool, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	if db.closed {
		return nil, false, fmt.Errorf("database is closed")
	}
	if db.failed != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrDatabaseFailed, db.failed)
	}

	entry, ok := db.index[string(key)]
	if !ok {
		db.recordGet(nil, false)
		return nil, false, nil
	}
	offset, size := unpackIndexEntry(entry)

	data, err := db.log.readRecordAt(offset, size)
	if err != nil {
		return nil, false, fmt.Errorf("read record for key at offset %d: %w", offset, err)
	}
	record, err := decodeRecord(data)
	if err != nil {
		return nil, false, fmt.Errorf("decode record for key at offset %d: %w", offset, err)
	}
	if record.Op != OpSet {
		return nil, false, fmt.Errorf("indexed record at offset %d is not a SET record", offset)
	}
	if string(record.Key) != string(key) {
		return nil, false, fmt.Errorf("indexed record at offset %d has a different key", offset)
	}

	db.recordGet(key, true)
	return record.Value, true, nil
}

func (db *DB) Set(key, value []byte) error {
	record := Record{Op: OpSet, Key: key, Value: value}
	return db.submitSingle(record)
}

// Delete is idempotent: deleting an absent key succeeds without appending.
func (db *DB) Delete(key []byte) error {
	return db.submitSingle(Record{Op: OpDelete, Key: key})
}

func (db *DB) deadBytes() int64 {
	payload := db.fileSize - logHeaderSize
	if payload <= db.liveBytes {
		return 0
	}
	return payload - db.liveBytes
}

func (db *DB) rollbackMutation(previousEnd int64, operationErr error) error {
	if err := db.truncateLog(previousEnd); err != nil {
		db.failed = errors.Join(operationErr, fmt.Errorf("rollback failed: %w", err))
		return errors.Join(ErrWriteOutcomeUnknown, db.failed)
	}
	if err := db.syncLog(); err != nil {
		db.failed = errors.Join(operationErr, fmt.Errorf("rollback sync failed: %w", err))
		return errors.Join(ErrWriteOutcomeUnknown, db.failed)
	}
	db.fileSize = previousEnd
	return operationErr
}

func (db *DB) recover() error {
	start := time.Now()

	info, err := db.log.file.Stat()
	if err != nil {
		return fmt.Errorf("stat log for recovery: %w", err)
	}
	end := info.Size()
	offset := int64(logHeaderSize)

	var recordsScanned int64
	var bytesTruncated int64

	sr := io.NewSectionReader(db.log.file, logHeaderSize, end-logHeaderSize)
	br := bufio.NewReaderSize(sr, recoveryBufSize)

	var lengthPrefix [4]byte
	var recordBuf []byte

	for offset < end {
		remaining := end - offset
		if remaining < 4 {
			if err := db.recoverTail(offset); err != nil {
				return err
			}
			bytesTruncated = end - offset
			break
		}

		if _, err := io.ReadFull(br, lengthPrefix[:]); err != nil {
			return fmt.Errorf("read record length at offset %d: %w", offset, err)
		}

		if db.log.version == logVersion && string(lengthPrefix[:]) == batchFrameMagic {
			if remaining < batchFrameHeaderSize {
				if err := db.recoverTail(offset); err != nil {
					return err
				}
				bytesTruncated = remaining
				break
			}
			header := make([]byte, batchFrameHeaderSize)
			copy(header, lengthPrefix[:])
			if _, err := io.ReadFull(br, header[4:]); err != nil {
				return fmt.Errorf("read batch header: %w", err)
			}
			_, _, err := decodeBatchFrame(header)
			if !errors.Is(err, errIncompleteBatchFrame) {
				return fmt.Errorf("invalid batch header at %d: %w", offset, err)
			}
			frameSize := int64(binary.BigEndian.Uint32(header[4:8]))
			if frameSize > remaining {
				if err := db.recoverTail(offset); err != nil {
					return err
				}
				bytesTruncated = remaining
				break
			}
			frame := make([]byte, int(frameSize))
			copy(frame, header)
			if _, err := io.ReadFull(br, frame[batchFrameHeaderSize:]); err != nil {
				return fmt.Errorf("read batch frame: %w", err)
			}
			records, offsets, err := decodeBatchFrame(frame)
			if err != nil {
				return fmt.Errorf("decode batch frame at %d: %w", offset, err)
			}
			if err := db.applyBatchRecords(records, offsets, offset); err != nil {
				return err
			}
			recordsScanned += int64(len(records))
			offset += frameSize
			continue
		}

		recordLength := binary.BigEndian.Uint32(lengthPrefix[:])
		if recordLength < 13 || recordLength > maxRecordLength {
			return fmt.Errorf("invalid record length %d at offset %d", recordLength, offset)
		}

		physicalSize := int64(recordLength) + 4
		if physicalSize > remaining {
			if err := db.recoverTail(offset); err != nil {
				return err
			}
			bytesTruncated = end - offset
			break
		}

		if cap(recordBuf) < int(physicalSize) {
			recordBuf = make([]byte, physicalSize)
		} else {
			recordBuf = recordBuf[:physicalSize]
		}
		copy(recordBuf[:4], lengthPrefix[:])
		if _, err := io.ReadFull(br, recordBuf[4:]); err != nil {
			return fmt.Errorf("read record at offset %d: %w", offset, err)
		}

		record, err := decodeRecord(recordBuf)
		if err != nil {
			return fmt.Errorf("decode record at offset %d: %w", offset, err)
		}

		recordsScanned++
		k := string(record.Key)
		switch record.Op {
		case OpSet:
			entry, err := packIndexEntry(offset, uint32(physicalSize))
			if err != nil {
				return fmt.Errorf("pack index entry at offset %d: %w", offset, err)
			}
			if oldEntry, exists := db.index[k]; exists {
				_, oldSize := unpackIndexEntry(oldEntry)
				db.liveBytes -= int64(oldSize)
			}
			db.index[k] = entry
			db.liveBytes += physicalSize
		case OpDelete:
			if oldEntry, exists := db.index[k]; exists {
				_, oldSize := unpackIndexEntry(oldEntry)
				db.liveBytes -= int64(oldSize)
				delete(db.index, k)
			}
		}

		offset += physicalSize
	}

	db.fileSize = offset
	db.recoveryDuration = time.Since(start)
	db.recoveryRecordsScanned = recordsScanned
	db.recoveryBytesTruncated = bytesTruncated
	return nil
}

func (db *DB) recoverTail(offset int64) error {
	if err := db.log.truncate(offset); err != nil {
		return fmt.Errorf("truncate recoverable log tail at offset %d: %w", offset, err)
	}
	if err := db.log.sync(); err != nil {
		return fmt.Errorf("sync recovered log tail at offset %d: %w", offset, err)
	}
	return nil
}

// applyBatchRecords publishes a fully validated frame in record order.
// The caller holds db.mu or is performing single-threaded recovery.
func (db *DB) applyBatchRecords(records []Record, offsets []int, frameOffset int64) error {
	var singleEntry [1]uint64
	entries := singleEntry[:]
	if len(records) > 1 {
		entries = make([]uint64, len(records))
	}
	for i, record := range records {
		if record.Op == OpSet {
			entry, err := packIndexEntry(frameOffset+int64(offsets[i]), uint32(17+len(record.Key)+len(record.Value)))
			if err != nil {
				return fmt.Errorf("batch index entry: %w", err)
			}
			entries[i] = entry
		}
	}
	for i, record := range records {
		key := string(record.Key)
		if old, exists := db.index[key]; exists {
			_, size := unpackIndexEntry(old)
			db.liveBytes -= int64(size)
			delete(db.index, key)
		}
		if record.Op == OpSet {
			db.index[key] = entries[i]
			_, size := unpackIndexEntry(entries[i])
			db.liveBytes += int64(size)
		}
	}
	return nil
}
