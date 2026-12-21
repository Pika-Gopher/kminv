package main

import (
	"errors"
	"fmt"
	"github.com/Pika-Gopher/kminv/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeDatabase struct {
	batchWrites  int
	batchErr     error
	closeCalls   int
	closeErr     error
	values       map[string]string
	setErr       error
	getErr       error
	deleteErr    error
	compactCalls int
	compactErr   error
	stats        kminv.Stats
}

func (db *fakeDatabase) Write(batch *kminv.WriteBatch) error { db.batchWrites++; return db.batchErr }

func (db *fakeDatabase) Compact() error {
	db.compactCalls++
	return db.compactErr
}

func (db *fakeDatabase) Stats() kminv.Stats {
	return db.stats
}

func (db *fakeDatabase) Set(key, value []byte) error {
	if db.setErr != nil {
		return db.setErr
	}
	if db.values == nil {
		db.values = make(map[string]string)
	}
	db.values[string(key)] = string(value)
	return nil
}

func (db *fakeDatabase) Get(key []byte) ([]byte, bool, error) {
	if db.getErr != nil {
		return nil, false, db.getErr
	}
	value, ok := db.values[string(key)]
	return []byte(value), ok, nil
}

func (db *fakeDatabase) Delete(key []byte) error {
	if db.deleteErr != nil {
		return db.deleteErr
	}
	delete(db.values, string(key))
	return nil
}

func (db *fakeDatabase) Close() error {
	db.closeCalls++
	return db.closeErr
}

