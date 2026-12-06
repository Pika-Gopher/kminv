# kminv — Design Specification

**Version:** 1.1.0

**Language:** Go

**Project type:** Persistent, embedded key-value database

**Status:** V1.1.0 hardening release — index snapshots removed, single-instance locking enforced, and fault-injection recovery verified.

## 1. Project Overview

### 1.1 What is kminv?

kminv is a small, persistent key-value database engine implemented from scratch in Go.

It accepts keys and values, stores mutations in a local binary log, and maintains an in-memory hash index to make lookups efficient. It is designed to teach the engineering fundamentals behind storage engines: binary serialization, file I/O, indexing, crash recovery, durability, synchronization, and performance measurement.

kminv is a database engine, not an application built on top of an existing database.

kminv is an embedded, single-instance database. Opening the same database concurrently from multiple instances or processes is unsupported and is actively rejected via exclusive file locking (`<log path>.lock`) and an in-process path guard.

### 1.2 Primary goals

* Implement a persistent key-value store from first principles.

* Maintain correctness across process restarts and recoverable crashes.

* Separate authoritative storage from disposable in-memory state.

* Develop clear component boundaries and maintainable interfaces.

* Reason explicitly about failure modes, data integrity, and synchronization.

* Establish a measurable performance baseline before attempting optimizations.

### 1.3 Non-goals for V1.x

kminv V1.x will not implement:

* SQL, transactions, or multi-key atomic operations.

* A network server or distributed replication.

* Multiple processes accessing the same database simultaneously.

* A B-tree or LSM-tree storage architecture.

* Background compaction or log deletion (crash-safe compaction is planned for V2).

* Automatic eviction or expiration of keys.

* Encryption or cryptographic integrity protection.

* A general-purpose query language.

These features may be considered later, but they must not complicate the core storage engine without a demonstrated need.

## 2. Core Design Principles

### 2.1 The log is authoritative

The append-only log contains the history of committed mutations. The in-memory index is derived from that history and is reconstructed directly from the log on startup.

### 2.2 Append instead of overwrite

An update appends a new record rather than modifying an earlier record in place.

For example:

```
SET("color", "red")     -> record at offset 12
SET("color", "blue")    -> record at offset 40
DELETE("color")         -> record at offset 81

```

The index points to the latest record for the key. Earlier records remain in the log.

### 2.3 Correctness before optimization

The implementation prioritizes understandable behavior, explicit failure handling, and deterministic recovery over throughput. Optimizations are kept only when measurements justify their complexity.

### 2.4 Keep abstractions proportional to the project

kminv uses a single Go package. Components have clear responsibilities without introducing unnecessary packages or generic frameworks.

### 2.5 Validate at trust boundaries

Public API inputs are validated for clear errors. The record codec independently validates records before encoding and validates untrusted bytes before decoding.

The log layer must never trust lengths, offsets, or operation codes read from disk without validation.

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

The database supports three public operations:

* **Set:** Store or replace the value associated with a key.

* **Get:** Retrieve the current value associated with a key.

* **Delete:** Remove a key from the logical database.

The on-disk log stores only mutations: `SET` and `DELETE`. Reads do not create log records.

### 3.3 Operation constants

```
const (
    OpSet    byte = 0x01
    OpDelete byte = 0x02
)

```

A record with an unknown operation code is invalid.

## 4. Public API

The public API is:

```
var ErrDatabaseLocked = errors.New("database is already locked")

func Open(path string) (*DB, error)

func (db *DB) Set(key, value []byte) error

func (db *DB) Get(key []byte) ([]byte, bool, error)

func (db *DB) Delete(key []byte) error

func (db *DB) Close() error

```

### 4.1 `Open`

Opens or creates a database at the supplied path.

Responsibilities:

1. Acquire the exclusive single-instance lock at `<log path>.lock` (rejecting duplicate opens from both the same process and other processes with `ErrDatabaseLocked`).

2. Open or create the authoritative log, releasing the lock if opening fails.

3. Validate the file header.

4. Recover and validate the authoritative log sequentially, repairing only a clearly incomplete final tail, and rebuild the in-memory index directly from the recovered records.

