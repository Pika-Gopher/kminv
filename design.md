# kminv — Design Specification

**Version:** 2.0.0

**Language:** Go

**Project type:** Persistent, embedded key-value database

**Status:** V2.0.0 release — bit-packed `uint64` index, 1-syscall `Get()`, buffered sequential recovery, crash-safe synchronous `Compact()`, verifiable crash-recovery matrix, `Stats()`, and workload-driven benchmarks.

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

### 1.3 Non-goals for V2.0.0

kminv V2.0.0 does not implement:

* SQL, transactions, or multi-key atomic operations.
* A network server or distributed replication.
* Multiple processes accessing the same database simultaneously.
* A B-tree or LSM-tree on-disk storage architecture.
* Concurrent read paths (`sync.RWMutex`), heat-packed online compaction, or automatic background compaction (planned for V2.1.0).
* Ordered iteration, range queries, or prefix scans (planned for V2.2.0).
* Automatic eviction or expiration of keys.
* Encryption or cryptographic integrity protection.
* A general-purpose query language.

## 2. Core Design Principles

### 2.1 The log is authoritative

The append-only log contains the history of committed mutations. The in-memory index is derived from that history and is reconstructed directly from the log on startup.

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

func Open(path string) (*DB, error)

func (db *DB) Set(key, value []byte) error

func (db *DB) Get(key []byte) ([]byte, bool, error)

func (db *DB) Delete(key []byte) error

func (db *DB) Compact() error

func (db *DB) Stats() Stats

func (s Stats) Sub(prev Stats) Stats

