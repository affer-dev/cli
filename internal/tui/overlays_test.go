package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/tools"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestMoveModalIdxClampsPageJumpAndWrapsSingleStep(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.openModal(modalTheme)

	items := m.buildModalItems()
	var selectable []int
	for i, it := range items {
		if !it.IsHeader {
			selectable = append(selectable, i)
		}
	}
	if len(selectable) < 4 {
		t.Fatalf("need at least 4 selectable theme items, got %d", len(selectable))
	}

	// Near top: pgup (-6) clamps to first selectable item instead of wrapping to bottom.
	m.modalIdx = selectable[1]
	m.moveModalIdx(-6)
	if m.modalIdx != selectable[0] {
		t.Fatalf("pgup near top: modalIdx = %d, want first selectable %d", m.modalIdx, selectable[0])
	}

	// Single-step up (-1) at top wraps to last selectable item.
	m.moveModalIdx(-1)
	if m.modalIdx != selectable[len(selectable)-1] {
		t.Fatalf("single up at top: modalIdx = %d, want last selectable %d", m.modalIdx, selectable[len(selectable)-1])
	}

	// Single-step down (+1) at bottom wraps to first selectable item.
	m.moveModalIdx(1)
	if m.modalIdx != selectable[0] {
		t.Fatalf("single down at bottom: modalIdx = %d, want first selectable %d", m.modalIdx, selectable[0])
	}

	// Near bottom: pgdown (+6) clamps to last selectable item instead of wrapping to top.
	m.modalIdx = selectable[len(selectable)-2]
	m.moveModalIdx(6)
	if m.modalIdx != selectable[len(selectable)-1] {
		t.Fatalf("pgdown near bottom: modalIdx = %d, want last selectable %d", m.modalIdx, selectable[len(selectable)-1])
	}
}

func TestModalConnectKeyClearsPlaintextBuffer(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	app, _ := newTestApp(t)

	for _, tc := range []struct {
		name string
		key  tea.KeyMsg
	}{
		{"esc", tea.KeyMsg{Type: tea.KeyEsc}},
		{"ctrl+c", tea.KeyMsg{Type: tea.KeyCtrlC}},
		{"enter", tea.KeyMsg{Type: tea.KeyEnter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(app)
			m.modal = modalConnectKey
			m.connectTarget = "openai"
			m.connectKeyBuf = "sk-secret-value-123"

			next, _ := m.handleModalKey(tc.key)
			got := next.(model)
			if got.connectKeyBuf != "" {
				t.Fatalf("after %s: connectKeyBuf = %q, want empty", tc.name, got.connectKeyBuf)
			}
		})
	}
}

func TestModalSessionRenameGraphemeBackspace(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.modal = modalSessionRename
	m.renameBuf = "hello e\u0301👩‍💻"

	// First backspace deletes entire ZWJ emoji cluster.
	next, _ := m.handleModalKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.renameBuf != "hello e\u0301" {
		t.Fatalf("after 1st backspace = %q, want %q", m.renameBuf, "hello e\u0301")
	}

	// Second backspace deletes base rune + combining acute accent together.
	next, _ = m.handleModalKey(tea.KeyMsg{Type: tea.KeyBackspace})
	m = next.(model)
	if m.renameBuf != "hello " {
		t.Fatalf("after 2nd backspace = %q, want %q", m.renameBuf, "hello ")
	}
}

func assertFrameBounds(t *testing.T, label, rendered string, width, height int, exactHeight bool) []string {
	t.Helper()
	lines := strings.Split(rendered, "\n")
	if exactHeight {
		if len(lines) != height {
			t.Fatalf("%s: got %d lines, want exact %d", label, len(lines), height)
		}
	} else if len(lines) > height {
		t.Fatalf("%s: got %d lines, exceeds height %d", label, len(lines), height)
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > width {
			t.Fatalf("%s: line %d visual width %d exceeds terminal width %d: %q", label, i, w, width, ansi.Strip(ln))
		}
	}
	return lines
}