5. Return a usable `DB` instance only after successful initialization; release both the log handle and the lock if recovery fails.

If unrecoverable corruption is detected, `Open` returns an error.

### 4.2 `Set`

Stores a value for a key.

Rules:

* Validate the key and value lengths.

* Encode a `SET` record.

* Append the record to the log.

* Synchronize the log to durable storage using `File.Sync`.

* Update the in-memory index only after the append and synchronization succeed.

An empty value is a valid value and must remain distinguishable from a missing key.

### 4.3 `Get`

Returns:

* The value, `true`, and `nil` if the key exists.

* `nil`, `false`, and `nil` if the key does not exist.

* An error if the database cannot safely complete the operation.

The index provides the latest record offset. The database reads and validates that record from the log before returning its value.

The returned byte slice must be independent of internal mutable buffers.

A storage corruption error must not be treated as an ordinary cache miss or missing key.

### 4.4 `Delete`

Removes a key from the logical database.

Rules:

* Validate the key length.

* If the key exists, append and synchronize a `DELETE` record, then remove it from the index.

* If the key does not exist, return success without appending a record.

* If appending or synchronizing fails, do not report a successful deletion.

### 4.5 `Close`

Closes the database safely.

It must:

1. Mark the instance closed while holding the database mutex, preventing new operations from beginning.

2. Close the log file.

3. Release the single-instance lock even if closing the log file returns an error.

4. Return log-close and/or lock-release errors, preserving both via `errors.Join` when both fail.

The instance remains terminally closed after `Close()` begins, including when log closure or lock release returns an error. Repeated `Close()` calls are no-ops and return `nil`.

### 4.6 CLI boundary

The interactive client is a separate executable under `cmd/kminv` and imports the root `kminv` package. It opens one database at startup and supports:

```
SET <key> <value>
GET <key>
DELETE <key>
HAS <key>
HELP
EXIT
QUIT

```

Commands are case-insensitive. Arguments are separated by whitespace, and double quotes preserve spaces or represent empty arguments. Values are displayed as terminal text rather than a lossless binary representation. Invalid commands, argument counts, and unterminated quotes are reported while the session continues. `EXIT`, `QUIT`, EOF, and input errors close the database exactly once; close errors are returned to the CLI process.

## 5. On-Disk Log Format

The database uses a binary append-only log.

### 5.1 File header

Every log starts with a 12-byte header.

| Field | Size | Encoding | 
| ----- | ----- | ----- | 
| Magic | 8 bytes | ASCII `MINIKVDB` | 
| Version | 4 bytes | Unsigned big-endian integer; value `1` | 

The magic identifies the file format. The version allows incompatible formats to be rejected explicitly.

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

The record length excludes its own four-byte prefix but includes the checksum and every subsequent field.

Therefore:

$$
\text{record\_length} = 13 + \text{key\_length} + \text{value\_length}
$$

$$
\text{physical\_size} = 17 + \text{key\_length} + \text{value\_length}
$$

The maximum encoded record length is 1,049,613 bytes. The maximum physical record size is 1,049,617 bytes.

### 5.3 Checksum

The checksum uses Go's `hash/crc32` package with the IEEE CRC-32 polynomial.

It covers:

* Operation byte.

* Key length.

* Value length.

* Key bytes.

* Value bytes.

It excludes the record-length prefix and the checksum field itself.

CRC-32 detects many accidental corruption cases. It is not a cryptographic integrity guarantee and cannot repair damaged data.

### 5.4 Record invariants

Before encoding or after decoding, a record must satisfy these rules:

1. The operation is recognized.

2. The key length is at most 1,024 bytes.

3. The value length is at most 1 MiB.

4. A `DELETE` record has an empty value.

5. A `SET` record may contain an empty value.

6. Encoded lengths exactly match the corresponding byte sequences.

7. The complete record fits within the supported maximum size.

The codec must validate lengths before allocation or slicing based on decoded values.

A malformed record must never cause an unbounded allocation, integer overflow, or panic.

## 6. Shared Record Model

Record-related functions use one common model.

```
type Record struct {
    Op    byte
    Key   []byte
    Value []byte
}

```

