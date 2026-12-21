package kminv

import (
	"errors"
	"fmt"
	"time"
)

// WriteBatch collects ordered mutations for an atomic database write. It is
// not safe for concurrent use. Set and Delete copy their inputs so callers may
// reuse their buffers after adding an operation.
type WriteBatch struct {
	operations []Record
}

// NewWriteBatch returns an empty batch.
func NewWriteBatch() *WriteBatch { return &WriteBatch{} }

// Set appends a set operation. Validation happens when the batch is written.
func (b *WriteBatch) Set(key, value []byte) {
	b.operations = append(b.operations, Record{
		Op: OpSet, Key: append([]byte(nil), key...), Value: append([]byte(nil), value...),
	})
}

// Delete appends a delete operation.
func (b *WriteBatch) Delete(key []byte) {
	b.operations = append(b.operations, Record{Op: OpDelete, Key: append([]byte(nil), key...)})
}

// Reset discards the batch's operations so it can be reused.
func (b *WriteBatch) Reset() {
	clear(b.operations)
	b.operations = b.operations[:0]
}

// Write atomically applies the batch after its frame is synchronized.
func (db *DB) Write(batch *WriteBatch) error {
	if batch == nil {
		return fmt.Errorf("nil write batch")
	}
	if len(batch.operations) == 0 {
		return db.submitEmpty()
	}
	size, err := batchFrameSize(batch.operations)
	if err != nil {
		return fmt.Errorf("encode batch: %w", err)
	}
	if err := db.reserveCommit(size, len(batch.operations)); err != nil {
		return err
	}
	frame, offsets, err := encodeBatchFrame(batch.operations)
	if err != nil {
		db.releaseCommit(size, len(batch.operations))
		return fmt.Errorf("encode batch: %w", err)
	}
	records := append([]Record(nil), batch.operations...)
	return db.submitCommit(&commitRequest{data: frame, records: records, offsets: offsets, result: make(chan error, 1)})
}

const (
	maxQueuedCommitBytes = 64 << 20
	maxQueuedCommitOps   = 65536
	maxCohortCommitOps   = 65536
)

type commitRequest struct {
	data         []byte
	records      []Record
	offsets      []int
	singleDelete bool
	result       chan error
}

func (db *DB) submitEmpty() error {
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return fmt.Errorf("database is closed")
	}
	if db.failed != nil {
		return fmt.Errorf("%w: %w", ErrDatabaseFailed, db.failed)
	}
	return nil
}

func (db *DB) submitSingle(record Record) error {
	if err := validateRecord(record); err != nil {
		return fmt.Errorf("encode mutation: %w", err)
	}
	size := 17 + len(record.Key) + len(record.Value)
	if err := db.reserveCommit(size, 1); err != nil {
		return err
	}
	record.Key = append([]byte(nil), record.Key...)
	record.Value = append([]byte(nil), record.Value...)
	data, err := encodeRecord(record)
	if err != nil {
		db.releaseCommit(size, 1)
		return fmt.Errorf("encode mutation: %w", err)
	}
	return db.submitCommit(&commitRequest{data: data, records: []Record{record}, offsets: []int{0}, singleDelete: record.Op == OpDelete, result: make(chan error, 1)})
}

// Reserve encoded bytes and operations before allocating queue-owned buffers.
// Active cohorts are separate from the bounded queue and reservations.
func (db *DB) reserveCommit(bytes, ops int) error {
	db.commitMu.Lock()
	defer db.commitMu.Unlock()
	for !db.commitClosing && (db.commitBytes+bytes > maxQueuedCommitBytes || db.commitOps+ops > maxQueuedCommitOps) {
		db.commitCond.Wait()
	}
	if db.commitClosing {
		return fmt.Errorf("database is closed")
	}
	db.commitBytes += bytes
	db.commitOps += ops
	return nil
}

func (db *DB) releaseCommit(bytes, ops int) {
	db.commitMu.Lock()
	db.commitBytes -= bytes
	db.commitOps -= ops
	db.commitCond.Broadcast()
	db.commitMu.Unlock()
}

