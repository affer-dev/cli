package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// BannerInfo carries everything the welcome banner displays.
type BannerInfo struct {
	AppName string // e.g. "afference"
	Version string // e.g. "0.2.0"
	User    string // username; empty shows "Welcome to afference"
	Model   string // model ref from config
	Effort  string // reasoning effort; may be empty
	Cwd     string // project directory
}

// logoTone distinguishes the gradient bands of the sunrise dome and the two
// softer horizon reflection bars underneath.
type logoTone int

const (
	logoSunTop  logoTone = iota // warm gold crown
	logoSunMid                  // coral mid-band
	logoSunBase                 // terracotta base
	logoBar1                    // wider secondary reflection bar
	logoBar2                    // shorter muted reflection bar
)

type logoSegment struct {
	text string
	tone logoTone
}

// bannerLogo is a 16-column, 5-row sunrise emblem built with Unicode
// half-block characters (▀, ▄, █) over two softer horizon bars.
var bannerLogo = [][]logoSegment{
	{{"   ▄▄██████▄▄   ", logoSunTop}},
	{{" ▄████████████▄ ", logoSunMid}},
	{{" ▀▀▀▀▀▀▀▀▀▀▀▀▀▀ ", logoSunBase}},
	{{"▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀", logoBar1}},
	{{"   ▀▀▀▀▀▀▀▀▀▀   ", logoBar2}},
}

type tipTone int

const (
	tipHeading tipTone = iota
	tipMuted
	tipPrimary
	tipAccent
)

type tipSpan struct {
	text string
	tone tipTone
}

var bannerTips = [][]tipSpan{
	{{"Ask afference to edit or run commands", tipMuted}},
	{{"/help", tipAccent}, {" for commands & shortcuts", tipMuted}},
	{{"/session", tipAccent}, {" to switch, rename, or delete chats", tipMuted}},
	{{"Esc", tipPrimary}, {" or ", tipMuted}, {"Ctrl+C", tipPrimary}, {" to interrupt · ", tipMuted}, {"Ctrl+C", tipPrimary}, {" ×2 to quit", tipMuted}},
}

// RenderBanner renders the rounded welcome card using transparent/native surface
// inheritance, crisp borders, and responsive single-column stacking below 80 columns.
func RenderBanner(in BannerInfo, t Theme, width int) string {
	return RenderBannerAnimated(in, t, width, -1)
}

