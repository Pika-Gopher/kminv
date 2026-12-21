<div align="center">

# kminv

**A minimalist embedded key-value store, built in Go.**

[Quick start](#quick-start) · [Go API](#go-api) · [CLI](#cli) · [How it works](#how-it-works) · [Performance](#performance) · [Limits](#limits-and-compatibility)

</div>

---

kminv stores byte keys and values in an append-only log and uses an in-memory
hash index for point lookups. It combines synchronous writes and crash recovery
with concurrent reads, online compaction, atomic write batches, and group commit.
It runs inside your process; there is no server to start.

## At a glance

| Area | Design |
|---|---|
| **Storage** | Append-only log, checksummed records, in-memory hash index |
| **Writes** | Synchronous mutations, atomic batches, bounded group commit |
| **Maintenance** | Online compaction; automatic compaction is optional |
| **Access** | Embedded Go API and interactive CLI; one database instance at a time |
| **Scope** | Point operations; no SQL, ordered scans, network replication, or snapshot transactions |

## Quick start

**Requires Go 1.26.** From the repository root, open the CLI:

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

Run `HELP` in the CLI to see the available commands. To use kminv in another Go
module, install the versioned package:

```sh
go get github.com/Pika-Gopher/kminv/v2@v2.2.1
```

The former v2.2.0 tag predates the GitHub module-path fix. Use v2.2.1 or later
for the `/v2` import path.

## Go API

```go
package main

import (
    "fmt"
    "log"

    "github.com/Pika-Gopher/kminv/v2"
)

func main() {
    if err := run(); err != nil {
        log.Fatal(err)
    }
}

func run() error {
    db, err := kminv.Open("data.kv")
    if err != nil {
        return err
    }
    defer db.Close()

    if err := db.Set([]byte("name"), []byte("kminv")); err != nil {
        return err
    }
    value, found, err := db.Get([]byte("name"))
    if err != nil {
        return err
    }
    if found {
        fmt.Println(string(value))
    }

    batch := kminv.NewWriteBatch()
    batch.Set([]byte("a"), []byte("one"))
    batch.Delete([]byte("old"))
    return db.Write(batch)
}
```

A batch applies its mutations in order as one atomic write. It copies its inputs
and may be reset and reused after `Write` returns. Do not mutate a batch
concurrently or while it is being written. Separate reads do not form a snapshot.

## CLI

Use a batch explicitly when several writes need to commit together:

```text
BATCH BEGIN
BATCH SET a one
BATCH DELETE old
BATCH COMMIT
```

`GET` and `HAS` see committed data, not staged changes. Plain `SET` and `DELETE`
are rejected while a batch is active. `BATCH DISCARD`, exit, and EOF discard
pending changes; a failed commit clears the pending batch.

Automatic compaction is off by default. To enable it, pass options **before**
the database path:

```sh
go run ./cmd/kminv -auto-compact -compact-min-bytes=67108864 -compact-soft-bloat=0.30 -compact-hard-bloat=0.70 -compact-idle=2s -compact-interval=5s -compact-bytes-per-sec=20971520 ./data.kv
```

Run `go run ./cmd/kminv -help` for all options. Settings apply to the current
process and are not saved in the database. The automatic copy rate defaults to
unlimited; manual `COMPACT` targets an average 50 MiB/s during snapshot copy.

## How it works

```text
   Writes ──> commit queue ──> append + sync ──> update index
   Get ─────> in-memory index ─────────────────> read record from log
   Compaction ──> copy snapshot ──> replay concurrent writes ──> replace log
```

The log is authoritative. On open, kminv replays it to rebuild the index and
repairs clearly incomplete trailing writes. A packed index entry stores a
record's offset and size, so a point lookup can read the record directly.

Compaction copies live records while foreground work continues, then replays
concurrent writes and replaces the log under an exclusive lock. It orders the
snapshot using approximate read heat from a fixed-size sketch. Group commit
lets independent concurrent writes share a sync without merging them into a
single transaction.

## Performance

These are local observations, not guarantees. Tests ran on WSL2 with an Intel
i7-13700HX and Go 1.26. Write times below are **aggregate time per operation**,
not individual request latency.

**Version comparison:** median of six alternating one-second samples, using
256-byte values and synchronous writes.

| Version | One writer | 16 writers |
|---|---:|---:|
| v2.1 | 542 µs/op | 602 µs/op |
| v2.2 | 600 µs/op | 86 µs/op |

In this 16-writer workload, v2.2 achieved approximately **7× v2.1's aggregate
throughput**. The samples did not establish a clear single-writer or cached-read
difference between the versions.

**Peer comparison:** median of three short, sequential and unpaired 16-writer
tests with synchronous writes.

| Engine | Aggregate time |
|---|---:|
| kminv v2.2 | 190 µs/op |
| Bitcask | 1,356 µs/op |
| bbolt | 945 µs/op |
| Pebble | 139 µs/op |

On a separate **7.25 GiB logical** Zipfian dataset with four workers, v2.2's
three-run medians were **48,299 reads/s** and **14,219 ops/s** for a 95% read /
5% synchronous-write mix. Those runs had substantial system drift and a
cache-friendly hot set; they are not cold-storage measurements. The peer tests
cover selected workloads and do not establish a general engine ranking.

See [design.md](./design.md) for latency percentiles, version and peer tables,
compaction results, methodology, and limitations.

## Limits and compatibility

- Keys are limited to 1,024 bytes, values to 1 MiB, and an encoded batch to
  16 MiB and 65,536 operations. Empty keys and values are supported.
- Opening a format 1 database upgrades it to format 2 using a separate copy.
  Allow temporary disk space and keep a backup if you may need an older version:
  older binaries reject format 2, and restoring a backup loses later writes.
- A mutation that appends data is synced before its index update becomes visible.
  Empty batches and standalone deletes of absent keys do not require an append
  or sync. Durability depends on filesystem and hardware sync semantics.
- `ErrWriteOutcomeUnknown` means a failed write's outcome could not be
  confirmed. Close, reopen, and inspect state before deciding whether to retry.
  `ErrDatabaseFailed` identifies an operation rejected by an already-failed
  instance. A crash or lost response can also leave an outcome unknown.
- Compaction and slow write syncs can delay reads. Large WSL tests observed
  occasional multi-second pauses; measure latency on your target storage.
- A lock file enforces single-instance access. Locking is not guaranteed on
  network filesystems. kminv does not provide encryption or cryptographic
  integrity protection.

## Tests and documentation

```sh
go test ./...
go test -race ./...
go test -v -race -run TestVerifiableRecoveryMatrix ./...
```

The suite covers recovery, batch atomicity, upgrades, failure injection, and
compaction. Process-termination tests do not simulate power loss. WSL and native
Windows runtime tests have passed; macOS binaries were cross-built but not run
on macOS in this project environment.

- [Design and benchmark details](./design.md)
- [Software requirements](./srs.md)
