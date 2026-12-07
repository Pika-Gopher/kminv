package kminv

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const compactBufSize = 128 * 1024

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
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.closed {
		return fmt.Errorf("database is closed")
	}
	if db.failed != nil {
		return fmt.Errorf("database has failed: %w", db.failed)
	}

	start := time.Now()
	bytesBefore := db.fileSize
	compactPath := db.log.path + ".compact"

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

	newIndex := make(map[string]uint64, len(db.index))
	writeOffset := int64(logHeaderSize)
	var newLiveBytes int64

	for key, entry := range db.index {
		offset, size := unpackIndexEntry(entry)
		data, err := db.log.readRecordAt(offset, size)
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
		return fmt.Errorf("compact close previous log: %w", oldCloseErr)
	}
	return nil
}