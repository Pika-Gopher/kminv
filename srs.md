# kminv — Version 2 Detailed Specifications (V2.0.0 – V2.2.0)

**Applies to:** `v2.0.0`, `v2.1.0`, `v2.2.0`  
**Baseline:** `v1.1.0`  
**Detailed Roadmap Context:** See `roadmap.md`

---

# Part 1: V2.0.0 — Core Compaction, Fast Recovery & Verifiable Durability

## 1.1 Bit-Packed `uint64` Index & 1-Syscall `Get()`

### Requirements
* Replace `map[string]int64` with `map[string]uint64` using bit-packing:
  * **Lower 21 bits:** Physical record size in bytes (`17 + key_length + value_length`). Because the maximum physical record size is $1,049,617 < 2^{21}$ ($2,097,152$), every valid record fits without overflow.
  * **Upper 43 bits:** Byte offset in `data.log`, supporting log sizes up to $2^{43}$ bytes (8 TiB).
* Helper functions `packIndexEntry(offset int64, size uint32) (uint64, error)` and `unpackIndexEntry(v uint64) (offset int64, size uint32)` must validate bounds before packing and reject offsets $\ge 2^{43}$ or sizes $\ge 2^{21}$.
* **`Get()` optimization:** Use the unpacked `offset` and `size` to read the complete record frame in a **single `ReadAt`** call, eliminating the separate `Stat()` and 4-byte length-prefix `ReadAt()` calls.
* **Exact `liveBytes` accounting:** Maintain an in-memory `liveBytes int64` counter updated in $O(1)$ on every `Set`, `Delete`, `recover`, and `Compact`:
  * On `Set` of a new key: `liveBytes += int64(newSize)`.
  * On `Set` overwriting an existing key: `liveBytes += int64(newSize) - int64(oldSize)`.
  * On `Delete` of an existing key: `liveBytes -= int64(oldSize)`.
  * `deadBytes` is derived strictly as `(fileSize - headerSize) - liveBytes` so it cannot drift negative.

## 1.2 Buffered Sequential Startup Recovery (`recover()`)

### Requirements
* Replace per-record `Stat()` and `ReadAt()` calls in `recover()` with a buffered sequential reader (`bufio.Reader`, e.g., 64 KB–256 KB buffer) starting at offset `12` (immediately after the validated header).
* Preserve 100% of V1.1.0 recovery semantics:
  * Advance `validEnd` strictly by each fully validated record's physical size.
  * Truncate and `Sync()` only on a clearly incomplete final tail (partial 4-byte length prefix or valid declared length extending past EOF).
  * Reject mid-log corruption, invalid checksums, unknown opcodes, and oversized/impossible record lengths without silently skipping bytes.
* Record `RecoveryDuration`, `RecoveryRecordsScanned`, and `RecoveryBytesTruncated` during `Open()` for `Stats()`.

## 1.3 Synchronous Crash-Safe Log Compaction (`Compact()`)

### Public API
```go
func (db *DB) Compact() error
```

### Execution Protocol
1. Hold `db.mu` (reject if closed or in `failed` state).
2. Create `<log path>.compact` (truncating any leftover temp file), write the 12-byte header.
3. Stream every live record referenced by `db.index` from `data.log` into `<log path>.compact` using buffered I/O, validating each record's CRC-32 and key match, and building `newIndex` with the new packed `(offset, size)` entries.
4. Flush the buffer and call `Sync()` on `<log path>.compact`.
5. Close `<log path>.compact`.
6. **Atomic Publish:**
   * **Unix (`linux`, `darwin`):** Rename `<log path>.compact` over `<log path>`, sync the parent directory, open the new `<log path>`, and close the old file handle.
   * **Windows:** Close the active `<log path>` handle (while retaining `<log path>.lock`), atomically replace `<log path>` with `<log path>.compact` (e.g., `MoveFileEx` with `MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH`), and reopen `<log path>`.
7. Swap `db.log`, `db.index = newIndex`, update `fileSize` and compaction stats, and release `db.mu`.

### Crash-State Matrix (Must Be Enforced & Tested)

| Crash / Failure Point | State on Disk | Required Behavior on Next `Open()` |
|---|---|---|
| Mid-write to `.compact` | Old `data.log` intact; partial `.compact` exists | Delete orphan `.compact`; recover intact `data.log`. |
| `.compact` written, `Sync()` fails | Old `data.log` intact; unsynced `.compact` exists | Delete orphan `.compact`; recover intact `data.log`. |
| `.compact` synced, `Rename` fails | Old `data.log` intact; valid `.compact` exists | Delete orphan `.compact`; recover intact `data.log`. Running DB remains usable if old handle is still open, or enters `failed` if active handle was already closed (Windows). |
| `Rename` succeeds, `SyncDir` or reopen fails | New compacted `data.log` is in place | Running DB enters `failed` state; next `Open()` recovers the compacted `data.log` cleanly. |
| Orphan `.compact` left from prior crash | `data.log` intact; stale `.compact` exists | `Open()` removes `<log path>.compact` after acquiring `<log path>.lock` and before returning. |

