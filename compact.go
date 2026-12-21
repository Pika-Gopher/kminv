package kminv

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const compactBufSize = 128 * 1024
const defaultCompactBytesPerSecond int64 = 50 * 1024 * 1024

var errCompactionRunning = errors.New("compaction already running")

type offsetWriter struct {
	file   storageFile
	offset int64
}

func (w *offsetWriter) Write(p []byte) (int, error) {
	n, err := w.file.WriteAt(p, w.offset)
	w.offset += int64(n)
	if err == nil && n != len(p) {
		return n, io.ErrShortWrite
	}
	return n, err
}

// Compact rewrites the authoritative log to contain only live records and
// atomically replaces the active log file.
func (db *DB) Compact() error {
	return db.compact(defaultCompactBytesPerSecond)
}

// compact limits pre-copy throughput; zero disables the limit.
func (db *DB) compact(maxBytesPerSecond int64) error {
	return db.compactContext(context.Background(), maxBytesPerSecond)
}

func (db *DB) compactContext(ctx context.Context, maxBytesPerSecond int64) error {
	db.mu.Lock()

	if db.closed {
		db.mu.Unlock()
		return fmt.Errorf("database is closed")
	}
	if db.failed != nil {
		err := db.failed
		db.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrDatabaseFailed, err)
	}
	if db.compacting != nil {
		db.mu.Unlock()
		return errCompactionRunning
	}
	db.compacting = make(chan struct{})
	defer func() {
		db.mu.Lock()
		close(db.compacting)
		db.compacting = nil
		db.mu.Unlock()
	}()

	start := time.Now()
	bytesBefore := db.fileSize
	cutoff := db.fileSize
	source := db.log
	compactPath := db.log.path + ".compact"
	type compactEntry struct {
		key   string
		entry uint64
		heat  uint32
	}
	entries := make([]compactEntry, 0, len(db.index))
	for key, entry := range db.index {
		entries = append(entries, compactEntry{key: key, entry: entry})
	}
	db.mu.Unlock()
	for i := range entries {
		entries[i].heat = db.heat.estimate([]byte(entries[i].key))
	}

	compactFile, err := db.fs.OpenFile(compactPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("compact create temp log %q: %w", compactPath, err)
	}

	cleanupTemp := func() {
		_ = compactFile.Close()
		_ = db.fs.Remove(compactPath)
	}

	bw := bufio.NewWriterSize(&offsetWriter{file: compactFile}, compactBufSize)

	var header [logHeaderSize]byte
	copy(header[:8], logMagic)
	binary.BigEndian.PutUint32(header[8:], logVersion)
	if _, err := bw.Write(header[:]); err != nil {
		cleanupTemp()
		return fmt.Errorf("compact write header: %w", err)
	}

	newIndex := make(map[string]uint64, len(entries))
	writeOffset := int64(logHeaderSize)
	var newLiveBytes int64

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].heat != entries[j].heat {
			return entries[i].heat > entries[j].heat
		}
		return entries[i].key < entries[j].key
	})
	copyStart := time.Now()
	var copied int64
	for _, item := range entries {
		if err := ctx.Err(); err != nil {
			cleanupTemp()
			return err
		}
		key, entry := item.key, item.entry
		offset, size := unpackIndexEntry(entry)
		if maxBytesPerSecond > 0 {
			copied += int64(size)
			target := time.Duration(float64(copied) / float64(maxBytesPerSecond) * float64(time.Second))
			if delay := target - time.Since(copyStart); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					cleanupTemp()
					return ctx.Err()
				}
			}
		}
		data, err := source.readRecordAt(offset, size)
		if err != nil {
			cleanupTemp()
			return fmt.Errorf("compact read record at offset %d: %w", offset, err)
		}
		record, err := decodeRecord(data)
		if err != nil {
			cleanupTemp()
			return fmt.Errorf("compact decode record at offset %d: %w", offset, err)
		}
		if record.Op != OpSet {
			cleanupTemp()
			return fmt.Errorf("compact indexed record at offset %d is not a SET record", offset)
		}
		if string(record.Key) != key {
			cleanupTemp()
			return fmt.Errorf("compact indexed record at offset %d has a different key", offset)
		}

		newEntry, err := packIndexEntry(writeOffset, size)
		if err != nil {
			cleanupTemp()
			return fmt.Errorf("compact pack index entry: %w", err)
		}
		if _, err := bw.Write(data); err != nil {
			cleanupTemp()
			return fmt.Errorf("compact write record: %w", err)
		}

		newIndex[key] = newEntry
		newLiveBytes += int64(size)
		writeOffset += int64(size)
	}

	// Push the snapshot to storage before taking the exclusive lock. The final
	// sync below remains necessary for delta records appended during the copy.
	if err := bw.Flush(); err != nil {
		cleanupTemp()
		return fmt.Errorf("compact flush snapshot: %w", err)
	}
	if err := compactFile.Sync(); err != nil {
		cleanupTemp()
		return fmt.Errorf("compact sync snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		cleanupTemp()
		return err
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	if db.failed != nil {
		cleanupTemp()
		return fmt.Errorf("%w: %w", ErrDatabaseFailed, db.failed)
	}
	// Replay all committed mutations appended since the snapshot.
	for offset := cutoff; offset < db.fileSize; {
		var prefix [4]byte
		if _, err := source.file.ReadAt(prefix[:], offset); err != nil {
			cleanupTemp()
			return fmt.Errorf("compact read delta length: %w", err)
		}
		if string(prefix[:]) == batchFrameMagic {
			if db.fileSize-offset < batchFrameHeaderSize {
				cleanupTemp()
				return fmt.Errorf("compact truncated batch header at %d", offset)
			}
			header := make([]byte, batchFrameHeaderSize)
			if _, err := source.file.ReadAt(header, offset); err != nil {
				cleanupTemp()
				return fmt.Errorf("compact read batch header: %w", err)
			}
			_, _, err := decodeBatchFrame(header)
			if !errors.Is(err, errIncompleteBatchFrame) {
				cleanupTemp()
				return fmt.Errorf("compact invalid batch header at %d: %w", offset, err)
			}
			frameSize := int64(binary.BigEndian.Uint32(header[4:8]))
			if frameSize > db.fileSize-offset {
				cleanupTemp()
				return fmt.Errorf("compact truncated batch at %d", offset)
			}
			frame := make([]byte, int(frameSize))
			if _, err := source.file.ReadAt(frame, offset); err != nil {
				cleanupTemp()
				return fmt.Errorf("compact read batch: %w", err)
			}
			records, offsets, err := decodeBatchFrame(frame)
			if err != nil {
				cleanupTemp()
				return fmt.Errorf("compact decode batch: %w", err)
			}
			for i, record := range records {
				key := string(record.Key)
				if old, ok := newIndex[key]; ok {
					_, size := unpackIndexEntry(old)
					newLiveBytes -= int64(size)
					delete(newIndex, key)
				}
				if record.Op == OpSet {
					size := uint32(17 + len(record.Key) + len(record.Value))
					entry, err := packIndexEntry(writeOffset+int64(offsets[i]), size)
					if err != nil {
						cleanupTemp()
						return fmt.Errorf("compact pack batch entry: %w", err)
					}
					newIndex[key] = entry
					newLiveBytes += int64(size)
				}
			}
			if _, err := bw.Write(frame); err != nil {
				cleanupTemp()
				return fmt.Errorf("compact write batch: %w", err)
			}
			writeOffset += frameSize
			offset += frameSize
			continue
		}
		length := binary.BigEndian.Uint32(prefix[:])
		if length < 13 || length > maxRecordLength || int64(length)+4 > db.fileSize-offset {
			cleanupTemp()
			return fmt.Errorf("compact invalid delta record at offset %d", offset)
		}
		size := length + 4
		data, err := source.readRecordAt(offset, size)
		if err != nil {
			cleanupTemp()
			return fmt.Errorf("compact read delta: %w", err)
		}
		record, err := decodeRecord(data)
		if err != nil {
			cleanupTemp()
			return fmt.Errorf("compact decode delta: %w", err)
		}
		key := string(record.Key)
		if old, ok := newIndex[key]; ok {
			_, oldSize := unpackIndexEntry(old)
			newLiveBytes -= int64(oldSize)
			delete(newIndex, key)
		}
		if record.Op == OpSet {
			entry, err := packIndexEntry(writeOffset, size)
			if err != nil {
				cleanupTemp()
				return fmt.Errorf("compact pack delta: %w", err)
			}
			newIndex[key] = entry
			newLiveBytes += int64(size)
		}
		if _, err := bw.Write(data); err != nil {
			cleanupTemp()
			return fmt.Errorf("compact write delta: %w", err)
		}
		writeOffset += int64(size)
		offset += int64(size)
	}
	bytesBefore = db.fileSize
	if err := bw.Flush(); err != nil {
		cleanupTemp()
		return fmt.Errorf("compact flush temp log: %w", err)
	}
	if err := compactFile.Sync(); err != nil {
		cleanupTemp()
		return fmt.Errorf("compact sync temp log: %w", err)
	}
	if err := compactFile.Close(); err != nil {
		_ = db.fs.Remove(compactPath)
		return fmt.Errorf("compact close temp log: %w", err)
	}

	if err := db.publishCompactedLog(compactPath); err != nil {
		return err
	}

	db.index = newIndex
	db.liveBytes = newLiveBytes
	db.fileSize = writeOffset
	db.compactionsCompleted++
	db.lastCompactionDuration = time.Since(start)
	db.lastBytesBeforeCompact = bytesBefore
	db.lastBytesAfterCompact = writeOffset
	return nil
}

func (db *DB) publishCompactedLog(compactPath string) error {
	logPath := db.log.path
	dir := filepath.Dir(logPath)

	if db.fs.NeedsCloseBeforeRename() {
		if err := db.closeLog(); err != nil {
			db.failed = fmt.Errorf("compact close active log before replace: %w", err)
			return db.failed
		}
		if err := db.fs.Rename(compactPath, logPath); err != nil {
			db.failed = fmt.Errorf("compact replace log: %w", err)
			return db.failed
		}
		if err := db.fs.SyncDir(dir); err != nil {
			db.failed = fmt.Errorf("compact sync directory: %w", err)
			return db.failed
		}
		newLog, err := openLogWithFS(db.fs, logPath)
		if err != nil {
			db.failed = fmt.Errorf("compact reopen log: %w", err)
			return db.failed
		}
		db.setLog(newLog)
		return nil
	}

	// Unix path: keep active handle open across Rename so a rename failure
	// leaves the running DB intact and usable.
	if err := db.fs.Rename(compactPath, logPath); err != nil {
		_ = db.fs.Remove(compactPath)
		return fmt.Errorf("compact replace log: %w", err)
	}
	if err := db.fs.SyncDir(dir); err != nil {
		db.failed = fmt.Errorf("compact sync directory: %w", err)
		return db.failed
	}
	newLog, err := openLogWithFS(db.fs, logPath)
	if err != nil {
		db.failed = fmt.Errorf("compact reopen log: %w", err)
		return db.failed
	}
	oldCloseErr := db.closeLog()
	db.setLog(newLog)
	if oldCloseErr != nil {
		// The replacement is already published, but the caller has not installed
		// its new index. Refuse operations rather than use offsets from the old log.
		db.failed = fmt.Errorf("compact close previous log: %w", oldCloseErr)
		return db.failed
	}
	return nil
}