// submitCommit takes ownership of an existing matching capacity reservation.
func (db *DB) submitCommit(req *commitRequest) error {
	db.commitMu.Lock()
	if db.commitClosing {
		db.commitBytes -= len(req.data)
		db.commitOps -= len(req.records)
		db.commitCond.Broadcast()
		db.commitMu.Unlock()
		return fmt.Errorf("database is closed")
	}
	db.commitQueue = append(db.commitQueue, req)
	if !db.commitActive {
		db.commitActive = true
		db.commitDone = make(chan struct{})
		go db.runCommitQueue(db.commitDone)
	}
	db.commitMu.Unlock()
	return <-req.result
}

func (db *DB) runCommitQueue(done chan struct{}) {
	for {
		db.commitMu.Lock()
		if len(db.commitQueue) == 0 {
			db.commitActive = false
			close(done)
			db.commitCond.Broadcast()
			db.commitMu.Unlock()
			return
		}
		count, bytes, ops := 0, 0, 0
		for count < len(db.commitQueue) {
			n := len(db.commitQueue[count].data)
			if count > 0 && (bytes+n > maxBatchFrameBytes || ops+len(db.commitQueue[count].records) > maxCohortCommitOps) {
				break
			}
			bytes += n
			ops += len(db.commitQueue[count].records)
			count++
		}
		cohort := append([]*commitRequest(nil), db.commitQueue[:count]...)
		copy(db.commitQueue, db.commitQueue[count:])
		clear(db.commitQueue[len(db.commitQueue)-count:])
		db.commitQueue = db.commitQueue[:len(db.commitQueue)-count]
		db.commitBytes -= bytes
		db.commitOps -= ops
		db.commitCond.Broadcast()
		db.commitMu.Unlock()
		err := db.commitCohort(cohort)
		for _, req := range cohort {
			req.result <- err
		}
	}
}

func (db *DB) commitCohort(cohort []*commitRequest) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return fmt.Errorf("database is closed")
	}
	if db.failed != nil {
		return fmt.Errorf("%w: %w", ErrDatabaseFailed, db.failed)
	}
	info, err := db.log.file.Stat()
	if err != nil {
		return fmt.Errorf("stat log before commit: %w", err)
	}
	previousEnd := info.Size()
	var data []byte
	var oneStart [1]int64
	var oneSkipped [1]bool
	starts := oneStart[:]
	skipped := oneSkipped[:]
	var overlay map[string]bool
	if len(cohort) > 1 {
		starts = make([]int64, len(cohort))
		skipped = make([]bool, len(cohort))
		overlay = make(map[string]bool)
	}
	for i, req := range cohort {
		starts[i] = previousEnd + int64(len(data))
		if req.singleDelete {
			key := string(req.records[0].Key)
			exists, known := overlay[key]
			if !known {
				_, exists = db.index[key]
			}
			if !exists {
				skipped[i] = true
				continue
			}
		}
		for j, record := range req.records {
			if record.Op == OpSet {
				if _, err := packIndexEntry(starts[i]+int64(req.offsets[j]), uint32(17+len(record.Key)+len(record.Value))); err != nil {
					return fmt.Errorf("commit index entry: %w", err)
				}
			}
			if overlay != nil {
				overlay[string(record.Key)] = record.Op == OpSet
			}
		}
		if len(cohort) == 1 {
			data = req.data
		} else {
			data = append(data, req.data...)
		}
	}
	if len(data) > 0 {
		offset, err := db.log.appendRecord(data)
		if err != nil {
			return db.rollbackMutation(previousEnd, fmt.Errorf("append commit: %w", err))
		}
		if offset != previousEnd {
			return db.rollbackMutation(previousEnd, fmt.Errorf("unexpected commit offset %d", offset))
		}
		if err := db.syncLog(); err != nil {
			return db.rollbackMutation(previousEnd, fmt.Errorf("sync commit: %w", err))
		}
		for i, req := range cohort {
			if skipped[i] {
				continue
			}
			if err := db.applyBatchRecords(req.records, req.offsets, starts[i]); err != nil {
				db.failed = err
				return errors.Join(ErrWriteOutcomeUnknown, err)
			}
		}
		db.fileSize = previousEnd + int64(len(data))
		db.lastMutationUnixNano.Store(time.Now().UnixNano())
	}
	for _, req := range cohort {
		for _, record := range req.records {
			if record.Op == OpSet {
				db.sets++
			} else {
				db.deletes++
			}
		}
	}
	return nil
}
