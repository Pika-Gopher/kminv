package kminv

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

type Option func(*options)

type options struct{ auto *AutoCompactConfig }

// AutoCompactConfig controls background compaction. Zero values select the
// documented defaults, except MaxBytesPerSec, where zero means unlimited.
// OnError runs on the scheduler goroutine and must not call Close.
type AutoCompactConfig struct {
	MinFileSizeBytes int64
	SoftBloatRatio   float64
	HardBloatRatio   float64
	IdleWindow       time.Duration
	CheckInterval    time.Duration
	MaxBytesPerSec   int64
	OnError          func(error)
}

func WithAutoCompact(cfg AutoCompactConfig) Option {
	return func(o *options) {
		if cfg.MinFileSizeBytes == 0 {
			cfg.MinFileSizeBytes = 4 << 20
		}
		if cfg.SoftBloatRatio == 0 {
			cfg.SoftBloatRatio = 0.30
		}
		if cfg.HardBloatRatio == 0 {
			cfg.HardBloatRatio = 0.70
		}
		if cfg.IdleWindow == 0 {
			cfg.IdleWindow = 500 * time.Millisecond
		}
		if cfg.CheckInterval == 0 {
			cfg.CheckInterval = 250 * time.Millisecond
		}
		copy := cfg
		o.auto = &copy
	}
}

func (c AutoCompactConfig) validate() error {
	if c.MinFileSizeBytes < 0 || c.MaxBytesPerSec < 0 || c.IdleWindow < 0 || c.CheckInterval <= 0 ||
		math.IsNaN(c.SoftBloatRatio) || math.IsNaN(c.HardBloatRatio) ||
		c.SoftBloatRatio <= 0 || c.HardBloatRatio > 1 || c.SoftBloatRatio > c.HardBloatRatio {
		return fmt.Errorf("invalid auto-compaction configuration")
	}
	return nil
}

func (db *DB) runAutoCompact(ctx context.Context, cfg AutoCompactConfig) {
	defer db.autoWG.Done()
	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		db.mu.RLock()
		payload := db.fileSize - logHeaderSize
		var ratio float64
		if payload > 0 {
			ratio = float64(db.deadBytes()) / float64(payload)
		}
		idle := time.Since(time.Unix(0, db.lastMutationUnixNano.Load())) >= cfg.IdleWindow
		shouldCompact := !db.closed && db.failed == nil && db.compacting == nil &&
			db.fileSize >= cfg.MinFileSizeBytes &&
			(ratio >= cfg.HardBloatRatio || (ratio >= cfg.SoftBloatRatio && idle))
		db.mu.RUnlock()
		if shouldCompact {
			err := db.compactContext(ctx, cfg.MaxBytesPerSec)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errCompactionRunning) && cfg.OnError != nil {
				cfg.OnError(err)
			}
		}
	}
}