## 1.4 Verifiable Recovery (Model-Checked Crash Testing)

### Requirements
* Extend the internal `storageFile` seam into a `storageFS` interface covering `OpenFile`, `Rename`, `Remove`, and `SyncDir` so tests can deterministically inject faults or simulate abrupt crashes (dropping handles without `Close()`) at every mutation and compaction step.
* Build a seeded, deterministic differential test harness (`TestVerifiableRecoveryMatrix`):
  * **Driver:** Generates randomized sequences of `Set`, overwrite `Set`, empty-value `Set`, `Delete`, and `Compact` using a logged `math/rand/v2` seed.
  * **Two-State Reference Oracle:**
    * `committed map[string][]byte`: Ground truth after every operation returning `err == nil`.
    * `inFlight *op`: The operation executing when a fault is triggered.
  * **Post-Crash Verification:** Reopen the database cleanly and assert across all keys ever touched:
    * Zero missing acknowledged keys, zero stale values, zero resurrected deleted keys.
    * For ambiguous failures (e.g., valid record reached disk before both `Sync` and rollback `Truncate` failed), recovered state must equal **either** `committed` **or** `committed + inFlight`—never a corrupted or partial state.
    * Subsequent mutations and `Compact()` on the reopened DB continue to match the oracle.

## 1.5 Lightweight Storage Diagnostics (`Stats()`) & CLI

### Public API
```go
type Stats struct {
    // Storage layout (instantaneous gauges)
    LiveKeys      int
    FileSizeBytes int64
    LiveBytes     int64
    DeadBytes     int64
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

func (db *DB) Stats() Stats
func (s Stats) Sub(prev Stats) Stats
```

### Semantics
* `Stats()` returns an on-demand point-in-time value snapshot under `db.mu` with zero disk I/O and zero background goroutines.
* `Sub(prev)` subtracts cumulative counters (`Gets`, `Sets`, `Deletes`, `CompactionsCompleted`) while preserving the newer snapshot's instantaneous gauges (`LiveKeys`, `FileSizeBytes`, `LiveBytes`, `DeadBytes`, `BloatRatio`).
* **CLI (`cmd/kminv`):** Add `COMPACT` (runs `db.Compact()` and prints before/after size and duration) and `STATS` (prints formatted output of `db.Stats()`).

## 1.6 Workload-Driven Benchmark Suite

### Requirements
* Use `for b.Loop()` (Go 1.24+) and report storage-specific metrics via `b.ReportMetric` (`MB-disk`, `%-bloat`, `MB-reclaimed`, `p50-us`, `p95-us`, `p99-us`).
* Include reproducible benchmarks for:
  1. Exact-key `Get` / `Set` and missing-key `Get` across 1k, 10k, 100k keys (64 B and 4 KB values).
  2. Overwrite-heavy hot-key churn (pre- vs. post-compaction disk size and `Open()` time).
  3. Delete-heavy workloads (e.g., insert $N$, delete 80% of $N$, measure `Open()` before vs. after `Compact()`).
  4. Mixed read/write workloads (80/20 and 95/5, uniform and Zipfian `rand.NewZipf`).
  5. Cold `Open()` sweep at 0%, 50%, and 80% dead bytes.
  6. `Compact()` latency, allocations, and reclamation across 10k, 50k, and 100k live keys.
* Validate performance deltas against `v1.1.0` using `benchstat` with `-count=6` and publish the `goos/goarch/cpu` header.

---

# Part 2: V2.1.0 — Heat-Packed Online Compaction & Concurrent Reads

## 2.1 Concurrent Read Path (`sync.RWMutex`)
* Upgrade `db.mu` from `sync.Mutex` to `sync.RWMutex`.
* `Get()` and `Stats()` acquire `RLock()`, allowing concurrent reads to execute in parallel via `ReadAt` without blocking each other.
* `Set()`, `Delete()`, `Close()`, and compaction's snapshot/swap phases acquire the exclusive `Lock()`.
* Verify zero data races under `go test -race ./...` with concurrent readers, writers, and compactors.

## 2.2 Read-Heat Tracking (64 KB Lock-Free Count-Min Sketch)
* Add a fixed-size Count-Min Sketch (e.g., 4 rows $\times$ 4,096 `atomic.Uint32` counters = 64 KB flat array, zero GC pointers, zero per-key RAM growth).
* On every `Get()` hit, hash the key into 4 row indices and atomically increment each slot (100% lock-free under `RLock()`).
* Apply periodic counter halving (decay) every $K$ reads (e.g., every 100,000 `Get()` calls) so formerly hot keys cool down as access patterns shift.
* Estimate key heat via `min(row[0], row[1], row[2], row[3])`.

## 2.3 Heat-Packed Online Pre-Copy + Delta Catch-Up Compaction

