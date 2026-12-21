package main

import (
	"bytes"
	"errors"
	"flag"
	"path/filepath"
	"testing"

	"github.com/Pika-Gopher/kminv/v2"
)

func TestParseCLI(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantOptions bool
		wantErr     bool
	}{
		{"legacy", []string{"data.kv"}, false, false},
		{"automatic defaults", []string{"-auto-compact", "data.kv"}, true, false},
		{"configured", []string{"-auto-compact", "-compact-min-bytes=1024", "-compact-soft-bloat=0.2", "-compact-hard-bloat=0.8", "-compact-idle=1s", "-compact-interval=2s", "-compact-bytes-per-sec=1000", "data.kv"}, true, false},
		{"missing enable", []string{"-compact-idle=1s", "data.kv"}, false, true},
		{"missing path", nil, false, true},
		{"extra path", []string{"a", "b"}, false, true},
		{"invalid duration", []string{"-auto-compact", "-compact-idle=bad", "data.kv"}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			path, opts, err := parseCLI(tt.args, &output)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil {
				return
			}
			if path != "data.kv" || (len(opts) > 0) != tt.wantOptions {
				t.Fatalf("path = %q, options = %d", path, len(opts))
			}
			db, err := kminv.Open(filepath.Join(t.TempDir(), path), opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCLIRejectsInvalidCompactionConfig(t *testing.T) {
	_, opts, err := parseCLI([]string{"-auto-compact", "-compact-soft-bloat=0.9", "-compact-hard-bloat=0.1", "data.kv"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if db, err := kminv.Open(filepath.Join(t.TempDir(), "data.kv"), opts...); err == nil {
		db.Close()
		t.Fatal("expected invalid configuration error")
	}
}

func TestCLIHelp(t *testing.T) {
	var output bytes.Buffer
	_, _, err := parseCLI([]string{"-help"}, &output)
	if !errors.Is(err, flag.ErrHelp) || !bytes.Contains(output.Bytes(), []byte("-auto-compact")) {
		t.Fatalf("error %v, output %q", err, output.String())
	}
}
