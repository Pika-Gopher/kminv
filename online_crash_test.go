package kminv

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// This tests process termination, not power loss or hardware cache durability.
func TestOnlineCompactionProcessCrash(t *testing.T) {
	if os.Getenv("KMINV_CRASH_CHILD") == "1" {
		runOnlineCrashChild(t, os.Getenv("KMINV_CRASH_PATH"), os.Getenv("KMINV_CRASH_PHASE"))
		return
	}
	for _, phase := range []string{"before-snapshot-sync", "after-snapshot-sync", "after-final-sync", "after-publish"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.log")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOnlineCompactionProcessCrash$")
			cmd.Env = append(os.Environ(), "KMINV_CRASH_CHILD=1", "KMINV_CRASH_PATH="+path, "KMINV_CRASH_PHASE="+phase)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ready := make(chan bool, 1)
			go func() { scanner := bufio.NewScanner(out); ready <- scanner.Scan() && scanner.Text() == "READY" }()
			select {
			case ok := <-ready:
				if !ok {
					_ = cmd.Wait()
					t.Fatalf("child exited before checkpoint: %s", stderr.String())
				}
			case <-ctx.Done():
				_ = cmd.Wait()
				t.Fatalf("child did not reach checkpoint: %v", ctx.Err())
			}
			if err := cmd.Process.Kill(); err != nil {
				_ = cmd.Wait()
				t.Fatal(err)
			}
			_ = cmd.Wait()
			db, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, key := range []string{"overwrite", "added"} {
				value, ok, err := db.Get([]byte(key))
				if err != nil || !ok || string(value) != "new" {
					t.Fatalf("Get(%s) = %q, %t, %v", key, value, ok, err)
				}
			}
			if _, ok, err := db.Get([]byte("delete")); err != nil || ok {
				t.Fatalf("deleted key present=%t err=%v", ok, err)
			}
		})
	}
}

func runOnlineCrashChild(t *testing.T, path, phase string) {
	fs := &faultFS{base: osStorageFS{}}
	var db *DB
	fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
		file, err := fs.base.OpenFile(name, flag, perm)
		if err != nil || name != path+".compact" {
			return file, err
		}
		calls := 0
		return &faultFile{base: file, onSync: func() error {
			calls++
			if calls == 1 {
				for _, key := range []string{"overwrite", "added"} {
					if err := db.Set([]byte(key), []byte("new")); err != nil {
						return err
					}
				}
				if err := db.Delete([]byte("delete")); err != nil {
					return err
				}
				if phase == "before-snapshot-sync" {
					fmt.Println("READY")
					time.Sleep(time.Hour)
				}
			}
			if err := file.Sync(); err != nil {
				return err
			}
			if (calls == 1 && phase == "after-snapshot-sync") || (calls == 2 && phase == "after-final-sync") {
				fmt.Println("READY")
				time.Sleep(time.Hour)
			}
			return nil
		}}, nil
	}
	fs.onRename = func(old, new string) error {
		if err := fs.base.Rename(old, new); err != nil {
			return err
		}
		if phase == "after-publish" {
			fmt.Println("READY")
			time.Sleep(time.Hour)
		}
		return nil
	}
	var err error
	db, err = openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, key := range []string{"overwrite", "delete"} {
		if err := db.Set([]byte(key), []byte("old")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.compact(0); err != nil {
		t.Fatal(err)
	}
	t.Fatal("compaction passed the requested crash checkpoint")
}
