package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/permissions"
	tea "github.com/charmbracelet/bubbletea"
)

func TestMoveInputVerticalUnicodeSoftWrapAndClamp(t *testing.T) {
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 24 // composerWrapWidth(24) = 17

	// Multi-line prompt with ASCII, CJK (2 cols/rune), and multi-rune ZWJ emoji (2 cols).
	family := "👩\u200d👩\u200d👧\u200d👦"
	m.app.Input = "abcdef0123456789XY\n設計書" + family + "tail"
	runes := []rune(m.app.Input)

	// Start at column 6 on row 0 ("abcdef|..."), move down across soft-wrapped row 1 to row 2.
	m.cursor = 6
	if !m.moveInputVertical(1) {
		t.Fatal("expected move down from row 0 to soft-wrapped row 1")
	}
	rows := inputRows(m.app.Input, composerWrapWidth(m.width))
	if len(rows) < 3 {
		t.Fatalf("expected >= 3 rows, got %d: %+v", len(rows), rows)
	}
	if m.cursor != rows[1].end {
		// Row 1 is "Y" (1 col < target col 6), so cursor lands at end of row 1 (before \n).
		t.Fatalf("row 1 cursor = %d, want %d", m.cursor, rows[1].end)
	}
	if !m.moveInputVertical(1) {
		t.Fatal("expected move down to CJK+ZWJ row 2")
	}
	// Row 2 starts with "設計書" (3 runes = 6 display cols), so target col 6 lands right before the ZWJ emoji.
	wantRow2Pos := rows[2].start + 3
	if m.cursor != wantRow2Pos {
		t.Fatalf("row 2 cursor = %d, want %d (prefix %q)", m.cursor, wantRow2Pos, string(runes[rows[2].start:m.cursor]))
	}

	// Moving up from end of row 1 to soft-wrapped row 0 must step back before the wrap boundary.
	m.verticalInput = false
	m.cursor = rows[2].start + 3 + len([]rune(family)) + 4 // far right of row 2
	if !m.moveInputVertical(-1) {
		t.Fatal("expected move up to row 1")
	}
	if !m.moveInputVertical(-1) {
		t.Fatal("expected move up to soft-wrapped row 0")
	}
	if m.cursor >= rows[0].end {
		t.Fatalf("soft-wrap step-back failed: cursor=%d, row0.end=%d", m.cursor, rows[0].end)
	}

	// Out-of-range cursor values must clamp cleanly without panic.
	m.verticalInput = false
	m.cursor = -10
	if !m.moveInputVertical(1) {
		t.Fatal("expected clamped negative cursor to move down")
	}
	m.verticalInput = false
	m.cursor = len(runes) + 50
	if !m.moveInputVertical(-1) {
		t.Fatal("expected clamped overflow cursor to move up")
	}
}

func TestFileMatchesRecognizesSymlinkedDirectory(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "target-dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "linked-dir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	app := &App{Root: root, VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.app.Input = "@linked"
	m.cursor = len([]rune(m.app.Input))

	matches := m.fileMatches()
	if len(matches) != 1 {
		t.Fatalf("expected 1 match for @linked, got %d: %+v", len(matches), matches)
	}
	if !matches[0].FileDir || matches[0].Name != "@linked-dir/" || matches[0].Fill != "@linked-dir/" {
		t.Fatalf("expected symlinked directory completion with trailing slash, got %+v", matches[0])
	}
}

func BenchmarkMoveInputVertical(b *testing.B) {
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 80
	// Multi-kilobyte wrapped prompt mixing ASCII and CJK lines.
	line := "func example(alpha, beta string) { /* 設計書の確認 */ }\n"
	m.app.Input = strings.Repeat(line, 120) // ~6.7 KiB
	rows := inputRows(m.app.Input, composerWrapWidth(m.width))
	mid := len(rows) / 2
	m.cursor = rows[mid].start + 12

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.verticalInput = false
		m.moveInputVertical(1)
		m.moveInputVertical(-1)
	}
}