func modalBorderPositions(lines []string) (topRow, botRow, leftCol int) {
	topRow, botRow, leftCol = -1, -1, -1
	for i, ln := range lines {
		plain := ansi.Strip(ln)
		if idx := strings.Index(plain, "┌"); idx >= 0 && topRow == -1 {
			topRow = i
			leftCol = ansi.StringWidth(plain[:idx])
		}
		if strings.Contains(plain, "└") {
			botRow = i
		}
	}
	return topRow, botRow, leftCol
}

func TestModalAnchoredLayoutAndScrollAcrossSizes(t *testing.T) {
	sizes := [][2]int{
		{80, 24},
		{95, 28},
		{60, 18},
		{45, 14},
	}
	modals := []modalKind{
		modalConnect,
		modalModel,
		modalSession,
		modalTheme,
		modalInfo,
		modalRewind,
	}

	for _, sz := range sizes {
		w, h := sz[0], sz[1]
		for _, kind := range modals {
			app, _ := newTestApp(t)
			app.Theme.NoColor = true // NoColor so '>' selection marker is countable unambiguously
			m := newModel(app)
			m.width = w
			m.height = h
			m.openModal(kind)
			m.rebuildFrame()

			baseLines := assertFrameBounds(t, "open", m.View(), w, h, true)
			wantTop, wantBot, wantLeft := modalBorderPositions(baseLines)
			if wantTop < 0 || wantBot < 0 || wantBot <= wantTop {
				t.Fatalf("size %dx%d modal %v: clipped borders top=%d bot=%d", w, h, kind, wantTop, wantBot)
			}

			items := m.buildModalItems()
			steps := min(len(items)+2, 24)
			for step := 0; step < steps; step++ {
				next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
				m = next.(model)
				lines := assertFrameBounds(t, "down", m.View(), w, h, true)
				top, bot, left := modalBorderPositions(lines)
				if top != wantTop || bot != wantBot || left != wantLeft {
					t.Fatalf("size %dx%d modal %v step %d: modal shifted from (%d,%d,%d) to (%d,%d,%d)",
						w, h, kind, step, wantTop, wantBot, wantLeft, top, bot, left)
				}
				// Verify at most one selected row ('>') inside the modal box.
				if len(items) > 0 {
					selCount := 0
					for _, ml := range strings.Split(m.renderModalBox(), "\n") {
						plain := ansi.Strip(ml)
						if strings.HasPrefix(plain, "│ >") || strings.HasPrefix(plain, "│>") {
							selCount++
						}
					}
					if selCount != 1 {
						t.Fatalf("size %dx%d modal %v step %d: expected exactly 1 selected row, got %d", w, h, kind, step, selCount)
					}
				}
			}

			// Move back up: borders must stay anchored.
			for step := 0; step < steps; step++ {
				next, _ := m.Update(tea.KeyMsg{Type: tea.KeyUp})
				m = next.(model)
				lines := assertFrameBounds(t, "up", m.View(), w, h, true)
				top, bot, left := modalBorderPositions(lines)
				if top != wantTop || bot != wantBot || left != wantLeft {
					t.Fatalf("size %dx%d modal %v up %d: modal shifted from (%d,%d,%d) to (%d,%d,%d)",
						w, h, kind, step, wantTop, wantBot, wantLeft, top, bot, left)
				}
			}

			// Typing in Search (shrinking to 1 or 0 matches) must keep the modal
			// box height and position 100% anchored.
			for _, r := range "zzzznomatch" {
				next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
				m = next.(model)
				lines := assertFrameBounds(t, "search", m.View(), w, h, true)
				top, bot, left := modalBorderPositions(lines)
				if top != wantTop || bot != wantBot || left != wantLeft {
					t.Fatalf("size %dx%d modal %v search %q: modal shifted from (%d,%d,%d) to (%d,%d,%d)",
						w, h, kind, m.modalQuery, wantTop, wantBot, wantLeft, top, bot, left)
				}
			}
		}
	}
}