func (db *DB) Close() error
```

### 4.1 `Open`

Opens or creates a database at the supplied path.

Responsibilities:

1. Acquire the exclusive single-instance lock at `<log path>.lock` (rejecting duplicate opens from both the same process and other processes with `ErrDatabaseLocked`).
2. Remove any orphan `<log path>.compact` file left behind by an interrupted prior compaction.
3. Open or create the authoritative log, releasing the lock if opening fails.
4. Validate the file header.
5. Recover and validate the authoritative log sequentially using buffered I/O, repairing only a clearly incomplete final tail, and rebuild the bit-packed in-memory index and exact `liveBytes` accounting.
6. Return a usable `DB` instance only after successful initialization; release both the log handle and the lock if recovery fails.

If unrecoverable corruption is detected, `Open` returns an error.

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

### 4.6 `Stats` and `Stats.Sub`

`Stats()` acquires `db.mu` and returns a point-in-time value snapshot with zero disk I/O and zero background goroutines. `BloatRatio` is `DeadBytes / (FileSizeBytes - logHeaderSize)` (or `0` when the log contains no payload).

`Sub(prev)` subtracts cumulative counters (`Gets`, `Sets`, `Deletes`, `CompactionsCompleted`) while preserving the newer snapshot's instantaneous gauges (`LiveKeys`, `FileSizeBytes`, `LiveBytes`, `DeadBytes`, `BloatRatio`) and latest recovery/compaction metadata.

### 4.7 `Close`

Closes the database safely.

It must:

1. Mark the instance closed while holding `db.mu`, preventing new operations from beginning.
2. Close the log file.
3. Release the single-instance lock even if closing the log file returns an error.
4. Return log-close and/or lock-release errors, preserving both via `errors.Join` when both fail.

The instance remains terminally closed after `Close()` begins, including when log closure or lock release returns an error. Repeated `Close()` calls are no-ops and return `nil`.

### 4.8 CLI boundary

The interactive client is a separate executable under `cmd/kminv` and imports the root `kminv` package. It opens one database at startup and supports:

```
SET <key> <value>
GET <key>
DELETE <key>
HAS <key>
COMPACT
STATS
HELP
EXIT
QUIT
```

Commands are case-insensitive. Arguments are separated by whitespace, and double quotes preserve spaces or represent empty arguments. Values are displayed as terminal text rather than a lossless binary representation. Invalid commands, argument counts, and unterminated quotes are reported while the session continues. `EXIT`, `QUIT`, EOF, and input errors close the database exactly once; close errors are returned to the CLI process.

## 5. On-Disk Log Format

The database uses a binary append-only log (format unchanged from V1.x; V1.x logs are directly compatible with V2.0.0).

### 5.1 File header

Every log starts with a 12-byte header.

| Field | Size | Encoding |
| ----- | ----- | ----- |
| Magic | 8 bytes | ASCII `MINIKVDB` |
| Version | 4 bytes | Unsigned big-endian integer; value `1` |

A missing or truncated header is an initialization error. An unrecognized magic or unsupported version is not silently repaired.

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

### 8.6 `compact.go` — Synchronous log compaction

* Implements `DB.Compact()`, streaming verified live records through a 128 KB `bufio.Writer` (backed by an `offsetWriter` over `storageFile.WriteAt`) into `<log path>.compact`, syncing, closing, and publishing atomically.

### 8.7 `stats.go` — Storage diagnostics

* Defines `Stats`, `DB.Stats()`, and `Stats.Sub(prev)`.

### 8.8 `lock.go`, `lock_unix.go`, `lock_windows.go` — Single-instance locking

* Enforces single-instance ownership of `<log path>.lock` using an in-process canonical-path map plus `syscall.Flock` (`LOCK_EX | LOCK_NB`) on Unix and `windows.LockFileEx` (`LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY`) on Windows.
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

### 9.2 Orphan compaction file cleanup

After acquiring `<log path>.lock` and before opening the log, `Open()` removes `<log path>.compact` if it exists (ignoring `os.ErrNotExist`).

### 9.3 Recoverable tail damage

The following cases are treated as an incomplete final append:

1. Fewer than 4 remaining bytes at EOF (partial record-length prefix).
2. A valid declared record length (`13 <= recordLength <= maxRecordLength`) whose frame extends beyond EOF.

In these cases, recovery preserves all prior validated records, truncates the log to the exact last valid boundary (`offset`), calls `Sync()`, and continues startup.

### 9.4 Unrecoverable corruption

Startup fails if it encounters:

* An invalid or truncated file header, or unsupported format version.
* An unknown operation code or invalid CRC-32 checksum in a complete record.
* Inconsistent, impossible (`< 13`), or oversized (`> maxRecordLength`) record lengths.
* Corruption within the middle of the log.

Recovery never scans arbitrary bytes looking for a next record.

## 10. Synchronous Crash-Safe Compaction (`Compact()`)

### 10.1 Execution protocol

1. Acquire `db.mu` (reject if closed or in `failed` state).
2. Create `<log path>.compact` (`O_RDWR | O_CREATE | O_TRUNC`) and write the 128-byte-buffered 12-byte log header via a 128 KB `bufio.Writer`.
3. Iterate `db.index`, reading each live record via `readRecordAt(offset, size)`, verifying its CRC-32, `OpSet`, and key match, writing the raw validated frame to `<log path>.compact`, and recording its new packed `(writeOffset, size)` in `newIndex`.
4. Flush the writer, call `Sync()` on `<log path>.compact`, and close it.
5. Atomically publish `<log path>.compact` over `<log path>`:
   * **Unix:** `Rename`, `SyncDir(parentDir)`, open the new `<log path>`, close the old handle.
   * **Windows:** Close the active `<log path>` handle (while keeping `<log path>.lock` held), `MoveFileEx(..., MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)`, `SyncDir`, reopen `<log path>`.
6. Swap `db.log`, `db.index = newIndex`, `db.liveBytes`, `db.fileSize`, and update compaction metrics.

### 10.2 Crash-state matrix

| Crash / Failure Point | State on Disk | Behavior on Next `Open()` / Running Instance |
|---|---|---|
| Mid-write to `.compact` | Old `data.log` intact; partial `.compact` exists | Running DB cleans temp file and remains usable; if process crashed, next `Open()` deletes orphan `.compact` and recovers intact `data.log`. |
| `.compact` written, `Sync()` fails | Old `data.log` intact; unsynced `.compact` exists | Running DB cleans temp file and remains usable; if process crashed, next `Open()` deletes orphan `.compact` and recovers intact `data.log`. |
| `.compact` synced, `Rename` fails | Old `data.log` intact; valid `.compact` exists | Unix: running DB removes `.compact` and remains usable. Windows: active handle was closed before replace, so running DB enters `failed`. Next `Open()` removes orphan `.compact` and recovers intact `data.log`. |
| `Rename` succeeds, `SyncDir` or reopen fails | New compacted `data.log` is in place | Running DB enters terminal `failed` state; next `Open()` recovers the compacted `data.log` cleanly. |
| Orphan `.compact` left from prior crash | `data.log` intact; stale `.compact` exists | `Open()` deletes `<log path>.compact` after acquiring `<log path>.lock`. |

## 11. Write Durability and Failure Handling

### 11.1 Mutation ordering

1. Validate the request and encode the record.
2. Record `previousEnd` from `Stat()`.
3. Validate bit-packed index bounds (for `SET`).
4. Append the complete record via `WriteAt` (rejecting both I/O errors and short writes).
5. Call `File.Sync`.
6. Update `db.index`, `db.liveBytes`, `db.fileSize`, and operation counters.

### 11.2 Failed writes and ambiguous outcomes

If appending or synchronizing fails:

1. Do not update the index.
2. Attempt to truncate the log back to `previousEnd`.
3. Synchronize the truncation.

Outcome rules:

* **Rollback confirmed (truncate + rollback sync succeed):** Restore `db.fileSize = previousEnd`, return the original mutation error, and permit further operations.
* **Rollback unconfirmed (truncate or rollback sync fails):** Transition to terminal `failed` state (`db.failed`), return joined errors, and reject subsequent `Get`, `Set`, `Delete`, and `Compact` calls until closed and reopened.
* **Ambiguous write outcomes:** If a complete checksum-valid record reaches disk, `File.Sync` fails, and rollback truncation also fails, the caller receives an error and the instance enters `failed`, **yet the valid record remains on disk and will be recovered on the next `Open()`**. Callers must treat any write error triggering a failed state as **outcome unknown** until reopened and inspected.

### 11.3 Failed-state behavior

`Get`, `Set`, `Delete`, and `Compact` return errors while `db.failed != nil`. `Stats` and `Close` remain permitted.

## 12. Concurrency and Lifecycle

### 12.1 In-process concurrency model

One `DB` instance serializes concurrent goroutine calls with a single mutex (`db.mu`). Upgrading `db.mu` to `sync.RWMutex` for parallel `Get()` paths is planned for V2.1.0.

### 12.2 Single-instance locking

Enforced on `<log path>.lock` via an in-process canonical-path map (case-folded on Windows) plus OS non-blocking exclusive locks (`flock` on Unix, `LockFileEx` on Windows). Abnormal process termination automatically releases the OS lock. Exclusivity is reliable on local filesystems and is not guaranteed across NFS/SMB.

### 12.3 Close semantics

Closing holds `db.mu`, marks the instance closed, closes the log, and releases the lock even if closing the log fails. Repeated `Close()` calls return `nil`.

## 13. Historical Note: Index Snapshots (Removed in V1.1.0)

V1.0 implemented an index snapshot sidecar (`<log path>.index`) written on `Close()` and validated on `Open()`. Benchmarks showed snapshot validation made `Open()` **~3x slower** than direct sequential replay. Snapshots were removed in V1.1.0, and startup performance is now addressed directly in V2.0.0 through buffered sequential recovery (~60x faster) and crash-safe log compaction.

## 14. Error Handling

Errors preserve context via `fmt.Errorf("%w", ...)` and `errors.Join`. Categories include oversized keys/values, index-entry bounds errors, `ErrDatabaseLocked`, closed or failed database instances, I/O and short-write failures, codec and checksum errors, unsupported log headers, and unrecoverable corruption. A missing key is not an error; a corrupt record is never treated as a missing key.

## 15. Testing Strategy

Correctness is verified under standard runs and `go test -race ./...`:

* **Unit & API suites:** `record_test.go`, `log_test.go`, `index_test.go`, `db_test.go`, `recovery_test.go`, `lock_test.go`, `stats_test.go`, and `cmd/kminv/repl_test.go`.
* **Fault-injection suites:** `fault_injection_test.go` (mutation partial writes, short writes, sync failures, rollback failures, ambiguous write outcomes) and `compact_test.go` (full compaction crash-state matrix across Unix and Windows replace semantics).
* **Model-checked verifiable recovery (`verifiable_recovery_test.go`):** `TestVerifiableRecoveryMatrix` drives randomized `Set`, overwrite, empty-value `Set`, `Delete`, and `Compact` sequences across 10 crash scenarios × 3 deterministic `math/rand/v2` seeds (30 subtests) using `storageFS`. After simulating an abrupt crash, it reopens the database on the real OS filesystem and asserts exact equality against a two-state reference oracle (`committed` or, for ambiguous sync+rollback crashes, `committed + inFlight`), then runs post-crash mutations and `Compact()` to confirm ongoing integrity.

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

## 16. Implementation Summary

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

## 17. Repository Structure

```
kminv/
├── cmd/
│   └── kminv/
│       ├── main.go
│       ├── repl.go
│       └── repl_test.go
├── go.mod
├── go.sum
├── db.go
├── index.go
├── record.go
├── log.go
├── compact.go
├── stats.go
├── fs.go
├── fs_unix.go
├── fs_windows.go
├── lock.go
├── lock_unix.go
├── lock_windows.go
├── db_test.go
├── index_test.go
├── record_test.go
├── log_test.go
├── recovery_test.go
├── lock_test.go
├── fault_injection_test.go
├── compact_test.go
├── verifiable_recovery_test.go
├── stats_test.go
├── db_bench_test.go
├── design.md
├── srs.md
└── README.md
```

## 18. Design Risks and Trade-offs

* **Stop-the-world compaction (V2.0.0):** `Compact()` holds `db.mu` for the duration of the rewrite (533–603 ms on Windows, 161–189 ms on Linux/WSL2 for 100k live keys). **Decision:** Establish crash-safe compaction and verifiable recovery first; V2.1.0 will introduce paced online pre-copy + delta catch-up compaction.
* **Single mutex:** Holding `db.mu` across reads and writes keeps concurrency simple and race-free. **Decision:** Upgrade to `sync.RWMutex` for parallel `Get()` in V2.1.0.
* **Synchronous writes:** Calling `File.Sync` per mutation limits write throughput (~0.11–0.26 ms/op on native Windows; ~0.77–1.42 ms/op on WSL2 `.vhdx`) in exchange for a clear durability boundary.
* **Disk read per lookup:** Keeping values out of RAM holds index memory to ~51.0 B/key at 100k keys while 1-syscall `Get()` keeps lookups at ~3 µs on Windows and ~0.5–0.9 µs on Linux from the OS page cache.
* **Local-filesystem locking and directory durability:** OS file locking (`flock` / `LockFileEx`) is reliable on local filesystems but not guaranteed across NFS/SMB. Parent-directory syncing is performed during Unix compaction replacement, not initial file creation.

## 19. Definition of Done for V2.0.0

* [x] Bit-packed `uint64` index (`43-bit offset | 21-bit size`), bounds validation, exact `liveBytes`/`deadBytes` accounting, and 1-syscall `Get()`.
* [x] 128 KB buffered sequential `recover()` preserving V1.1.0 tail-truncation and corruption rejection semantics.
* [x] Synchronous crash-safe `Compact()` with atomic cross-OS publish, orphan `.compact` cleanup on `Open()`, and full crash-state matrix tests.
* [x] `storageFS` seam and `TestVerifiableRecoveryMatrix` passing all 30 seeded crash scenarios under `-race`.
* [x] Zero-I/O `DB.Stats()`, `Stats.Sub()`, and CLI `COMPACT` / `STATS` commands with test coverage.
* [x] Workload-driven benchmark suite (`b.Loop()`, `-count=6`) validating V1.1.0 → V2.0.0 deltas on Windows plus a Linux/WSL2 baseline for V2.1.0+.
* [x] `go test -race ./...` passes and cross-OS builds (`linux/amd64`, `darwin/arm64`, `darwin/amd64`, `windows/amd64`) succeed.

## 20. Final Design Summary

kminv V2.0.0 is an embedded, single-instance key-value storage engine built around an append-only CRC-32 binary log and a bit-packed in-memory hash index.

The log remains authoritative and is rebuilt via buffered sequential replay on startup. Single-instance locking prevents concurrent corruption, mutations are synchronized before updating the index, failed writes roll back or enter a terminal failed state, `Compact()` reclaims dead space atomically across Unix and Windows, and `Stats()` exposes live storage and recovery telemetry without disk overhead.