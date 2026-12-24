package macos

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleInstanceSignalsPrimaryAndRecoversStaleSocket(t *testing.T) {
	dir := t.TempDir()

	// Simulate stale socket left behind after abnormal exit (no live flock).
	staleSock := socketPathForDir(dir)
	if err := os.MkdirAll(filepath.Dir(staleSock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleSock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	var activated atomic.Int32
	primary, err := AcquireSingleInstance(dir, func() {
		activated.Add(1)
	})
	if err != nil {
		t.Fatalf("primary AcquireSingleInstance failed despite stale socket: %v", err)
	}
	defer primary.Close()

	// Second instance should receive ErrAlreadyRunning and trigger primary's callback.
	secondary, err := AcquireSingleInstance(dir, nil)
	if !errors.Is(err, ErrAlreadyRunning) {
		if secondary != nil {
			_ = secondary.Close()
		}
		t.Fatalf("expected ErrAlreadyRunning, got %v", err)
	}
	if err != ErrAlreadyRunning {
		t.Fatalf("secondary activation returned wrapped error: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for activated.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if activated.Load() != 1 {
		t.Fatalf("expected primary activation callback once, got %d", activated.Load())
	}

	// After clean shutdown, a new primary can acquire the lock immediately.
	if err := primary.Close(); err != nil {
		t.Fatalf("primary Close: %v", err)
	}
	restarted, err := AcquireSingleInstance(dir, nil)
	if err != nil {
		t.Fatalf("restarted AcquireSingleInstance failed: %v", err)
	}
	_ = restarted.Close()
}

func TestSingleInstanceSymlinkPathMatches(t *testing.T) {
	base := t.TempDir()
	realDir := base + "/real"
	linkDir := base + "/link"
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if gotA, gotB := socketPathForDir(realDir), socketPathForDir(linkDir); gotA != gotB {
		t.Fatalf("symlink socket path mismatch: %q vs %q", gotA, gotB)
	}
	// 超长 TMPDIR 下回退路径不得突破 macOS sun_path 上限。
	t.Setenv("TMPDIR", "/var/folders/xx/very_long_sandbox_tmpdir_segment_exceeding_ninety_bytes_limit/T")
	longDir := realDir + "/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if p := socketPathForDir(longDir); len(p) > maxUnixSunPath {
		t.Fatalf("socketPathForDir exceeded maxUnixSunPath (%d): len=%d path=%q", maxUnixSunPath, len(p), p)
	}
}