The codec functions are:

```
func encodeRecord(r Record) ([]byte, error)

func decodeRecord(data []byte) (Record, error)

```

The encoder validates the model before serialization. The decoder validates the encoded representation before returning a model.

The `Record` type is not the universal data structure for the entire database. Different components use different types when their responsibilities differ. For example, the index stores keys and offsets rather than full records.

## 7. In-Memory Index

The index maps each key to the offset of its latest log record.

Conceptually:

```
type Index map[string]int64

```

The offset points to the beginning of the record's four-byte length prefix.

### 7.1 Why store offsets?

Storing offsets rather than values keeps the index relatively small and makes the log the single authoritative store of values.

The cost is that a `Get` operation must read and decode the record from disk.

### 7.2 Index update rules

For a successful `SET`:

1. Append the record.

2. Synchronize the log.

3. Update the key's index entry to the new offset.

For a successful `DELETE`:

1. Append the record.

2. Synchronize the log.

3. Remove the key's index entry.

The index must never be updated before the corresponding mutation is successfully synchronized.

### 7.3 Deleted keys and historical records

A deletion removes the key from the logical index, but historical records remain in the log.

If the same key is subsequently set again, the new `SET` record becomes its current value.

### 7.4 Read validation

A `Get` operation must validate the record read at the indexed offset, including its checksum, operation, and key.

If the offset points to a deletion record, a different key, or an invalid record, the database reports corruption rather than returning incorrect data.

## 8. Component Architecture

kminv lives in a single package named `kminv`. The components below are logical responsibilities separated by file.

### 8.1 `db.go` — Database coordinator

Responsibilities:

* Implement the public API (`Open`, `Get`, `Set`, `Delete`, `Close`).

* Coordinate the lock, log, index, and codec.

* Enforce synchronization, rollback, and database lifecycle rules.

* Apply mutations in the correct order.

* Coordinate startup recovery and shutdown.

### 8.2 `record.go` — Record codec

Responsibilities:

* Define `Record` and operation constants.

* Encode valid records.

* Decode and validate records.

* Calculate and verify checksums.

* Reject malformed or oversized records.

The codec is deterministic and independent of filesystem state.

### 8.3 `log.go` — Log storage

Responsibilities:

* Create and validate the file header.

* Append encoded records via `WriteAt` and reject short writes.

* Read records by offset.

* Synchronize writes.

* Truncate to a known valid boundary when rollback or recovery requires it.

`logFile` wraps an internal `storageFile` interface (`ReadAt`, `WriteAt`, `Stat`, `Sync`, `Truncate`, `Close`). Production code uses `*os.File` directly; fault-injection tests swap in a test double to simulate partial writes, I/O errors, sync failures, and truncation failures deterministically.

### 8.4 `lock.go` — Single-instance locking

Responsibilities:

* Enforce single-instance ownership of `<log path>.lock` from `Open()` until `Close()`.

* Maintain a package-level in-process registry keyed by normalized absolute path to reject duplicate opens within the same process.

* Acquire and release non-blocking exclusive OS file locks via platform-specific helpers:

  * `lock_unix.go` (`//go:build unix`): `syscall.Flock` (`LOCK_EX | LOCK_NB`).

  * `lock_windows.go` (`//go:build windows`): `windows.LockFileEx` (`LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY`) and `windows.UnlockFileEx`.

* Leave the 0-byte `.lock` file on disk after `Close()` rather than unlinking it, preventing inode-replacement races between concurrent openers.

### 8.5 Tests

Tests live in the same package for direct access to internal seams and helpers:

* `record_test.go`

* `log_test.go`

* `db_test.go`

* `recovery_test.go`

* `lock_test.go`

* `fault_injection_test.go`

* `db_bench_test.go`

## 9. Startup and Recovery

Recovery rebuilds the logical database state sequentially from the authoritative log.

### 9.1 Record replay

During replay:

* A valid `SET` makes its key point to that record's offset.

* A valid `DELETE` removes the key from the index.

* Reads are never replayed because they are not stored.

* The latest valid mutation for each key determines its state.

### 9.2 Recoverable tail damage

The following cases are treated as an incomplete final append:

