# kminv

kminv is a small embedded, single-instance Go key-value store. It accepts
arbitrary byte-oriented keys and values, persists mutations in an append-only
binary log, and maintains a bit-packed in-memory hash index. V2.2.0 adds atomic
write batches and group commit to concurrent reads, paced online compaction,
optional automatic compaction, synchronous writes, and buffered recovery.

## Features

* Embedded Go package with no server process.
* Enforced single-instance access via `<log path>.lock` (in-process guard plus
  OS exclusive file locking), returning `ErrDatabaseLocked` on concurrent opens.
* Arbitrary `[]byte` keys and values, including empty and binary data.
* Append-only durable log with IEEE CRC-32 checksummed records.
* Atomic ordered write batches and group commit for concurrent durable writes.
* Bit-packed `uint64` in-memory index (43-bit offset + 21-bit physical record
  size), enabling single-`ReadAt` lookups and exact $O(1)$ live/dead byte
  accounting without keeping values in RAM.
* Buffered sequential startup recovery that truncates only clearly incomplete
  final tails, removes orphan `.compact` files, and rejects mid-log or complete
  corruption.
* Crash-safe online log compaction (`Compact()`) with atomic cross-OS log
  replacement (`os.Rename` + directory sync on Unix; `MoveFileEx` with
  `MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH` on Windows).
* Explicit write-failure rollback with a terminal `failed` state when rollback
  cannot be confirmed, verified by deterministic fault-injection tests and a
  seeded model-checked recovery matrix.
* Optional automatic compaction with configurable thresholds, scheduling, and copy rate.
* On-demand, zero-I/O storage and operation diagnostics via `Stats()` and
  `Stats.Sub()`.

## Installation and usage

The module path is `kminv`. From another Go module, import it with:

```go
import "kminv"
```

Example:

```go
package main

import (
	"fmt"
	"log"

	"kminv"
)

func main() {
	db, err := kminv.Open("data.log")
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Fatal(err)
		}
	}()

	if err := db.Set([]byte("language"), []byte("Go")); err != nil {
		log.Fatal(err)
	}

	value, ok, err := db.Get([]byte("language"))
	if err != nil {
		log.Fatal(err)
	}
	if ok {
		fmt.Println(string(value))
	}

	if err := db.Delete([]byte("language")); err != nil {
		log.Fatal(err)
	}

	if err := db.Compact(); err != nil {
		log.Fatal(err)
	}

	s := db.Stats()
	fmt.Printf("live=%d file=%dB bloat=%.1f%%\n", s.LiveKeys, s.FileSizeBytes, s.BloatRatio*100)
}
```

Within this repository, run the package tests with `go test ./...`.

## CLI

The interactive client is available as a separate executable:

```text
go run ./cmd/kminv ./data.kv
```

Automatic compaction is optional. Enable it and set its thresholds when starting the CLI (options must come before the database path):

```text
go run ./cmd/kminv -auto-compact -compact-min-bytes=67108864 -compact-soft-bloat=0.30 -compact-hard-bloat=0.70 -compact-idle=2s -compact-interval=5s -compact-bytes-per-sec=20971520 ./data.kv
```

Use `-help` to list all options. Omitted values use the API defaults: 4 MiB minimum file size, 0.30 soft bloat, 0.70 hard bloat, 500 ms idle, and 250 ms between checks. The copy rate defaults to unlimited (`0`); it only controls the snapshot copy phase. A nonzero rate is bytes per second. Background errors are reported to stderr. Manual `COMPACT` uses its own fixed 50 MiB/s snapshot copy rate. Auto-compaction settings apply to the current process and are not saved in the database.

To build the CLI executable instead:

```text
go build -o ./kminv-cli ./cmd/kminv
```

It opens the database once, displays a `kminv>` prompt, and supports `SET`,
`GET`, `DELETE`, `HAS`, `BATCH`, `COMPACT`, `STATS`, `HELP`, `EXIT`, and `QUIT`. Values
are displayed as text; binary values are not guaranteed to be readable losslessly
in the terminal. Quote arguments containing spaces, for example:

```text
SET greeting "hello world"
```

`SET` and `DELETE` print `OK` on success. `GET` prints the value or
`Key not found`; `HAS` prints `true` or `false`. `COMPACT` runs `db.Compact()`
and prints before/after sizes and duration; `STATS` prints live keys, file size,
live/dead bytes, bloat percentage, startup recovery stats, compaction history,
and operation counters. Commands and surrounding whitespace are
case-insensitive/ignored as appropriate. Invalid commands, invalid argument
counts, and unterminated quotes print an error and return to the prompt. `EXIT`,
`QUIT`, and EOF close the database before the process exits; input and shutdown
errors are reported.

The CLI can stage an atomic write batch explicitly:

```text
BATCH BEGIN
BATCH SET alice 100
BATCH SET bob 200
BATCH DELETE obsolete
BATCH COMMIT
```

