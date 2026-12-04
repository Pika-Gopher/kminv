# kminv — Software Requirements Specification & Feature Roadmap

**Target Versions:** V1.1.0 (Hardening & Simplification) → V2.0.0 (Storage Capabilities)  
**Language:** Go  
**Project Type:** Persistent, embedded key-value database engine

---

## Project Goal

Build a persistent embedded key-value database in Go, focused on reliable storage, crash-safe recovery, and measurable, evidence-based performance.

**Proposed V2 identity:** A persistent key-value store with crash-safe storage reclamation, verifiable recovery, and workload-driven performance analysis.

---

# V1.1.0 — Reliability, Hardening, and Simplification

**Goal:** Simplify the engine by removing unvalidated complexity, harden failure handling, and enforce single-instance safety before introducing V2 compaction.

### 1. Remove Index Snapshots (Evidence-Based Simplification)
- **Rationale:** V1 baseline benchmarks demonstrated that opening with a snapshot is ~3x slower than a cold log replay across all tested scales (e.g., 3.77–4.22 s vs. 1.24–1.34 s at 100,000 keys) because full-log validation plus snapshot verification duplicates work.
- Remove `.index` snapshot serialization, loading, and fallback paths (`snapshot.go`, `snapshot_test.go`).
- Remove snapshot-only platform helpers (`snapshot_replace_*.go`, `snapshot_dirsync_*.go`) until atomic file replacement is needed for V2 compaction.
- Simplify `Open()` to always perform sequential authoritative log validation and index reconstruction.
- Simplify `Close()` to mark the instance closed and close the log file without sidecar persistence.
- Update benchmarks to measure cold `Open()` directly across key counts.

### 2. Write Failure Handling
- Audit the complete mutation sequence: validate, encode, append, sync, index update, and rollback.
- Define explicit behavior when a write fails before or after bytes reach disk.
- Prevent the database from continuing with potentially inconsistent in-memory state by transitioning to a terminal `failed` state whenever rollback cannot be confirmed.
- Document ambiguous write outcomes, including when a `File.Sync` failure leaves valid bytes on disk that will be recovered on the next `Open()`.

### 3. Fault-Injection Testing
- Introduce internal testable seams around log file I/O (`Write`, `Sync`, `Truncate`, `Close`).
- Test partial record writes and write errors.
- Test synchronization failures.
- Test truncation and rollback failures (verifying transition to the `failed` state).
- Test interrupted writes followed by database reopening.
- Verify that recovery produces the expected logical database state in all cases.

### 4. Single-Instance Database Locking
- Prevent multiple database instances or processes from opening and modifying the same database simultaneously.
- Implement cross-process exclusive locking (e.g., `flock` on Unix, `LockFileEx` on Windows) paired with an in-process canonical-path guard.
- Define lock acquisition order (before log read/repair in `Open()`) and release behavior (after log close in `Close()`, even on error).
- Test concurrent open rejection (same-process and cross-process), normal shutdown release, and automatic release after abnormal process termination.
- Document platform-specific locking limitations.

### 5. Recovery Audit
- Audit recovery behavior for partial length prefixes, incomplete final record bodies, complete corrupted records, and middle-of-log corruption.
- Verify that incomplete tails are truncated to the exact last validated boundary and synced.
- Verify that unrecoverable corruption always fails `Open()` without silently skipping bytes.

### 6. Release Verification
- Run the full test suite and race detector (`go test -race ./...`) in a supported environment.
- Verify builds across supported operating systems (`linux`, `windows`, `darwin`).
- Ensure `design.md` and `README.md` accurately reflect actual V1.1.0 behavior, including the removal of snapshots.
- Record known limitations and durability guarantees accurately.

**V1.1.0 exit criterion:** Index snapshots are removed, single-instance locking is enforced, failure behavior is explicit and fault-tested, and the database never silently continues in an uncertain state.

---

# V2 — Storage Capabilities and Differentiation

**Goal:** Give kminv a meaningful differentiator through crash-safe compaction, verifiable recovery, and evidence-based performance analysis.

## 1. Crash-Safe Log Compaction — Core Feature
- Reclaim obsolete records created by overwrites and deletions.
- Preserve only the latest live value for each key.
- Rebuild the in-memory index using the new compacted record offsets.
- Publish the compacted log safely using atomic replacement and directory synchronization where supported.
- Define exact behavior if the process crashes at any stage during compaction.
- Preserve the previous valid database until the compacted log is safely published.
- Ensure the database can reopen cleanly after an interrupted compaction (including cleaning up orphaned temporary files).
- Test repeated compaction and compaction of databases containing deleted, overwritten, and empty-value keys.

**Success criterion:** Compaction reduces disk usage and startup replay time without losing acknowledged writes or producing an incorrect logical state.