// RenderBannerAnimated renders the banner with the logo intro at phase
// (0..1): the emblem fades up from the background along a diagonal sweep with
// a soft highlight that settles into the exact static tones at phase 1.
// phase < 0 renders the static banner. The logo art itself is unchanged.
func RenderBannerAnimated(in BannerInfo, t Theme, width int, phase float64) string {
	if width < 40 {
		width = 40
	}

	cardW := minInt(width-4, 100)
	if cardW < 36 {
		cardW = minInt(36, width)
	}
	marginLeft := maxInt(0, (width-cardW)/2)
	padX := 2
	if cardW >= 90 {
		padX = 3
	}
	contentW := maxInt(20, cardW-2-padX*2)

	user := cleanUserName(in.User)
	welcome := "Welcome to " + in.AppName
	if user != "" {
		welcome = "Welcome back, " + user + "!"
	}

	logoTones := bannerLogoTones(t)
	title := in.AppName
	if in.Version != "" {
		if in.Version[0] >= '0' && in.Version[0] <= '9' {
			title += " v" + in.Version
		} else {
			title += " " + in.Version
		}
	}

	welcomeStyle := t.Text.Bold(true)
	headingStyle := t.Text.Bold(true)
	accentStyle := t.Accent
	primaryStyle := t.Text
	secondaryStyle := t.Secondary
	mutedStyle := t.Dim
	borderStyle := t.Border
	titleStyle := t.Accent.Bold(true)
	if t.NoColor {
		plain := lipgloss.NewStyle()
		welcomeStyle = plain
		headingStyle = plain
		accentStyle = plain
		primaryStyle = plain
		secondaryStyle = plain
		mutedStyle = plain
		borderStyle = plain
		titleStyle = plain
	}

	renderCentered := func(s string, w int, st lipgloss.Style) string {
		s = ansi.Truncate(s, w, "…")
		sw := ansi.StringWidth(s)
		if sw >= w {
			return st.Render(s)
		}
		lpad := (w - sw) / 2
		rpad := w - sw - lpad
		return strings.Repeat(" ", lpad) + st.Render(s) + strings.Repeat(" ", rpad)
	}

	renderMetaLine := func(w int) string {
		if in.Model == "" && in.Effort == "" {
			return ""
		}
		if in.Effort == "" || t.NoColor {
			plain := in.Model
			if in.Effort != "" {
				if plain != "" {
					plain += " · " + in.Effort
				} else {
					plain = in.Effort
				}
			}
			return renderCentered(plain, w, secondaryStyle)
		}
		sepTxt := " · "
		effW := ansi.StringWidth(in.Effort)
		sepW := ansi.StringWidth(sepTxt)
		if effW+sepW+4 >= w {
			return renderCentered(in.Model+sepTxt+in.Effort, w, secondaryStyle)
		}
		modelClip := ansi.Truncate(in.Model, w-effW-sepW, "…")
		totalW := ansi.StringWidth(modelClip) + sepW + effW
		lpad := maxInt(0, (w-totalW)/2)
		rpad := maxInt(0, w-totalW-lpad)
		return strings.Repeat(" ", lpad) +
			secondaryStyle.Render(modelClip) +
			mutedStyle.Render(sepTxt) +
			secondaryStyle.Render(in.Effort) +
			strings.Repeat(" ", rpad)
	}

	renderLogoLines := func(w int) []string {
		out := make([]string, 0, len(bannerLogo))
		toneHex := bannerLogoToneHex(t)
		for row, ll := range bannerLogo {
			lw := 0
			for _, seg := range ll {
				lw += ansi.StringWidth(seg.text)
			}
			if lw >= w {
				var plain strings.Builder
				for _, seg := range ll {
					plain.WriteString(seg.text)
				}
				out = append(out, renderCentered(plain.String(), w, logoTones[logoSunBase]))
				continue
			}
			lpad := (w - lw) / 2
			rpad := w - lw - lpad
			var line strings.Builder
			line.WriteString(strings.Repeat(" ", lpad))
			for _, seg := range ll {
				if phase >= 0 && phase < 1 && !t.NoColor {
					line.WriteString(renderLogoIntroSegment(seg, row, toneHex, t, phase))
					continue
				}
				line.WriteString(logoTones[seg.tone].Render(seg.text))
			}
			line.WriteString(strings.Repeat(" ", rpad))
			out = append(out, line.String())
		}
		return out
	}

	styleForSpan := func(tone tipTone) lipgloss.Style {
		switch tone {
		case tipHeading:
			return headingStyle
		case tipPrimary:
			return primaryStyle
		case tipAccent:
			return accentStyle
		default:
			return mutedStyle
		}
	}

	renderTipLine := func(spans []tipSpan, w int) string {
		clipped := truncateTipSpans(spans, w)
		var line strings.Builder
		used := 0
		for _, sp := range clipped {
			if sp.text == "" {
				continue
			}
			line.WriteString(styleForSpan(sp.tone).Render(sp.text))
			used += ansi.StringWidth(sp.text)
		}
		if used < w {
			line.WriteString(strings.Repeat(" ", w-used))
		}
		return line.String()
	}

	buildTipsLines := func(w int) []string {
		var lines []string
		lines = append(lines, renderTipLine([]tipSpan{{"Tips for getting started", tipHeading}}, w))
		lines = append(lines, strings.Repeat(" ", w))
		for i, tip := range bannerTips {
			if i > 0 {
				lines = append(lines, strings.Repeat(" ", w))
			}
			wrapped := wrapTipSpans(tip, w)
			for _, wLine := range wrapped {
				lines = append(lines, renderTipLine(wLine, w))
			}
		}
		return lines
	}

	var rows []string
	if width < 80 {
		// Responsive compact/narrow fallback: stack brand and tips vertically.
		rows = append(rows, renderCentered(welcome, contentW, welcomeStyle))
		rows = append(rows, strings.Repeat(" ", contentW))
		rows = append(rows, renderLogoLines(contentW)...)
		rows = append(rows, strings.Repeat(" ", contentW))
		if metaLine := renderMetaLine(contentW); metaLine != "" {
			rows = append(rows, metaLine)
		}
		if in.Cwd != "" {
			rows = append(rows, renderCentered(in.Cwd, contentW, mutedStyle))
		}
		rows = append(rows, strings.Repeat(" ", contentW))
		rows = append(rows, mutedStyle.Render(strings.Repeat("─", contentW)))
		rows = append(rows, strings.Repeat(" ", contentW))
		rows = append(rows, buildTipsLines(contentW)...)
	} else {
		// Wide/standard two-column layout with an inset column divider.
		divText := " │ "
		if cardW >= 90 {
			divText = "  │  "
		}
		divW := ansi.StringWidth(divText)
		avail := contentW - divW
		leftW := avail * 43 / 100
		if leftW < 22 {
			leftW = 22
		}
		rightW := avail - leftW

		var leftLines []string
		leftLines = append(leftLines, renderCentered(welcome, leftW, welcomeStyle))
		leftLines = append(leftLines, strings.Repeat(" ", leftW))
		leftLines = append(leftLines, renderLogoLines(leftW)...)
		leftLines = append(leftLines, strings.Repeat(" ", leftW))
		if metaLine := renderMetaLine(leftW); metaLine != "" {
			leftLines = append(leftLines, metaLine)
		}
		if in.Cwd != "" {
			leftLines = append(leftLines, renderCentered(in.Cwd, leftW, mutedStyle))
		}

		rightLines := buildTipsLines(rightW)

		h := maxInt(len(leftLines), len(rightLines))
		for len(leftLines) < h {
			leftLines = append(leftLines, strings.Repeat(" ", leftW))
		}
		for len(rightLines) < h {
			rightLines = append(rightLines, strings.Repeat(" ", rightW))
		}

		div := mutedStyle.Render(divText)
		rows = make([]string, h)
		for i := 0; i < h; i++ {
			rows[i] = leftLines[i] + div + rightLines[i]
		}
	}

	// Build outer rounded frame with consistent 1-row top/bottom and 2-3 col horizontal padding.
	innerSpan := cardW - 2
	titleClip := ansi.Truncate(title, maxInt(4, innerSpan-6), "…")
	dashes := maxInt(innerSpan-3-ansi.StringWidth(titleClip), 0)

	prefix := strings.Repeat(" ", marginLeft)
	top := prefix + borderStyle.Render("╭─ ") + titleStyle.Render(titleClip) + borderStyle.Render(" "+strings.Repeat("─", dashes)+"╮")
	bottom := prefix + borderStyle.Render("╰"+strings.Repeat("─", innerSpan)+"╯")
	side := borderStyle.Render("│")
	blankRow := prefix + side + strings.Repeat(" ", innerSpan) + side
	hPad := strings.Repeat(" ", padX)

	var b strings.Builder
	b.WriteString(top + "\n")
	b.WriteString(blankRow + "\n")
	for _, r := range rows {
		b.WriteString(prefix + side + hPad + r + hPad + side + "\n")
	}
	b.WriteString(blankRow + "\n")
	b.WriteString(bottom)
	return b.String()
}