func TestModalScrollPersistsAndDoesNotJumpInsideWindow(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.width = 80
	m.height = 18 // bodyRows = 8; modalConnect has many providers (> 8)
	m.openModal(modalConnect)
	m.rebuildFrame()

	bodyRows := modalBodyRows(m.height)
	if bodyRows != 8 {
		t.Fatalf("expected bodyRows=8 at height 18, got %d", bodyRows)
	}

	// Scroll down just past the first window (without wrapping) so m.modalScroll > 0.
	items := m.buildModalItems()
	if len(items) <= bodyRows {
		t.Fatalf("expected modalConnect to have > %d items, got %d", bodyRows, len(items))
	}
	for i := 0; i < bodyRows; i++ {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = next.(model)
	}
	if m.modalScroll <= 0 {
		t.Fatalf("expected persisted m.modalScroll > 0 after scrolling past window, got %d", m.modalScroll)
	}
	anchoredScroll := m.modalScroll

	// Pressing Up once while selection remains inside [anchoredScroll, anchoredScroll+bodyRows-1]
	// must NOT move m.modalScroll.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = next.(model)
	if m.modalScroll != anchoredScroll {
		t.Fatalf("expected m.modalScroll to remain anchored at %d on Up inside window, got %d", anchoredScroll, m.modalScroll)
	}
}

func TestSlashPopupAnchoredScrollAndWidthBounds(t *testing.T) {
	app, _ := newTestApp(t)
	app.Theme.NoColor = true
	m := newModel(app)
	m.width = 80
	m.height = 24
	m.setInput("/", 1)
	m.rebuildFrame()

	// Move down past slashPopupMaxVisible (8) so slashScroll > 0.
	for i := 0; i < slashPopupMaxVisible+2; i++ {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = next.(model)
		assertFrameBounds(t, "slash down", m.View(), m.width, m.height, false)
	}
	if m.slashScroll <= 0 {
		t.Fatalf("expected slashScroll > 0 after moving down past %d items, got %d", slashPopupMaxVisible, m.slashScroll)
	}
	anchored := m.slashScroll

	// Pressing Up once keeps slashScroll anchored (only selection moves).
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m = next.(model)
	if m.slashScroll != anchored {
		t.Fatalf("expected slashScroll to stay anchored at %d on Up inside window, got %d", anchored, m.slashScroll)
	}

	// Narrow terminal width must never overflow.
	next, _ = m.Update(tea.WindowSizeMsg{Width: 30, Height: 14})
	m = next.(model)
	assertFrameBounds(t, "slash narrow", m.View(), 30, 14, false)
}

func TestRequestCardAndDiffViewerBounds(t *testing.T) {
	// Permission & Ask request cards on compact terminals.
	for _, sz := range [][2]int{{40, 12}, {80, 24}} {
		w, h := sz[0], sz[1]
		app, _ := newTestApp(t)
		m := newModel(app)
		m.width = w
		m.height = h
		m.req = &uiRequestMsg{
			req: uiRequest{
				kind:    "permission",
				call:    permissions.ToolCall{Tool: "bash"},
				preview: strings.Repeat("echo very-long-command-argument ", 12),
			},
		}
		m.rebuildFrame()
		assertFrameBounds(t, "permission card", m.View(), w, h, false)

		m.req = &uiRequestMsg{
			req: uiRequest{
				kind: "ask",
				question: tools.AskQuestion{
					Header:   "Choose option",
					Question: strings.Repeat("Please pick one of the available deployment strategies ", 6),
					Options:  []string{"canary", "blue-green", "rolling"},
				},
			},
		}
		m.rebuildFrame()
		assertFrameBounds(t, "ask card", m.View(), w, h, false)
	}

	// Diff viewer on short and narrow terminals (including height < 10).
	for _, sz := range [][2]int{{35, 8}, {60, 14}, {100, 24}} {
		w, h := sz[0], sz[1]
		app, _ := newTestApp(t)
		m := newModel(app)
		m.width = w
		m.height = h
		m.modal = modalDiff
		m.diffReport = DiffReport{
			Branch: "main",
			Files: []DiffFile{
				{
					Path:    "internal/tui/very/long/nested/path/overlays.go",
					Status:  "M",
					Added:   3,
					Removed: 1,
					Lines: []DiffLine{
						{Kind: DiffLineHunk, Text: "@@ -1,3 +1,5 @@ func renderModalBox()"},
						{Kind: DiffLineDel, OldNum: 1, Text: "old line with lots of text to test horizontal truncation and wrapping safety"},
						{Kind: DiffLineAdd, NewNum: 1, Text: "new line with lots of text to test horizontal truncation and wrapping safety"},
					},
				},
			},
		}
		m.rebuildFrame()
		assertFrameBounds(t, "diff viewer", m.View(), w, h, true)
	}
}

