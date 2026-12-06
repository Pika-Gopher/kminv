# kminv

kminv is a small embedded, single-instance Go key-value store. It accepts
arbitrary byte-oriented keys and values, persists mutations in an append-only
binary log, and keeps an in-memory key-to-record-offset index. V1.1.0 provides
crash-tail recovery, authoritative-log validation, exclusive single-instance
locking, and fault-injected write-failure hardening.

## Features

* Embedded Go package with no server process.

* Enforced single-instance access via `<log path>.lock` (in-process guard plus
  OS exclusive file locking), returning `ErrDatabaseLocked` on concurrent opens.

* Arbitrary `[]byte` keys and values, including empty and binary data.

* Append-only durable log with IEEE CRC-32 checksummed records.

* In-memory offset index; values remain in the log rather than the index.

* Recovery that truncates only clearly incomplete final tails and rejects
  complete or mid-log corruption.

* Explicit write-failure rollback with a terminal `failed` state when rollback
  cannot be confirmed, verified by deterministic fault-injection tests.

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
`GET`, `DELETE`, `HAS`, `HELP`, `EXIT`, and `QUIT`. Values are displayed as
text; binary values are not guaranteed to be readable losslessly in the
terminal. Quote arguments containing spaces, for example:

```text
SET greeting "hello world"
```

`SET` and `DELETE` print `OK` on success. `GET` prints the value or `Key not found`; `HAS` prints `true` or `false`. Commands and surrounding whitespace
are case-insensitive/ignored as appropriate. Invalid commands, invalid
argument counts, and unterminated quotes print an error and return to the
prompt. `EXIT`, `QUIT`, and EOF close the database before the process exits;
input and shutdown errors are reported.

## Behavior and limitations

* Keys are limited to 1,024 bytes.

* Values are limited to 1 MiB.

* Empty keys, empty values, and binary bytes are supported.

* The log is authoritative and is validated sequentially on startup to rebuild
  the in-memory index. Index snapshots from V1.0 were removed in V1.1.0 after
  baseline benchmarks showed they made `Open()` ~3x slower than direct replay.

* Each successful mutation is appended and synchronized before the in-memory
  index is updated.

* If a write or `File.Sync` fails, the database attempts to truncate back to
  the previous valid log end and sync the truncation. If rollback cannot be
  confirmed, the instance enters a terminal `failed` state and rejects further
  `Get`, `Set`, and `Delete` calls until closed and reopened.

* **Ambiguous write outcomes:** If a complete, valid record reaches disk,
  `File.Sync` fails, and rollback truncation also fails, the caller receives an
  error and the instance enters `failed`, yet the valid record will be
  recovered on the next `Open()`. Treat any write error that triggers a failed
  state as outcome-unknown until reopened.

* The append-only log grows when keys are overwritten or deleted; crash-safe
  compaction and log reclamation are planned for V2.

* `File.Sync` is the practical durability boundary, not a guarantee against
  every hardware or filesystem failure. Parent-directory syncing on initial
  file creation is not performed.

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

The regular suite, race suite, and cross-OS builds (`linux`, `darwin`,
`windows`) pass in the current development environment. Results can vary with
the local Go toolchain and platform.

## Benchmark baseline

The benchmark source is [db_bench_test.go](./db_bench_test.go). Run it with:

```text
go test -run=^$ -bench=. -benchmem -count=3 ./...
```

The following approximate ranges were observed on Windows/amd64 with an Intel
13th Gen Core i7-13700HX on V1.1.0 (snapshots removed, single-instance locking
enabled). They are baseline measurements, not universal performance guarantees.
Results depend on the machine, operating system, Go version, filesystem, and
background load.

| Benchmark | Observed result |
|---|---|
| Set | 0.22–0.25 ms/op; 834 B/op; 6 allocs/op |
| Get existing key | 15.93–17.89 µs/op; 708 B/op; 5 allocs/op |
| Get missing key | 31.18–33.83 ns/op; 0 B/op; 0 allocs/op |
| Delete existing key | 0.21–0.27 ms/op; 289 B/op; 4 allocs/op |
| Get with 1,000 keys | 14.97–15.59 µs/op; 708 B/op; 5 allocs/op |
| Get with 10,000 keys | 15.44–17.88 µs/op; 708–709 B/op; 5 allocs/op |
| Get with 100,000 keys | 16.79–32.15 µs/op; 708 B/op; 5 allocs/op |
| Index heap estimate, 1,000 keys | ~68.0 bytes/key |
| Index heap estimate, 10,000 keys | ~59.8 bytes/key |
| Index heap estimate, 100,000 keys | ~51.0 bytes/key |
| Open, 1,000 keys | 25.13–38.80 ms/op; 840 KB/op; 7,044–7,045 allocs/op |
| Open, 10,000 keys | 362–390 ms/op; 8.17 MB/op; 70,120–70,123 allocs/op |
| Open, 100,000 keys | 3.42–3.65 s/op; 79.9 MB/op; 700,706–700,713 allocs/op |

SET and DELETE include synchronous durability work (`File.Sync`) and are not
memory-only measurements. The bytes-per-key values are approximate heap
estimates, not exact total memory usage. Single-instance locking adds ~10
allocations (~1.1 KB) once per `Open()` and zero runtime overhead to `Get`,
`Set`, or `Delete`.

## Design documentation

See [design.md](./design.md) for the detailed public API, binary format,
recovery rules, single-instance locking, write-failure handling, fault-injection
strategy, platform limitations, and engineering decisions.