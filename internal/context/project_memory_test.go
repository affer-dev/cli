package context

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestProjectMemoryPersistenceCRUDAndIsolation(t *testing.T) {
	dataDir := t.TempDir()
	projA := t.TempDir()
	projB := t.TempDir()

	stA := NewProjectMemoryStore(dataDir, projA)
	stB := NewProjectMemoryStore(dataDir, projB)

	if stA.Path() == stB.Path() {
		t.Fatalf("distinct projects should not share memory file: %s", stA.Path())
	}
	if strings.HasPrefix(stA.Path(), projA) {
		t.Fatalf("memory file should live in dataDir, not inside repo: %s", stA.Path())
	}

	idx1, err := stA.Add("Always run CGO_ENABLED=0 go build ./...")
	if err != nil || idx1 != 1 {
		t.Fatalf("Add 1 = (%d, %v), want (1, nil)", idx1, err)
	}
	idx2, err := stA.Add("Never stage notes/")
	if err != nil || idx2 != 2 {
		t.Fatalf("Add 2 = (%d, %v), want (2, nil)", idx2, err)
	}
	// Duplicate returns existing 1-based index without adding a second copy.
	idxDup, err := stA.Add("  Always   run\nCGO_ENABLED=0 go build ./...  ")
	if err != nil || idxDup != 1 {
		t.Fatalf("Add dup = (%d, %v), want (1, nil)", idxDup, err)
	}

	// Re-open in a fresh store instance (simulating a new session).
	stA2 := NewProjectMemoryStore(dataDir, projA)
	items, err := stA2.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 2 || items[0] != "Always run CGO_ENABLED=0 go build ./..." || items[1] != "Never stage notes/" {
		t.Fatalf("unexpected items: %#v", items)
	}

	// Project B remains empty.
	if bItems, err := stB.List(); err != nil || len(bItems) != 0 {
		t.Fatalf("projB should be isolated, got (%#v, %v)", bItems, err)
	}

	// Forget by substring (case-insensitive).
	removed, err := stA2.Forget("NOTES/")
	if err != nil || removed != "Never stage notes/" {
		t.Fatalf("Forget substring = (%q, %v)", removed, err)
	}
	// Forget by 1-based index.
	removed, err = stA2.Forget("1")
	if err != nil || removed != "Always run CGO_ENABLED=0 go build ./..." {
		t.Fatalf("Forget index = (%q, %v)", removed, err)
	}
	if items, _ := stA2.List(); len(items) != 0 {
		t.Fatalf("expected empty after forgetting all, got %#v", items)
	}

	// Clear returns count removed.
	_, _ = stA2.Add("note one")
	_, _ = stA2.Add("note two")
	cleared, err := stA2.Clear()
	if err != nil || cleared != 2 {
		t.Fatalf("Clear = (%d, %v), want (2, nil)", cleared, err)
	}
}

func TestProjectMemoryCaps(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	// Entry cap.
	for i := 1; i <= MaxProjectMemoryEntries; i++ {
		if _, err := st.Add(fmt.Sprintf("short note #%d", i)); err != nil {
			t.Fatalf("Add %d failed unexpectedly: %v", i, err)
		}
	}
	if _, err := st.Add("overflow entry"); err == nil {
		t.Fatal("expected error when exceeding MaxProjectMemoryEntries")
	}

	// Byte cap.
	_, _ = st.Clear()
	huge := strings.Repeat("x", MaxProjectMemoryBytes+10)
	if _, err := st.Add(huge); err == nil {
		t.Fatal("expected error when exceeding MaxProjectMemoryBytes")
	}
}

func TestProjectMemoryIncludedInPromptPrefix(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "AFFER.md"), []byte("Project rule from AFFER.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := NewProjectMemoryStore(dataDir, proj)
	if _, err := st.Add("Keep golden frames byte-identical"); err != nil {
		t.Fatal(err)
	}

	files, err := Load(Options{Root: proj, DataDir: dataDir})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rendered := Render(files, 4000)
	if !strings.Contains(rendered, "Project rule from AFFER.md") {
		t.Fatalf("missing AFFER.md in rendered prompt:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Keep golden frames byte-identical") {
		t.Fatalf("missing project memory in rendered prompt:\n%s", rendered)
	}
	if !strings.Contains(rendered, "<!-- project-memory:") {
		t.Fatalf("expected project-memory source tag:\n%s", rendered)
	}
}

func TestProjectMemoryConcurrentAtomicWrites(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, _ = st.Add(fmt.Sprintf("concurrent note %d", id))
			_, _ = st.List()
			_ = st.Render()
		}(i)
	}
	wg.Wait()

	items, err := st.List()
	if err != nil {
		t.Fatalf("List after concurrent writes: %v", err)
	}
	if len(items) != 12 {
		t.Fatalf("expected 12 persisted notes, got %d: %#v", len(items), items)
	}
}