`BATCH SET` and `BATCH DELETE` queue operations in order; validation happens at commit. `GET` and `HAS` read committed data and do not see queued writes. Plain `SET` and `DELETE` are rejected while a batch is active, to avoid accidental writes outside it. Use `BATCH DISCARD` to cancel; quitting or EOF also discards a pending batch. `BATCH COMMIT` clears the pending batch even on error: if rollback cannot be confirmed, the write outcome is unknown, so do not blindly retry. This is a write batch, not a transaction with snapshot reads or read-modify-write isolation.

## Compatibility

V2.2 opens version 1 logs and upgrades them to format 2 before writes. The
upgrade uses a separate copy and requires temporary disk space. Older KMinV
versions cannot open format 2 logs, so keep a backup before upgrading if you
may need to return to an older version. Restoring it loses later changes.

## Behavior and limitations

* Keys are limited to 1,024 bytes; values are limited to 1 MiB.
* Empty keys, empty values, and binary bytes are supported.
* The bit-packed `uint64` index supports log offsets up to $2^{43}$ bytes
  (8 TiB) and physical record sizes up to $2^{21}$ bytes (2 MiB).
* The log is authoritative and is validated sequentially on startup using a
  128 KB buffered reader to rebuild the in-memory index.
* Each successful mutation is appended and synchronized (`File.Sync`) before
  the in-memory index is updated.
* Batches are limited to 16 MiB encoded and 65,536 operations. Separate reads
  do not form a snapshot; a batch is not a general transaction.
* If a write or `File.Sync` fails, the database attempts to truncate back to
  the previous valid log end and sync the truncation. If rollback cannot be
  confirmed, the instance enters a terminal `failed` state and rejects further
  `Get`, `Set`, `Delete`, and `Compact` calls until closed and reopened.
* **Write errors:** `errors.Is(err, kminv.ErrWriteOutcomeUnknown)` marks a write whose outcome could not be confirmed. Close and reopen the database and inspect the application state before deciding whether to retry. `errors.Is(err, kminv.ErrDatabaseFailed)` marks an operation rejected because the instance was already in a terminal failed state; that rejected operation was not applied. A process crash or lost response can still leave the outcome unknown without returning an error.
* Overwrites and deletes leave dead bytes in the append-only log until
  compaction reclaims them. Manual `Compact()` waits for completion; its online
  pre-copy permits foreground operations, while final catch-up and replacement
  require exclusive access. Writes hold the database lock through sync, so
  slow storage during compaction can also delay reads. WSL scale tests observed
  occasional multi-second pauses; validate latency on your own storage.
  Automatic compaction is opt-in.
* If a crash interrupts compaction, any orphan `<log path>.compact` file is
  removed automatically on the next `Open()` after acquiring the lock, leaving
  the intact authoritative log untouched.
* `File.Sync` is the practical durability boundary, not a guarantee against
  every hardware or filesystem failure. Parent-directory syncing is performed
  on Unix during compaction log replacement, not on initial file creation.
* Single-instance locking uses `<log path>.lock` (`flock` on Unix, `LockFileEx`
  on Windows) paired with an in-process path guard. The 0-byte `.lock` file is
  intentionally left on disk after `Close()`, and the OS kernel releases the
  lock automatically on abnormal process termination. Exclusivity is reliable
  on local filesystems but is not guaranteed on network filesystems (NFS/SMB).
* `Close()` is terminal. Log-close and lock-release errors are preserved via
  `errors.Join`, and lock release is attempted even if closing the log fails.
  Repeated `Close()` calls are no-ops and return `nil`.

For example, after importing Go's `errors` package, an application can distinguish these cases:

```go
err := db.Write(batch)
switch {
case err == nil:
    // The batch committed successfully.
case errors.Is(err, kminv.ErrWriteOutcomeUnknown):
    // Close, reopen, and inspect application state before deciding whether to retry.
case errors.Is(err, kminv.ErrDatabaseFailed):
    // This operation was rejected; close and reopen the failed instance.
default:
    // Handle a validation, closed-database, or confirmed-rollback error.
}
```

## Testing

Run the regular suite:

```text
go test -v -count=1 ./...
```

Run the race suite:

```text
go test -race -count=1 ./...
```

Run the seeded model-checked crash recovery matrix:

```text
go test -v -race -run TestVerifiableRecoveryMatrix ./...
```

The regular suite, race suite, verifiable recovery matrix, and cross-OS builds
(`linux/amd64`, `darwin/arm64`, `darwin/amd64`, `windows/amd64`) pass in the
current development environment. Results can vary with the local Go toolchain
and platform.

## Benchmarks

The benchmark suite is in [db_bench_test.go](./db_bench_test.go). Run it with:

```text
go test -run='^$' -bench='.' -benchmem -count=6 .
```

The measurements below were captured on `windows/amd64` with a `13th Gen Intel(R) Core(TM) i7-13700HX` using `-count=6` (16-byte keys, 256-byte values unless noted). They are reproducible local baselines, not universal performance guarantees.

