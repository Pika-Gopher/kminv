# kminv — Software Requirements Specification (V2.0.0 – V3.0.0)

**Applies to:** `v2.0.0` (Released), `v2.1.0` (Next), `v2.2.0` (Planned), `v3.0.0` (Exploratory)

**Baseline:** `v1.1.0`

**Architecture Model:** Spec-driven, benchmark-gated embedded key-value storage engine (single root Go package `kminv` through V2.x; networked replication layer added in V3.0.0).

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

# Part 2: V2.1.0 — Heat-Packed Online Compaction & Concurrent Reads (Next)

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

* Track `lastMutationUnixNano` via `atomic.Int64`.

* `Close()` cancels the scheduler's `context.Context` and waits on a `sync.WaitGroup` before closing the log and releasing `<log path>.lock`.

## 2.5 V2.1.0 Verification & Benchmarks

* Race-detector stress tests (`go test -race ./...`) exercising concurrent readers, writers, and online compaction (including keys overwritten and deleted during Phase 2).

* Benchmarks comparing:

  * Parallel `Get()` scaling across 1, 2, 4, and 8 goroutines (`b.RunParallel`).

  * Foreground `Get`/`Set` p99 latency during V2.0.0 Stop-the-World vs. V2.1.0 Online Paced compaction.

  * Heat-packed vs. random-order layout on Zipfian workloads (including cache-constrained / cold-cache measurements).

# Part 3: V2.2.0 — Group Commit & `WriteBatch` (Planned)

> **Architectural Decision:** Ordered range/prefix scans are intentionally excluded from `kminv`. Like Bitcask and Pogreb, `kminv` commits strictly to $O(1)$ hash-indexed point operations and focuses V2.2.0 on removing the per-mutation `File.Sync()` write ceiling.

## 3.1 `WriteBatch` (Atomic Multi-Key Batch Writes)

### Public API

```go
type WriteBatch struct { ... }

func NewWriteBatch() *WriteBatch
func (b *WriteBatch) Set(key, value []byte)
func (b *WriteBatch) Delete(key []byte)
func (b *WriteBatch) Reset()
func (db *DB) Write(batch *WriteBatch) error
```

### Requirements

* Validate all operations in the batch (key/value lengths, index bounds) before writing any bytes to disk.

* Encode all records in the batch into a single contiguous buffer and perform one `WriteAt` + one `File.Sync()`.

* Apply all index and `liveBytes` updates under `db.mu.Lock()` only after `File.Sync()` succeeds.

* If `WriteAt` or `File.Sync()` fails, roll back the entire batch via `Truncate(previousEnd)` + rollback `Sync()`, preserving V2.0.0's failed-state and ambiguous-outcome semantics.

## 3.2 Concurrent Group Commit

### Requirements

* Coalesce concurrent `Set()`, `Delete()`, and `Write()` callers arriving while a prior `File.Sync()` is in flight into a single leader-managed commit cohort:

  * A single **leader** goroutine drains waiting mutation requests (up to a configurable `MaxBatchOps` / `MaxBatchBytes` cap), concatenates their encoded records, performs one `WriteAt` + one `File.Sync()`, updates the in-memory index, and notifies all cohort waiters.

  * Preserve strict **linearizability** and **FIFO ordering** within each cohort (e.g., if `Set(k, v1)` and `Set(k, v2)` land in the same cohort, the final index state reflects `v2`).

* **Failure & Rollback Semantics:**

  * If `WriteAt` or `File.Sync()` fails for a cohort, attempt a single rollback `Truncate(previousEnd)` + `Sync()`.

  * Return the error to every waiter in the cohort; if rollback cannot be confirmed, transition `db.failed` before waking waiters.

* **No Regression on Single-Writer Latency:** When only 1 goroutine is writing, execute directly with zero artificial sleep/linger delay by default.

## 3.3 V2.2.0 Verification & Benchmarks

* Fault-injection tests covering mid-cohort partial writes, sync failures, rollback failures, and ambiguous outcomes across multiple waiting goroutines.

* Multi-goroutine write-throughput benchmarks (`1, 2, 4, 8, 16` concurrent writers) comparing V2.1.0 serialized `fsync` vs. V2.2.0 Group Commit (`ops/sec`, `p50/p95/p99` latency, and `fsync` coalescing ratio).

# Part 4: V3.0.0 — Primary-Replica (Master-Slave) Replication (Exploratory)

> **Scope Boundary:** The V2.x embedded storage engine (`package kminv` at repo root) remains dependency-free and self-contained. V3.0.0 moves up a layer into `repl/` and `cmd/kminvd/`, exposing a networked Primary-Replica topology without adding automatic failover or Raft consensus complexity.

## 4.1 Topology & Operational Model

* **Primary:** Accepts all `Set`, `Delete`, and `Write` mutations, commits locally to `kminv`, and streams committed mutations over TCP to connected Replicas.

* **Replica:** Connects to the Primary, applies incoming mutations to its own local `kminv` instance, and serves local `Get()` reads at full embedded speed.

* **Replication Mode:** Async replication by default (Primary acknowledges clients after local `File.Sync()`). Optional semi-sync mode (wait for 1 Replica ACK per V2.2.0 Group Commit cohort) may be evaluated post-MVP.

* **Promotion:** Explicit manual promotion (`REPLICAOF NO ONE`) only; automatic leader election is a non-goal.

## 4.2 Compaction-Safe Replication Protocol (Design Candidates)

Because V2.1.0 online compaction rewrites physical byte offsets, V3.0.0 will evaluate and select one of two cursor strategies:

1. **Epoch + Raw Byte Shipping:** Track a `compactionEpoch` in the log header. While `replica.epoch == primary.epoch`, ship raw log bytes from `[replica.offset, primary.end)`. If epochs diverge, stream the compacted file as a full snapshot and resume tailing.

2. **Monotonic LSN + Logical Record Streaming:** Assign every committed mutation a monotonic 64-bit Log Sequence Number (`LSN`) and stream logical `(LSN, Op, Key, Value)` frames backed by a bounded in-memory ring buffer on the Primary. This decouples physical file layouts so each Replica can run V2.1.0 compaction independently and pack *its own* hot keys via its own Count-Min Sketch.

## 4.3 Repository Layout Evolution (V3.0.0 Only)

Keep V2.1.0 and V2.2.0 flat at the repository root (with `*_test.go` alongside their source files). Introduce subpackages only when V3.0.0 begins:

```text
kminv/
├── db.go, log.go, record.go, compact.go, sketch.go, batch.go  # V2.x embedded core (package kminv)
├── *_test.go                                                  # White-box unit, fault & bench suites
├── repl/                                                      # V3.0: TCP framing, LSN/epoch stream, primary/replica
└── cmd/
    ├── kminv/                                                 # Embedded interactive CLI
    └── kminvd/                                                # V3.0: Primary/Replica server binary
```

# Cross-Cutting Acceptance Criteria (All Releases)

* `go test -race ./...` passes with zero race warnings.

* Cross-OS builds succeed cleanly for `linux/amd64`, `darwin/arm64`, `darwin/amd64`, and `windows/amd64`.

* Every new on-disk or crash-sensitive code path has deterministic fault-injection coverage verified by reopening the database.

* All performance claims in `README.md` and `design.md` are backed by reproducible `benchstat` output.
