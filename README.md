# kminv

kminv is an embedded, single-instance key-value store written in Go. It keeps
an append-only log on disk and a compact in-memory hash index for point lookups.
Version 2.2 adds atomic write batches and group commit for concurrent writes.

- Synchronous writes and checksummed records, with recovery on open.
- Concurrent reads, online compaction, and optional automatic compaction.
- Ordered atomic batches, without requiring a server or network service.
- Storage, recovery, and compaction statistics through `Stats()`.

Keys and values are byte slices. The engine targets a single local database
instance; it does not provide SQL, ordered scans, replication, or general
transactions with snapshot reads.

## Get started

The module requires Go 1.26. From the repository root, start the CLI with:

```sh
go run ./cmd/kminv ./data.kv
```

```text
SET greeting "hello world"
GET greeting
STATS
COMPACT
EXIT
```

Run `HELP` for commands. To enable automatic compaction, pass options before
the database path:

```sh
go run ./cmd/kminv -auto-compact -compact-min-bytes=67108864 -compact-soft-bloat=0.30 -compact-hard-bloat=0.70 -compact-idle=2s -compact-interval=5s -compact-bytes-per-sec=20971520 ./data.kv
```

Run `go run ./cmd/kminv -help` for all flags. Settings apply to the current
process and are not stored in the database. Automatic compaction is off by
default; its copy rate defaults to unlimited. Manual `COMPACT` targets 50 MiB/s
during the snapshot copy.

## Use from Go

After a release containing the module-path change is published, install the
package in your Go project with:

```sh
go get github.com/Pika-Gopher/kminv/v2
```

The existing v2.2.0 tag predates this change; it does not expose the `/v2`
module path. A later patch release is needed for the command above.

```go
package main

import (
    "fmt"
    "log"

    "github.com/Pika-Gopher/kminv/v2"
)

func main() {
    db, err := kminv.Open("data.kv")
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()

    if err := db.Set([]byte("name"), []byte("kminv")); err != nil {
        log.Fatal(err)
    }
    value, found, err := db.Get([]byte("name"))
    if err != nil {
        log.Fatal(err)
    }
    if found {
        fmt.Println(string(value))
    }

    batch := kminv.NewWriteBatch()
    batch.Set([]byte("a"), []byte("one"))
    batch.Delete([]byte("old"))
    if err := db.Write(batch); err != nil {
        log.Fatal(err)
    }
}
```

A batch applies its mutations in order as one atomic write. It copies keys and
values when they are added, and may be reset and reused after `Write` returns.
It is not safe to mutate concurrently. Separate reads do not form a snapshot.

The equivalent CLI workflow is explicit:

```text
BATCH BEGIN
BATCH SET a one
BATCH DELETE old
BATCH COMMIT
```

`GET` and `HAS` see committed state, not staged changes. Plain `SET` and
`DELETE` are rejected during a batch. `BATCH DISCARD`, exit, and EOF discard
pending changes; a commit error clears the pending batch.

## Compatibility and limits

- Opening a format 1 database upgrades it to format 2 using a separate copy.
  Allow temporary disk space and keep a backup if you may need an older KMinV
  version: older versions reject upgraded logs, and restoring a backup loses
  subsequent writes.
- Keys are limited to 1,024 bytes, values to 1 MiB, and an encoded batch to
  16 MiB and 65,536 operations. Empty keys and values are allowed.
- A successful mutation that appends data is synced before its index update
  becomes visible. Empty batches and standalone deletes of absent keys are
  no-ops and do not require an append or sync.
  `ErrWriteOutcomeUnknown` means a failed write's outcome could not be
  confirmed; close, reopen, and inspect state before deciding whether to retry.
  `ErrDatabaseFailed` identifies an operation rejected by an already-failed
  instance. A crash or lost response can also leave an outcome unknown.
- Compaction copies live data online but can delay foreground requests, including
  reads during a slow write sync. Occasional multi-second pauses occurred in a
  large WSL test; measure on your target storage.
- A lock file enforces single-instance access. Local filesystem locking is not
  guaranteed on network filesystems. Durability depends on the filesystem and
  hardware honoring sync and replacement semantics.

## Performance snapshot

On one WSL2 system with an i7-13700HX, six alternating one-second samples of a
256-byte synchronous-write workload gave v2.2 a median aggregate **86 µs/op**
with 16 writers, versus **602 µs/op** for v2.1. This is approximately **7× the
aggregate throughput** in that workload; it is not per-request latency.

In separate short, unpaired 16-writer tests, median aggregate times were
**190 µs/op** for KMinV, **1,356 µs/op** for Bitcask, **945 µs/op** for bbolt,
and **139 µs/op** for Pebble. On a 7.25 GiB logical Zipfian dataset, KMinV v2.2
reached a median **48,299 reads/s** and **14,219 ops/s** in a 95% read / 5%
synchronous-write mix. These figures show strengths in selected workloads, not
a general ranking: the large run had substantial system drift, a cache-friendly
hot set, and non-interleaved Pebble trials.

See [design.md](./design.md) for methodology, latency, version and
peer tables, and tradeoffs. Benchmark results are workload- and machine-specific.

## Testing

```sh
go test ./...
go test -race ./...
go test -v -race -run TestVerifiableRecoveryMatrix ./...
```

The regular tests cover recovery, batch atomicity, upgrade, failure injection,
and compaction. Process-termination tests do not simulate power loss. WSL and
Windows runtime tests have passed; macOS has been cross-built but not runtime
tested in this project environment.