func TestRunREPLHelpAndExit(t *testing.T) {
	db := new(fakeDatabase)
	var output strings.Builder

	err := runREPL(db, strings.NewReader("HELP\nEXIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
	result := output.String()
	for _, want := range []string{"kminv> ", "Commands:", "SET <key> <value>", "GET <key>", "DELETE <key>", "HAS <key>", "EXIT", "QUIT", "Goodbye."} {
		if !strings.Contains(result, want) {
			t.Fatalf("output missing %q:\n%s", want, result)
		}
	}
}

func TestRunREPLInvalidCommandReturnsToPrompt(t *testing.T) {
	db := new(fakeDatabase)
	var output strings.Builder

	err := runREPL(db, strings.NewReader("NOPE\nQUIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
	if !strings.Contains(output.String(), `unknown command "NOPE"`) {
		t.Fatalf("output = %q, want helpful unknown-command message", output.String())
	}
	if strings.Count(output.String(), "kminv> ") != 2 {
		t.Fatalf("prompt count = %d, want 2", strings.Count(output.String(), "kminv> "))
	}
}

func TestRunREPLClosesOnEOF(t *testing.T) {
	db := new(fakeDatabase)
	var output strings.Builder

	err := runREPL(db, strings.NewReader("HELP\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
}

func TestRunREPLReportsCloseError(t *testing.T) {
	closeErr := errors.New("close failed")
	db := &fakeDatabase{closeErr: closeErr}

	err := runREPL(db, strings.NewReader("EXIT\n"), &strings.Builder{})
	if !errors.Is(err, closeErr) {
		t.Fatalf("runREPL() error = %v, want close error", err)
	}
}

func TestRunREPLDatabaseCommands(t *testing.T) {
	db := &fakeDatabase{values: make(map[string]string)}
	var output strings.Builder

	err := runREPL(db, strings.NewReader("set greeting \"hello world\"\nGET greeting\nHAS greeting\nDELETE greeting\nGET greeting\nHAS greeting\nQUIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	result := output.String()
	for _, want := range []string{"OK", "hello world", "true", "Key not found", "false"} {
		if !strings.Contains(result, want) {
			t.Fatalf("output missing %q:\n%s", want, result)
		}
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
}

func TestRunREPLSetOverwriteAndEmptyQuotedArguments(t *testing.T) {
	db := &fakeDatabase{values: make(map[string]string)}
	var output strings.Builder

	err := runREPL(db, strings.NewReader("SET key old\nSET key new\nGET key\nSET \"\" \"\"\nGET \"\"\nEXIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if !strings.Contains(output.String(), "new\n") {
		t.Fatalf("output = %q, want overwritten value", output.String())
	}
	if db.values[""] != "" {
		t.Fatalf("empty key value = %q, want empty value", db.values[""])
	}
}

func TestRunREPLCommandErrorsContinue(t *testing.T) {
	db := &fakeDatabase{
		values:    make(map[string]string),
		setErr:    errors.New("set failed"),
		getErr:    errors.New("get failed"),
		deleteErr: errors.New("delete failed"),
	}
	var output strings.Builder

	err := runREPL(db, strings.NewReader("SET key value\nGET key\nDELETE key\nSET only\nSET greeting hello world\nSET greeting \"unterminated\nEXIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	result := output.String()
	for _, want := range []string{"SET failed", "GET failed", "DELETE failed", "usage: SET <key> <value>", "unterminated double quote"} {
		if !strings.Contains(result, want) {
			t.Fatalf("output missing %q:\n%s", want, result)
		}
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
}

func TestRunREPLClosesOnInputError(t *testing.T) {
	db := new(fakeDatabase)
	var output strings.Builder
	inputErr := errors.New("input failed")

	err := runREPL(db, errorReader{err: inputErr}, &output)
	if !errors.Is(err, inputErr) {
		t.Fatalf("runREPL() error = %v, want input error", err)
	}
	if db.closeCalls != 1 {
		t.Fatalf("Close() calls = %d, want 1", db.closeCalls)
	}
}
func TestRunREPLCompactAndStats(t *testing.T) {
	db := &fakeDatabase{
		values: make(map[string]string),
		stats: kminv.Stats{
			LiveKeys:               4,
			FileSizeBytes:          1024,
			LiveBytes:              600,
			DeadBytes:              412,
			BloatRatio:             0.4071,
			RecoveryRecordsScanned: 10,
			RecoveryBytesTruncated: 0,
			RecoveryDuration:       2 * time.Millisecond,
			CompactionsCompleted:   1,
			LastBytesBeforeCompact: 2048,
			LastBytesAfterCompact:  1024,
			LastCompactionDuration: 5 * time.Millisecond,
			Gets:                   7,
			Sets:                   5,
			Deletes:                1,
		},
	}
	var output strings.Builder

	err := runREPL(db, strings.NewReader("COMPACT\nSTATS\nCOMPACT extra\nSTATS extra\nEXIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if db.compactCalls != 1 {
		t.Fatalf("Compact() calls = %d, want 1", db.compactCalls)
	}
	result := output.String()
	for _, want := range []string{
		"Compacted: 2048 B -> 1024 B in 5ms",
		"Live keys:    4",
		"File size:    1024 B",
		"40.7% bloat",
		"7 gets, 5 sets, 1 deletes",
		"COMPACT takes no arguments",
		"STATS takes no arguments",
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("output missing %q:\n%s", want, result)
		}
	}
}
func TestRunREPLCompactErrorContinues(t *testing.T) {
	db := &fakeDatabase{compactErr: errors.New("disk full")}
	var output strings.Builder

	err := runREPL(db, strings.NewReader("COMPACT\nEXIT\n"), &output)
	if err != nil {
		t.Fatalf("runREPL() error = %v", err)
	}
	if !strings.Contains(output.String(), "COMPACT failed: disk full") {
		t.Fatalf("output = %q, want COMPACT failure message", output.String())
	}
}

func TestParseArguments(t *testing.T) {
	tests := []struct {
		line string
		want []string
	}{
		{line: `SET greeting "hello world"`, want: []string{"SET", "greeting", "hello world"}},
		{line: `SET "" ""`, want: []string{"SET", "", ""}},
		{line: "  GET key  ", want: []string{"GET", "key"}},
	}
	for _, test := range tests {
		got, err := parseArguments(test.line)
		if err != nil {
			t.Fatalf("parseArguments(%q) error = %v", test.line, err)
		}
		if fmt.Sprint(got) != fmt.Sprint(test.want) {
			t.Errorf("parseArguments(%q) = %q, want %q", test.line, got, test.want)
		}
	}
	if _, err := parseArguments(`SET key "unterminated`); err == nil {
		t.Fatal("parseArguments() error = nil, want unterminated quote error")
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestREPLBatchCommitAndDiscard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db, err := kminv.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	input := "SET key old\nBATCH BEGIN\nBATCH SET key new\nGET key\nSET accidental value\nBATCH SET added yes\nBATCH COMMIT\nGET key\nBATCH BEGIN\nBATCH DELETE added\nBATCH DISCARD\nGET added\nEXIT\n"
	var output strings.Builder
	if err := runREPL(db, strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"QUEUED", "old\n", "batch active", "new\n", "Batch discarded.", "yes\n"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("output missing %q: %s", want, output.String())
		}
	}
	reopened, err := kminv.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for key, want := range map[string]string{"key": "new", "added": "yes"} {
		value, ok, err := reopened.Get([]byte(key))
		if err != nil || !ok || string(value) != want {
			t.Fatalf("%s=%q %v %v", key, value, ok, err)
		}
	}
	if _, ok, err := reopened.Get([]byte("accidental")); err != nil || ok {
		t.Fatalf("accidental write: %v %v", ok, err)
	}
}

func TestREPLBatchCommitFailureClearsBatch(t *testing.T) {
	db := &fakeDatabase{batchErr: errors.Join(kminv.ErrWriteOutcomeUnknown, errors.New("injected failure"))}
	var output strings.Builder
	if err := runREPL(db, strings.NewReader("BATCH BEGIN\nBATCH SET k v\nBATCH COMMIT\nBATCH COMMIT\nEXIT\n"), &output); err != nil {
		t.Fatal(err)
	}
	if db.batchWrites != 1 {
		t.Fatalf("Write calls=%d", db.batchWrites)
	}
	for _, want := range []string{"batch cleared", "outcome unknown", "no active batch"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("missing %q: %s", want, output.String())
		}
	}
}

func TestREPLUncommittedBatchDiscardedOnExit(t *testing.T) {
	for _, end := range []string{"EXIT\n", ""} {
		t.Run(fmt.Sprintf("end=%q", end), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.log")
			db, err := kminv.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			if err := runREPL(db, strings.NewReader("BATCH BEGIN\nBATCH SET key value\n"+end), &output); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "Batch discarded.") {
				t.Fatalf("output: %s", output.String())
			}
			db, err = kminv.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, ok, err := db.Get([]byte("key")); err != nil || ok {
				t.Fatalf("uncommitted key present=%v err=%v", ok, err)
			}
		})
	}
}

func TestREPLBatchRejectsInvalidTransitions(t *testing.T) {
	db := new(fakeDatabase)
	input := "BATCH SET k v\nBATCH BEGIN\nBATCH BEGIN\nBATCH SET k\nBATCH COMMIT extra\nBATCH DISCARD\nBATCH DELETE k\nEXIT\n"
	var output strings.Builder
	if err := runREPL(db, strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no active batch", "batch already active", "usage: BATCH SET", "usage: BATCH COMMIT", "Batch discarded."} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("missing %q: %s", want, output.String())
		}
	}
	if db.batchWrites != 0 {
		t.Fatalf("unexpected batch commits: %d", db.batchWrites)
	}
}

func TestREPLConfirmedBatchFailureDoesNotClaimUnknownOutcome(t *testing.T) {
	db := &fakeDatabase{batchErr: errors.New("validation failed")}
	var output strings.Builder
	if err := runREPL(db, strings.NewReader("BATCH BEGIN\nBATCH SET k v\nBATCH COMMIT\nEXIT\n"), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "batch cleared") || strings.Contains(output.String(), "outcome unknown") {
		t.Fatalf("output: %s", output.String())
	}
}