1. A partial record-length prefix at the end of the file (fewer than 4 remaining bytes).

2. A complete length prefix declaring a record whose bytes extend beyond EOF, provided the declared length is within valid bounds (`13 <= recordLength <= maxRecordLength`).

In these cases:

1. Preserve all records before the incomplete record.

2. Truncate the file to the last valid record boundary.

3. Synchronize the truncation.

4. Continue startup.

Recovery must not silently treat arbitrary invalid bytes as a valid record.

### 9.3 Unrecoverable corruption

Startup must fail if it encounters:

* An invalid or truncated file header.

* An unsupported format version.

* An unknown operation code in a complete record.

* An invalid checksum in a complete record.

* Inconsistent or impossible length fields.

* An oversized declared record.

* Corruption within the middle of the log.

The implementation must not scan arbitrary bytes for a possible next record. Doing so could reinterpret corrupted data as valid mutations.

### 9.4 Valid boundary tracking

Recovery advances `offset` strictly by each fully validated record's physical size. Tail truncation uses that exact boundary, never a guessed offset.

## 10. Write Durability and Failure Handling

### 10.1 Mutation ordering

For every mutation that changes the database:

1. Validate the request and encode the record.

2. Record `previousEnd` from `Stat()`.

3. Append the complete record via `WriteAt` (rejecting both I/O errors and short writes).

4. Call `File.Sync`.

5. Update the in-memory index.

6. Return success.

This ordering ensures that the index does not advertise a mutation before the log has passed the selected durability boundary.

A successful `File.Sync` is the application's practical durability boundary, not an absolute guarantee against every hardware, filesystem, or storage-device failure.

### 10.2 Failed writes and ambiguous outcomes

If appending or synchronizing fails:

1. Do not update the index.

2. Attempt to truncate the log back to `previousEnd`.

3. Synchronize the truncation.

Outcome rules:

* **Rollback confirmed (truncate + rollback sync both succeed):** Return the original mutation error and permit further operations.

* **Rollback unconfirmed (truncate fails OR rollback sync fails):** Transition the instance into the terminal `failed` state (`db.failed`), return the joined errors, and reject subsequent `Get`, `Set`, and `Delete` calls until the instance is closed and reopened.

* **Ambiguous write outcomes:** If `appendRecord` writes a complete, checksum-valid record to disk, `File.Sync` returns an error, and rollback truncation also fails, the caller receives an error and the running instance enters `failed`, **yet the valid record remains on disk and will be recovered on the next `Open()`**. Conversely, if a partial write fails and rollback truncation fails, the next `Open()` will detect the incomplete tail and truncate it back to `previousEnd`. Callers must therefore treat any write error that triggers a failed state as **outcome unknown** until the database is reopened and inspected.

### 10.3 Failed-state behavior

A failed database instance must not silently resume normal reads and writes.

`Get`, `Set`, and `Delete` return errors while the instance is failed. `Close` remains permitted and closes the log file and releases the instance lock.

### 10.4 File creation durability

Synchronizing the log file does not guarantee that a newly created filename's parent directory entry is durable on every supported platform or filesystem. V1.1.0 does not sync parent directories on initial file creation and does not claim cross-platform directory-entry durability.

## 11. Concurrency and Lifecycle

### 11.1 In-process concurrency model

One `DB` instance supports concurrent calls from goroutines through a single mutex (`db.mu`).

The mutex is held across relevant disk operations, including synchronization. This favors simple, understandable correctness over high throughput.

### 11.2 Single-instance locking

Only one active `DB` instance or OS process may hold a database open at a time.

`Open()` enforces this using two layers on `<log path>.lock`:

1. **In-process guard:** A mutex-protected map keyed by canonical absolute path (case-folded on Windows) rejects duplicate `Open()` calls inside the same process.

2. **Cross-process OS lock:** `flock` (`LOCK_EX | LOCK_NB`) on Unix and `LockFileEx` (`LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY`) on Windows reject concurrent opens from separate processes with `ErrDatabaseLocked`.

Because OS file locks are tied to the open file descriptor in the kernel, abnormal process termination (`SIGKILL`, crash, or forced termination) releases the lock automatically without requiring manual cleanup of stale lock files.