func TestInputRowsAndMoveInputVerticalCRLFAndCR(t *testing.T) {
	text := "alpha\r\nbeta\rgamma\ndelta"
	rows := inputRows(text, 40)
	if len(rows) != 4 {
		t.Fatalf("inputRows len = %d, want 4: %+v", len(rows), rows)
	}
	runes := []rune(text)
	wantRows := []string{"alpha", "beta", "gamma", "delta"}
	for i, want := range wantRows {
		got := string(runes[rows[i].start:rows[i].end])
		if got != want {
			t.Fatalf("row[%d] = %q, want %q", i, got, want)
		}
	}

	lines := visibleComposerLines(text, 0, 40)
	if len(lines) != 4 {
		t.Fatalf("visibleComposerLines len = %d, want 4: %q", len(lines), lines)
	}
	for i, ln := range lines {
		if strings.ContainsAny(ln, "\r\n") {
			t.Fatalf("visibleComposerLines[%d] leaked CR/LF: %q", i, ln)
		}
	}

	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 40
	m.app.Input = text
	m.cursor = 2 // "al|pha"
	if !m.moveInputVertical(1) {
		t.Fatal("moveInputVertical(1) from alpha -> beta returned false")
	}
	if m.cursor != rows[1].start+2 {
		t.Fatalf("cursor after down to beta = %d, want %d", m.cursor, rows[1].start+2)
	}
	if !m.moveInputVertical(1) {
		t.Fatal("moveInputVertical(1) from beta -> gamma returned false")
	}
	if m.cursor != rows[2].start+2 {
		t.Fatalf("cursor after down to gamma = %d, want %d", m.cursor, rows[2].start+2)
	}
	if !m.moveInputVertical(-1) {
		t.Fatal("moveInputVertical(-1) from gamma -> beta returned false")
	}
	if m.cursor != rows[1].start+2 {
		t.Fatalf("cursor after up to beta = %d, want %d", m.cursor, rows[1].start+2)
	}
}

func TestFileMatchesDeniedDirBlockedBeforeOpen(t *testing.T) {
	root := t.TempDir()
	secretDir := filepath.Join(root, "secret")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "keys.txt"), []byte("topsecret"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := &permissions.Engine{
		Cfg: permissions.Config{
			Root:  root,
			Rules: permissions.Rules{Deny: []string{"Read(secret)", "Read(secret/**)"}},
		},
	}
	app := &App{Root: root, VM: NewViewModel(), Theme: GetTheme("affer"), permEngine: eng}
	m := newModel(app)
	m.app.Input = "@secret/"
	m.cursor = len([]rune(m.app.Input))

	if matches := m.fileMatches(); len(matches) != 0 {
		t.Fatalf("expected denied directory to return no matches, got %+v", matches)
	}
}

func TestCompletionMatchesCacheHitNavigationAndInvalidation(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"alpha.go", "amber.go", "beta.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	app := &App{Root: root, VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 100
	m.height = 24
	m.app.Input = "@a"
	m.cursor = len([]rune(m.app.Input))

	// First call scans the directory once.
	m1 := m.completionMatches()
	if len(m1) != 2 {
		t.Fatalf("expected 2 matches for @a, got %d: %+v", len(m1), m1)
	}
	if m.completionCache.dirScans != 1 {
		t.Fatalf("dirScans after first call = %d, want 1", m.completionCache.dirScans)
	}

	// Repeated calls with unchanged input/cursor reuse cached results without re-scanning.
	m2 := m.completionMatches()
	if len(m2) != 2 || m.completionCache.dirScans != 1 {
		t.Fatalf("expected cache hit on repeated call, len=%d dirScans=%d", len(m2), m.completionCache.dirScans)
	}

	// Navigating popup with Down/Up must not re-scan the directory.
	nextM, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = nextM.(model)
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = nextM.(model)
	if m.completionCache.dirScans != 1 {
		t.Fatalf("expected zero re-scans during popup Up/Down navigation, got dirScans=%d", m.completionCache.dirScans)
	}

	// Changing input invalidates cache and re-scans.
	m.app.Input = "@al"
	m.cursor = len([]rune(m.app.Input))
	m3 := m.completionMatches()
	if len(m3) != 1 || m3[0].Name != "@alpha.go" || m.completionCache.dirScans != 2 {
		t.Fatalf("input change did not invalidate cache: matches=%+v dirScans=%d", m3, m.completionCache.dirScans)
	}

	// Adding a new matching file to the directory updates mtime/size and invalidates cache.
	time.Sleep(15 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(root, "alpine.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m4 := m.completionMatches()
	if len(m4) != 2 || m.completionCache.dirScans != 3 {
		t.Fatalf("adding file did not invalidate cache: matches=%+v dirScans=%d", m4, m.completionCache.dirScans)
	}
}

func BenchmarkCompletionMatchesPopupNav(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("file_%03d.go", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("package p\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	app := &App{Root: root, VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.app.Input = "@file_"
	m.cursor = len([]rune(m.app.Input))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for step := 0; step < 100; step++ {
			matches := m.completionMatches()
			if len(matches) == 0 {
				b.Fatal("expected matches")
			}
			m.slashIdx = (m.slashIdx + 1) % len(matches)
		}
	}
}
