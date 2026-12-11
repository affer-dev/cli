package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestLayoutPolishWideAndCompactViewports(t *testing.T) {
	// Force TrueColor output in tests so ANSI assertions verify actual palette colors.
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(prevProfile)

	th := NewTheme(builtinPalettes["affer"], false)
	wantWarning := th.Warning.Render("⚠ bypass permissions on")
	wantAccentTop := strings.TrimSuffix(lipgloss.NewStyle().Foreground(lipgloss.Color(th.Palette.Accent)).Render("┌"), "\x1b[0m")
	wantBlue := strings.TrimSuffix(lipgloss.NewStyle().Foreground(lipgloss.Color(th.Palette.Tool)).Render("Tips"), "Tips\x1b[0m")

	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"wide_160x45", 160, 45},
		{"compact_80x24", 80, 24},
		{"narrow_64x24", 64, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{
				Cfg: &config.Config{Providers: map[string]*config.ProviderConfig{
					"openrouter": {APIKey: "test-key"},
				}},
				VM:         NewViewModel(),
				Theme:      th,
				Root:       `C:\Users\devuser`,
				modelRef:   "openrouter/baidu/ernie-5.5-flash-preview:free",
				permEngine: &permissions.Engine{Cfg: permissions.Config{Mode: permissions.ModeBypass}},
			}
			mdl := newModel(app)
			mdl.width = tc.w
			mdl.height = tc.h

			out := mdl.View()
			t.Logf("\n=== %s (%dx%d) ===\n%s\n=== END %s ===", tc.name, tc.w, tc.h, ansi.Strip(out), tc.name)
			lines := strings.Split(out, "\n")
			if len(lines) != tc.h {
				t.Fatalf("View line count = %d, want %d\n%s", len(lines), tc.h, out)
			}
			for i, ln := range lines {
				if w := ansi.StringWidth(ln); w > tc.w {
					t.Errorf("line %d overflows terminal width (%d > %d): %q", i, w, tc.w, ansi.Strip(ln))
				}
			}

			// Verify Option A transparent surface (no cell background colors leaked in base view).
			if strings.Contains(out, "\x1b[48;") {
				t.Fatalf("expected transparent Option A surface without 24-bit/256-color background fills, got ANSI background in:\n%q", out)
			}
			// Verify no clashing cool blue on Tips heading.
			if strings.Contains(out, wantBlue) {
				t.Fatalf("expected cool blue removed from base view / Tips heading")
			}

			// Locate banner top border and verify vertical centering (empty chat).
			topBannerIdx := -1
			statusIdx := -1
			footerIdx := len(lines) - 1
			for i, ln := range lines {
				plain := ansi.Strip(ln)
				if topBannerIdx < 0 && strings.Contains(plain, "┌─ affer") {
					topBannerIdx = i
				}
				if strings.Contains(plain, "context ") {
					statusIdx = i
				}
			}
			if tc.w >= 80 && topBannerIdx <= 0 {
				t.Fatalf("expected top banner vertically padded above row 0, got topBannerIdx=%d\n%s", topBannerIdx, ansi.Strip(out))
			}
			if statusIdx < 0 {
				t.Fatalf("expected context meter row above input box:\n%s", ansi.Strip(out))
			}

			// Top status row above input box is strictly for context meter (no model or duplicate hints).
			statusPlain := ansi.Strip(lines[statusIdx])
			if strings.Contains(statusPlain, "● ") || strings.Contains(statusPlain, "/model") || strings.Contains(statusPlain, "ctrl+p") {
				t.Fatalf("unexpected model or hint in context row above input: %q", statusPlain)
			}

			// Bottom footer is one scannable line with bypass permissions warning, key hints, and right-aligned ● model.
			footerPlain := ansi.Strip(lines[footerIdx])
			if !strings.Contains(footerPlain, "⚠ bypass permissions on") {
				t.Errorf("footer missing bypass warning in %q", footerPlain)
			}
			if !strings.Contains(footerPlain, "● ") {
				t.Errorf("footer missing active model indicator ● on bottom row: %q", footerPlain)
			}
			if tc.w >= 100 {
				if !strings.Contains(footerPlain, "(shift+tab │ /help │ ctrl+p)") {
					t.Errorf("wide footer missing full closed hints '(shift+tab │ /help │ ctrl+p)' in %q", footerPlain)
				}
			}

			// Verify amber warning color (#E5A93C) on bypass permissions footer.
			if !strings.Contains(lines[footerIdx], wantWarning) {
				t.Errorf("expected amber warning style %q in footer: %q", wantWarning, lines[footerIdx])
			}
			// Verify focused input box border uses terracotta accent (#E07A5F).
			inputTopLine := lines[statusIdx+1]
			if !strings.Contains(inputTopLine, wantAccentTop) {
				t.Errorf("expected focused input box top border to contain %q, got %q", wantAccentTop, inputTopLine)
			}
			// Verify crisp '>' prompt glyph.
			if !strings.Contains(ansi.Strip(lines[statusIdx+2]), "> ") {
				t.Errorf("expected '>' prompt glyph in input box, got %q", ansi.Strip(lines[statusIdx+2]))
			}
		})
	}
}