**Platform limitations:** `flock` and `LockFileEx` provide reliable exclusivity on local filesystems. Behavior on network filesystems (such as NFS or SMB) or across certain container/mount namespaces is OS- and mount-dependent and is not guaranteed.

### 11.3 Close semantics

Closing holds `db.mu`, serializing it with `Get`, `Set`, and `Delete`. The instance is marked closed before closing the log and releasing the lock. A failed shutdown is still terminal. Repeated calls return `nil` after the first call.

### 11.4 Future concurrency improvements

Only after correctness and compaction are established may the implementation consider:

* Read/write locks (`sync.RWMutex`) for concurrent `Get` paths.

* Group commit.

* Per-key synchronization.

These are not V1.x requirements.

## 12. Index Snapshots (Removed in V1.1.0)

V1 originally implemented an index snapshot sidecar (`<log path>.index`) written on `Close()` and validated on `Open()`.

To guarantee that a snapshot could never conceal corruption in an unexamined log prefix, V1 validated the complete authoritative log, decoded every snapshot-referenced record, and replayed the log prefix to diff it against the snapshot. V1 baseline benchmarks demonstrated that this made `Open()` **~3x slower with a snapshot than without one** across all tested scales (e.g., 3.77–4.22 s vs. 1.24–1.34 s at 100,000 keys).

**Decision (V1.1.0):** Index snapshots and their platform-specific replacement/dirsync helpers were removed. Startup now performs a single sequential log validation and index rebuild. Storage size and startup replay cost will be addressed directly in V2 through crash-safe log compaction rather than a redundant sidecar index.

## 13. Future Caching Design

Caching is not part of V1.x.

The index stores only key-to-offset mappings. Any future value cache must never become an independent source of truth and must address invalidation on `SET`/`DELETE`, concurrent read/write races, memory bounds, returned slice isolation, and post-failure consistency. Caching will only be considered if workload benchmarks demonstrate a clear need.

## 14. Error Handling

Errors preserve context via `fmt.Errorf("%w", ...)` and `errors.Join` and are never silently ignored.

Categories include:

* Invalid API input (oversized key/value).

* Database already locked (`ErrDatabaseLocked`).

* Closed database.

* Failed database instance.

* File I/O failure (including short writes).

* Record encoding or decoding failure.

* Checksum mismatch.

* Unsupported format version or invalid magic.

* Unrecoverable log corruption.

A missing key is not an error. A corrupt record is not a missing key.

## 15. Testing Strategy

Correctness is established through automated tests under both standard runs and the Go race detector.

### 15.1 Record codec tests (`record_test.go`)

Covers round-tripping valid `SET`/`DELETE` records, empty/binary keys and values, maximum sizes, oversized inputs, unknown operations, non-empty `DELETE` values, truncated records, mismatched lengths, corrupted checksums, and malformed length fields.

### 15.2 Log tests (`log_test.go`)

Covers header creation/validation, appending and reading records, offset calculations, sync and truncation behavior, invalid offsets, incomplete final records, and unsupported versions.

### 15.3 Database API tests (`db_test.go`)

Covers `Set`/`Get`/`Delete`, overwrites, idempotent deletes, empty values vs. missing keys, binary keys/values, returned slice independence, operations after `Close` and failed state, and persistence across reopen.

### 15.4 Persistence and recovery tests (`recovery_test.go`)

Covers replay of overwrites and deletions, partial final length prefixes, incomplete final record bodies, invalid checksums, invalid operation codes, impossible record lengths, truncated headers, middle-of-log corruption, and exact truncation to the last valid boundary.

### 15.5 Concurrency tests (`db_test.go`)

Runs concurrent `Get`, `Set`, and `Delete` goroutines against one `DB` instance under `go test -race ./...`.

### 15.6 Single-instance locking tests (`lock_test.go`)

Covers:

* Rejecting duplicate `Open()` calls within the same process with `ErrDatabaseLocked`, and allowing reopen after `Close()`.

* Releasing the lock cleanly when `Open()` fails during header validation or recovery.

* Rejecting a second OS process via a helper subprocess while the lock is held.