### Execution Phases
1. **Phase 1 — Snapshot (Exclusive `Lock()`, microseconds):**
   * Clone `db.index` and record `cutoffOffset = db.fileSize`.
   * Release `Lock()`.
2. **Phase 2 — Heat-Sorted Paced Pre-Copy (No lock held):**
   * Sort the cloned live entries by descending Count-Min Sketch heat score (hottest keys packed contiguously starting at offset `12`, cold keys at the back).
   * Stream live records from `[12 .. cutoffOffset)` into `<log path>.compact` through a configurable token-bucket I/O pacer (e.g., default 50 MB/s) so compaction does not starve foreground NVMe queues.
   * Normal `Get`, `Set`, and `Delete` continue concurrently, appending new mutations at offsets $\ge \text{cutoffOffset}$.
   * Optionally apply best-effort OS page-cache bypass hints (`posix_fadvise(POSIX_FADV_DONTNEED)` on Linux; `FILE_FLAG_SEQUENTIAL_SCAN` on Windows; no-op elsewhere) on compaction file descriptors.
3. **Phase 3 — Delta Catch-Up & Atomic Swap (Exclusive `Lock()`, milliseconds):**
   * Sequentially scan `[cutoffOffset .. currentFileSize)` from `data.log`, copy all delta records onto the end of `<log path>.compact`, and reconcile `newIndex` (overwriting or deleting entries modified during Phase 2).
   * `Sync()` `<log path>.compact`, atomically publish over `data.log`, swap `db.log` and `db.index`, and release `Lock()`.

### Crash Safety
* Identical on-disk crash contract to V2.0.0: `data.log` is untouched until the final atomic swap in Phase 3, and any interrupted `<log path>.compact` is deleted on the next `Open()`.

## 2.4 Opt-In Bloat & Idle-Window Auto-Compaction

### Public API
```go
type Option func(*options)

type AutoCompactConfig struct {
    MinFileSizeBytes int64         // Do not compact tiny files (e.g., default 4 MiB)
    SoftBloatRatio   float64       // Trigger during idle window (e.g., default 0.30)
    HardBloatRatio   float64       // Force immediately under load (e.g., default 0.70)
    IdleWindow       time.Duration // Quiet time since last mutation (e.g., default 500ms)
    CheckInterval    time.Duration // Poll interval (e.g., default 250ms)
    MaxBytesPerSec   int64         // I/O pacer rate limit (0 = unlimited)
    OnError          func(error)   // Callback for background compaction failures
}

func Open(path string, opts ...Option) (*DB, error)
func WithAutoCompact(cfg AutoCompactConfig) Option
```

### Semantics
* Manual-only compaction remains the default when `Open(path)` is called without options (zero background goroutines).
* Track `lastMutationUnixNano` via `atomic.Int64`.
* `Close()` cancels the scheduler's `context.Context` and waits on a `sync.WaitGroup` before closing the log and releasing `<log path>.lock`, preventing shutdown/swap races.

## 2.5 V2.1.0 Verification & Zipfian Benchmarks
* Add Zipfian (80/20 and 95/5) read-heavy benchmarks comparing:
  * Parallel `Get()` scaling across 1, 2, 4, and 8 goroutines (`b.RunParallel`).
  * Foreground `Get`/`Set` p99 latency during Stop-the-World vs. Online Pre-Copy + Paced compaction.
  * Read latency / page-cache efficiency of heat-packed layout vs. random map-order compaction.

---

# Part 3: V2.2.0 — Ordered Queries & Index Architecture

## 3.1 Ordered Iteration, Range Queries & Prefix Scans

### Requirements
* Add an API for bytewise lexicographic iteration over keys, supporting:
  * Bounded range queries (`[start, end)` with explicit inclusive/exclusive boundary semantics).
  * Prefix scans (`prefix []byte`).
  * Optional result limits and clean behavior for empty or unbounded ranges.
  * Full support for arbitrary binary keys (including null bytes).
* Define explicit concurrency semantics when iteration overlaps concurrent `Set`/`Delete` calls (e.g., snapshot of matching keys captured under `RLock()`).
* Implement a scan-and-sort baseline over the hash index first to establish exact semantics and comprehensive test coverage.

## 3.2 Ordered-Index Experiment
* Benchmark the existing bit-packed hash index against an ordered in-memory structure (e.g., B-tree) across:
  * Exact-key `Get` / `Set` / `Delete` latency.
  * Range and prefix scan latency across varying result sizes.
  * Per-key heap memory usage and startup `Open()` cost.
* Retain the hash index as the default unless benchmark evidence clearly justifies the added complexity of an ordered index.

---

# Cross-Cutting Acceptance Criteria (All V2 Releases)

* `go test -race ./...` passes with zero race warnings.
* Cross-OS builds succeed cleanly for `linux/amd64`, `darwin/arm64`, `darwin/amd64`, and `windows/amd64`.
* Every new on-disk or crash-sensitive code path has deterministic fault-injection coverage verified by reopening the database.
* All performance claims in `README.md` and `design.md` are backed by reproducible `benchstat` output.