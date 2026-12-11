package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestCollectDiffIncludesTrackedAndUntrackedContents(t *testing.T) {
	proj := t.TempDir()
	runGitTest(t, proj, "init")
	runGitTest(t, proj, "config", "user.name", "affer-test")
	runGitTest(t, proj, "config", "user.email", "affer@example.com")

	demo := filepath.Join(proj, "demo.txt")
	if err := os.WriteFile(demo, []byte("line 1\nline 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, proj, "add", "demo.txt")
	runGitTest(t, proj, "commit", "-m", "init")

	if err := os.WriteFile(demo, []byte("line 1\nline 2 modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "scratch.txt"), []byte("new file\nsecond line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := CollectDiff(proj, t.TempDir())
	if rep.StatusMsg != "" {
		t.Fatalf("unexpected StatusMsg: %q", rep.StatusMsg)
	}
	if len(rep.Files) != 2 {
		t.Fatalf("expected 2 diff files, got %d: %+v", len(rep.Files), rep.Files)
	}

	byPath := map[string]DiffFile{}
	for _, f := range rep.Files {
		byPath[f.Path] = f
	}
	if byPath["demo.txt"].Status != "M" || byPath["demo.txt"].Added != 1 || byPath["demo.txt"].Removed != 1 {
		t.Fatalf("unexpected demo.txt stats: %+v", byPath["demo.txt"])
	}
	scr := byPath["scratch.txt"]
	if !scr.Untracked || scr.Status != "A" || scr.Added != 2 || scr.Removed != 0 {
		t.Fatalf("expected untracked scratch.txt content +2/-0, got %+v", scr)
	}
	if len(scr.Lines) != 2 || scr.Lines[0].Text != "new file" || scr.Lines[1].NewNum != 2 {
		t.Fatalf("unexpected scratch.txt lines: %+v", scr.Lines)
	}
}

func TestDiffViewerNavigationReviewToggleAndNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	app := &App{
		VM:    NewViewModel(),
		Theme: GetTheme("affer"),
	}
	m := newModel(app)
	m.width = 110
	m.height = 24

	rep := DiffReport{
		BaseLabel: "HEAD",
		Branch:    "main",
		TotalAdd:  3,
		TotalDel:  1,
		Files: []DiffFile{
			{
				Path:    "demo.txt",
				Status:  "M",
				Added:   2,
				Removed: 1,
				Lines: []DiffLine{
					{Kind: DiffLineHunk, Text: "@@ -1,2 +1,3 @@"},
					{Kind: DiffLineContext, OldNum: 1, NewNum: 1, Text: "line 1"},
					{Kind: DiffLineDel, OldNum: 2, Text: "line 2"},
					{Kind: DiffLineAdd, NewNum: 2, Text: "line 2 modified"},
					{Kind: DiffLineAdd, NewNum: 3, Text: "line 3"},
				},
			},
			{
				Path:      "scratch.txt",
				Status:    "A",
				Untracked: true,
				Added:     1,
				Lines: []DiffLine{
					{Kind: DiffLineAdd, NewNum: 1, Text: "new file"},
				},
			},
		},
	}

	// Empty report prints status rather than opening modalDiff.
	nextM, _ := m.Update(diffDoneMsg{report: DiffReport{StatusMsg: "working tree clean (no modified or untracked files)"}})
	m = nextM.(model)
	if m.modal != modalNone || !strings.Contains(app.VM.Notice, "working tree clean") {
		t.Fatalf("expected clean diff notice without modal, modal=%v notice=%q", m.modal, app.VM.Notice)
	}

	// Non-empty report opens split-pane modalDiff.
	nextM, _ = m.Update(diffDoneMsg{report: rep})
	m = nextM.(model)
	if m.modal != modalDiff {
		t.Fatalf("expected modalDiff to open, got %v", m.modal)
	}

	view := m.View()
	if strings.Contains(view, "\x1b") {
		t.Fatalf("expected NO_COLOR output without ANSI escapes, got %q", view)
	}
	for _, want := range []string{"All · main", "0/2", "demo.txt", "scratch.txt", "+2 -1", "new file"} {
		if !strings.Contains(view, want) {
			t.Fatalf("diff view missing %q:\n%s", want, view)
		}
	}
	for _, ln := range strings.Split(view, "\n") {
		if w := ansi.StringWidth(ln); w > m.width {
			t.Fatalf("line exceeded terminal width %d (%d): %q", m.width, w, ln)
		}
	}

	// Space marks demo.txt reviewed (0/2 -> 1/2) and advances cursor to scratch.txt.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	m = nextM.(model)
	if !m.diffReport.Files[0].Reviewed || m.diffFileIdx != 1 {
		t.Fatalf("expected file 0 reviewed and cursor at 1, got reviewed=%v idx=%d", m.diffReport.Files[0].Reviewed, m.diffFileIdx)
	}
	if v2 := m.View(); !strings.Contains(v2, "1/2") {
		t.Fatalf("expected reviewed counter 1/2, got:\n%s", v2)
	}

	// Tab switches to single-file focus ("File · main") showing only scratch.txt card.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = nextM.(model)
	if !m.diffSingle {
		t.Fatalf("expected diffSingle=true after tab")
	}
	vSingle := m.View()
	if !strings.Contains(vSingle, "File · main") || strings.Contains(vSingle, "line 2 modified") {
		t.Fatalf("single-file view unexpected:\n%s", vSingle)
	}

	// Question mark toggles help bar; esc closes modalDiff cleanly.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = nextM.(model)
	if !m.diffShowHelp || !strings.Contains(m.View(), "mark reviewed") {
		t.Fatalf("expected help bar after '?'")
	}
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = nextM.(model)
	if m.modal != modalNone {
		t.Fatalf("expected esc to close modalDiff, got %v", m.modal)
	}
}

func TestHandleDiffKeyClampsOutOfRangeFileIdxOnSpace(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 100
	m.height = 24
	m.modal = modalDiff
	m.diffReport = DiffReport{
		Files: []DiffFile{
			{Path: "only.go", Status: "M", Added: 1, Lines: []DiffLine{{Kind: DiffLineAdd, NewNum: 1, Text: "x"}}},
		},
	}

	// Out-of-bounds high index (e.g. after refresh shrank Files) must clamp without panic.
	m.diffFileIdx = 5
	nextM, _ := m.handleDiffKey(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	m = nextM.(model)
	if m.diffFileIdx != 0 || !m.diffReport.Files[0].Reviewed {
		t.Fatalf("expected clamped idx=0 and Reviewed=true, got idx=%d reviewed=%v", m.diffFileIdx, m.diffReport.Files[0].Reviewed)
	}

	// Negative index must also clamp without panic.
	m.diffFileIdx = -3
	nextM, _ = m.handleDiffKey(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	m = nextM.(model)
	if m.diffFileIdx != 0 || m.diffReport.Files[0].Reviewed {
		t.Fatalf("expected clamped idx=0 and Reviewed=false, got idx=%d reviewed=%v", m.diffFileIdx, m.diffReport.Files[0].Reviewed)
	}
}

func TestRenderDiffHelpBarNoColorExactDisplayWidth(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	for _, w := range []int{60, 120, 140} {
		bar := m.renderDiffHelpBar(w)
		if got := ansi.StringWidth(bar); got != w {
			t.Fatalf("renderDiffHelpBar(%d) display width = %d, want %d (%q)", w, got, w, bar)
		}
	}
}

func TestTruncatePathLeftWideCJKColumns(t *testing.T) {
	path := "docs/設計書/詳細仕様.md"
	for _, maxW := range []int{4, 8, 10, 14} {
		got := truncatePathLeft(path, maxW)
		if w := ansi.StringWidth(got); w > maxW {
			t.Fatalf("truncatePathLeft(%q, %d) = %q has display width %d > %d", path, maxW, got, w, maxW)
		}
		if !strings.HasPrefix(got, "…") {
			t.Fatalf("truncatePathLeft(%q, %d) = %q missing leading ellipsis", path, maxW, got)
		}
	}
}

func TestSliceHorizontalCJKAndDiffHorizCap(t *testing.T) {
	// Each CJK rune is 2 display columns wide.
	got := sliceHorizontal("設計書ABCDEF", 2, 6)
	if !strings.HasPrefix(got, "計") {
		t.Fatalf("sliceHorizontal offset 2 = %q, expected to start at '計'", got)
	}
	if w := ansi.StringWidth(got); w > 6 {
		t.Fatalf("sliceHorizontal width = %d > 6 (%q)", w, got)
	}
	if empty := sliceHorizontal("設計書", 10, 6); empty != "" {
		t.Fatalf("sliceHorizontal past end = %q, want empty", empty)
	}

	// Holding right/l must clamp diffHoriz to max horizontal overflow rather than drifting unboundedly.
	t.Setenv("NO_COLOR", "1")
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 80
	m.height = 24
	m.modal = modalDiff
	m.diffReport = DiffReport{
		Files: []DiffFile{
			{
				Path:   "wide.txt",
				Status: "M",
				Lines:  []DiffLine{{Kind: DiffLineAdd, NewNum: 1, Text: strings.Repeat("a", 80)}},
			},
		},
	}
	_, _, _, _, cardW, _ := m.diffLayoutDims()
	wantMax := m.maxDiffHoriz(cardW)
	if wantMax <= 0 {
		t.Fatalf("expected positive maxDiffHoriz, got %d", wantMax)
	}
	for i := 0; i < 50; i++ {
		nextM, _ := m.handleDiffKey(tea.KeyMsg{Type: tea.KeyRight})
		m = nextM.(model)
	}
	if m.diffHoriz != wantMax {
		t.Fatalf("diffHoriz after 50 right presses = %d, want capped %d", m.diffHoriz, wantMax)
	}
}

func TestDiffViewerSpaceToggleSingleFileUpdatesViewImmediately(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 110
	m.height = 24

	rep := DiffReport{
		BaseLabel: "HEAD",
		Branch:    "main",
		TotalAdd:  1,
		Files: []DiffFile{
			{
				Path:   "single.go",
				Status: "M",
				Added:  1,
				Lines: []DiffLine{
					{Kind: DiffLineAdd, NewNum: 1, Text: "fmt.Println(1)"},
				},
			},
		},
	}

	nextM, _ := m.Update(diffDoneMsg{report: rep})
	m = nextM.(model)
	v1 := m.View()
	if !strings.Contains(v1, "0/1") || strings.Contains(v1, "✓") {
		t.Fatalf("initial 1-file diff view unexpected (want 0/1 without ✓):\n%s", v1)
	}

	// Space on a 1-file diff does not change diffFileIdx or diffFilesLen, so
	// frameStamp and diffDocCache must both invalidate via diffRev.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	m = nextM.(model)
	v2 := m.View()
	if !strings.Contains(v2, "1/1") || !strings.Contains(v2, "✓") {
		t.Fatalf("after Space on 1-file diff, expected 1/1 and ✓ in View():\n%s", v2)
	}

	// Pressing Space again unmarks reviewed immediately.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	m = nextM.(model)
	v3 := m.View()
	if !strings.Contains(v3, "0/1") || strings.Contains(v3, "✓") {
		t.Fatalf("after second Space on 1-file diff, expected 0/1 without ✓ in View():\n%s", v3)
	}
}

func TestDiffViewerRefreshSameFileCountUpdatesViewImmediately(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 110
	m.height = 24

	rep1 := DiffReport{
		BaseLabel: "HEAD",
		Branch:    "main",
		TotalAdd:  1,
		Files: []DiffFile{
			{
				Path:   "refresh.go",
				Status: "M",
				Added:  1,
				Lines: []DiffLine{
					{Kind: DiffLineAdd, NewNum: 1, Text: "alpha_before_refresh"},
				},
			},
		},
	}
	nextM, _ := m.Update(diffDoneMsg{report: rep1})
	m = nextM.(model)
	v1 := m.View()
	if !strings.Contains(v1, "alpha_before_refresh") {
		t.Fatalf("initial view missing alpha_before_refresh:\n%s", v1)
	}

	// Simulate 'r' refresh returning a new DiffReport with the same file count (1)
	// and updated content.
	rep2 := DiffReport{
		BaseLabel: "HEAD",
		Branch:    "main",
		TotalAdd:  1,
		Files: []DiffFile{
			{
				Path:   "refresh.go",
				Status: "M",
				Added:  1,
				Lines: []DiffLine{
					{Kind: DiffLineAdd, NewNum: 1, Text: "beta_after_refresh"},
				},
			},
		},
	}
	nextM, _ = m.Update(diffDoneMsg{report: rep2})
	m = nextM.(model)
	v2 := m.View()
	if !strings.Contains(v2, "beta_after_refresh") || strings.Contains(v2, "alpha_before_refresh") {
		t.Fatalf("refreshed view did not update content:\n%s", v2)
	}
}

func BenchmarkDiffViewerScroll(b *testing.B) {
	files := make([]DiffFile, 25)
	totalAdd, totalDel := 0, 0
	for i := 0; i < 25; i++ {
		lines := make([]DiffLine, 0, 101)
		lines = append(lines, DiffLine{Kind: DiffLineHunk, Text: fmt.Sprintf("@@ -1,50 +1,50 @@ func file%d()", i)})
		for l := 1; l <= 100; l++ {
			switch l % 4 {
			case 0:
				lines = append(lines, DiffLine{Kind: DiffLineAdd, NewNum: l, Text: fmt.Sprintf("\tval := computeSomething(%d, %d) // added line content", i, l)})
				totalAdd++
			case 1:
				lines = append(lines, DiffLine{Kind: DiffLineDel, OldNum: l, Text: fmt.Sprintf("\tval := oldCompute(%d, %d) // removed line content", i, l)})
				totalDel++
			default:
				lines = append(lines, DiffLine{Kind: DiffLineContext, OldNum: l, NewNum: l, Text: fmt.Sprintf("\t// unchanged context line %d in file %d", l, i)})
			}
		}
		files[i] = DiffFile{
			Path:    fmt.Sprintf("internal/pkg%02d/handler_%02d.go", i%5, i),
			Status:  "M",
			Added:   25,
			Removed: 25,
			Lines:   lines,
		}
	}
	rep := DiffReport{
		BaseLabel: "HEAD",
		Branch:    "main",
		TotalAdd:  totalAdd,
		TotalDel:  totalDel,
		Files:     files,
	}

	app := &App{VM: NewViewModel(), Theme: GetTheme("affer")}
	m := newModel(app)
	m.width = 140
	m.height = 40
	nextM, _ := m.Update(diffDoneMsg{report: rep})
	m = nextM.(model)
	_ = m.View()

	keyDown := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}}
	keyUp := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for step := 0; step < 50; step++ {
			nextM, _ = m.Update(keyDown)
			m = nextM.(model)
			_ = m.View()
		}
		for step := 0; step < 50; step++ {
			nextM, _ = m.Update(keyUp)
			m = nextM.(model)
			_ = m.View()
		}
	}
}
