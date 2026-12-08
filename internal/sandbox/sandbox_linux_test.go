//go:build linux

package sandbox

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestLandlockDevNullWriteOnlyNoTruncate(t *testing.T) {
	rights := landlockDevNullRights()
	if rights&uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE) == 0 {
		t.Fatalf("expected /dev/null rights to allow LANDLOCK_ACCESS_FS_WRITE_FILE, got %#x", rights)
	}
	if rights&uint64(unix.LANDLOCK_ACCESS_FS_TRUNCATE) != 0 {
		t.Fatalf("expected /dev/null rights to omit LANDLOCK_ACCESS_FS_TRUNCATE, got %#x", rights)
	}
	if rights != uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE) {
		t.Fatalf("expected write-only /dev/null rights (%#x), got %#x", uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE), rights)
	}
}
