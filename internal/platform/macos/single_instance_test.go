package macos

import (
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleInstanceSignalsPrimaryAndRecoversStaleSocket(t *testing.T) {
	dir := t.TempDir()

	// Simulate stale socket left behind after abnormal exit (no live flock).
	staleSock := socketPathForDir(dir)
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