// cleanUserName strips Windows domain prefixes (e.g. "DOMAIN\\user" -> "user").
func cleanUserName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if idx := strings.LastIndexAny(name, `\/`); idx >= 0 && idx+1 < len(name) {
		return name[idx+1:]
	}
	return name
}

// bannerLogoTones maps the 3-shade warm sunrise gradient and two softer muted
// horizon bars with no background fills so the emblem inherits the terminal background.
func bannerLogoTones(t Theme) map[logoTone]lipgloss.Style {
	plain := lipgloss.NewStyle()
	tones := map[logoTone]lipgloss.Style{
		logoSunTop:  plain,
		logoSunMid:  plain,
		logoSunBase: plain,
		logoBar1:    plain,
		logoBar2:    plain,
	}
	if t.NoColor {
		return tones
	}
	midHex := mixHexColor(t.Palette.Strong, t.Palette.Accent, 0.5)
	return map[logoTone]lipgloss.Style{
		logoSunTop:  lipgloss.NewStyle().Foreground(lipgloss.Color(t.Palette.Strong)),
		logoSunMid:  lipgloss.NewStyle().Foreground(lipgloss.Color(midHex)),
		logoSunBase: t.Accent,
		logoBar1:    t.Secondary,
		logoBar2:    t.Dim,
	}
}

// bannerLogoToneHex returns the hex color behind each logo tone, mirroring
// bannerLogoTones (Strong, Strong/Accent mid, Accent, Secondary, Dim).
func bannerLogoToneHex(t Theme) map[logoTone]string {
	sec := t.Palette.Secondary
	if sec == "" {
		sec = t.Palette.Text
	}
	return map[logoTone]string{
		logoSunTop:  t.Palette.Strong,
		logoSunMid:  mixHexColor(t.Palette.Strong, t.Palette.Accent, 0.5),
		logoSunBase: t.Palette.Accent,
		logoBar1:    sec,
		logoBar2:    t.Palette.Dim,
	}
}

