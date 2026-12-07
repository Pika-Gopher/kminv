# kminv

kminv is a small embedded, single-instance Go key-value store. It accepts
arbitrary byte-oriented keys and values, persists mutations in an append-only
binary log, and maintains a bit-packed in-memory hash index. V2.0.0 adds
crash-safe synchronous log compaction, 1-syscall `Get()` lookups, buffered
sequential startup recovery, lightweight `Stats()` diagnostics, and
model-checked crash recovery tests.

## Features

* Embedded Go package with no server process.
* Enforced single-instance access via `<log path>.lock` (in-process guard plus
  OS exclusive file locking), returning `ErrDatabaseLocked` on concurrent opens.
* Arbitrary `[]byte` keys and values, including empty and binary data.
* Append-only durable log with IEEE CRC-32 checksummed records.
* Bit-packed `uint64` in-memory index (43-bit offset + 21-bit physical record
  size), enabling single-`ReadAt` lookups and exact $O(1)$ live/dead byte
  accounting without keeping values in RAM.
* Buffered sequential startup recovery that truncates only clearly incomplete
  final tails, removes orphan `.compact` files, and rejects mid-log or complete
  corruption.
* Crash-safe synchronous log compaction (`Compact()`) with atomic cross-OS log
  replacement (`os.Rename` + directory sync on Unix; `MoveFileEx` with
  `MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH` on Windows).
* Explicit write-failure rollback with a terminal `failed` state when rollback
  cannot be confirmed, verified by deterministic fault-injection tests and a
  seeded model-checked recovery matrix.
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

To build the CLI executable instead:

```text
go build -o ./kminv-cli ./cmd/kminv
```

It opens the database once, displays a `kminv>` prompt, and supports `SET`,
`GET`, `DELETE`, `HAS`, `COMPACT`, `STATS`, `HELP`, `EXIT`, and `QUIT`. Values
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

## Behavior and limitations

* Keys are limited to 1,024 bytes; values are limited to 1 MiB.
* Empty keys, empty values, and binary bytes are supported.
* The bit-packed `uint64` index supports log offsets up to $2^{43}$ bytes
  (8 TiB) and physical record sizes up to $2^{21}$ bytes (2 MiB).
* The log is authoritative and is validated sequentially on startup using a
  128 KB buffered reader to rebuild the in-memory index.
* Each successful mutation is appended and synchronized (`File.Sync`) before
  the in-memory index is updated.
* If a write or `File.Sync` fails, the database attempts to truncate back to
  the previous valid log end and sync the truncation. If rollback cannot be
  confirmed, the instance enters a terminal `failed` state and rejects further
  `Get`, `Set`, `Delete`, and `Compact` calls until closed and reopened.
* **Ambiguous write outcomes:** If a complete, valid record reaches disk,
  `File.Sync` fails, and rollback truncation also fails, the caller receives an
  error and the instance enters `failed`, yet the valid record will be
  recovered on the next `Open()`. Treat any write error that triggers a failed
  state as outcome-unknown until reopened.
