package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