* Automatically releasing the lock after abnormal subprocess termination (`Process.Kill()`).

### 15.7 Fault-injection tests (`fault_injection_test.go`)

Uses the `storageFile` interface seam in `log.go` (`faultFile` test double) to deterministically simulate:

* Partial writes returning an error, confirming rollback and clean reopen.

* Partial writes where rollback truncation also fails, confirming `failed` state and tail truncation on reopen.

* Short writes returning no error, confirming rejection and rollback.

* Sync failures on `Set` and `Delete`, confirming rollback and state preservation on reopen.

* Rollback-sync failures (truncate succeeds, second sync fails), confirming transition to `failed`.

* Ambiguous write outcomes (complete valid record written, `Sync` fails, rollback `Truncate` fails), confirming `failed` state and documenting that the valid record is recovered on reopen.

### 15.8 Benchmarks (`db_bench_test.go`)

Run the benchmark suite with:

```
go test -run=^$ -bench=. -benchmem -count=3 ./...

```

`db_bench_test.go` uses deterministic 16-byte keys and 256-byte values:

* `BenchmarkDBSet` and `BenchmarkDBDeleteExisting` measure single-key mutations (truncating and syncing outside the timed region so log growth does not skew the workload).

* `BenchmarkDBGetExisting` and `BenchmarkDBGetMissing` measure single-key lookups.

* `BenchmarkDBGetScaling` measures lookups across 1,000, 10,000, and 100,000 populated keys.

* `BenchmarkDBIndexHeapPerKey` reports an approximate process heap delta per retained index key after forced GC.

* `BenchmarkDBOpen` measures cold startup recovery and index reconstruction across 1,000, 10,000, and 100,000 keys.

**V1.1.0 observed baseline** (Windows/amd64, Intel 13th Gen Core i7-13700HX, `-count=3`):

| Benchmark | Observed result |
|---|---|
| `BenchmarkDBSet` | 0.22–0.25 ms/op; 834 B/op; 6 allocs/op |
| `BenchmarkDBGetExisting` | 15.93–17.89 µs/op; 708 B/op; 5 allocs/op |
| `BenchmarkDBGetMissing` | 31.18–33.83 ns/op; 0 B/op; 0 allocs/op |
| `BenchmarkDBDeleteExisting` | 0.21–0.27 ms/op; 289 B/op; 4 allocs/op |
| `BenchmarkDBGetScaling` (1k / 10k / 100k keys) | 14.97–15.59 / 15.44–17.88 / 16.79–32.15 µs/op; 708–709 B/op; 5 allocs/op |
| `BenchmarkDBIndexHeapPerKey` (1k / 10k / 100k keys) | ~68.0 / ~59.8 / ~51.0 heap-bytes/key |
| `BenchmarkDBOpen` (1k keys) | 25.13–38.80 ms/op; 840 KB/op; 7,044–7,045 allocs/op |
| `BenchmarkDBOpen` (10k keys) | 362–390 ms/op; 8.17 MB/op; 70,120–70,123 allocs/op |
| `BenchmarkDBOpen` (100k keys) | 3.42–3.65 s/op; 79.9 MB/op; 700,706–700,713 allocs/op |

Benchmarks are baselines, not pass/fail tests. Single-instance locking adds ~10 allocations (~1.1 KB) once per `Open()` and zero runtime overhead to `Get`, `Set`, or `Delete`. Startup latency scales linearly with record count and is currently syscall-bound because `recover()` performs per-record `ReadAt`/`Stat` calls; buffered sequential replay is a candidate optimization for V2 alongside compaction.

## 16. Implementation Summary

### V1.0 — Core Storage Engine

* **Milestone 1 — Record codec:** Framing, CRC-32 checksums, and boundary validation.

* **Milestone 2 — Log lifecycle:** Header management, `WriteAt` appends, reads by offset, sync, and truncation.

* **Milestone 3 — Database API & index:** `Open`, `Close`, `Get`, `Set`, `Delete`, and key-to-offset hash index.

* **Milestone 4 — Recovery:** Sequential replay, recoverable tail truncation, and failed-state rollback handling.

