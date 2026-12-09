package checkpoint

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func openHardeningStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dir, "work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(&schema.Session{ID: "s1", Title: "test", ProjectDir: root}); err != nil {
		t.Fatal(err)
	}
	return st, root
}

func TestRewindPreservesExecutablePermissions(t *testing.T) {
	st, root := openHardeningStore(t)
	script := filepath.Join(root, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cpID, err := SnapshotBefore(st, "s1", "m1", script)
	if err != nil {
		t.Fatalf("SnapshotBefore: %v", err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m1", script); err != nil {
		t.Fatalf("SnapshotAfter: %v", err)
	}

	if err := Rewind(st, root, RewindCode, cpID.ID, "s1", ""); err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	got, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "#!/bin/sh\necho v1\n" {
		t.Fatalf("unexpected restored content: %q", string(got))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(script)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("expected perm 0755 preserved, got %04o", info.Mode().Perm())
		}
	}
}

func TestRewindPrunesEmptyParentDirsPreservingRootAndSiblings(t *testing.T) {
	st, root := openHardeningStore(t)
	keepFile := filepath.Join(root, "keep", "stay.txt")
	if err := os.MkdirAll(filepath.Dir(keepFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(root, "a", "b", "c", "new.go")
	cpID, err := SnapshotBefore(st, "s1", "m1", nested)
	if err != nil {
		t.Fatalf("SnapshotBefore absent: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("package c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotAfter(st, "s1", "m1", nested); err != nil {
		t.Fatalf("SnapshotAfter: %v", err)
	}

	if err := Rewind(st, root, RewindCode, cpID.ID, "s1", ""); err != nil {
		t.Fatalf("Rewind: %v", err)
	}

	// File and empty nested parent dirs a/b/c, a/b, a must all be pruned.
	for _, p := range []string{
		nested,
		filepath.Join(root, "a", "b", "c"),
		filepath.Join(root, "a", "b"),
		filepath.Join(root, "a"),
	} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, stat err=%v", p, err)
		}
	}
	// Root and sibling non-empty dir must remain intact.
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("workspace root should still exist: %v", err)
	}
	if raw, err := os.ReadFile(keepFile); err != nil || string(raw) != "keep\n" {
		t.Fatalf("sibling file should remain intact, got (%q, %v)", string(raw), err)
	}
}

func TestRewindPreflightRejectsCollisionAndSymlinkEscapeWithoutPartialMutation(t *testing.T) {
	t.Run("directory_collision", func(t *testing.T) {
		st, root := openHardeningStore(t)
		f1 := filepath.Join(root, "a_first.txt")
		f2 := filepath.Join(root, "z_second.txt")
		if err := os.WriteFile(f1, []byte("orig1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("orig2"), 0o644); err != nil {
			t.Fatal(err)
		}
		cp1, err := SnapshotBefore(st, "s1", "m1", f1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotBefore(st, "s1", "m1", f2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f1, []byte("edited1"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Replace f2 with a directory to force pre-flight collision.
		if err := os.Remove(f2); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f2, 0o755); err != nil {
			t.Fatal(err)
		}

		err = Rewind(st, root, RewindCode, cp1.ID, "s1", "")
		if err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("expected directory collision error, got %v", err)
		}
		// Pre-flight failure must leave a_first.txt untouched ("edited1", NOT half-rewound to "orig1").
		got, _ := os.ReadFile(f1)
		if string(got) != "edited1" {
			t.Fatalf("a_first.txt was mutated despite pre-flight failure: got %q, want %q", string(got), "edited1")
		}
	})

	t.Run("symlink_escape", func(t *testing.T) {
		st, root := openHardeningStore(t)
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		f1 := filepath.Join(root, "a_safe.txt")
		f2 := filepath.Join(root, "z_link.txt")
		if err := os.WriteFile(f1, []byte("orig1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("orig2"), 0o644); err != nil {
			t.Fatal(err)
		}
		cp1, err := SnapshotBefore(st, "s1", "m1", f1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotBefore(st, "s1", "m1", f2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f1, []byte("edited1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f2); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, f2); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}

		err = Rewind(st, root, RewindCode, cp1.ID, "s1", "")
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected symlink escape error, got %v", err)
		}
		got1, _ := os.ReadFile(f1)
		if string(got1) != "edited1" {
			t.Fatalf("a_safe.txt was mutated despite symlink escape: got %q", string(got1))
		}
		gotOut, _ := os.ReadFile(outside)
		if string(gotOut) != "secret" {
			t.Fatalf("outside file was modified: got %q", string(gotOut))
		}
	})
}

func TestRewindDeterministicMultiFileConcurrent(t *testing.T) {
	st, root := openHardeningStore(t)
	files := []string{"c.txt", "a.txt", "b.txt"}
	var firstCP string
	for _, name := range files {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("v1-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		cp, err := SnapshotBefore(st, "s1", "m1", p)
		if err != nil {
			t.Fatal(err)
		}
		if firstCP == "" {
			firstCP = cp.ID
		}
		if err := os.WriteFile(p, []byte("v2-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotAfter(st, "s1", "m1", p); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Rewind(st, root, RewindCode, firstCP, "s1", ""); err != nil {
				t.Errorf("concurrent Rewind error: %v", err)
			}
		}()
	}
	wg.Wait()

	for _, name := range files {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "v1-"+name {
			t.Fatalf("%s = %q, want %q", name, string(got), "v1-"+name)
		}
	}
}