## 2. Verifiable Recovery — Core Differentiator
- Build a systematic recovery test suite around injected failures.
- Simulate crashes or failures at critical persistence and compaction stages.
- Reopen the database after each simulated failure.
- Compare the recovered state against an expected reference model.
- Verify that all acknowledged operations remain present.
- Verify that incomplete or unacknowledged operations follow the documented durability contract.
- Detect missing, duplicated, stale, or incorrectly recovered values.
- Document exactly which failure scenarios are tested and what guarantees they establish.

**Success criterion:** Recovery guarantees are demonstrated through repeatable, automated tests rather than documentation claims alone.

## 3. Self-Measuring Storage Diagnostics
Expose or report lightweight storage statistics, including:
- Total log size (bytes).
- Number of live keys.
- Estimated obsolete-record space (bytes / ratio).
- Number of records scanned during startup recovery.
- Startup and recovery duration.
- Disk usage before and after compaction.

Keep diagnostics simple. Do not introduce a monitoring server or a complex observability stack.

**Success criterion:** Users can observe storage overhead and measure the impact of compaction and recovery directly.

## 4. Workload-Driven Benchmark Suite
Create reproducible benchmarks for:
- Exact-key reads and writes.
- Missing-key lookups.
- Repeated overwrites of existing keys.
- Delete-heavy workloads.
- Sequential and random keys.
- Mixed read/write workloads.
- Startup across different database sizes and fragmentation ratios.
- Recovery after interrupted operations.
- Disk usage and startup time before and after compaction.

Measure where practical:
- Latency and throughput.
- Allocations per operation.
- Memory usage.
- Startup and recovery time.
- On-disk size.

Publish baseline and post-compaction results. Avoid performance claims that are not supported by measurements.

**Success criterion:** Every optimization has a measurable purpose and a reproducible result.

## 5. Ordered Iteration, Range Queries, and Prefix Scans
- Add an API for iterating through keys in bytewise lexicographic order.
- Support bounded range queries.
- Support prefix scans.
- Define inclusive and exclusive boundaries.
- Define ordering, limits, and behavior for empty or unbounded ranges.
- Preserve correct behavior for arbitrary binary keys.
- Define consistency behavior when reads overlap concurrent writes.

Initially, evaluate a scan-and-sort implementation against adding an ordered index.

**Success criterion:** The API has precise semantics and is covered by correctness tests and benchmarks.

## 6. Ordered-Index Experiment
- Compare the existing hash index against an ordered structure (e.g., B-tree).
- Measure exact-key lookup performance.
- Measure range and prefix query performance.
- Measure memory usage, mutation overhead, and startup cost.
- Keep the ordered index only if the measurements justify its added complexity.

The hash index remains the default unless benchmark evidence supports changing the design.

**Success criterion:** The data-structure choice is justified by workload measurements rather than assumptions.

## 7. Documentation and Final Release
- Document the storage format and core invariants.
- Explain mutation durability and recovery behavior.
- Document compaction and its crash-safety guarantees.
- Publish reproducible benchmark results.
- Explain the trade-offs of the hash index and optional ordered index.
- Update the README with examples, limitations, and supported environments.
- Keep the public API small and coherent.

**Success criterion:** A developer can understand the architecture, run the tests and benchmarks, and verify the main reliability claims.

---

# Explicitly Out of Scope

Do not add these merely to increase the feature count:
- Index snapshots (removed in V1.1.0 after benchmarks showed ~3x startup regression; revisit only if V2 compaction proves insufficient and a true fast-path is justified).
- SQL query engine.
- Transactions spanning multiple keys.
- Distributed replication.
- Network server or client protocol.
- LSM-tree architecture.
- Background compaction.
- Complex caching or eviction.
- Authentication, users, or permissions.
- Encryption.
- Multiple competing storage engines.
- A large plugin or configuration system.
- Group commit or batch writes without a demonstrated need.

These can be reconsidered only if a concrete requirement and measurable benefit justify them.

---

# Recommended Implementation Order

1. Remove index snapshots and simplify `Open()` / `Close()` (V1.1.0).
2. Implement single-instance database locking and cross-process tests (V1.1.0).
3. Audit write-failure handling and add fault-injection tests (V1.1.0).
4. Complete the recovery audit and V1.1.0 release verification.
5. Design the compaction protocol and its crash states before implementation (V2).
6. Implement crash-safe compaction incrementally (V2).
7. Add crash and recovery verification tests for every critical compaction stage (V2).
8. Add lightweight storage diagnostics (V2).
9. Expand the workload-driven benchmark suite and publish results (V2).
10. Define and implement ordered-scan API semantics (V2).
11. Experiment with an ordered index only if benchmarks justify the added complexity (V2).