func TestComposerUnfocusedBorderAndPopupNoBackgroundBleed(t *testing.T) {
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(prevProfile)

	th := NewTheme(builtinPalettes["affer"], false)
	wantMutedTop := strings.TrimSuffix(lipgloss.NewStyle().Foreground(lipgloss.Color(th.Palette.Border)).Render("┌"), "\x1b[0m")

	// Unfocused composer should use muted Border (#3A3F4B), not accent.
	unfocused := renderComposer("", 0, th, 80, "openrouter/test", "auto", true, false, false, "", "context 0 tokens · $0.0000")
	uLines := strings.Split(unfocused, "\n")
	if len(uLines) < 2 {
		t.Fatalf("unexpected composer lines: %d", len(uLines))
	}
	if !strings.Contains(uLines[1], wantMutedTop) {
		t.Errorf("expected unfocused input border to use muted border %q, got %q", wantMutedTop, uLines[1])
	}

	// Overlays should never paint background colors on top/bottom border rows (no corner bleed).
	sampleMatches := []slashMatch{
		{Name: "/help", Desc: "Show commands and shortcuts"},
		{Name: "/model", Desc: "Select active model"},
	}
	for name, rendered := range map[string]string{
		"noMatchSlashPopup": renderNoMatchSlashPopup(80, th),
		"slashPopup":        renderSlashPopup(sampleMatches, 0, 80, th),
		"requestCard":       renderRequestCard("Permission required", "bash", "echo hi", "", "Enter allow · Esc deny", 80, th),
	} {
		rLines := strings.Split(rendered, "\n")
		if strings.Contains(rLines[0], "\x1b[48;") || strings.Contains(rLines[len(rLines)-1], "\x1b[48;") {
			t.Errorf("%s leaks background color onto rounded border row:\nfirst=%q\nlast=%q", name, rLines[0], rLines[len(rLines)-1])
		}
	}
}

func TestRenderBannerRightColumnUniformRhythm(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	out := RenderBanner(BannerInfo{
		AppName: "afference",
		Version: "0.1",
		User:    `EXAMPLE\devuser`,
		Model:   "openrouter/baidu/ernie-5.5-flash-preview:free",
		Cwd:     `C:\Users\devuser`,
	}, th, 160)
	lines := strings.Split(out, "\n")

	var rightCols []string
	for _, ln := range lines[2 : len(lines)-2] {
		parts := strings.Split(ln, "│")
		if len(parts) == 4 { // prefix │ left │ right │
			rightCols = append(rightCols, strings.TrimSpace(parts[2]))
		}
	}
	want := []string{
		"Tips for getting started",
		"",
		"Ask afference to edit or run commands",
		"",
		"/help for commands & shortcuts",
		"",
		"/session to switch, rename, or delete chats",
		"",
		"Esc or Ctrl+C to interrupt · Ctrl+C ×2 to quit",
		"",
	}
	if fmt.Sprintf("%q", rightCols) != fmt.Sprintf("%q", want) {
		t.Fatalf("right column rhythm mismatch:\ngot:  %q\nwant: %q", rightCols, want)
	}
}

func TestFoldedWriteAndDiffPreviewFormatting(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	theme := GetTheme("affer")

	for name, pal := range builtinPalettes {
		if pal.DiffAdd == "23" || pal.DiffDel == "52" {
			t.Fatalf("palette %q still uses harsh 256-color diff tints (%s/%s)", name, pal.DiffAdd, pal.DiffDel)
		}
	}

	const width = 50
	wrow := &ToolRow{
		Tool:    "write",
		Summary: "src/main.go",
		Preview: []string{
			"package main",
			strings.Repeat("x", 120),
		},
	}
	wout := ansi.Strip(renderFoldedWrite(wrow, theme, width))
	if strings.Contains(wout, "┌ src/main.go") {
		t.Fatalf("renderFoldedWrite repeated file path header:\n%s", wout)
	}
	if !strings.Contains(wout, "  1 + package main") {
		t.Fatalf("renderFoldedWrite missing line-numbered gutter:\n%s", wout)
	}
	for i, line := range strings.Split(wout, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("write preview line %d width %d > %d: %q", i, w, width, line)
		}
	}

	drow := &ToolRow{
		Tool:       "edit",
		DiffPath:   "src/main.go",
		FullResult: "@@ -1,2 +1,2 @@\n-old " + strings.Repeat("a", 100) + "\n+new " + strings.Repeat("b", 100) + "\n",
	}
	dout := ansi.Strip(renderFoldedDiff(drow, theme, width))
	for i, line := range strings.Split(dout, "\n") {
		if w := ansi.StringWidth(line); w > width {
			t.Fatalf("diff preview line %d width %d > %d: %q", i, w, width, line)
		}
	}
}
