package context

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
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

func TestProjectMemoryBoundedOversizedFileReadAndRender(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	if err := os.MkdirAll(filepath.Dir(st.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	// Construct a >128 KiB file with UTF-8 entries.
	var b strings.Builder
	b.WriteString(projectMemoryHeader)
	for i := 1; i <= 1500; i++ {
		fmt.Fprintf(&b, "- note %04d: café %s\n", i, strings.Repeat("x", 90))
	}
	if b.Len() <= maxProjectMemoryReadBytes {
		t.Fatalf("test file size %d should exceed maxProjectMemoryReadBytes (%d)", b.Len(), maxProjectMemoryReadBytes)
	}
	if err := os.WriteFile(st.Path(), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := st.List()
	if err != nil {
		t.Fatalf("List on oversized file failed: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected bounded entries from oversized file")
	}
	if len(entries) >= 1500 {
		t.Fatalf("expected bounded read to stop before all 1500 lines, got %d", len(entries))
	}

	rendered := st.Render()
	if len(rendered) > MaxProjectMemoryBytes {
		t.Fatalf("Render() length %d exceeds MaxProjectMemoryBytes (%d)", len(rendered), MaxProjectMemoryBytes)
	}
	if !utf8.ValidString(rendered) {
		t.Fatal("Render() produced invalid UTF-8")
	}
	if !strings.Contains(rendered, "note 0001: café") {
		t.Fatalf("Render() missing first entry: %q", rendered)
	}
}

func TestProjectMemoryForgetNoCorruptionAndConcurrentCRUD(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	for _, note := range []string{"alpha one", "beta two", "gamma three", "delta four"} {
		if _, err := st.Add(note); err != nil {
			t.Fatal(err)
		}
	}

	// Forget middle by index and verify adjacent entries remain intact.
	removed, err := st.Forget("2")
	if err != nil || removed != "beta two" {
		t.Fatalf("Forget(2) = (%q, %v), want (beta two, nil)", removed, err)
	}
	got, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alpha one", "gamma three", "delta four"}
	if len(got) != len(want) {
		t.Fatalf("List() = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("List()[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Forget by case-insensitive substring.
	removed, err = st.Forget("GAMMA")
	if err != nil || removed != "gamma three" {
		t.Fatalf("Forget(GAMMA) = (%q, %v), want (gamma three, nil)", removed, err)
	}
	got, err = st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "alpha one" || got[1] != "delta four" {
		t.Fatalf("List() after substring forget = %#v", got)
	}

	// Concurrent Add / Forget / List / Render under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				tag := fmt.Sprintf("worker-%d-item-%d", id, i)
				_, _ = st.Add(tag)
				_, _ = st.List()
				_ = st.Render()
				if i%2 == 0 {
					_, _ = st.Forget(tag)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestProjectMemoryOversizedWithEarlyInvalidUTF8PreservesNotes(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	if err := os.MkdirAll(filepath.Dir(st.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(projectMemoryHeader)
	b.WriteString("- note before invalid byte\n")
	b.WriteByte(0xff)
	b.WriteString("\n")
	b.WriteString("- note after invalid byte\n")
	for b.Len() <= maxProjectMemoryReadBytes+2048 {
		b.WriteString("- padding entry " + strings.Repeat("a", 80) + "\n")
	}
	if err := os.WriteFile(st.Path(), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := st.List()
	if err != nil {
		t.Fatalf("List() failed: %v", err)
	}
	if len(entries) < 3 {
		t.Fatalf("expected valid notes preserved, got %d entries: %#v", len(entries), entries)
	}
	if entries[0] != "note before invalid byte" {
		t.Fatalf("entries[0] = %q, want %q", entries[0], "note before invalid byte")
	}
	if entries[1] != "note after invalid byte" {
		t.Fatalf("entries[1] = %q, want %q", entries[1], "note after invalid byte")
	}
}

func TestProjectMemoryOversizedSplitMultiByteRuneAtBoundary(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	if err := os.MkdirAll(filepath.Dir(st.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(projectMemoryHeader)
	b.WriteString("- first valid note\n")
	// Fill up to maxProjectMemoryReadBytes-2 so a 4-byte rune straddles the 64 KiB boundary.
	prefix := "- boundary line "
	for b.Len()+len(prefix)+100 < maxProjectMemoryReadBytes-2 {
		b.WriteString(prefix + strings.Repeat("b", 99) + "\n")
	}
	remaining := (maxProjectMemoryReadBytes - 2) - b.Len()
	if remaining > 0 {
		b.WriteString("- " + strings.Repeat("c", max(0, remaining-2)))
	}
	// 4-byte UTF-8 emoji straddling maxProjectMemoryReadBytes.
	b.WriteString("\U0001f680 trailing text\n- after boundary\n")
	if b.Len() <= maxProjectMemoryReadBytes {
		t.Fatalf("test file size %d must exceed %d", b.Len(), maxProjectMemoryReadBytes)
	}
	if err := os.WriteFile(st.Path(), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := st.List()
	if err != nil {
		t.Fatalf("List() failed: %v", err)
	}
	if len(entries) == 0 || entries[0] != "first valid note" {
		t.Fatalf("unexpected entries after boundary split: %#v", entries)
	}
	for i, e := range entries {
		if !utf8.ValidString(e) {
			t.Fatalf("entry[%d] contains invalid UTF-8: %q", i, e)
		}
	}
}

func TestProjectMemoryNonRegularPathRejected(t *testing.T) {
	dataDir := t.TempDir()
	proj := t.TempDir()
	st := NewProjectMemoryStore(dataDir, proj)

	// Create a directory at the exact project memory file path.
	if err := os.MkdirAll(st.Path(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.List(); err == nil {
		t.Fatal("expected List() to return an error when memory path is a directory")
	}
	if rendered := st.Render(); rendered != "" {
		t.Fatalf("expected Render() to return empty string for directory path, got %q", rendered)
	}
}
