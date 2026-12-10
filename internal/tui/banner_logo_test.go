package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestBannerLogoShapeAndAlignment(t *testing.T) {
	if len(bannerLogo) != 5 {
		t.Fatalf("logo has %d lines, want 5", len(bannerLogo))
	}
	width := ansi.StringWidth(bannerLogo[0][0].text)
	for i, line := range bannerLogo {
		w := 0
		for _, seg := range line {
			w += ansi.StringWidth(seg.text)
		}
		if w != width {
			t.Errorf("logo line %d width = %d, want %d", i, w, width)
		}
	}
	// Three warm gradient bands crown->mid->base above two horizon bars.
	wantTones := []logoTone{logoSunTop, logoSunMid, logoSunBase, logoBar1, logoBar2}
	for i, want := range wantTones {
		if bannerLogo[i][0].tone != want {
			t.Errorf("line %d tone = %v, want %v", i, bannerLogo[i][0].tone, want)
		}
	}
	bar1 := strings.TrimSpace(bannerLogo[3][0].text)
	bar2 := strings.TrimSpace(bannerLogo[4][0].text)
	if ansi.StringWidth(bar1) <= ansi.StringWidth(bar2) {
		t.Errorf("expected upper bar (%d) wider than lower bar (%d)", ansi.StringWidth(bar1), ansi.StringWidth(bar2))
	}
}

func TestBannerLogoTonesTransparentGradient(t *testing.T) {
	for _, name := range ThemeNames() {
		t.Run(name, func(t *testing.T) {
			th := NewTheme(builtinPalettes[name], false)
			tones := bannerLogoTones(th)

			if got := tones[logoSunTop].GetForeground(); got != lipgloss.Color(th.Palette.Strong) {
				t.Errorf("%s logoSunTop foreground = %v, want %v", name, got, th.Palette.Strong)
			}
			if got := tones[logoSunBase].GetForeground(); got != lipgloss.Color(th.Palette.Accent) {
				t.Errorf("%s logoSunBase foreground = %v, want %v", name, got, th.Palette.Accent)
			}
			if got := tones[logoBar1].GetForeground(); got != lipgloss.Color(th.Palette.Secondary) {
				t.Errorf("%s logoBar1 foreground = %v, want %v", name, got, th.Palette.Secondary)
			}
			if got := tones[logoBar2].GetForeground(); got != lipgloss.Color(th.Palette.Dim) {
				t.Errorf("%s logoBar2 foreground = %v, want %v", name, got, th.Palette.Dim)
			}
			for _, tone := range []logoTone{logoSunTop, logoSunMid, logoSunBase, logoBar1, logoBar2} {
				if bg := tones[tone].GetBackground(); bg != (lipgloss.NoColor{}) {
					t.Errorf("%s tone %v should inherit transparent background, got %v", name, tone, bg)
				}
			}
		})
	}
}

func TestBannerLogoRendersUnderNoColor(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)
	in := BannerInfo{AppName: "afference", Version: "0.1-beta", Model: "test/model", Cwd: "/repo"}
	out := RenderBanner(in, th, 80)
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("no-color banner contains ANSI: %q", out)
	}
	for _, want := range []string{"▄▄██████▄▄", "▄████████████▄", "▀▀▀▀▀▀▀▀▀▀▀▀▀▀", "▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀", "▀▀▀▀▀▀▀▀▀▀"} {
		if !strings.Contains(out, want) {
			t.Errorf("no-color banner missing %q", want)
		}
	}
}

func TestRenderBannerDomainStripWidthCapAndResponsive(t *testing.T) {
	th := NewTheme(builtinPalettes["affer"], true)

	// Wide (160 cols): domain stripped, max card width capped at 100 and centered cleanly.
	wide := RenderBanner(BannerInfo{
		AppName: "afference",
		Version: "0.1-beta",
		User:    `EXAMPLE\devuser`,
		Model:   "openrouter/baidu/very-long-organization/model-name-that-exceeds-column-width",
		Cwd:     `C:\Users\devuser`,
	}, th, 160)
	if !strings.Contains(wide, "Welcome back, devuser!") {
		t.Fatalf("expected stripped username in banner, got:\n%s", wide)
	}
	if strings.Contains(wide, `EXAMPLE\`) {
		t.Fatalf("expected domain prefix stripped from banner, got:\n%s", wide)
	}
	wideLines := strings.Split(wide, "\n")
	if got := ansi.StringWidth(wideLines[0]); got != 130 { // marginLeft (160-100)/2=30 + cardW 100
		t.Fatalf("wide line width = %d, want 130 (30 margin + 100 card)", got)
	}
	if strings.Contains(wideLines[1], "│   ") {
		// Inner padding row has outer borders only (inset vertical column divider).
		t.Logf("row 1: %q", wideLines[1])
	}
	if strings.Count(wideLines[1], "│") != 2 {
		t.Fatalf("top inner padding row should not draw center column divider, got %q", wideLines[1])
	}
	if strings.Count(wideLines[2], "│") != 3 {
		t.Fatalf("content row should draw inset center column divider, got %q", wideLines[2])
	}

	// Narrow (< 80 cols): stacks columns vertically without corner bleed or jagged widths.
	narrow := RenderBanner(BannerInfo{
		AppName: "afference",
		Version: "0.1-beta",
		User:    `CORP\dev`,
		Model:   "openrouter/very-long-provider-name/very-long-model-name-for-compact-view",
		Cwd:     `C:\Users\dev`,
	}, th, 72)
	narrowLines := strings.Split(narrow, "\n")
	wantW := ansi.StringWidth(narrowLines[0])
	for i, l := range narrowLines {
		if w := ansi.StringWidth(l); w != wantW {
			t.Errorf("narrow line %d width = %d, want %d: %q", i, w, wantW, l)
		}
	}
	if !strings.Contains(narrow, "Tips for getting started") || !strings.Contains(narrow, "Welcome back, dev!") {
		t.Fatalf("narrow stacked banner missing core sections:\n%s", narrow)
	}
	if !strings.Contains(narrow, "…") {
		t.Fatalf("expected long model name truncated with ellipsis in narrow view:\n%s", narrow)
	}
}
