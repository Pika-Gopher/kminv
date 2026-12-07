package kminv

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type crashScenario int

const (
	crashMutationPartialWrite crashScenario = iota
	crashMutationShortWrite
	crashMutationSyncCleanRollback
	crashMutationSyncAmbiguous
	crashCompactMidWriteOrphan
	crashCompactSyncOrphan
	crashCompactRenameUnix
	crashCompactRenameWindows
	crashCompactPostRenameSyncDir
	crashCompactPostRenameReopen
)

func (s crashScenario) String() string {
	switch s {
	case crashMutationPartialWrite:
		return "mutation_partial_write"
	case crashMutationShortWrite:
		return "mutation_short_write"
	case crashMutationSyncCleanRollback:
		return "mutation_sync_clean_rollback"
	case crashMutationSyncAmbiguous:
		return "mutation_sync_ambiguous"
	case crashCompactMidWriteOrphan:
		return "compact_mid_write_orphan"
	case crashCompactSyncOrphan:
		return "compact_sync_orphan"
	case crashCompactRenameUnix:
		return "compact_rename_unix"
	case crashCompactRenameWindows:
		return "compact_rename_windows"
	case crashCompactPostRenameSyncDir:
		return "compact_post_rename_syncdir"
	case crashCompactPostRenameReopen:
		return "compact_post_rename_reopen"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

func (s crashScenario) isCompact() bool {
	return s >= crashCompactMidWriteOrphan
}

func (s crashScenario) allowsInFlight() bool {
	return s == crashMutationSyncAmbiguous
}

var errSimulatedCrash = errors.New("simulated crash fault")

type crashFS struct {
	base    storageFS
	logPath string

	armed    bool
	scenario crashScenario
	rng      *rand.Rand
	crashed  bool
}

func (c *crashFS) arm(scenario crashScenario, rng *rand.Rand) {
	c.armed = true
	c.scenario = scenario
	c.rng = rng
	c.crashed = false
}

func (c *crashFS) NeedsCloseBeforeRename() bool {
	if c.armed {
		switch c.scenario {
		case crashCompactRenameUnix:
			return false
		case crashCompactRenameWindows:
			return true
		}
	}
	return c.base.NeedsCloseBeforeRename()
}

func (c *crashFS) OpenFile(name string, flag int, perm os.FileMode) (storageFile, error) {
	if c.armed && c.scenario == crashCompactPostRenameReopen && name == c.logPath && c.crashed {
		return nil, errSimulatedCrash
	}
	f, err := c.base.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &crashFile{
		base:      f,
		fs:        c,
		isCompact: strings.HasSuffix(name, ".compact"),
	}, nil
}

func (c *crashFS) Rename(oldpath, newpath string) error {
	if c.armed {
		switch c.scenario {
		case crashCompactRenameUnix, crashCompactRenameWindows:
			c.crashed = true
			return errSimulatedCrash
		case crashCompactPostRenameReopen:
			if err := c.base.Rename(oldpath, newpath); err != nil {
				return err
			}
			// Mark crashed after rename so the subsequent reopen fails.
			c.crashed = true
			return nil
		}
	}
	return c.base.Rename(oldpath, newpath)
}

func (c *crashFS) Remove(name string) error {
	// Once an orphan-producing crash fires, block cleanup to simulate SIGKILL / power loss.
	if c.armed && c.crashed && strings.HasSuffix(name, ".compact") {
		return errSimulatedCrash
	}
	return c.base.Remove(name)
}

func (c *crashFS) SyncDir(dir string) error {
	if c.armed && c.scenario == crashCompactPostRenameSyncDir {
		c.crashed = true
		return errSimulatedCrash
	}
	return c.base.SyncDir(dir)
}

type crashFile struct {
	base      storageFile
	fs        *crashFS
	isCompact bool
}

func (f *crashFile) ReadAt(p []byte, off int64) (int, error) {
	return f.base.ReadAt(p, off)
}

func (f *crashFile) Stat() (os.FileInfo, error) {
	return f.base.Stat()
}

func (f *crashFile) Close() error {
	return f.base.Close()
}

func (f *crashFile) WriteAt(p []byte, off int64) (int, error) {
	if f.fs.armed && !f.fs.crashed {
		if !f.isCompact && (f.fs.scenario == crashMutationPartialWrite || f.fs.scenario == crashMutationShortWrite) {
			f.fs.crashed = true
			cut := 1
			if len(p) > 2 {
				cut = 1 + f.fs.rng.IntN(len(p)-1)
			}
			n, _ := f.base.WriteAt(p[:cut], off)
			if f.fs.scenario == crashMutationShortWrite {
				return n, nil
			}
			return n, errSimulatedCrash
		}
		if f.isCompact && f.fs.scenario == crashCompactMidWriteOrphan {
			f.fs.crashed = true
			cut := 1
			if len(p) > 2 {
				cut = 1 + f.fs.rng.IntN(len(p)-1)
			}
			n, _ := f.base.WriteAt(p[:cut], off)
			return n, errSimulatedCrash
		}
	}
	return f.base.WriteAt(p, off)
}

func (f *crashFile) Sync() error {
	if f.fs.armed && !f.fs.crashed {
		if !f.isCompact && (f.fs.scenario == crashMutationSyncCleanRollback || f.fs.scenario == crashMutationSyncAmbiguous) {
			f.fs.crashed = true
			return errSimulatedCrash
		}
		if f.isCompact && f.fs.scenario == crashCompactSyncOrphan {
			f.fs.crashed = true
			return errSimulatedCrash
		}
	}
	return f.base.Sync()
}

func (f *crashFile) Truncate(size int64) error {
	if f.fs.armed && f.fs.crashed && !f.isCompact {
		switch f.fs.scenario {
		case crashMutationPartialWrite, crashMutationShortWrite, crashMutationSyncAmbiguous:
			// Block rollback truncation to simulate abrupt crash before rollback completes.
			return errSimulatedCrash
		}
	}
	return f.base.Truncate(size)
}

type simOpKind int

const (
	simOpSet simOpKind = iota
	simOpSetEmpty
	simOpDelete
	simOpCompact
)

type simOp struct {
	kind  simOpKind
	key   string
	value []byte
}

func (o simOp) apply(state map[string][]byte) {
	switch o.kind {
	case simOpSet, simOpSetEmpty:
		state[o.key] = append([]byte(nil), o.value...)
	case simOpDelete:
		delete(state, o.key)
	case simOpCompact:
		// Logical state is unchanged.
	}
}

func cloneOracle(src map[string][]byte) map[string][]byte {
	dst := make(map[string][]byte, len(src))
	for k, v := range src {
		dst[k] = append([]byte(nil), v...)
	}
	return dst
}

func randomValue(rng *rand.Rand) []byte {
	n := 1 + rng.IntN(256)
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(rng.Uint32())
	}
	return buf
}

func pickExistingKey(rng *rand.Rand, state map[string][]byte, keySpace []string) (string, bool) {
	var present []string
	for _, k := range keySpace {
		if _, ok := state[k]; ok {
			present = append(present, k)
		}
	}
	if len(present) == 0 {
		return "", false
	}
	return present[rng.IntN(len(present))], true
}

func generateRandomOp(rng *rand.Rand, committed map[string][]byte, keySpace []string, allowCompact bool) simOp {
	roll := rng.IntN(100)
	switch {
	case allowCompact && roll < 8:
		return simOp{kind: simOpCompact}
	case roll < 45:
		return simOp{
			kind:  simOpSet,
			key:   keySpace[rng.IntN(len(keySpace))],
			value: randomValue(rng),
		}
	case roll < 65:
		// Overwrite an existing key if available.
		if k, ok := pickExistingKey(rng, committed, keySpace); ok {
			return simOp{kind: simOpSet, key: k, value: randomValue(rng)}
		}
		return simOp{kind: simOpSet, key: keySpace[rng.IntN(len(keySpace))], value: randomValue(rng)}
	case roll < 78:
		return simOp{
			kind:  simOpSetEmpty,
			key:   keySpace[rng.IntN(len(keySpace))],
			value: []byte{},
		}
	default:
		if k, ok := pickExistingKey(rng, committed, keySpace); ok && rng.IntN(4) != 0 {
			return simOp{kind: simOpDelete, key: k}
		}
		return simOp{kind: simOpDelete, key: keySpace[rng.IntN(len(keySpace))]}
	}
}

func executeOp(db *DB, op simOp) error {
	switch op.kind {
	case simOpSet, simOpSetEmpty:
		return db.Set([]byte(op.key), op.value)
	case simOpDelete:
		return db.Delete([]byte(op.key))
	case simOpCompact:
		return db.Compact()
	default:
		panic("unexpected simOpKind")
	}
}

func matchesState(t *testing.T, db *DB, allKeys []string, expected map[string][]byte) (bool, string) {
	t.Helper()
	if len(db.index) != len(expected) {
		return false, fmt.Sprintf("live key count = %d, want %d", len(db.index), len(expected))
	}
	for _, k := range allKeys {
		want, wantOK := expected[k]
		got, gotOK, err := db.Get([]byte(k))
		if err != nil {
			return false, fmt.Sprintf("Get(%q) unexpected error: %v", k, err)
		}
		if gotOK != wantOK {
			return false, fmt.Sprintf("Get(%q) found = %t, want %t", k, gotOK, wantOK)
		}
		if wantOK && !bytes.Equal(got, want) {
			return false, fmt.Sprintf("Get(%q) value mismatch (got %d bytes, want %d bytes)", k, len(got), len(want))
		}
	}
	return true, ""
}

func TestVerifiableRecoveryMatrix(t *testing.T) {
	scenarios := []crashScenario{
		crashMutationPartialWrite,
		crashMutationShortWrite,
		crashMutationSyncCleanRollback,
		crashMutationSyncAmbiguous,
		crashCompactMidWriteOrphan,
		crashCompactSyncOrphan,
		crashCompactRenameUnix,
		crashCompactRenameWindows,
		crashCompactPostRenameSyncDir,
		crashCompactPostRenameReopen,
	}

	seeds := []uint64{101, 2026, 987654321}

	for _, scenario := range scenarios {
		for _, seed := range seeds {
			name := fmt.Sprintf("%s/seed=%d", scenario.String(), seed)
			t.Run(name, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, seed^0x5a5a5a5a))
				path := filepath.Join(t.TempDir(), "data.log")

				keySpace := make([]string, 24)
				for i := range keySpace {
					keySpace[i] = fmt.Sprintf("k-%02d", i)
				}
				// Include edge-case empty and binary keys in the workspace.
				keySpace[0] = ""
				keySpace[1] = "bin\x00key\xff"

				cfs := &crashFS{base: osStorageFS{}, logPath: path}
				db, err := openWithFS(cfs, path)
				if err != nil {
					t.Fatalf("seed=%d openWithFS() error = %v", seed, err)
				}

				committed := make(map[string][]byte)
				preCrashOps := 30 + rng.IntN(30)
				for i := 0; i < preCrashOps; i++ {
					op := generateRandomOp(rng, committed, keySpace, true)
					if err := executeOp(db, op); err != nil {
						_ = db.Close()
						t.Fatalf("seed=%d pre-crash op %d failed: %v", seed, i, err)
					}
					op.apply(committed)
				}

				// Choose an in-flight operation guaranteed to exercise the target fault path.
				var inFlight simOp
				if scenario.isCompact() {
					inFlight = simOp{kind: simOpCompact}
				} else {
					inFlight = generateRandomOp(rng, committed, keySpace, false)
					if inFlight.kind == simOpDelete {
						// Ensure Delete actually writes a tombstone instead of being a no-op.
						if k, ok := pickExistingKey(rng, committed, keySpace); ok {
							inFlight.key = k
						} else {
							inFlight = simOp{kind: simOpSet, key: keySpace[rng.IntN(len(keySpace))], value: randomValue(rng)}
						}
					}
				}

				// Arm fault and execute the in-flight operation.
				cfs.arm(scenario, rng)
				opErr := executeOp(db, inFlight)
				if opErr == nil {
					_ = db.Close()
					t.Fatalf("seed=%d scenario=%s expected injected failure, got nil", seed, scenario)
				}

				// Simulate abrupt process exit: release OS handles and lock without writing anything.
				_ = db.Close()

				// Reopen cleanly on real OS filesystem and verify against two-state oracle.
				reopened, err := Open(path)
				if err != nil {
					t.Fatalf("seed=%d scenario=%s Open() after crash failed: %v", seed, scenario, err)
				}
				defer reopened.Close()

				if _, statErr := os.Stat(path + ".compact"); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("seed=%d scenario=%s orphan .compact not cleaned on Open(): %v", seed, scenario, statErr)
				}
				if reopened.deadBytes() < 0 {
					t.Fatalf("seed=%d scenario=%s negative deadBytes: %d", seed, scenario, reopened.deadBytes())
				}

				okCommitted, diffCommitted := matchesState(t, reopened, keySpace, committed)
				if !okCommitted {
					if !scenario.allowsInFlight() {
						t.Fatalf("seed=%d scenario=%s recovered state diverged from committed: %s", seed, scenario, diffCommitted)
					}
					withInFlight := cloneOracle(committed)
					inFlight.apply(withInFlight)
					okInFlight, diffInFlight := matchesState(t, reopened, keySpace, withInFlight)
					if !okInFlight {
						t.Fatalf("seed=%d scenario=%s ambiguous crash matched neither committed (%s) nor committed+inFlight (%s)",
							seed, scenario, diffCommitted, diffInFlight)
					}
					committed = withInFlight
				}

				// Post-crash continuation: run additional mutations + Compact() and re-verify.
				for i := 0; i < 20; i++ {
					op := generateRandomOp(rng, committed, keySpace, false)
					if err := executeOp(reopened, op); err != nil {
						t.Fatalf("seed=%d scenario=%s post-crash op %d failed: %v", seed, scenario, i, err)
					}
					op.apply(committed)
				}
				if err := reopened.Compact(); err != nil {
					t.Fatalf("seed=%d scenario=%s post-crash Compact() failed: %v", seed, scenario, err)
				}
				if reopened.deadBytes() != 0 {
					t.Fatalf("seed=%d scenario=%s deadBytes after post-crash Compact() = %d, want 0", seed, scenario, reopened.deadBytes())
				}
				if ok, diff := matchesState(t, reopened, keySpace, committed); !ok {
					t.Fatalf("seed=%d scenario=%s post-crash continuation diverged from oracle: %s", seed, scenario, diff)
				}
			})
		}
	}
}