* Overwrites and deletes leave dead bytes in the append-only log until
  `Compact()` is called. Compaction in V2.0.0 is synchronous and manual
  (holding the database mutex); concurrent reads and paced online/auto
  compaction are planned for V2.1.0.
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
go test -run='^$' -bench='.' -benchmem -count=6 -timeout=0 .
```

All measurements below were captured on a `13th Gen Intel(R) Core(TM) i7-13700HX`
using `-count=6` (16-byte keys, 256-byte values unless noted). They are
reproducible local baselines, not universal performance guarantees.

### V1.1.0 vs. V2.0.0 core operations (`windows/amd64`)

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

### V2.0.0 compaction & workload suite (`windows/amd64`)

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

### V2.0.0 Linux baseline (`linux/amd64`, WSL2 ext4)

Captured on native WSL2 ext4 (`-count=6`) to provide nanosecond `clock_gettime`
percentile resolution and serve as the `benchstat` baseline for V2.1.0+:

| Benchmark | Observed result (`-count=6`) |
|---|---|
| `BenchmarkDBSet` | 0.77–1.38 ms/op; 1,024–1,027 B/op; 6 allocs/op |
| `BenchmarkDBGetExisting` | 0.51–0.65 µs/op; 592 B/op; 3 allocs/op |
| `BenchmarkDBGetMissing` | 23.81–28.47 ns/op; 0 B/op; 0 allocs/op |
| `BenchmarkDBDeleteExisting` | 0.90–1.42 ms/op; 480 B/op; 4 allocs/op |
| `BenchmarkDBGetScaling` (1k / 10k / 100k keys) | 0.63–0.76 / 0.71–0.86 / 0.67–0.92 µs/op; 592 B/op; 3 allocs/op |
| `BenchmarkDBGetValueSizes` (64 B: 1k / 10k / 100k) | 0.57–0.73 / 0.52–0.67 / 0.57–0.68 µs/op; 192 B/op; 3 allocs/op |
| `BenchmarkDBGetValueSizes` (4 KB: 1k / 10k / 100k) | 3.52–4.16 / 3.39–4.03 / 2.68–4.13 µs/op; 8,976 B/op; 3 allocs/op |
| `BenchmarkDBIndexHeapPerKey` (1k / 10k / 100k keys) | ~68.0 / ~59.8 / ~51.0 B/key |
| `BenchmarkDBOpen` (1k / 10k / 100k keys) | 0.35–0.59 ms / 4.52–6.39 ms / 44.24–61.77 ms |
| `BenchmarkDBOpenDeadBytesSweep` (10k live: 0% / 50% / 80% dead) | 4.67–6.52 ms (2.76 MB) / 9.73–12.71 ms (5.51 MB) / 20.51–30.79 ms (13.78 MB) |
| `BenchmarkDBOverwriteHotKeyChurn` (`Open()`, before → after compact) | 3.57–4.18 ms (3.03 MB, 90.9% bloat) → 0.44–0.54 ms (0.28 MB, 0% bloat) |
| `BenchmarkDBDeleteHeavyOpen` (80% deleted, before → after compact) | 4.51–6.71 ms (3.01 MB, 81.7% bloat) → 0.80–1.01 ms (0.55 MB, 0% bloat) |
| `BenchmarkDBMixedWorkload` (80r/20w uniform) | 182–329 µs/op; p50 1.50–1.90 µs; p95 1.02–1.89 ms; p99 1.56–4.24 ms |
| `BenchmarkDBMixedWorkload` (80r/20w zipf) | 177–289 µs/op; p50 1.29–1.54 µs; p95 0.99–1.70 ms; p99 1.59–3.68 ms |
| `BenchmarkDBMixedWorkload` (95r/5w uniform) | 53–101 µs/op; p50 0.83–1.03 µs; p95 444–590 µs; p99 1.29–2.82 ms |
| `BenchmarkDBMixedWorkload` (95r/5w zipf) | 54–83 µs/op; p50 0.64–0.84 µs; p95 394–562 µs; p99 1.30–2.15 ms |
| `BenchmarkDBCompact` (10k / 50k / 100k live, 50% bloat) | 16.32–18.96 ms (2.76 MB) / 83.77–107.32 ms (13.78 MB) / 160.55–188.80 ms (27.56 MB reclaimed) |

On Linux (WSL2), page-cache `Get()` lookups drop below 1 µs across 1k–100k keys
and `Compact()` runs ~3.2x faster than on Windows, while synchronous `Set()` and
`Delete()` latencies (~0.77–1.42 ms) reflect WSL2 virtual-disk (`.vhdx`)
`fsync` overhead.

## Design documentation

See [design.md](./design.md) for the detailed public API, binary format,
bit-packed index, compaction protocol, crash-state matrix, recovery rules,
single-instance locking, verifiable crash testing, and platform limitations.