### V1.1.0 vs. V2.0.0 core operations

| Benchmark | V1.1.0 Baseline (`-count=3`) | V2.0.0 (`-count=6`) |
|---|---|---|
| `BenchmarkDBSet` | 0.22–0.25 ms/op; 834 B/op; 6 allocs/op | 0.11–0.24 ms/op; 833–834 B/op; 6 allocs/op |
| `BenchmarkDBGetExisting` | 15.93–17.89 µs/op; 708 B/op; 5 allocs/op | 2.93–3.18 µs/op; 592 B/op; 3 allocs/op |
| `BenchmarkDBGetMissing` | 31.18–33.83 ns/op; 0 B/op; 0 allocs/op | 23.04–64.07 ns/op; 0 B/op; 0 allocs/op |
| `BenchmarkDBDeleteExisting` | 0.21–0.27 ms/op; 289 B/op; 4 allocs/op | 0.12–0.26 ms/op; 289 B/op; 4 allocs/op |
| `BenchmarkDBGetScaling` (1k / 10k / 100k keys) | 14.97–15.59 / 15.44–17.88 / 16.79–32.15 µs/op; 708 B/op; 5 allocs/op | 3.07–3.97 / 3.09–3.61 / 3.27–3.89 µs/op; 592 B/op; 3 allocs/op |
| `BenchmarkDBIndexHeapPerKey` (1k / 10k / 100k keys) | ~68.0 / ~59.8 / ~51.0 B/key | ~68.1 / ~59.8 / ~51.0 B/key |
| `BenchmarkDBOpen` (1k keys) | 25.13–38.80 ms/op; 840 KB/op; 7,044 allocs/op | 0.52–0.58 ms/op; 532 KB/op; 3,051 allocs/op |
| `BenchmarkDBOpen` (10k keys) | 362–390 ms/op; 8.17 MB/op; 70,121 allocs/op | 8.27–13.07 ms/op; 3.89 MB/op; 30,116 allocs/op |
| `BenchmarkDBOpen` (100k keys) | 3.42–3.65 s/op; 79.9 MB/op; 700,710 allocs/op | 43.91–109.08 ms/op; 35.95 MB/op; 300,590 allocs/op |

### V2.0.0 compaction & workload suite

| Benchmark | Observed result (`-count=6`) |
|---|---|
| `BenchmarkDBGetValueSizes` (64 B: 1k / 10k / 100k) | 5.56–8.98 / 3.10–3.67 / 3.08–3.44 µs/op; 192 B/op; 3 allocs/op |
| `BenchmarkDBGetValueSizes` (4 KB: 1k / 10k / 100k) | 5.31–6.38 / 5.52–6.76 / 5.57–6.15 µs/op; 8,977–8,988 B/op; 3 allocs/op |
| `BenchmarkDBOpenDeadBytesSweep` (10k live: 0% / 50% / 80% dead) | 3.97–8.77 ms (2.76 MB) / 16.87–22.31 ms (5.51 MB) / 38.75–48.11 ms (13.78 MB) |
| `BenchmarkDBOverwriteHotKeyChurn` (`Open()`, before → after compact) | 7.96–11.35 ms (3.03 MB, 90.9% bloat) → 1.37–1.63 ms (0.28 MB, 0% bloat) |
| `BenchmarkDBDeleteHeavyOpen` (80% deleted, before → after compact) | 4.82–14.16 ms (3.01 MB, 81.7% bloat) → 0.82–0.95 ms (0.55 MB, 0% bloat) |
| `BenchmarkDBMixedWorkload` (80r/20w uniform / zipf) | 15.19–27.75 µs/op (p99 518–619 µs) / 15.87–27.42 µs/op (p99 521–631 µs) |
| `BenchmarkDBMixedWorkload` (95r/5w uniform / zipf) | 6.69–9.30 µs/op / 8.21–8.96 µs/op (p99 508–513 µs) |
| `BenchmarkDBCompact` (10k live, 50% bloat) | 60.97–68.14 ms/op; 2.76 MB reclaimed; 6.50 MB/op; 30,062 allocs/op |
| `BenchmarkDBCompact` (50k live, 50% bloat) | 255.28–304.04 ms/op; 13.78 MB reclaimed; 31.50 MB/op; 150,170 allocs/op |
| `BenchmarkDBCompact` (100k live, 50% bloat) | 533.46–603.11 ms/op; 27.56 MB reclaimed; 62.85 MB/op; 300,304 allocs/op |

`SET` and `DELETE` include synchronous durability work (`File.Sync`). On Windows,
the ~500 µs monotonic clock resolution causes ~3 µs individual `Get()` samples
in `BenchmarkDBMixedWorkload` to report `0 p50-us`/`0 p95-us`, while synchronous
writes appear cleanly in `p99-us`.

## Design documentation

See [design.md](./design.md) for the detailed public API, binary format,
bit-packed index, compaction protocol, crash-state matrix, recovery rules,
single-instance locking, verifiable crash testing, and platform limitations.
