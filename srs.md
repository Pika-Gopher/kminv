<div align="center">

# kminv · Software Requirements

**Requirements and verification across v2.0, v2.1, and v2.2.**

[v2.0](#v2-0) · [v2.1](#v2-1) · [v2.2](#v2-2) · [Acceptance criteria](#acceptance-criteria) · [Design](./design.md)

</div>

---

**Applies to:** `v2.0.0` (Released), `v2.1.0` (Released), `v2.2.0` (Release Candidate)

**Baseline:** `v1.1.0`

**Architecture Model:** Spec-driven, benchmark-gated embedded key-value storage engine (single root Go package `kminv`).

<a id="v2-0"></a>

# Part 1: V2.0.0 — Core Compaction, Fast Recovery & Verifiable Durability (Released)

## 1.1 Bit-Packed `uint64` Index & 1-Syscall `Get()`

### Requirements

* Replace `map[string]int64` with `map[string]uint64` using bit-packing:

  * **Lower 21 bits (`[0..20]`):** Physical record size in bytes ($17 + \text{key\_length} + \text{value\_length}$). Since the maximum physical record size is $1,049,617 < 2^{21}$ ($2,097,152$), every valid record fits without overflow.

  * **Upper 43 bits (`[21..63]`):** Byte offset in `data.log`, supporting log sizes up to $2^{43}$ bytes (8 TiB).

* `packIndexEntry(offset int64, size uint32) (uint64, error)` and `unpackIndexEntry(v uint64) (offset int64, size uint32)` validate bounds before packing and reject offsets $\ge 2^{43}$ or sizes $\ge 2^{21}$.

* **`Get()` optimization:** Use the unpacked `(offset, size)` to fetch the complete record frame in a **single `ReadAt`** syscall, eliminating separate `Stat()` and 4-byte length-prefix reads.

* **Exact** $O(1)$ **`liveBytes` accounting:**

  * New key `Set`: `liveBytes += int64(newSize)`.

  * Overwrite `Set`: `liveBytes += int64(newSize) - int64(oldSize)`.

  * Existing key `Delete`: `liveBytes -= int64(oldSize)`.

  * `deadBytes` is derived strictly as $(\text{fileSize} - \text{headerSize}) - \text{liveBytes}$ (clamped at $0$).

## 1.2 Buffered Sequential Startup Recovery (`recover()`)

### Requirements

* Replace per-record `Stat()` and `ReadAt()` calls in `recover()` with a 128 KB `bufio.Reader` over `io.NewSectionReader` starting at offset `12`.

* Preserve 100% of V1.1.0 recovery semantics:

  * Advance `validEnd` strictly by each fully validated record's physical size.

  * Truncate and `Sync()` only on a clearly incomplete final tail (partial 4-byte length prefix or valid declared length extending past EOF).

  * Reject mid-log corruption, invalid CRC-32 checksums, unknown opcodes, and impossible/oversized record lengths without skipping bytes.

* Capture `RecoveryDuration`, `RecoveryRecordsScanned`, and `RecoveryBytesTruncated` during `Open()` for `Stats()`.

## 1.3 Synchronous Crash-Safe Log Compaction (`Compact()`)

### Public API

```go
func (db *DB) Compact() error
```

### Execution Protocol

1. Hold `db.mu` (reject if closed or in `failed` state).

2. Create `<log path>.compact` (`O_RDWR | O_CREATE | O_TRUNC`) and write the 12-byte log header.

3. Stream every live record referenced by `db.index` into `<log path>.compact` via a 128 KB `bufio.Writer`, verifying each record's CRC-32, `OpSet`, and key match while constructing `newIndex`.

4. Flush, `Sync()`, and close `<log path>.compact`.

5. **Atomic Publish:**

   * **Unix (`linux`, `darwin`):** `os.Rename` `<log path>.compact` over `<log path>`, `SyncDir` on parent directory, open the new `<log path>`, and close the old handle.

   * **Windows:** Close the active `<log path>` handle (retaining `<log path>.lock`), replace atomically via `MoveFileEx` (`MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH`), and reopen `<log path>`.

6. Swap `db.log`, `db.index = newIndex`, `db.liveBytes`, `db.fileSize`, and compaction metrics.

### Crash-State Matrix

| Crash / Failure Point | State on Disk | Required Behavior on Next `Open()` / Running Instance | 
| ----- | ----- | ----- | 
| Mid-write to `.compact` | Old `data.log` intact; partial `.compact` exists | Running DB removes `.compact` and stays usable; next `Open()` deletes orphan `.compact` and recovers intact `data.log`. | 
| `.compact` written, `Sync()` fails | Old `data.log` intact; unsynced `.compact` exists | Running DB removes `.compact` and stays usable; next `Open()` deletes orphan `.compact` and recovers intact `data.log`. | 
| `.compact` synced, `Rename` fails | Old `data.log` intact; valid `.compact` exists | Unix: running DB cleans `.compact` and stays usable. Windows: active handle closed before replace, so running DB enters `failed`. Next `Open()` removes orphan `.compact` and recovers intact `data.log`. | 
| `Rename` succeeds, `SyncDir` or reopen fails | New compacted `data.log` is in place | Running DB enters terminal `failed` state; next `Open()` recovers compacted `data.log` cleanly. | 
| Orphan `.compact` from prior crash | `data.log` intact; stale `.compact` exists | `Open()` removes `<log path>.compact` after acquiring `<log path>.lock`. | 

## 1.4 Verifiable Recovery, `Stats()`, CLI & Benchmarks

* **Filesystem seam & oracle:** `storageFS` (`OpenFile`, `Rename`, `Remove`, `SyncDir`, `NeedsCloseBeforeRename`) powers `TestVerifiableRecoveryMatrix` across 10 crash scenarios $\times$ 3 deterministic `math/rand/v2` seeds (30 subtests), verifying recovered state against a two-state reference oracle (`committed` or, for ambiguous sync+rollback failures, `committed + inFlight`).

* **Diagnostics:** Zero-I/O `DB.Stats()` and `Stats.Sub(prev)` plus CLI `COMPACT` and `STATS` commands.

* **Benchmarks:** `b.Loop()` workload suite with `-count=6` baselines recorded on Windows and Linux (WSL2).

<a id="v2-1"></a>

# Part 2: V2.1.0 — Heat-Packed Online Compaction & Concurrent Reads (Released)

## 2.1 Concurrent Read Path (`sync.RWMutex`)

* Upgrade `db.mu` from `sync.Mutex` to `sync.RWMutex`.

* `Get()` and `Stats()` acquire `RLock()`, allowing parallel `ReadAt` lookups without blocking one another.

* `Set()`, `Delete()`, `Close()`, and compaction's snapshot/swap phases acquire exclusive `Lock()`.

* Replace non-atomic `gets` counter updates on the read path with `atomic.Int64` so `Get()` remains race-free under `RLock()`.

## 2.2 Read-Heat Tracking (64 KB Lock-Free Count-Min Sketch)

* Add a fixed-size Count-Min Sketch ($4 \text{ rows} \times 4,096$ `atomic.Uint32` counters = 64 KB flat array, zero GC pointers, zero per-key RAM growth).

* On every `Get()` hit, hash the key into 4 row indices and atomically increment each slot (lock-free under `RLock()`).

* Apply periodic counter halving (decay) every $K$ completed hits or misses (currently 100,000) so formerly hot keys cool down as workloads shift.

* Estimate key heat via $\min(\text{row}[0], \text{row}[1], \text{row}[2], \text{row}[3])$.

## 2.3 Heat-Packed Online Pre-Copy + Delta Catch-Up Compaction

### Execution Phases

1. **Phase 1 — Snapshot (Exclusive `Lock()`, duration grows with live-key count):**

   * Reject if closed, failed, or another compaction is already running.

   * Clone `db.index` and record `cutoffOffset = db.fileSize`.

   * Release `Lock()`.

2. **Phase 2 — Heat-Sorted Paced Pre-Copy (No lock held):**

   * Sort cloned live entries by descending Count-Min Sketch heat score so hot keys are packed contiguously starting at offset `12` and cold keys sit at the back.

   * Stream live records from $[12, \text{cutoffOffset})$ into `<log path>.compact` with an average-rate I/O limiter. Manual compaction targets 50 MiB/s; automatic compaction uses its configured `MaxBytesPerSec` (zero is unlimited). The limiter is not a token bucket: after a stall it may catch up above the target rate, and individual records can be written in bursts. It does not limit delta catch-up.

   * Foreground `Get`, `Set`, and `Delete` continue concurrently, appending new mutations at offsets $\ge \text{cutoffOffset}$.

   * Optionally apply best-effort OS page-cache hints (`posix_fadvise(POSIX_FADV_DONTNEED)` on Linux; `FILE_FLAG_SEQUENTIAL_SCAN` on Windows; no-op elsewhere) on compaction file descriptors.

3. **Phase 3 — Delta Catch-Up & Atomic Swap (Exclusive `Lock()`, duration depends on delta and storage latency):**

   * Sequentially scan $[\text{cutoffOffset}, \text{currentFileSize})$ from `data.log`, append delta records to `<log path>.compact`, and reconcile `newIndex` (applying overwrites and deletes that occurred during Phase 2).

   * `Sync()` `<log path>.compact`, atomically publish over `data.log`, swap `db.log` and `db.index`, and release `Lock()`.

### Crash Safety

* Preserves the exact V2.0.0 on-disk crash contract: `data.log` is untouched until the atomic publish in Phase 3, and any interrupted `<log path>.compact` is deleted on the next `Open()`.

## 2.4 Opt-In Bloat & Idle-Window Auto-Compaction

### Public API

```go
type Option func(*options)

type AutoCompactConfig struct {
    MinFileSizeBytes int64         // Skip tiny files (e.g., default 4 MiB)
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

* The CLI accepts `-auto-compact` and startup flags for minimum size, soft/hard bloat, idle window, check interval, and snapshot copy rate. Flags precede the database path; background errors go to stderr. CLI settings are process-local. `COMPACT` remains manual with its fixed 50 MiB/s snapshot copy target.

* Track `lastMutationUnixNano` via `atomic.Int64`.

* `Close()` cancels the scheduler's `context.Context` and waits on a `sync.WaitGroup` before closing the log and releasing `<log path>.lock`.

## 2.5 V2.1.0 Verification & Benchmarks

* Race-detector stress tests (`go test -race ./...`) exercising concurrent readers, writers, and online compaction (including keys overwritten and deleted during Phase 2).

* Benchmarks comparing:

  * Parallel `Get()` scaling across 1, 2, 4, and 8 goroutines (`b.RunParallel`).

  * Foreground `Get`/`Set` p99 latency during V2.0.0 Stop-the-World vs. V2.1.0 Online Paced compaction.

  * Heat-packed vs. random-order layout on Zipfian workloads (including cache-constrained / cold-cache measurements).

<a id="v2-2"></a>

# Part 3: V2.2.0 - Atomic Batches & Group Commit

The implementation details and tradeoffs are in [design.md](./design.md). V2.2 remains an embedded, single-instance, hash-indexed point-operation engine. Range/prefix scans, full transactions, snapshot reads, and network replication are out of scope.

## 3.1 Atomic `WriteBatch`

* Provide a batch of ordered set and delete operations with all-or-nothing visibility and crash recovery. Repeated keys are resolved in insertion order. Validate the entire batch before appending.
* The CLI exposes explicit `BATCH BEGIN`, `BATCH SET`, `BATCH DELETE`, `BATCH COMMIT`, and `BATCH DISCARD` commands. Reads see committed data; plain mutations are rejected while a batch is active. Exit and EOF discard pending operations. Failed commits clear the pending batch and may have an unknown outcome.
* Successful calls return only after the write is synced and published. Separate reads are not a snapshot. The precise public API and input/error edge cases remain under design.
* Use explicit checked batch boundaries in log format version 2. A single `WriteAt` and `File.Sync()` do not by themselves guarantee crash atomicity. Recovery validates an entire unit before applying it and repairs only a clearly incomplete tail; complete corruption must not be silently discarded.
* Keep the `MINIKVDB` magic. V2.2 accepts format 1 databases and upgrades a recovered log using a synced separate file before writes. Older binaries reject format 2; upgrade requires temporary space and is not reversible by an older binary.

## 3.2 Group commit

* Coalesce independent concurrent `Set`, `Delete`, and `Write` requests into bounded cohorts sharing a sync. Each request remains a separate atomic unit; never split a user batch across cohorts.
* Preserve linearizability and admission order. Publish updates only after sync succeeds; notify successful callers after publication. Do not add a deliberate delay for a lone writer.
* Limit a batch or cohort to 16 MiB encoded and 65,536 operations. Bound queued reservations separately to 64 MiB and 65,536 operations; waiting writers wake on shutdown. These limits are not runtime configurable.
* On write or sync failure, attempt truncate to the previous end and sync the rollback. If rollback is unconfirmed, enter the failed state and return `ErrWriteOutcomeUnknown` for affected requests. Subsequent operations rejected because the instance already failed return `ErrDatabaseFailed` without marking their own outcomes unknown. Crashes before acknowledgment can also leave outcomes unknown.
* Adapt online compaction, recovery, accounting, and close to the new format and queue. Ensure enqueueing can proceed during a previous sync.

## 3.3 Verification and benchmarks

* Test complete and incomplete batches, corruption, partial writes, sync/rollback failures, compatibility and interrupted upgrades, concurrent ordering, compaction, close, queue bounds, and recovery after crashes.
* Compare v2.1 and v2.2 on identical single-writer and concurrent workloads, including throughput, p50/p95/p99 latency, read latency during writes, and sync coalescing. Benchmark peer engines separately with matched workloads and durability settings.

<a id="acceptance-criteria"></a>

# Cross-Cutting Acceptance Criteria (All Releases)

* `go test -race ./...` passes with zero race warnings.

* Cross-OS builds succeed cleanly for `linux/amd64`, `darwin/arm64`, `darwin/amd64`, and `windows/amd64`.

* Every new on-disk or crash-sensitive code path has deterministic fault-injection coverage verified by reopening the database.

* All performance claims in `README.md` and `design.md` are backed by reproducible `benchstat` output.