// renderLogoIntroSegment renders one logo segment for the intro animation.
// Each cell's color is derived only from palette colors: it fades from the
// palette background to its tone and briefly mixes toward the palette text
// color as the highlight passes.
func renderLogoIntroSegment(seg logoSegment, row int, toneHex map[logoTone]string, t Theme, phase float64) string {
	tone := toneHex[seg.tone]
	bg := t.Palette.Bg
	hi := t.Palette.Text
	if _, _, _, ok := parseHexRGB(tone); !ok {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(tone)).Render(seg.text)
	}
	const maxDiag = 16 + 2*4
	pos := phase*float64(maxDiag+8) - 4
	var b strings.Builder
	for col, r := range []rune(seg.text) {
		if r == ' ' {
			b.WriteRune(r)
			continue
		}
		diag := float64(col + 2*row)
		reveal := clamp01((pos - diag + 4) / 4)
		c := tone
		if bg != "" {
			c = mixHexColor(bg, tone, reveal)
		}
		if d := math.Abs(diag - pos); d < 2.5 && hi != "" {
			c = mixHexColor(c, hi, (1-d/2.5)*0.6)
		}
		b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(c)).Render(string(r)))
	}
	return b.String()
}

func mixHexColor(a, b string, ratio float64) string {
	r1, g1, b1, ok1 := parseHexRGB(a)
	r2, g2, b2, ok2 := parseHexRGB(b)
	if !ok1 || !ok2 {
		if b != "" {
			return b
		}
		return a
	}
	lerp := func(x, y int) int {
		v := float64(x)*(1-ratio) + float64(y)*ratio
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return int(v + 0.5)
	}
	return fmt.Sprintf("#%02X%02X%02X", lerp(r1, r2), lerp(g1, g2), lerp(b1, b2))
}

func parseHexRGB(hex string) (int, int, int, bool) {
	hex = strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(hex) != 6 {
		return 0, 0, 0, false
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return int((v >> 16) & 0xff), int((v >> 8) & 0xff), int(v & 0xff), true
}

func wrapTipSpans(spans []tipSpan, maxW int) [][]tipSpan {
	if maxW <= 0 {
		return [][]tipSpan{spans}
	}
	type wordToken struct {
		text  string
		tone  tipTone
		space bool
	}
	var tokens []wordToken
	for _, sp := range spans {
		parts := strings.Split(sp.text, " ")
		for i, p := range parts {
			if i > 0 {
				tokens = append(tokens, wordToken{text: " ", tone: sp.tone, space: true})
			}
			if p != "" {
				tokens = append(tokens, wordToken{text: p, tone: sp.tone})
			}
		}
	}

	var lines [][]tipSpan
	var cur []tipSpan
	curW := 0
	var pendingSpace *wordToken

	appendSpan := func(line []tipSpan, text string, tone tipTone) []tipSpan {
		if n := len(line); n > 0 && line[n-1].tone == tone {
			line[n-1].text += text
			return line
		}
		return append(line, tipSpan{text: text, tone: tone})
	}

	for i := range tokens {
		tok := tokens[i]
		if tok.space {
			if curW > 0 {
				t := tok
				pendingSpace = &t
			}
			continue
		}
		tw := ansi.StringWidth(tok.text)
		spaceW := 0
		if pendingSpace != nil && curW > 0 {
			spaceW = 1
		}
		if curW > 0 && curW+spaceW+tw > maxW {
			lines = append(lines, cur)
			cur = nil
			curW = 0
			pendingSpace = nil
			spaceW = 0
		}
		if pendingSpace != nil && curW > 0 {
			cur = appendSpan(cur, " ", pendingSpace.tone)
			curW++
		}
		pendingSpace = nil
		if tw > maxW {
			tok.text = ansi.Truncate(tok.text, maxW, "…")
			tw = ansi.StringWidth(tok.text)
		}
		cur = appendSpan(cur, tok.text, tok.tone)
		curW += tw
	}
	if len(cur) > 0 || len(lines) == 0 {
		lines = append(lines, cur)
	}
	return lines
}

func truncateTipSpans(spans []tipSpan, maxW int) []tipSpan {
	if maxW <= 0 {
		return nil
	}
	var out []tipSpan
	rem := maxW
	for _, sp := range spans {
		if rem <= 0 {
			break
		}
		w := ansi.StringWidth(sp.text)
		if w <= rem {
			out = append(out, sp)
			rem -= w
		} else {
			out = append(out, tipSpan{text: ansi.Truncate(sp.text, rem, "…"), tone: sp.tone})
			rem = 0
		}
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
