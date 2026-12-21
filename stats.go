package kminv

import "time"

type Stats struct {
	// Storage layout (instantaneous gauges)
	LiveKeys      int
	FileSizeBytes int64
	LiveBytes     int64   // Sizes of records currently referenced by the index.
	DeadBytes     int64   // Reclaimable payload, including batch frame overhead.
	BloatRatio    float64 // DeadBytes / (FileSizeBytes - HeaderSize); 0 if empty

	// Startup recovery (captured once at Open())
	RecoveryDuration       time.Duration
	RecoveryRecordsScanned int64
	RecoveryBytesTruncated int64

	// Compaction metrics (cumulative + last run)
	CompactionsCompleted   int64
	LastCompactionDuration time.Duration
	LastBytesBeforeCompact int64
	LastBytesAfterCompact  int64

	// Operation counters (cumulative; diffable via Sub())
	Gets    int64
	Sets    int64
	Deletes int64
}

// Stats returns an instantaneous point-in-time snapshot of database metrics
// without performing disk I/O.
func (db *DB) Stats() Stats {
	db.mu.RLock()
	defer db.mu.RUnlock()

	dead := db.deadBytes()
	payload := db.fileSize - logHeaderSize
	var bloatRatio float64
	if payload > 0 {
		bloatRatio = float64(dead) / float64(payload)
	}

	return Stats{
		LiveKeys:      len(db.index),
		FileSizeBytes: db.fileSize,
		LiveBytes:     db.liveBytes,
		DeadBytes:     dead,
		BloatRatio:    bloatRatio,

		RecoveryDuration:       db.recoveryDuration,
		RecoveryRecordsScanned: db.recoveryRecordsScanned,
		RecoveryBytesTruncated: db.recoveryBytesTruncated,

		CompactionsCompleted:   db.compactionsCompleted,
		LastCompactionDuration: db.lastCompactionDuration,
		LastBytesBeforeCompact: db.lastBytesBeforeCompact,
		LastBytesAfterCompact:  db.lastBytesAfterCompact,

		Gets:    db.gets.Load(),
		Sets:    db.sets,
		Deletes: db.deletes,
	}
}

// Sub subtracts cumulative counters from an earlier snapshot while preserving
// the receiver's instantaneous gauges and latest recovery/compaction metadata.
func (s Stats) Sub(prev Stats) Stats {
	out := s
	out.CompactionsCompleted -= prev.CompactionsCompleted
	out.Gets -= prev.Gets
	out.Sets -= prev.Sets
	out.Deletes -= prev.Deletes
	return out
}
