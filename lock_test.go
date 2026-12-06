package kminv

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestOpenRejectsDuplicateInSameProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")

	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open() error = %v", err)
	}

	if second, err := Open(path); !errors.Is(err, ErrDatabaseLocked) {
		if second != nil {
			_ = second.Close()
		}
		_ = first.Close()
		t.Fatalf("second Open() error = %v, want ErrDatabaseLocked", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after Close() error = %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("reopened Close() error = %v", err)
	}
}

func TestOpenReleasesLockWhenRecoveryFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	if err := os.WriteFile(path, []byte("BADHDR"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if db, err := Open(path); err == nil {
		_ = db.Close()
		t.Fatal("Open() on corrupt log error = nil, want error")
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() after failed open error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestOpenRejectsSecondProcessAndRecoversAfterCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}

	cmd := exec.Command(exe, "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"KMINV_LOCK_HELPER=1",
		"KMINV_LOCK_HELPER_PATH="+path,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start() helper process error = %v", err)
	}

	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "LOCKED" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper process failed to acquire lock: line=%q err=%v", scanner.Text(), scanner.Err())
	}

	if db, err := Open(path); !errors.Is(err, ErrDatabaseLocked) {
		if db != nil {
			_ = db.Close()
		}
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("Open() while another process holds lock: error = %v, want ErrDatabaseLocked", err)
	}

	// Simulate abnormal process termination without calling Close().
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill() helper process error = %v", err)
	}
	_ = cmd.Wait()
	_ = stdin.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() after helper crash error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestLockHelperProcess(t *testing.T) {
	if os.Getenv("KMINV_LOCK_HELPER") != "1" {
		return
	}
	path := os.Getenv("KMINV_LOCK_HELPER_PATH")
	db, err := Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper Open() error: %v\n", err)
		os.Exit(2)
	}
	defer db.Close()

	fmt.Println("LOCKED")
	// Block until killed or stdin closes.
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
}