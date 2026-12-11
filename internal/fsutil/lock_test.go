package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcquireLockFile_ConcurrentExclusion(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "sub", "mem.md.lock")
	var active int32
	var completed int32
	var wg sync.WaitGroup

	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := AcquireLockFile(lockPath, 5*time.Second, 30*time.Second)
			if err != nil {
				t.Errorf("AcquireLockFile failed: %v", err)
				return
			}
			defer release()
			if cur := atomic.AddInt32(&active, 1); cur != 1 {
				t.Errorf("lock violated mutual exclusion: active=%d", cur)
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			atomic.AddInt32(&completed, 1)
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(&completed); got != 12 {
		t.Fatalf("completed = %d, want 12", got)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock file left behind after all releases: err=%v", err)
	}
}

func TestAcquireLockFile_StaleTakeover(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "stale.lock")
	if err := os.WriteFile(lockPath, []byte("pid=999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}

	release, err := AcquireLockFile(lockPath, 1*time.Second, 5*time.Second)
	if err != nil {
		t.Fatalf("expected stale lock takeover, got %v", err)
	}
	release()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock file not removed after release: %v", err)
	}
}

func TestAcquireLockFile_TimeoutWhenHeld(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "held.lock")
	release, err := AcquireLockFile(lockPath, 1*time.Second, time.Hour)
	if err != nil {
		t.Fatalf("initial acquire: %v", err)
	}
	defer release()

	_, err = AcquireLockFile(lockPath, 50*time.Millisecond, time.Hour)
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("expected ErrLockTimeout, got %v", err)
	}
}

func TestAcquireLockFile_IdempotentRelease(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "idem.lock")
	release1, err := AcquireLockFile(lockPath, 1*time.Second, time.Hour)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	release1()

	// Acquire a second lock; calling release1() again must not remove lock #2.
	release2, err := AcquireLockFile(lockPath, 1*time.Second, time.Hour)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	defer release2()

	release1()
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("idempotent release1 removed second holder's lock: %v", err)
	}
}