func TestModalItemsCacheHitsOnNavigationAndInvalidatesOnMutations(t *testing.T) {
	app, _ := newTestApp(t)
	m := newModel(app)
	m.width = 120
	m.height = 36

	// 1. modalDoctor: arrow navigation & View() must not rebuild items.
	m.openModal(modalDoctor)
	_ = m.View()
	if got := m.modalItemsCache.builds; got != 1 {
		t.Fatalf("modalDoctor initial builds = %d, want 1", got)
	}
	for _, key := range []tea.KeyType{tea.KeyDown, tea.KeyDown, tea.KeyUp, tea.KeyPgDown, tea.KeyPgUp} {
		nextM, _ := m.Update(tea.KeyMsg{Type: key})
		m = nextM.(model)
		_ = m.View()
	}
	if got := m.modalItemsCache.builds; got != 1 {
		t.Fatalf("modalDoctor rebuilt during navigation: builds = %d, want 1", got)
	}

	// 2. modalCommands: navigation hits cache; query typing and backspace invalidate.
	m.openModal(modalCommands)
	_ = m.View()
	baseBuilds := m.modalItemsCache.builds
	for i := 0; i < 6; i++ {
		nextM, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = nextM.(model)
		_ = m.View()
	}
	if m.modalItemsCache.builds != baseBuilds {
		t.Fatalf("modalCommands rebuilt on Down navigation: got %d, want %d", m.modalItemsCache.builds, baseBuilds)
	}
	nextM, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	m = nextM.(model)
	_ = m.View()
	if m.modalItemsCache.builds != baseBuilds+1 {
		t.Fatalf("modalCommands query type did not invalidate cache: got %d, want %d", m.modalItemsCache.builds, baseBuilds+1)
	}
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	m = nextM.(model)
	_ = m.View()
	if m.modalItemsCache.builds != baseBuilds+2 {
		t.Fatalf("modalCommands backspace did not invalidate cache: got %d, want %d", m.modalItemsCache.builds, baseBuilds+2)
	}

	// 3. modalModel: navigation hits cache; ctrl+f and catalogRefreshedMsg invalidate and update View().
	m.openModal(modalModel)
	_ = m.View()
	modelBuilds := m.modalItemsCache.builds
	for i := 0; i < 4; i++ {
		nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = nextM.(model)
		_ = m.View()
	}
	if m.modalItemsCache.builds != modelBuilds {
		t.Fatalf("modalModel rebuilt on navigation: got %d, want %d", m.modalItemsCache.builds, modelBuilds)
	}

	// ctrl+f favorite toggle invalidates cache.
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	m = nextM.(model)
	_ = m.View()
	if m.modalItemsCache.builds != modelBuilds+1 {
		t.Fatalf("modalModel ctrl+f did not invalidate cache: got %d, want %d", m.modalItemsCache.builds, modelBuilds+1)
	}

	// Background catalog refresh while modalModel is open must invalidate frameStamp and modalItemsCache.
	const freshModelID = "gemini-fresh-live-999"
	const freshRef = "gemini/" + freshModelID
	m.modalQuery = "fresh-live-999"
	m.modalRev++
	m.ensureValidModalIdx()
	nextM, _ = m.Update(tea.KeyMsg{})
	m = nextM.(model)
	if vBefore := m.View(); strings.Contains(vBefore, freshModelID) {
		t.Fatalf("unexpected %s before catalogRefreshedMsg:\n%s", freshModelID, vBefore)
	}

	// Add freshRef to catalog and deliver catalogRefreshedMsg; View() must immediately show it.
	app.catalogMu.Lock()
	if app.catalog == nil {
		app.catalog = map[string]schema.ModelPrice{}
	}
	app.catalog[freshRef] = schema.ModelPrice{ContextWindow: 128000}
	app.catalogMu.Unlock()
	buildsBeforeRefresh := m.modalItemsCache.builds
	nextM, _ = m.Update(catalogRefreshedMsg{added: 1})
	m = nextM.(model)
	vAfter := m.View()
	if m.modalItemsCache.builds <= buildsBeforeRefresh {
		t.Fatalf("catalogRefreshedMsg did not invalidate modalItemsCache (%d -> %d)", buildsBeforeRefresh, m.modalItemsCache.builds)
	}
	if !strings.Contains(vAfter, freshModelID) {
		t.Fatalf("View() after catalogRefreshedMsg did not render refreshed model %q:\n%s", freshModelID, vAfter)
	}

	// 4. modalSession: ctrl+a (scope toggle) and ctrl+d (delete) invalidate cache.
	m.openModal(modalSession)
	_ = m.View()
	sessBuilds := m.modalItemsCache.builds
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m = nextM.(model)
	_ = m.View()
	if m.modalItemsCache.builds != sessBuilds+1 {
		t.Fatalf("modalSession ctrl+a did not invalidate cache: got %d, want %d", m.modalItemsCache.builds, sessBuilds+1)
	}
	sessBuilds = m.modalItemsCache.builds
	nextM, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlD})
	m = nextM.(model)
	_ = m.View()
	if m.modalItemsCache.builds < sessBuilds {
		t.Fatalf("modalSession ctrl+d unexpected build count: %d < %d", m.modalItemsCache.builds, sessBuilds)
	}
}

