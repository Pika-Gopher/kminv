<div align="center">

# kminv · Design Specification

**An embedded key-value engine, from the on-disk format to its design decisions.**

[Overview](#1-project-overview) · [Log format](#5-on-disk-log-format) · [Recovery](#9-startup-and-recovery) · [Durability](#11-write-durability-and-failure-handling) · [Benchmarks](#15-testing-strategy) · [Design history](#16-implementation-summary)

</div>

---

**Version:** 2.2.0 · **Language:** Go · **Project type:** Persistent, embedded key-value database

**Status:** V2.2.0 release candidate. Historical results are labeled by version.

## 1. Project Overview

### 1.1 What is kminv?

kminv is a small, persistent key-value database engine implemented from scratch in Go.

It accepts keys and values, stores mutations in a local binary log, and maintains a bit-packed in-memory hash index to make lookups efficient. It is designed to teach the engineering fundamentals behind storage engines: binary serialization, file I/O, indexing, crash recovery, durability, log compaction, synchronization, and performance measurement.

kminv is a database engine, not an application built on top of an existing database.

kminv is an embedded, single-instance database. Opening the same database concurrently from multiple instances or processes is unsupported and is actively rejected via exclusive file locking (`<log path>.lock`) and an in-process path guard.

### 1.2 Primary goals

* Implement a persistent key-value store from first principles.
* Maintain correctness across process restarts, write failures, and interrupted compactions.
* Separate authoritative storage from disposable in-memory state.
* Develop clear component boundaries and testable I/O seams (`storageFile`, `storageFS`).
* Reason explicitly about failure modes, data integrity, and synchronization.
* Validate every optimization against reproducible benchmarks.

### 1.3 Non-goals for V2.2.0

kminv V2.2.0 does not implement:

* SQL or general transactions with snapshot reads and read-modify-write isolation. Ordered atomic write batches are supported.
* A network server or distributed replication.
* Multiple processes accessing the same database simultaneously.
* A B-tree or LSM-tree on-disk storage architecture.
* Ordered iteration, range queries, or prefix scans (excluded from V2.2.0).
* Automatic eviction or expiration of keys.
* Encryption or cryptographic integrity protection.
* A general-purpose query language.

## 2. Core Design Principles

### 2.1 The log is authoritative

The append-only log is the authoritative record of mutations. It can also contain a complete, unacknowledged unit after a crash. The in-memory index is derived from the log and is reconstructed on startup.

### 2.2 Append instead of overwrite

An update appends a new record rather than modifying an earlier record in place.

```
SET("color", "red")     -> record at offset 12
SET("color", "blue")    -> record at offset 40
DELETE("color")         -> record at offset 81
```

The index points to the latest record for the key. Earlier records remain in the log until reclaimed by `Compact()`.

### 2.3 Correctness before optimization

The implementation prioritizes understandable behavior, explicit failure handling, and deterministic recovery over raw throughput. Optimizations are kept only when measurements justify their complexity.

### 2.4 Keep abstractions proportional to the project

kminv uses a single Go package. Components have clear responsibilities without introducing unnecessary packages or generic frameworks.

### 2.5 Validate at trust boundaries

Public API inputs are validated for clear errors. The record codec independently validates records before encoding and validates untrusted bytes before decoding.

The log and compaction layers never trust lengths, offsets, or operation codes read from disk without validation.

## 3. Supported Data Model

### 3.1 Keys and values

Keys and values are arbitrary byte sequences, not necessarily UTF-8 strings.

| Property | Rule |
| ----- | ----- |
| Key type | `[]byte` |
| Value type | `[]byte` |
| Minimum key length | 0 bytes |
| Maximum key length | 1,024 bytes |
| Minimum value length | 0 bytes |
| Maximum value length | 1,048,576 bytes (1 MiB) |
| Empty values | Allowed |
| Empty keys | Allowed |

Because keys may contain arbitrary bytes, the in-memory index uses `string(key)` as the map key. Go strings can contain arbitrary byte sequences, including zero bytes; they are not restricted to text.

### 3.2 Operations

The database supports three core data operations plus storage maintenance and diagnostics:

* **Set:** Store or replace the value associated with a key.
* **Get:** Retrieve the current value associated with a key.
* **Delete:** Remove a key from the logical database.
* **Write:** Apply an ordered batch of sets and deletes atomically.
* **Compact:** Rewrite the log with live records only and atomically replace the active log file.
* **Stats:** Capture an instantaneous snapshot of storage, recovery, compaction, and operation metrics.

The on-disk log stores only mutations: `SET` and `DELETE`. Reads do not create log records.

### 3.3 Operation constants

```go
const (
    OpSet    byte = 0x01
    OpDelete byte = 0x02
)
```

A record with an unknown operation code is invalid.

## 4. Public API

The public API is:

```go
var ErrDatabaseLocked = errors.New("database is already locked")

type Stats struct {
    // Storage layout (instantaneous gauges)
    LiveKeys      int
    FileSizeBytes int64
    LiveBytes     int64
    DeadBytes     int64
    BloatRatio    float64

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

type Option func(*options)

type AutoCompactConfig struct {
    MinFileSizeBytes int64
    SoftBloatRatio   float64
    HardBloatRatio   float64
    IdleWindow       time.Duration
    CheckInterval    time.Duration
    MaxBytesPerSec   int64
    OnError          func(error)
}

func Open(path string, opts ...Option) (*DB, error)
func WithAutoCompact(cfg AutoCompactConfig) Option

func (db *DB) Set(key, value []byte) error

func (db *DB) Get(key []byte) ([]byte, bool, error)

func (db *DB) Delete(key []byte) error

func (db *DB) Compact() error

func NewWriteBatch() *WriteBatch

func (b *WriteBatch) Set(key, value []byte)

func (b *WriteBatch) Delete(key []byte)

func (b *WriteBatch) Reset()

func (db *DB) Write(batch *WriteBatch) error

func (db *DB) Stats() Stats

func (s Stats) Sub(prev Stats) Stats

func (db *DB) Close() error
```

### 4.1 `Open`

Opens or creates a database at the supplied path.

Responsibilities:

1. Acquire the exclusive single-instance lock at `<log path>.lock` (rejecting duplicate opens from both the same process and other processes with `ErrDatabaseLocked`).
2. Remove orphan `<log path>.compact` and `<log path>.upgrade` files left by an interrupted operation.
3. Open or create the authoritative log, releasing the lock if opening fails.
4. Validate the file header.
5. Recover and validate the authoritative log sequentially using buffered I/O, repairing only a clearly incomplete final tail, and rebuild the bit-packed in-memory index and exact `liveBytes` accounting.
6. Upgrade a recovered format 1 log using a synced separate copy, then return a usable `DB`; release resources if initialization fails.

If unrecoverable corruption is detected, `Open` returns an error.

Without options, `Open` starts no background goroutine. `WithAutoCompact` enables periodic compaction. Zero values choose defaults of 4 MiB minimum file size, 0.30 soft bloat, 0.70 hard bloat, 500 ms idle window, and 250 ms check interval; `MaxBytesPerSec == 0` instead means unlimited. Invalid configurations fail before the database is opened. The callback runs on the scheduler goroutine and must not call `Close`, which waits for that goroutine.

### 4.2 `Set`

Stores a value for a key.

Rules:

* Validate the key and value lengths.
* Encode a `SET` record.
* Validate that the resulting `(offset, physicalSize)` fits within bit-packed index bounds before writing.
* Append the record to the log.
* Synchronize the log to durable storage using `File.Sync`.
* Update the in-memory index, `liveBytes`, `fileSize`, and `sets` counter only after the append and synchronization succeed.

An empty value is a valid value and remains distinguishable from a missing key.

### 4.3 `Get`

Returns:

* The value, `true`, and `nil` if the key exists.
* `nil`, `false`, and `nil` if the key does not exist.
* An error if the database cannot safely complete the operation.

The index provides both the latest record offset and its exact physical size. `Get` reads the entire record frame in a single `ReadAt` call (zero `Stat()` or separate length-prefix reads) and validates the checksum, operation, and key before returning its value.

The returned byte slice is independent of internal mutable buffers. A storage corruption error is never treated as a missing key.

### 4.4 `Delete`

Removes a key from the logical database.

Rules:

* Validate the key length.
* If the key exists, append and synchronize a `DELETE` record, then remove it from the index and subtract its old physical size from `liveBytes`.
* If the key does not exist, increment `deletes` and return success without appending a record.
* If appending or synchronizing fails, do not report a successful deletion.

### 4.5 `Compact`

Reclaims dead space from overwritten and deleted records by writing all live records to `<log path>.compact`, syncing the temporary file, and atomically replacing `<log path>`. See Section 10 for the full protocol and crash-state matrix.

### Atomic `WriteBatch`

`NewWriteBatch` creates an ordered list of set and delete operations. `Set` and `Delete` copy their input slices; `Write` validates the batch and commits it as one atomic unit. Operations on a repeated key take effect in order. A batch can be reset and reused after `Write` returns but is not safe for concurrent mutation or reuse during a write.

An encoded batch is limited to 16 MiB and 65,536 operations. Empty batches are successful no-ops on a healthy open database; a nil batch is an error. A batch provides atomic writes, not snapshot reads or a general read-modify-write transaction. Separate `Get` calls may observe different committed states.

### 4.6 `Stats` and `Stats.Sub`

`Stats()` takes a read lock and returns a metrics snapshot without disk I/O. `BloatRatio` is `DeadBytes / (FileSizeBytes - logHeaderSize)` (or `0` when the log contains no payload). The Get counter is atomic and may advance while the other fields are being read.

`Sub(prev)` subtracts cumulative counters (`Gets`, `Sets`, `Deletes`, `CompactionsCompleted`) while preserving the newer snapshot's instantaneous gauges (`LiveKeys`, `FileSizeBytes`, `LiveBytes`, `DeadBytes`, `BloatRatio`) and latest recovery/compaction metadata.

### 4.7 `Close`

Closes the database safely.

It must:

1. Stop commit admission and wait for accepted work; cancel and wait for the optional background scheduler.
2. Wait for any active manual compaction, then mark the instance closed while holding `db.mu`.
3. Close the log and release the single-instance lock even if log closure fails.
4. Return log-close and/or lock-release errors, preserving both via `errors.Join` when both fail.

Reads may continue while `Close` waits for active compaction; new writes are rejected after commit admission closes. Once marked closed, the instance remains terminally closed even if log closure or lock release returns an error. Repeated `Close()` calls return `nil`.

### 4.8 CLI boundary

The interactive client is a separate executable under `cmd/kminv` and imports `github.com/Pika-Gopher/kminv/v2`. It opens one database at startup and supports:

```
SET <key> <value>
GET <key>
DELETE <key>
HAS <key>
BATCH BEGIN
BATCH SET <key> <value>
BATCH DELETE <key>
BATCH COMMIT
BATCH DISCARD
COMPACT
STATS
HELP
EXIT
QUIT
```

The CLI enables automatic compaction only when started with `-auto-compact`. Startup flags configure minimum file size, soft and hard bloat ratios, idle window, check interval, and snapshot copy rate; options precede the database path. Zero values use API defaults except that a zero copy rate means unlimited. Background errors are printed to stderr. Settings are process-local. `COMPACT` uses the manual 50 MiB/s snapshot copy target. Run `kminv -help` for flag names.

Commands are case-insensitive. Arguments are separated by whitespace, and double quotes preserve spaces or represent empty arguments. Values are displayed as terminal text rather than a lossless binary representation. Invalid commands, argument counts, and unterminated quotes are reported while the session continues. `EXIT`, `QUIT`, EOF, and input errors close the database exactly once; close errors are returned to the CLI process.

During a batch, `GET` and `HAS` see committed state; ordinary `SET` and `DELETE` are rejected. Discard, exit, and EOF clear staged operations. A commit error also clears the staged batch and may report an unknown write outcome.

## 5. On-Disk Log Format

The database uses a binary append-only log. Format 2 preserves individual record encoding and adds frames for atomic batches.

### 5.1 File header

Every log starts with a 12-byte header.

| Field | Size | Encoding |
| ----- | ----- | ----- |
| Magic | 8 bytes | ASCII `MINIKVDB` |
| Version | 4 bytes | Unsigned big-endian integer; current value `2` |

An empty file is initialized with a new format 2 header. A nonempty file with a truncated header is an initialization error. An unrecognized magic or unsupported version is not silently repaired.

### 5.2 Record layout

Each record uses this exact layout:

| Field | Size | Description |
| ----- | ----- | ----- |
| Record length | 4 bytes | Big-endian unsigned integer |
| CRC-32 checksum | 4 bytes | Big-endian unsigned integer |
| Operation | 1 byte | `OpSet` or `OpDelete` |
| Key length | 4 bytes | Big-endian unsigned integer |
| Value length | 4 bytes | Big-endian unsigned integer |
| Key | Variable | Exactly `key_length` bytes |
| Value | Variable | Exactly `value_length` bytes |

All integer fields use big-endian encoding.

The record length excludes its own four-byte prefix but includes the checksum and every subsequent field:

$$
\text{record\_length} = 13 + \text{key\_length} + \text{value\_length}
$$

$$
\text{physical\_size} = 17 + \text{key\_length} + \text{value\_length}
$$

The maximum encoded record length is 1,049,613 bytes. The maximum physical record size is 1,049,617 bytes.

### 5.3 Checksum

The checksum uses Go's `hash/crc32` package with the IEEE CRC-32 polynomial. It covers the operation byte, key length, value length, key bytes, and value bytes, excluding the record-length prefix and the checksum field itself.

### 5.4 Record invariants

Before encoding or after decoding, a record must satisfy:

1. The operation is recognized (`OpSet` or `OpDelete`).
2. The key length is at most 1,024 bytes.
3. The value length is at most 1 MiB.
4. A `DELETE` record has an empty value.
5. A `SET` record may contain an empty value.
6. Encoded lengths exactly match the corresponding byte sequences.
7. The complete record fits within the supported maximum size.

The codec validates lengths before allocation or slicing so malformed records cannot cause unbounded allocations, integer overflow, or panics.

### 5.5 Atomic batch frame and upgrade

A format 2 log can contain standalone records and batch frames. All integer fields are big-endian:

| Field | Size | Meaning |
|---|---:|---|
| Magic | 4 bytes | ASCII `KMB2` |
| Total frame size | 4 bytes | Entire frame, including header and footer |
| Operation count | 4 bytes | Number of enclosed records |
| Header CRC-32 | 4 bytes | IEEE CRC-32 of the first 12 header bytes |
| Records | Variable | Ordinary encoded set and delete records, in order |
| Frame CRC-32 | 4 bytes | IEEE CRC-32 of the header and records |
| Footer magic | 4 bytes | ASCII `END2` |

Frames are limited to 16 MiB and 65,536 operations. The index points directly to individual records inside a frame, retaining the single-record lookup path. Frame overhead is counted as dead bytes and can be reclaimed by compaction.

Recovery validates the complete frame before applying its operations. A clearly incomplete trailing frame is truncated and synced; an invalid complete frame is rejected. A complete unacknowledged frame can survive a crash. CRC detects many forms of damage but cannot guarantee detection of every corruption.

Opening format 1 first recovers it, then copies the recovered log to `.upgrade` with a format 2 header, syncs and closes the copy, and publishes it through the log replacement path. Record offsets are unchanged. An interrupted operation may leave an orphan `.upgrade`, removed on the next open. This requires temporary disk space; older releases reject format 2, so retain a pre-upgrade backup if rollback is needed.

## 6. Shared Record Model

Record-related functions use one common model:

```go
type Record struct {
    Op    byte
    Key   []byte
    Value []byte
}
```

Codec functions:

```go
func encodeRecord(r Record) ([]byte, error)
func decodeRecord(data []byte) (Record, error)
```

The encoder validates the model before serialization, and the decoder validates encoded bytes before returning a model.

## 7. In-Memory Index

The index maps each key to a bit-packed `uint64` containing both the record offset and physical record size:

```go
index map[string]uint64
```

### 7.1 Bit-packed entry layout (`index.go`)

* **Lower 21 bits (`[0..20]`):** Physical record size in bytes (`17 + key_length + value_length`). Since the maximum physical record size is $1,049,617 < 2^{21}$ ($2,097,152$), every valid record fits without overflow.
* **Upper 43 bits (`[21..63]`):** Byte offset of the record's 4-byte length prefix in the log, supporting log files up to $2^{43}$ bytes (8 TiB).

`packIndexEntry(offset int64, size uint32) (uint64, error)` rejects out-of-bounds offsets (`offset < 0 || offset >= 1<<43`) and sizes (`size >= 1<<21`). `unpackIndexEntry(v uint64) (offset int64, size uint32)` extracts both values in two bitwise operations.

Because the map value remains 8 bytes (`uint64` vs. V1's `int64`), packing adds **zero extra memory per key** (~51.0 B/key at 100k keys) while unlocking two capabilities:

1. **1-syscall `Get()`:** `logFile.readRecordAt(offset, size)` fetches the exact record frame in a single `ReadAt` call instead of `Stat()` + prefix `ReadAt()` + payload `ReadAt()`.
2. **Exact $O(1)$ `liveBytes` accounting:** Overwrites subtract `oldSize` and add `newSize`; deletes subtract `oldSize`. `deadBytes` is derived strictly as `(fileSize - logHeaderSize) - liveBytes` (clamped at 0), preventing accounting drift.

### 7.2 Index update rules

For a successful `SET`:

1. Append the record.
2. Synchronize the log.
3. Update `db.index[k]` to the new packed entry, adjust `db.liveBytes`, and update `db.fileSize`.

For a successful `DELETE`:

1. Append the record.
2. Synchronize the log.
3. Subtract the old entry's size from `db.liveBytes`, delete `k` from `db.index`, and update `db.fileSize`.

The index is never updated before synchronization succeeds.

### 7.3 Read validation

`Get` validates the record read at `(offset, size)`—including declared length vs. read size, CRC-32 checksum, operation (`OpSet`), and key equality—and reports corruption on any mismatch.

## 8. Component Architecture

kminv lives in a single package named `kminv`, separated by responsibility:

### 8.1 `db.go` — Database coordinator

* Implements `Open`, `Get`, `Set`, `Delete`, `Close`, rollback, and buffered startup `recover()`.
* Coordinates the lock, filesystem seam (`storageFS`), log, bit-packed index, codec, and counters.

### 8.1.1 `batch.go` — Atomic writes and group commit

* Defines the ordered `WriteBatch` API and the bounded admission and commit queue.
* Groups independent recovery units for append and sync, then publishes their index updates together under the database lock.

### 8.2 `index.go` — Bit-packed index helpers

* Implements `packIndexEntry` and `unpackIndexEntry` with strict 43-bit offset and 21-bit size bounds enforcement.

### 8.3 `record.go` — Record codec

* Defines `Record`, operation constants, encoding/decoding, length validation, and IEEE CRC-32 verification.

### 8.4 `log.go` — Log storage

* Manages file header creation/validation, `WriteAt` appends (rejecting short writes), 1-syscall `readRecordAt(offset, size)`, legacy `readRecord(offset)`, `sync`, and `truncate`.
* Wraps the internal `storageFile` interface (`ReadAt`, `WriteAt`, `Stat`, `Sync`, `Truncate`, `Close`).

### 8.5 `fs.go`, `fs_unix.go`, `fs_windows.go` — Filesystem abstraction & atomic publish

* Defines `storageFS` (`OpenFile`, `Rename`, `Remove`, `SyncDir`, `NeedsCloseBeforeRename`).
* Unix (`//go:build unix`): `os.Rename` over the active log while keeping the old handle open, followed by `SyncDir` on the parent directory.
* Windows (`//go:build windows`): signals `NeedsCloseBeforeRename() == true` and calls `windows.MoveFileEx` with `MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH`.

### 8.6 `compact.go` — Online log compaction

* Implements heat-sorted pre-copy, delta replay, pacing, and atomic publication. It uses a 128 KiB buffered writer backed by `storageFile.WriteAt`.

`sketch.go` implements approximate read-heat tracking; `auto_compact.go` implements the opt-in scheduler and configuration.

### 8.7 `stats.go` — Storage diagnostics

* Defines `Stats`, `DB.Stats()`, and `Stats.Sub(prev)`.

### 8.8 `lock.go`, `lock_unix.go`, `lock_windows.go` — Single-instance locking

* Enforces single-instance ownership of `<log path>.lock` using an in-process normalized absolute-path map plus `syscall.Flock` (`LOCK_EX | LOCK_NB`) on Unix and `windows.LockFileEx` (`LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY`) on Windows.
* Leaves the 0-byte `.lock` file on disk after `Close()` to avoid inode-replacement races.

### 8.9 Tests

Tests live in the same package for direct access to internal seams:

* `record_test.go`
* `log_test.go`
* `index_test.go`
* `db_test.go`
* `recovery_test.go`
* `lock_test.go`
* `fault_injection_test.go`
* `compact_test.go`
* `verifiable_recovery_test.go`
* `stats_test.go`
* `db_bench_test.go`

## 9. Startup and Recovery

Recovery rebuilds logical state sequentially from the authoritative log.

### 9.1 Buffered sequential replay

`recover()` stats the file once, wraps `[logHeaderSize .. end)` in `io.NewSectionReader` and a 128 KB `bufio.Reader`, and reuses a single scratch buffer across records. This eliminates per-record `Stat()` and `ReadAt()` syscalls while keeping `storageFile` unchanged.

During replay:

* A valid `SET` packs `(offset, physicalSize)` into `db.index[key]` and adjusts `db.liveBytes`.
* A valid `DELETE` removes `key` from `db.index` and subtracts its previous physical size from `db.liveBytes`.
* `recoveryDuration`, `recoveryRecordsScanned`, and `recoveryBytesTruncated` are captured for `Stats()`.

### 9.2 Orphan temporary file cleanup

After acquiring `<log path>.lock` and before opening the log, `Open()` removes orphan `<log path>.compact` and `<log path>.upgrade` files if present (ignoring `os.ErrNotExist`).

### 9.3 Recoverable tail damage

The following cases are treated as an incomplete final append:

1. Fewer than 4 remaining bytes at EOF (partial record-length prefix).
2. A valid declared record length (`13 <= recordLength <= maxRecordLength`) whose frame extends beyond EOF.
3. A partial trailing batch header, or a valid batch header whose declared frame extends beyond EOF.

In these cases, recovery preserves all prior validated records, truncates the log to the exact last valid boundary (`offset`), calls `Sync()`, and continues startup.

### 9.4 Unrecoverable corruption

Startup fails if it encounters:

* An invalid or truncated file header, or unsupported format version.
* An unknown operation code or invalid CRC-32 checksum in a complete record.
* An invalid complete batch header, footer, checksum, record, or operation count.
* Inconsistent, impossible (`< 13`), or oversized (`> maxRecordLength`) record lengths.
* Corruption within the middle of the log.

Recovery never scans arbitrary bytes looking for a next record.

## 10. Online Crash-Safe Compaction (`Compact()`)

### 10.1 Execution protocol

1. Take the exclusive lock; reject closed, failed, or already-compacting databases. Copy index entries and capture the source log and file-size cutoff. Release the lock.
2. Estimate heat for the snapshot and sort entries by descending heat, breaking ties by key. Copy each verified live `SET` into `<log path>.compact` using a 128 KiB buffered writer, recording new offsets in a separate index. Foreground operations continue.
3. Flush and sync the snapshot without the database lock. Manual `Compact` targets an average pre-copy rate of 50 MiB/s; the automatic scheduler uses its configured rate. Pacing is based on elapsed time and bytes copied, not a token bucket. Stalls may permit catch-up bursts, and whole records can be read or written in bursts. Delta replay is not paced.
4. Take the exclusive lock. Sequentially read and validate all committed records appended since the cutoff, append them to the temporary log, and reconcile overwrites and deletes in the new index and live-byte count. Flush, sync again, and close the temporary log.
5. Atomically publish `<log path>.compact` over `<log path>`:
   * **Unix:** `Rename`, `SyncDir(parentDir)`, open the new `<log path>`, close the old handle.
   * **Windows:** Close the active `<log path>` handle (while keeping `<log path>.lock` held), call `MoveFileEx(..., MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)`, then reopen `<log path>`. The `SyncDir` abstraction is a no-op on Windows.
6. Install the new index, log handle, live-byte count, and file size; update compaction metrics; release the lock. Only one compaction runs at a time. The final replay, sync, and publication still block foreground operations; replayed delta records can themselves create dead bytes.

The optional scheduler checks bloat and size at its configured interval. It triggers immediately at the hard threshold, or at the soft threshold after the idle window since the last successful log mutation. It skips an already-running compaction and reports other background errors through `OnError` if supplied.

### 10.2 Read heat

Each DB has a fixed 4 × 4,096 array of atomic 32-bit counters. A successful `Get` increments one counter in each row; estimated heat is their minimum. The process-local hash seed and sketch are not persisted. Collisions make heat approximate. Every 100,000 completed hits or misses, the triggering reader halves the counters using atomic compare-and-swap; concurrent decay is approximate and adds work to that reader.

### 10.3 Crash-state matrix

| Crash / Failure Point | State on Disk | Behavior on Next `Open()` / Running Instance |
|---|---|---|
| Mid-write to `.compact` | Old `data.log` intact; partial `.compact` exists | Running DB cleans temp file and remains usable; if process crashed, next `Open()` deletes orphan `.compact` and recovers intact `data.log`. |
| `.compact` written, `Sync()` fails | Old `data.log` intact; unsynced `.compact` exists | Running DB cleans temp file and remains usable; if process crashed, next `Open()` deletes orphan `.compact` and recovers intact `data.log`. |
| `.compact` synced, `Rename` fails | Old `data.log` intact; valid `.compact` exists | Unix: running DB removes `.compact` and remains usable. Windows: active handle was closed before replace, so running DB enters `failed`. Next `Open()` removes orphan `.compact` and recovers intact `data.log`. |
| `Rename` succeeds, `SyncDir` or reopen fails | New compacted `data.log` is in place | Running DB enters terminal `failed` state; next `Open()` recovers the compacted `data.log` cleanly. |
| `Rename` succeeds but closing the old Unix handle fails | New compacted `data.log` is in place; the old index has not been installed for it | Running DB enters terminal `failed` state; close and reopen to recover the published log. |
| Orphan `.compact` left from prior crash | `data.log` intact; stale `.compact` exists | `Open()` deletes `<log path>.compact` after acquiring `<log path>.lock`. |

## 11. Write Durability and Failure Handling

### 11.1 Mutation ordering

1. Validate the request, reserve queue capacity, and encode its record or batch frame.
2. Enqueue it as a separate recovery unit. A leader groups already-waiting requests without an artificial collection delay; an individual batch is not split.
3. Under the database lock, record `previousEnd`, validate prospective index offsets, and append the cohort. Short writes are errors.
4. Call `File.Sync` once for the cohort, then publish its index and accounting updates.
5. Release the lock and notify callers. Independent requests share a sync, not a transaction.

Queue reservations are bounded to 64 MiB of encoded data and 65,536 operations; an active cohort is bounded separately to 16 MiB and 65,536 operations. Caller-owned batch data and allocation overhead are outside those limits. A separate queue mutex permits admission while a prior cohort syncs; writers wait for capacity and wake when admission closes.

### 11.2 Failed writes and ambiguous outcomes

If appending or synchronizing fails:

1. Do not update the index.
2. Attempt to truncate the log back to `previousEnd`.
3. Synchronize the truncation.

Outcome rules:

* **Rollback confirmed (truncate + rollback sync succeed):** Restore `db.fileSize = previousEnd`, return the original mutation error, and permit further operations.
* **Rollback unconfirmed (truncate or rollback sync fails):** Transition to terminal `failed` state (`db.failed`); affected writes return an error matching `ErrWriteOutcomeUnknown`. Later operations rejected by the failed instance match `ErrDatabaseFailed`.
* **Ambiguous write outcomes:** A complete checksum-valid unit may remain on disk after an unconfirmed rollback and be recovered on the next `Open()`. A post-sync publication failure also yields an unknown outcome. A crash or lost response can leave an outcome unknown even without a returned error. Close, reopen, and inspect application state before deciding whether to retry.

### 11.3 Failed-state behavior

`Get`, `Set`, `Delete`, and `Compact` return errors while `db.failed != nil`. `Stats` and `Close` remain permitted.

## 12. Concurrency and Lifecycle

### 12.1 In-process concurrency model

`db.mu` is an `RWMutex`. `Get` and `Stats` hold a read lock, while mutations, `Close`, and the snapshot and publish portions of compaction use the write lock. Get counts and heat counters are atomic. Readers and writers can run during pre-copy, but final delta replay and publication are exclusive.

### 12.2 Single-instance locking

Enforced on `<log path>.lock` via an in-process normalized absolute-path map (case-folded on Windows) plus OS non-blocking exclusive locks (`flock` on Unix, `LockFileEx` on Windows). The path normalization does not resolve symbolic links. Abnormal process termination automatically releases the OS lock. Exclusivity depends on filesystem locking semantics and is not guaranteed across NFS/SMB.

### 12.3 Close semantics

`Close` stops new commit admission, wakes waiting writers, and waits for accepted cohorts. It cancels and waits for the optional scheduler and waits for active compaction. It then marks the DB closed, closes the log, and releases the file lock even if log closure fails. Repeated calls return `nil`.

## 13. Historical Note: Index Snapshots (Removed in V1.1.0)

V1.0 implemented an index snapshot sidecar (`<log path>.index`) written on `Close()` and validated on `Open()`. Benchmarks showed snapshot validation made `Open()` **~3x slower** than direct sequential replay. Snapshots were removed in V1.1.0, and startup performance is now addressed directly in V2.0.0 through buffered sequential recovery (~60x faster) and crash-safe log compaction.

## 14. Error Handling

Errors preserve context via `fmt.Errorf("%w", ...)` and `errors.Join`. Categories include oversized keys/values, index-entry bounds errors, `ErrDatabaseLocked`, closed or failed database instances, I/O and short-write failures, codec and checksum errors, unsupported log headers, and unrecoverable corruption. A missing key is not an error; a corrupt record is never treated as a missing key.

## 15. Testing Strategy

Correctness is verified under standard runs and `go test -race ./...`:

* **Unit & API suites:** `record_test.go`, `log_test.go`, `index_test.go`, `db_test.go`, `recovery_test.go`, `lock_test.go`, `stats_test.go`, and `cmd/kminv/repl_test.go`.
* **Fault-injection suites:** `fault_injection_test.go` (mutation partial writes, short writes, sync failures, rollback failures, ambiguous write outcomes) and `compact_test.go` (full compaction crash-state matrix across Unix and Windows replace semantics).
* **Model-checked verifiable recovery (`verifiable_recovery_test.go`):** `TestVerifiableRecoveryMatrix` drives randomized `Set`, overwrite, empty-value `Set`, `Delete`, and `Compact` sequences across 10 crash scenarios × 3 deterministic `math/rand/v2` seeds (30 subtests) using `storageFS`. After simulating an abrupt crash, it reopens the database on the real OS filesystem and asserts exact equality against a two-state reference oracle (`committed` or, for ambiguous sync+rollback crashes, `committed + inFlight`), then runs post-crash mutations and `Compact()` to confirm ongoing integrity.
* **Online compaction:** race-tested readers and writers, concurrent mutations at injected failure points, scheduler cancellation and errors, and subprocess termination at snapshot sync, final sync, and publication boundaries. Process termination tests do not simulate power loss.

### 15.1 Benchmarks (`db_bench_test.go`)

Run with:

```
go test -run='^$' -bench='.' -benchmem -count=6 -timeout=0 .
```

The suite uses `for b.Loop()` (Go 1.24+) and reports `MB-disk`, `%-bloat`, `MB-reclaimed`, `heap-bytes/key`, and `p50/p95/p99-us` via `b.ReportMetric`.

**V1.1.0 vs. V2.0.0 observed results** (`windows/amd64`, `13th Gen Intel(R) Core(TM) i7-13700HX`, `-count=6`, 16-byte keys, 256-byte values unless noted):

| Benchmark | V1.1.0 Baseline | V2.0.0 (`-count=6`) |
|---|---|---|
| `BenchmarkDBSet` | 0.22–0.25 ms/op; 834 B/op; 6 allocs | 0.11–0.24 ms/op; 833–834 B/op; 6 allocs |
| `BenchmarkDBGetExisting` | 15.93–17.89 µs/op; 708 B/op; 5 allocs | 2.93–3.18 µs/op; 592 B/op; 3 allocs |
| `BenchmarkDBGetMissing` | 31.18–33.83 ns/op; 0 B/op; 0 allocs | 23.04–64.07 ns/op; 0 B/op; 0 allocs |
| `BenchmarkDBDeleteExisting` | 0.21–0.27 ms/op; 289 B/op; 4 allocs | 0.12–0.26 ms/op; 289 B/op; 4 allocs |
| `BenchmarkDBGetScaling` (1k / 10k / 100k) | 14.97–15.59 / 15.44–17.88 / 16.79–32.15 µs | 3.07–3.97 / 3.09–3.61 / 3.27–3.89 µs |
| `BenchmarkDBIndexHeapPerKey` (1k / 10k / 100k) | ~68.0 / ~59.8 / ~51.0 B/key | ~68.1 / ~59.8 / ~51.0 B/key |
| `BenchmarkDBOpen` (1k keys) | 25.13–38.80 ms; 840 KB; 7,044 allocs | 0.52–0.58 ms; 532 KB; 3,051 allocs |
| `BenchmarkDBOpen` (10k keys) | 362–390 ms; 8.17 MB; 70,121 allocs | 8.27–13.07 ms; 3.89 MB; 30,116 allocs |
| `BenchmarkDBOpen` (100k keys) | 3.42–3.65 s; 79.9 MB; 700,710 allocs | 43.91–109.08 ms; 35.95 MB; 300,590 allocs |
| `BenchmarkDBOpenDeadBytesSweep` (0% / 50% / 80% dead) | — | 3.97–8.77 ms / 16.87–22.31 ms / 38.75–48.11 ms |
| `BenchmarkDBOverwriteHotKeyChurn` (`Open`, before → after) | — | 7.96–11.35 ms (3.03 MB, 90.9% bloat) → 1.37–1.63 ms (0.28 MB, 0% bloat) |
| `BenchmarkDBDeleteHeavyOpen` (`Open`, before → after) | — | 4.82–14.16 ms (3.01 MB, 81.7% bloat) → 0.82–0.95 ms (0.55 MB, 0% bloat) |
| `BenchmarkDBCompact` (10k / 50k / 100k live, 50% bloat) | — | 61–68 ms (2.76 MB) / 255–304 ms (13.78 MB) / 533–603 ms (27.56 MB reclaimed) |

**V2.0.0 Linux baseline** (`linux/amd64` on WSL2 ext4, `13th Gen Intel(R) Core(TM) i7-13700HX`, `-count=6`; recorded for nanosecond `clock_gettime` percentile accuracy and V2.1.0+ `benchstat` diffs):

| Benchmark | V2.0.0 Linux/WSL2 (`-count=6`) |
|---|---|
| `BenchmarkDBSet` | 0.77–1.38 ms/op; 1,024–1,027 B/op; 6 allocs |
| `BenchmarkDBGetExisting` | 0.51–0.65 µs/op; 592 B/op; 3 allocs |
| `BenchmarkDBGetMissing` | 23.81–28.47 ns/op; 0 B/op; 0 allocs |
| `BenchmarkDBDeleteExisting` | 0.90–1.42 ms/op; 480 B/op; 4 allocs |
| `BenchmarkDBGetScaling` (1k / 10k / 100k) | 0.63–0.76 / 0.71–0.86 / 0.67–0.92 µs |
| `BenchmarkDBGetValueSizes` (64 B: 1k / 10k / 100k) | 0.57–0.73 / 0.52–0.67 / 0.57–0.68 µs; 192 B/op; 3 allocs |
| `BenchmarkDBGetValueSizes` (4 KB: 1k / 10k / 100k) | 3.52–4.16 / 3.39–4.03 / 2.68–4.13 µs; 8,976 B/op; 3 allocs |
| `BenchmarkDBIndexHeapPerKey` (1k / 10k / 100k) | ~68.0 / ~59.8 / ~51.0 B/key |
| `BenchmarkDBOpen` (1k / 10k / 100k keys) | 0.35–0.59 ms / 4.52–6.39 ms / 44.24–61.77 ms |
| `BenchmarkDBOpenDeadBytesSweep` (0% / 50% / 80% dead) | 4.67–6.52 ms / 9.73–12.71 ms / 20.51–30.79 ms |
| `BenchmarkDBOverwriteHotKeyChurn` (`Open`, before → after) | 3.57–4.18 ms (3.03 MB, 90.9% bloat) → 0.44–0.54 ms (0.28 MB, 0% bloat) |
| `BenchmarkDBDeleteHeavyOpen` (`Open`, before → after) | 4.51–6.71 ms (3.01 MB, 81.7% bloat) → 0.80–1.01 ms (0.55 MB, 0% bloat) |
| `BenchmarkDBMixedWorkload` (80r/20w uniform / zipf) | p50 1.50–1.90 µs, p95 1.02–1.89 ms, p99 1.56–4.24 ms / p50 1.29–1.54 µs, p95 0.99–1.70 ms, p99 1.59–3.68 ms |
| `BenchmarkDBMixedWorkload` (95r/5w uniform / zipf) | p50 0.83–1.03 µs, p95 444–590 µs, p99 1.29–2.82 ms / p50 0.64–0.84 µs, p95 394–562 µs, p99 1.30–2.15 ms |
| `BenchmarkDBCompact` (10k / 50k / 100k live, 50% bloat) | 16–19 ms (2.76 MB) / 84–107 ms (13.78 MB) / 161–189 ms (27.56 MB reclaimed) |

The repository also includes opt-in GB-scale tests in `scale_test.go`, `cache_compare_linux_test.go`, and `bench/peer/scale_test.go`. The cache test compares the same Zipfian trace across random and heat-packed layouts and reports process storage reads and system-wide swap counters. Its Linux eviction hint is advisory, and WSL guest storage reads can be served by the host cache. Exploratory runs are workload-specific and are not a general performance guarantee; run the tests on the target system before drawing conclusions.

### 15.2 V2.2 performance comparisons

These are exploratory measurements, not universal performance guarantees. Tests ran in WSL2 Linux/amd64 with Go 1.26 on an Intel i7-13700HX. Filesystem caching, durability implementation, background work, and system load affect results. The KMinV revisions were v2.0 `f102b5ed`, v2.1 `0621bd4b`, and v2.2 `b6be0dbf`.

**Version microbenchmarks.** Six alternating one-second samples per version used 256-byte values, one key per writer, and synchronous writes. Numbers are medians; the write figures are aggregate benchmark time per operation, not individual request latency. The cached `Get` uses one hot key.

| Version | One writer, µs/op | 16 writers, µs/op | Cached Get, ns/op |
|---|---:|---:|---:|
| v2.0 | 589 | 582 | 431 |
| v2.1 | 542 | 602 | 481 |
| v2.2 | 600 | 86 | 517 |

The v2.2 16-writer median corresponds to about 11,583 operations/s versus 1,662 for v2.1 (approximately 7×). Group commit amortizes syncs in this workload. The short samples did not establish a clear v2.1/v2.2 difference for single-writer time or cached `Get`; they also do not imply that every workload improves.

The following table reports individual request latency for the same 16-writer test, as the median of each percentile across the six samples. Syncs per operation are likewise the sample median; these values are not the same as the aggregate time per operation above.

| Version | Write p50 | Write p95 | Write p99 | Syncs/op |
|---|---:|---:|---:|---:|
| v2.0 | 8.25 ms | 15.64 ms | 22.01 ms | 1.000 |
| v2.1 | 9.17 ms | 13.61 ms | 16.75 ms | 1.000 |
| v2.2 | 1.16 ms | 2.71 ms | 4.35 ms | 0.125 |

**Large Zipfian dataset.** Each run loaded 118,784 keys with 64 KiB values (7.25 GiB logical data), warmed up 10,000 reads, then measured 40,000 read-only and 40,000 mixed operations with four workers. The mixed workload uses 95% reads and 5% synchronous writes. The table gives the median and range of three runs in operations/s. Throughput includes full-value validation, while per-call timings exclude validation. The KMinV versions were alternated; Pebble ran afterward.

| Engine | Read-only median (range), ops/s | Mixed median (range), ops/s | Initial reopen range |
|---|---:|---:|---:|
| v2.0 | 15,605 (11,161–20,149) | 9,343 (2,630–10,255) | 16.7–44.4 s |
| v2.1 | 43,108 (42,720–52,754) | 12,537 (2,798–14,807) | 7.4–54.7 s |
| v2.2 | 48,299 (40,679–53,458) | 14,219 (3,275–14,903) | 7.0–39.5 s |
| Pebble 1.1.5 | 25,639 (22,126–29,161) | 7,656 (7,395–9,995) | 0.12–0.16 s |

The read trace touched 9,212 distinct keys, roughly 576 MiB of values, within the larger database. Guest and host caches were not controlled; the results do not measure a 7.25 GiB cold working set. There was substantial system drift: the third KMinV round was much slower for the mixed workload, and Pebble's trials were not interleaved. Pebble uses a different storage architecture and automatic background compaction; reopen and throughput figures are observations under these conditions, not a definitive engine ranking.

For v2.2, individual call latencies are shown below as the median of the three per-run percentiles; the last column gives the range of per-run p99 values. These measurements exclude full-value validation and do not include compaction.

| Workload and operation | p50 | p95 | p99 | p99 range across runs |
|---|---:|---:|---:|---:|
| Read-only GET | 0.023 ms | 0.313 ms | 0.778 ms | 0.530–1.414 ms |
| 95/5 mixed GET | 0.030 ms | 1.230 ms | 2.234 ms | 2.083–11.312 ms |
| 95/5 mixed SET | 1.227 ms | 2.837 ms | 3.655 ms | 3.507–15.940 ms |

**Foreground operations during manual compaction.** Four workers used the same Zipfian distribution and a 20 ms think time. V2.0 stopped foreground calls for its compaction; v2.1 and v2.2 performed foreground operations during online copy. Results below are ranges over three trials; GET p99 values refer to individual calls, not aggregate throughput.

| Version | Compaction duration | GET p99 | Longest observed GET or SET |
|---|---:|---:|---:|
| v2.0 | 86–156 s | Not meaningful: four GET samples per run | 86–156 s (GET) |
| v2.1 | 150–167 s | 8.0–13.9 ms | 3.8–5.7 s |
| v2.2 | 150–170 s | 10.3–13.2 ms | 3.3–5.8 s |

Online compaction substantially reduced the period of total foreground blocking compared with v2.0 in this test. It did not establish a v2.2 latency improvement over v2.1. Long writes can hold the database lock during sync; compaction's final replay and publication also need exclusive access. Pebble's compaction was not measured as an equivalent manual operation.

**Peer microbenchmarks.** Separate, sequential, unpaired WSL runs compared KMinV v2.2, Bitcask v2.2.0, bbolt v1.5.1, and Pebble v1.1.5. Each result is the median of three one-second samples using 256-byte values. Writes request synchronous durability; bbolt uses a transaction per write. Cached reads return caller-owned values. These tests did not control equivalent compaction or establish general rankings.

| Engine | One writer, µs/op | Four writers, µs/op | 16 writers, µs/op | Cached Get, ns/op |
|---|---:|---:|---:|---:|
| KMinV v2.2 | 1,050 | 654 | 190 | 747 |
| Bitcask | 1,443 | 1,477 | 1,356 | 23,810 |
| bbolt | 781 | 1,004 | 945 | 1,017 |
| Pebble | 982 | 550 | 139 | 402 |

The peer microbenchmarks and large-dataset test cover selected workloads rather than a comprehensive comparison of engines, storage devices, cache conditions, crash behavior, or production configurations.

## 16. Implementation Summary

The major design choices followed the same embedded, single-instance model:

| Version | Decision and reason | Main tradeoff |
|---|---|---|
| v1.0 | Use an append-only log as authoritative storage and rebuild the in-memory index on open. | Simple recovery model, with startup replay and dead log records. |
| v1.1 | Remove index snapshots after the measured validation cost exceeded replay; enforce single-instance locking and introduce fault-injection seams. | Startup still depends on log replay; local locking limits concurrent access to one instance. |
| v2.0 | Pack offset and size into index entries, buffer recovery, and compact the log to improve reads, startup, and space reclamation. | The packed representation limits offsets and sizes; original compaction blocked foreground operations. |
| v2.1 | Allow concurrent reads and copy the compaction snapshot online, then reconcile concurrent writes under the lock. | Foreground operations can continue during copying, but final publication and slow synchronous writes can still block them. |
| v2.2 | Frame batches as atomic recovery units and share syncs between independent concurrent writes. | Format 1 databases require a one-way upgrade; queue and framing add overhead, and a batch is not a general transaction. |

The sections below summarize the implementation history; earlier sections describe the current format and failure behavior. This is a record of the main decisions, not an exhaustive log of every experiment or rejected alternative.

### V1.0 — Core Storage Engine

* Record codec with CRC-32 framing, append-only log, public API, sequential recovery, CLI REPL, and baseline benchmarks.

### V1.1.0 — Reliability, Hardening, and Simplification

* Removed `.index` snapshots after benchmarks proved ~3x slower startups.
* Enforced cross-process and in-process single-instance locking.
* Introduced `storageFile` seam and `fault_injection_test.go`.

### V2.0.0 — Core Compaction, Fast Recovery & Verifiable Durability

* Replaced `map[string]int64` with bit-packed `map[string]uint64` (`index.go`), adding exact `liveBytes`/`deadBytes` tracking and 1-syscall `Get()` (`readRecordAt`), cutting `Get()` latency ~5.5x and reducing allocs from 5 to 3.
* Replaced per-record `recover()` I/O with a 128 KB buffered sequential scanner, speeding up 100k-key `Open()` by ~40–80x and cutting recovery allocations by 55%.
* Added `storageFS` (`fs.go`, `fs_unix.go`, `fs_windows.go`) and crash-safe synchronous `Compact()` (`compact.go`) with orphan `.compact` cleanup and full crash-state matrix coverage (`compact_test.go`).
* Added `TestVerifiableRecoveryMatrix` (`verifiable_recovery_test.go`), testing 30 seeded differential crash cases across mutation and compaction fault points.
* Added `DB.Stats()`, `Stats.Sub()`, and CLI `COMPACT` / `STATS` commands.
* Migrated `db_bench_test.go` to `b.Loop()` with workload-driven compaction, bloat-sweep, and mixed Zipfian benchmarks across Windows and Linux (WSL2).

### V2.1.0 — Online Compaction and Concurrent Reads

* Added parallel reads, atomic read metrics, and bounded read-heat tracking.
* Added heat-sorted paced pre-copy, delta replay, and opt-in automatic compaction.
* Added concurrency, fault, process-termination, and large-scale comparison tests. WSL race tests and the native Windows database test suite have passed; macOS test binaries have been cross-compiled but not run on macOS.

### V2.2.0 - Atomic Batches and Group Commit

Atomic `WriteBatch` operations group ordered sets and deletes into one recoverable unit. The CLI stages them explicitly; reads see committed state, and separate reads do not form a snapshot. Concurrent `Set`, `Delete`, and `Write` requests can share a sync without becoming one transaction. A separate queue mutex permits admission during a sync; no artificial delay is added to gather work. Queue reservations are bounded to 64 MiB and 65,536 operations; a cohort is bounded separately to 16 MiB and 65,536 operations. Caller-owned data and the active cohort are outside the queue bound.

Each cohort appends its independent units, syncs, then publishes index updates under the database lock. A confirmed rollback returns an error without publishing; an unconfirmed rollback or post-sync publication failure returns `ErrWriteOutcomeUnknown` and puts the instance in a failed state. Later rejected operations report `ErrDatabaseFailed`. An unacknowledged write can survive a crash, so callers need their own idempotency strategy. Compaction copies live records without original frame overhead, then replays concurrent standalone records and whole batch frames. Frame overhead counts as dead bytes and is reclaimable by later compaction.

Windows replacement retries access-denied and sharing-violation failures up to 10 times, with 5 ms pauses between attempts; persistent failures are reported. The nominal pauses total 50 ms, but scheduling and filesystem calls can take longer. WSL scale tests observed occasional multi-second foreground pauses during compaction, including slow write syncs that block reads. Periodic pre-copy sync was explored only in test code and is not part of production. Process-termination tests do not simulate power loss; validate latency and durability assumptions on deployment storage.

## 17. Design Risks and Trade-offs

* **Online compaction pauses:** Snapshot cloning and final delta replay, sync, rename, reopen, and old-handle close require exclusive access. A large delta or slow filesystem can still produce long pauses. An initial snapshot sync outside the lock reduces the amount of dirty data left for the final sync, at the cost of an additional sync and a potentially larger delta.
* **Pacing:** The average-rate limiter is simple but allows catch-up bursts following stalls. Manual compaction targets 50 MiB/s; auto-compaction is configurable. Slower pre-copy can increase the final delta.
* **Read heat:** A fixed 64 KiB approximate sketch avoids per-key growth; collisions and non-atomic whole-sketch decay can affect ordering. Decay adds work to the read that triggers it.
* **Synchronous writes:** A cohort sync provides a clear durability boundary but can limit throughput and block reads while storage is slow. Group commit can share that sync among concurrent writes; individual write latency depends on the workload and storage.
* **Disk read per lookup:** Keeping values out of RAM holds index memory to ~51.0 B/key at 100k keys while 1-syscall `Get()` keeps lookups at ~3 µs on Windows and ~0.5–0.9 µs on Linux from the OS page cache.
* **Local-filesystem locking and directory durability:** OS file locking (`flock` / `LockFileEx`) is reliable on local filesystems but not guaranteed across NFS/SMB. Parent-directory syncing is performed during Unix compaction replacement, not initial file creation.

## 18. Design Summary

kminv V2.2.0 is an embedded, single-instance key-value storage engine built around an append-only CRC-32 binary log and a bit-packed in-memory hash index. It supports atomic write batches and group commit for concurrent mutations.

The log remains authoritative and is rebuilt via buffered sequential replay on startup. Single-instance locking prevents concurrent corruption; mutations are synchronized before updating the index; failed writes roll back or enter a terminal failed state. Reads run concurrently, and heat-sorted online compaction copies while foreground operations continue, then reconciles the delta and publishes under an exclusive lock. Automatic compaction is opt-in.