* **Milestone 5 — Index snapshots:** Implemented in V1.0; subsequently removed in V1.1.0 based on benchmark evidence.

* **Milestone 6 — Concurrency & hardening:** Mutex serialization, race-detector coverage, and CLI boundary (`cmd/kminv`).

* **Milestone 7 — Performance baseline:** Reproducible benchmarks for mutations, lookups, heap usage, and startup.

### V1.1.0 — Reliability, Hardening, and Simplification

* Removed `.index` snapshots and simplified `Open()`, `Close()`, and `recover()`.

* Enforced single-instance locking (`lock.go`, `lock_unix.go`, `lock_windows.go`) with cross-process and crash-release tests.

* Introduced the `storageFile` interface seam in `log.go` and built `fault_injection_test.go` with post-failure reopen verification.

* Audited and documented ambiguous write outcomes and local-filesystem locking limits.

* Verified builds across `linux`, `darwin`, and `windows`, passed `go test -race ./...`, and recorded the V1.1.0 benchmark baseline.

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
├── record.go
├── log.go
├── lock.go
├── lock_unix.go
├── lock_windows.go
├── db_test.go
├── record_test.go
├── log_test.go
├── recovery_test.go
├── lock_test.go
├── fault_injection_test.go
├── db_bench_test.go
├── design.md
├── srs.md
└── README.md

```

## 18. Design Risks and Trade-offs

### Append-only growth

Every overwrite and delete appends a new record. No compaction or log reclamation is implemented in V1.x. **Decision:** Accept this in V1.x and implement crash-safe compaction as the core V2 feature.

### Direct log replay (no index snapshots)

Startup scans and validates the entire log sequentially to rebuild the in-memory index. **Decision:** Prefer predictable linear replay over a snapshot sidecar that added ~3x startup overhead; V2 compaction will bound log size and replay time directly.

### Disk read per lookup

The index stores offsets rather than values, so a `Get` requires a log read. **Decision:** Keep the index small (~51.0 B/key at 100k keys) and introduce caching only if workload benchmarks justify it.

### Synchronous writes

Calling `File.Sync` for each mutation limits write throughput. **Decision:** Favor a clear durability boundary over unmeasured batching optimizations.

### Single mutex

Holding one mutex across disk operations limits concurrent throughput. **Decision:** Favor simple synchronization until V2 compaction and recovery verification are complete.

### Local-filesystem locking and directory durability

OS file locking (`flock` / `LockFileEx`) is reliable on local filesystems but not guaranteed across network filesystems (NFS/SMB). Similarly, `File.Sync` does not guarantee parent-directory durability for newly created files across all platforms. **Decision:** Document these boundaries explicitly rather than claiming guarantees the OS cannot provide.

## 19. Definition of Done for V1.1.0

* [x] Public API supports `Open`, `Set`, `Get`, `Delete`, and `Close`.

* [x] Binary format is explicitly defined and validated at all trust boundaries.

* [x] In-memory index stores only key-to-offset mappings; empty values are distinct from missing keys.

* [x] Index snapshots removed after baseline benchmarks proved a ~3x startup regression.

* [x] Recoverable incomplete tails are truncated safely; unrecoverable corruption fails startup.

* [x] Single-instance locking enforced for same-process and cross-process opens, tested across normal close and abnormal termination.

* [x] Fault-injection suite (`storageFile` seam) covers partial writes, short writes, sync failures, rollback failures, and reopen verification.

* [x] Ambiguous write outcomes and platform durability/locking limits are documented.

* [x] `go test -race ./...` passes and cross-OS builds (`linux`, `darwin`, `windows`) succeed.

* [x] Updated V1.1.0 benchmark baseline recorded without snapshots.

## 20. Final Design Summary

kminv V1.1.0 is an embedded, single-instance key-value database built around an append-only binary log and an in-memory hash index.

The log is authoritative and rebuilt directly on startup. Exclusive locking on `<log path>.lock` prevents concurrent instances or processes from corrupting shared state. Mutations are appended and synchronized before the index changes, failed writes roll back or transition the instance into a terminal failed state, and recovery truncates only clearly incomplete final tails while rejecting unrecoverable corruption.