func BenchmarkModalNavigation(b *testing.B) {
	b.Run("ModalModel", func(b *testing.B) {
		b.Setenv("XDG_CONFIG_HOME", b.TempDir())
		b.Setenv("XDG_DATA_HOME", b.TempDir())
		b.Setenv("OPENAI_API_KEY", "sk-test-bench-key")
		b.Setenv("ANTHROPIC_API_KEY", "sk-ant-bench-key")
		app, err := NewApp(Options{Config: config.NewDefault(), DataDir: b.TempDir()})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(app.Close)
		app.Root = b.TempDir()
		m := newModel(app)
		m.width = 120
		m.height = 36
		m.openModal(modalModel)
		_ = m.View()

		keyDown := tea.KeyMsg{Type: tea.KeyDown}
		keyUp := tea.KeyMsg{Type: tea.KeyUp}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for step := 0; step < 50; step++ {
				nextM, _ := m.Update(keyDown)
				m = nextM.(model)
				_ = m.View()
			}
			for step := 0; step < 50; step++ {
				nextM, _ := m.Update(keyUp)
				m = nextM.(model)
				_ = m.View()
			}
		}
	})

	b.Run("ModalCommands", func(b *testing.B) {
		b.Setenv("XDG_CONFIG_HOME", b.TempDir())
		b.Setenv("XDG_DATA_HOME", b.TempDir())
		app, err := NewApp(Options{Config: config.NewDefault(), DataDir: b.TempDir()})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(app.Close)
		app.Root = b.TempDir()
		m := newModel(app)
		m.width = 120
		m.height = 36
		m.openModal(modalCommands)
		_ = m.View()

		keyDown := tea.KeyMsg{Type: tea.KeyDown}
		keyUp := tea.KeyMsg{Type: tea.KeyUp}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for step := 0; step < 50; step++ {
				nextM, _ := m.Update(keyDown)
				m = nextM.(model)
				_ = m.View()
			}
			for step := 0; step < 50; step++ {
				nextM, _ := m.Update(keyUp)
				m = nextM.(model)
				_ = m.View()
			}
		}
	})
}

func TestCompositeModalCachedParityAndInvalidation(t *testing.T) {
	baseColor := strings.Join([]string{
		"\x1b[32mheader line with color and 日本語 wide chars\x1b[0m",
		"workspace line 2 — some code: func main() { fmt.Println(\"hi\") }",
		"\x1b[1;34mworkspace line 3\x1b[0m",
		"workspace line 4",
		"workspace line 5",
		"workspace line 6",
		"workspace line 7",
		"workspace line 8",
	}, "\n")

	modalA := strings.Join([]string{
		"┌──────────────┐",
		"│ item 1 (sel) │",
		"│ item 2       │",
		"└──────────────┘",
	}, "\n")
	modalB := strings.Join([]string{
		"┌──────────────┐",
		"│ item 1       │",
		"│ item 2 (sel) │",
		"└──────────────┘",
	}, "\n")
	modalWide := strings.Join([]string{
		"┌────────────────────────┐",
		"│ wider modal box row    │",
		"└────────────────────────┘",
	}, "\n")

	themeAffer := NewTheme(builtinPalettes["affer"], false)
	themeNoColor := NewTheme(builtinPalettes["affer"], true)
	themeCat := NewTheme(builtinPalettes["catppuccin"], false)

	// Parity across color, NoColor, narrow, and wide terminals.
	cases := []struct {
		name  string
		w, h  int
		theme Theme
		modal string
	}{
		{"color_wide", 80, 12, themeAffer, modalA},
		{"nocolor_wide", 80, 12, themeNoColor, modalA},
		{"color_narrow", 12, 6, themeAffer, modalWide},
		{"nocolor_narrow", 10, 4, themeNoColor, modalWide},
		{"catppuccin_wide", 60, 10, themeCat, modalB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := &modalBgCache{}
			want := compositeModal(baseColor, tc.modal, tc.w, tc.h, tc.theme)
			got1 := compositeModalCached(cache, baseColor, tc.modal, tc.w, tc.h, tc.theme)
			got2 := compositeModalCached(cache, baseColor, tc.modal, tc.w, tc.h, tc.theme)
			if got1 != want {
				t.Fatalf("first cached output mismatch:\ngot:  %q\nwant: %q", got1, want)
			}
			if got2 != want {
				t.Fatalf("second cached output mismatch:\ngot:  %q\nwant: %q", got2, want)
			}
			if cache.baseBuilds != 1 || cache.marginBuilds != 1 {
				t.Fatalf("expected 1 base build and 1 margin build, got base=%d margin=%d", cache.baseBuilds, cache.marginBuilds)
			}
		})
	}

	// Verify hit and invalidation transitions on a shared cache.
	cache := &modalBgCache{}
	gotA := compositeModalCached(cache, baseColor, modalA, 80, 12, themeAffer)
	if wantA := compositeModal(baseColor, modalA, 80, 12, themeAffer); gotA != wantA {
		t.Fatalf("initial modalA mismatch")
	}
	if cache.baseBuilds != 1 || cache.marginBuilds != 1 {
		t.Fatalf("after modalA: got base=%d margin=%d, want 1, 1", cache.baseBuilds, cache.marginBuilds)
	}

	// Same geometry, different modal content -> both base and margin hit.
	gotB := compositeModalCached(cache, baseColor, modalB, 80, 12, themeAffer)
	if wantB := compositeModal(baseColor, modalB, 80, 12, themeAffer); gotB != wantB {
		t.Fatalf("modalB mismatch")
	}
	if cache.baseBuilds != 1 || cache.marginBuilds != 1 {
		t.Fatalf("same-width modalB should hit both caches: got base=%d margin=%d, want 1, 1", cache.baseBuilds, cache.marginBuilds)
	}

	// Different modal width -> base hits, margin rebuilds.
	gotWide := compositeModalCached(cache, baseColor, modalWide, 80, 12, themeAffer)
	if wantWide := compositeModal(baseColor, modalWide, 80, 12, themeAffer); gotWide != wantWide {
		t.Fatalf("modalWide mismatch")
	}
	if cache.baseBuilds != 1 || cache.marginBuilds != 2 {
		t.Fatalf("modalWide should hit base and rebuild margin: got base=%d margin=%d, want 1, 2", cache.baseBuilds, cache.marginBuilds)
	}

	// baseView changes -> both rebuild.
	baseChanged := baseColor + "\nextra line"
	gotChanged := compositeModalCached(cache, baseChanged, modalWide, 80, 12, themeAffer)
	if wantChanged := compositeModal(baseChanged, modalWide, 80, 12, themeAffer); gotChanged != wantChanged {
		t.Fatalf("baseChanged mismatch")
	}
	if cache.baseBuilds != 2 || cache.marginBuilds != 3 {
		t.Fatalf("baseChanged should rebuild both: got base=%d margin=%d, want 2, 3", cache.baseBuilds, cache.marginBuilds)
	}

	// width changes -> both rebuild.
	gotW := compositeModalCached(cache, baseChanged, modalWide, 90, 12, themeAffer)
	if wantW := compositeModal(baseChanged, modalWide, 90, 12, themeAffer); gotW != wantW {
		t.Fatalf("width change mismatch")
	}
	if cache.baseBuilds != 3 || cache.marginBuilds != 4 {
		t.Fatalf("width change should rebuild both: got base=%d margin=%d, want 3, 4", cache.baseBuilds, cache.marginBuilds)
	}

	// height changes -> both rebuild.
	gotH := compositeModalCached(cache, baseChanged, modalWide, 90, 14, themeAffer)
	if wantH := compositeModal(baseChanged, modalWide, 90, 14, themeAffer); gotH != wantH {
		t.Fatalf("height change mismatch")
	}
	if cache.baseBuilds != 4 || cache.marginBuilds != 5 {
		t.Fatalf("height change should rebuild both: got base=%d margin=%d, want 4, 5", cache.baseBuilds, cache.marginBuilds)
	}

	// theme changes -> both rebuild.
	gotTheme := compositeModalCached(cache, baseChanged, modalWide, 90, 14, themeCat)
	if wantTheme := compositeModal(baseChanged, modalWide, 90, 14, themeCat); gotTheme != wantTheme {
		t.Fatalf("theme change mismatch")
	}
	if cache.baseBuilds != 5 || cache.marginBuilds != 6 {
		t.Fatalf("theme change should rebuild both: got base=%d margin=%d, want 5, 6", cache.baseBuilds, cache.marginBuilds)
	}

	// NoColor toggle -> both rebuild.
	gotNC := compositeModalCached(cache, baseChanged, modalWide, 90, 14, themeNoColor)
	if wantNC := compositeModal(baseChanged, modalWide, 90, 14, themeNoColor); gotNC != wantNC {
		t.Fatalf("NoColor change mismatch")
	}
	if cache.baseBuilds != 6 || cache.marginBuilds != 7 {
		t.Fatalf("NoColor change should rebuild both: got base=%d margin=%d, want 6, 7", cache.baseBuilds, cache.marginBuilds)
	}
}
