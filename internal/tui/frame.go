package tui

import (
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/charmbracelet/x/ansi"
)

// frameMetrics holds optional test-only counters tracking how many times
// layout and footer rendering execute across Update/View cycles.
// In production m.metrics is nil (zero overhead).
type frameMetrics struct {
	layoutPasses  int
	footerRenders int
}

// frameStamp captures all scalar inputs that determine a rendered frame.
// Comparing stamps by value lets View() return the precomputed FrameSnapshot
// without re-running layout or footer rendering, while still rebuilding on
// demand if a test mutates model or App fields directly outside Update().
type frameStamp struct {
	width                int
	height               int
	scrollOffset         int
	scrollTop            int
	scrollPinned         bool
	cursor               int
	input                string
	inputRevision        uint64
	spinner              int
	animFrame            int
	introFrame           int
	introActive          bool
	confirm              bool
	historySearch        bool
	historyQuery         string
	historyMatch         int
	req                  *uiRequestMsg
	askBuf               string
	askCursor            int
	permIdx              int
	permFeedback         string
	slashIdx             int
	slashScroll          int
	slashDismissed       bool
	modal                modalKind
	modalQuery           string
	modalIdx             int
	modalScroll          int
	modalRev             uint64
	connectTarget        string
	connectKeyBuf        string
	sessionAllProjects   bool
	renameTarget         string
	renameBuf            string
	infoKind             string
	rewindMode           checkpoint.RewindMode
	vimNormal            bool
	vimPending           string
	diffRev              uint64
	diffFileIdx          int
	diffScroll           int
	diffHoriz            int
	diffSideTop          int
	diffSingle           bool
	diffShowHelp         bool
	diffFilesLen         int
	subagentRev          uint64
	subagentIdx          int
	subagentScroll       int
	subagentShowInactive bool
	vm                   *ViewModel
	vmRev                uint64
	vmMsgCount           int
	vmNotice             string
	vmError              string
	running              bool
	elapsedSec           int
	modelRef             string
	permMode             string
	themeName            string
	noColor              bool
	rawMode              bool
	hideThinking         bool
	vimMode              bool
	hasAuth              bool
	usedTok              int
	limitTok             int
	cost                 float64
	pricingUnknown       bool
}

// bodyCacheKey captures all inputs that determine the rendered banner +
// conversation body lines. When unchanged (e.g. during scroll wheel ticks,
// composer typing, or spinner ticks with no running tools), buildFrameMut
// reuses the previously split bodyLines slice in O(1).
type bodyCacheKey struct {
	width        int
	themeName    string
	noColor      bool
	rawMode      bool
	hideThinking bool
	modelRef     string
	root         string
	effort       string
	introFrame   int
	introActive  bool
	spin         string
	vm           *ViewModel
	vmRev        uint64
	vmMsgCount   int
	vmNotice     string
	vmError      string
	subagentRev  uint64
}

func vmHasRunningTool(vm *ViewModel) bool {
	if vm == nil {
		return false
	}
	if vm.Subagents != nil && vm.Subagents.HasRunning() {
		return true
	}
	for i := len(vm.Messages) - 1; i >= 0; i-- {
		for _, r := range vm.Messages[i].ToolRows {
			if r.State == ToolRunning {
				return true
			}
		}
	}
	return false
}

func (m model) currentBodyKey(t Theme, spin string) bodyCacheKey {
	effort := m.app.EffectiveEffort()
	introFrame := 0
	if m.introActive {
		introFrame = m.introFrame
	}
	activeSpin := ""
	if spin != "" && vmHasRunningTool(m.app.VM) {
		activeSpin = spin
	}
	key := bodyCacheKey{
		width:        m.width,
		themeName:    t.Palette.Name,
		noColor:      t.NoColor,
		rawMode:      m.app.IsRawMode(),
		hideThinking: m.app.IsThinkingHidden(),
		modelRef:     m.app.ModelRef(),
		root:         m.app.Root,
		effort:       effort,
		introFrame:   introFrame,
		introActive:  m.introActive,
		spin:         activeSpin,
		vm:           m.app.VM,
	}
	if m.app.VM != nil {
		key.vmRev = m.app.VM.rev
		key.vmMsgCount = len(m.app.VM.Messages)
		key.vmNotice = m.app.VM.Notice
		key.vmError = m.app.VM.Error
		if m.app.VM.Subagents != nil {
			key.subagentRev = m.app.VM.Subagents.Rev()
		}
	}
	return key
}

// FrameSnapshot is an immutable, precomputed TUI frame built once per Update.
// View() renders directly from this snapshot without recomputing layout,
// visible message rows, status, or footer content.
type FrameSnapshot struct {
	Stamp        frameStamp
	Width        int
	Height       int
	ViewportH    int
	TotalLines   int
	MaxScroll    int
	VisibleRows  []string
	TopPad       int
	BotPad       int
	StatusLine   string
	Footer       string
	ModalBox     string
	DiffRendered string
	BodyRendered string
	Rendered     string
}

func (m model) currentStamp() frameStamp {
	st := frameStamp{
		width:                m.width,
		height:               m.height,
		scrollOffset:         m.scrollOffset,
		scrollTop:            m.scrollTop,
		scrollPinned:         m.scrollPinned,
		cursor:               m.cursor,
		inputRevision:        m.inputRevision,
		spinner:              m.spinner,
		animFrame:            m.animFrame,
		introFrame:           m.introFrame,
		introActive:          m.introActive,
		confirm:              m.confirm,
		historySearch:        m.historySearch,
		historyQuery:         m.historyQuery,
		historyMatch:         m.historyMatch,
		req:                  m.req,
		askBuf:               m.askBuf,
		askCursor:            m.askCursor,
		permIdx:              m.permIdx,
		permFeedback:         m.permFeedback,
		slashIdx:             m.slashIdx,
		slashScroll:          m.slashScroll,
		slashDismissed:       m.slashDismissed,
		modal:                m.modal,
		modalQuery:           m.modalQuery,
		modalIdx:             m.modalIdx,
		modalScroll:          m.modalScroll,
		modalRev:             m.modalRev,
		connectTarget:        m.connectTarget,
		connectKeyBuf:        m.connectKeyBuf,
		sessionAllProjects:   m.sessionAllProjects,
		renameTarget:         m.renameTarget,
		renameBuf:            m.renameBuf,
		infoKind:             m.infoKind,
		rewindMode:           m.rewindMode,
		vimNormal:            m.vimNormal,
		vimPending:           m.vimPending,
		diffRev:              m.diffRev,
		diffFileIdx:          m.diffFileIdx,
		diffScroll:           m.diffScroll,
		diffHoriz:            m.diffHoriz,
		diffSideTop:          m.diffSideTop,
		diffSingle:           m.diffSingle,
		diffShowHelp:         m.diffShowHelp,
		diffFilesLen:         len(m.diffReport.Files),
		subagentIdx:          m.subagentIdx,
		subagentScroll:       m.subagentScroll,
		subagentShowInactive: m.subagentShowInactive,
		elapsedSec:           int(m.elapsed() / time.Second),
	}
	if m.app != nil {
		st.input = m.app.Input
		st.vm = m.app.VM
		if m.app.Subagents != nil {
			st.subagentRev = m.app.Subagents.Rev()
		}
		if m.app.VM != nil {
			st.vmRev = m.app.VM.rev
			st.vmMsgCount = len(m.app.VM.Messages)
			st.vmNotice = m.app.VM.Notice
			st.vmError = m.app.VM.Error
		}
		st.running = m.app.IsRunning()
		st.modelRef = m.app.ModelRef()
		st.permMode = m.app.PermMode()
		st.themeName = m.app.Theme.Palette.Name
		st.noColor = m.app.Theme.NoColor
		st.rawMode = m.app.IsRawMode()
		st.hideThinking = m.app.IsThinkingHidden()
		st.vimMode = m.app.VimMode()
		curProv, _ := ai.ParseModelRef(st.modelRef)
		st.hasAuth = m.app.HasProviderAuth(curProv)
		st.usedTok, st.limitTok, st.cost = m.app.ContextUsage()
		st.pricingUnknown = m.app.PricingUnknown()
	}
	return st
}

// queueScroll records a scroll delta to be applied during the single frame
// build at the end of Update, avoiding intermediate layout passes.
func (m *model) queueScroll(delta int) {
	m.pendingScrollDelta += delta
}

// queueClamp marks scrollOffset to be clamped during the single frame build
// at the end of Update.
func (m *model) queueClamp() {
	if m.scrollOffset <= 0 {
		m.scrollOffset = 0
		m.scrollPinned = false
		return
	}
	m.needsClamp = true
}

// applyPendingScroll settles any queued scroll delta or clamp against maxOff
// before the footer and visible row slice are finalized.
func (m *model) applyPendingScroll(maxOff int) {
	if m.pendingScrollDelta != 0 {
		delta := m.pendingScrollDelta
		m.pendingScrollDelta = 0
		m.needsClamp = false
		if m.scrollPinned && m.scrollOffset > 0 {
			m.scrollOffset = max(0, maxOff-m.scrollTop)
		}
		m.scrollOffset += delta
		if m.scrollOffset <= 0 {
			m.scrollOffset = 0
			m.scrollPinned = false
		} else if m.scrollOffset > maxOff {
			m.scrollOffset = maxOff
		}
		m.scrollPinned = m.scrollOffset > 0
		m.scrollTop = max(0, maxOff-m.scrollOffset)
		return
	}
	if m.needsClamp {
		m.needsClamp = false
		if m.scrollOffset <= 0 {
			m.scrollOffset = 0
			m.scrollPinned = false
			return
		}
		if m.scrollOffset > maxOff {
			m.scrollOffset = maxOff
		}
		if m.scrollOffset == 0 {
			m.scrollPinned = false
		}
	}
}

// rebuildFrame builds a fresh immutable FrameSnapshot if state changed or
// scroll/clamp adjustments are pending.
func (m *model) rebuildFrame() {
	if m.app == nil || m.app.Cfg == nil {
		return
	}
	if m.pendingScrollDelta == 0 && !m.needsClamp && m.frame != nil && m.frame.Stamp == m.currentStamp() {
		return
	}
	m.frame = m.buildFrameMut()
}

// buildFrame builds a FrameSnapshot without mutating the caller's model
// (used by value-receiver fallbacks when tests bypass Update()).
func (m model) buildFrame() *FrameSnapshot {
	return m.buildFrameMut()
}

// buildFrameMut computes one complete immutable FrameSnapshot in a single
// layout pass and a single footer render.
func (m *model) buildFrameMut() *FrameSnapshot {
	if m.metrics != nil {
		m.metrics.layoutPasses++
	}
	if m.modal == modalDiff {
		rendered := clampFrame(m.renderDiffViewer(), m.width, m.height)
		return &FrameSnapshot{
			Stamp:        m.currentStamp(),
			Width:        m.width,
			Height:       m.height,
			DiffRendered: rendered,
			Rendered:     rendered,
		}
	}
	if m.modal == modalSubagents {
		rendered := clampFrame(m.renderSubagentView(), m.width, m.height)
		return &FrameSnapshot{
			Stamp:    m.currentStamp(),
			Width:    m.width,
			Height:   m.height,
			Rendered: rendered,
		}
	}

	t := m.app.Theme
	spin := ""
	if m.app.AnimationsEnabled() {
		spin = spinnerFrames[m.spinner]
	}
	var bodyLines []string
	bodyKey := m.currentBodyKey(t, spin)
	if m.renderCache != nil && m.renderCache.bodyValid && m.renderCache.bodyKey == bodyKey {
		bodyLines = m.renderCache.bodyLines
	} else {
		// Keep the welcome banner at the top of the scrollable transcript so
		// scrolling up always reaches the header cleanly.
		banner := m.renderBanner(t)
		var bannerLines []string
		if m.renderCache != nil && m.renderCache.bannerText == banner && m.renderCache.bannerLines != nil {
			bannerLines = m.renderCache.bannerLines
		} else {
			bannerLines = strings.Split(banner, "\n")
			if m.renderCache != nil {
				m.renderCache.bannerText = banner
				m.renderCache.bannerLines = bannerLines
			}
		}
		convLines := RenderConversationLinesCached(m.app.VM, t, m.width, spin, m.renderCache, m.app.IsRawMode(), m.app.IsThinkingHidden())
		if len(convLines) > 0 {
			bodyLines = make([]string, 0, len(bannerLines)+1+len(convLines))
			bodyLines = append(bodyLines, bannerLines...)
			bodyLines = append(bodyLines, "")
			bodyLines = append(bodyLines, convLines...)
		} else if trimmed := strings.TrimSuffix(banner, "\n"); trimmed != "" {
			if len(trimmed) < len(banner) {
				bodyLines = bannerLines[:len(bannerLines)-1]
			} else {
				bodyLines = bannerLines
			}
		}
		if m.renderCache != nil {
			m.renderCache.bodyKey = bodyKey
			m.renderCache.bodyLines = bodyLines
			m.renderCache.bodyValid = true
		}
	}

	// Build footer prefix parts once and compute exact footer height.
	// The scroll indicator shares the single composer status bar row, so
	// footer height is invariant to maxOff — eliminating the 2-pass footer render.
	prefixParts, statusLine := m.renderFooterPrefix()
	footLines := countJoinedLines(prefixParts) + composerLineCountWithHeight(m.app.Input, m.cursor, m.width, m.height)

	vpH := 0
	maxOff := 0
	if m.height > 0 {
		vpH = m.height - footLines
		if vpH < 0 {
			vpH = 0
		}
		maxOff = max(0, len(bodyLines)-vpH)
	}

	// Settle any pending scroll delta or clamp against the exact maxOff
	// before rendering the footer scroll indicator and slicing visible rows.
	m.applyPendingScroll(maxOff)

	footStr := m.renderFooterComplete(prefixParts, maxOff)

	var (
		visible []string
		topPad  int
		botPad  int
		bodyStr string
	)
	if m.height > 0 {
		if len(bodyLines) > vpH {
			off := m.scrollOffset
			if off > maxOff {
				off = maxOff
			}
			if off < 0 {
				off = 0
			}
			end := len(bodyLines) - off
			start := end - vpH
			if m.scrollPinned && m.scrollOffset > 0 {
				start = min(m.scrollTop, max(0, len(bodyLines)-vpH))
				end = min(len(bodyLines), start+vpH)
			}
			if start < 0 {
				start = 0
			}
			visible = append([]string(nil), bodyLines[start:end]...)
			bodyStr = strings.Join(visible, "\n")
		} else {
			// When chat history is empty, vertically center the welcome card in the
			// empty viewport; once messages exist, keep transcript top-aligned.
			padLines := vpH - len(bodyLines)
			emptyHistory := m.app.VM == nil || (len(m.app.VM.Messages) == 0 && m.app.VM.Notice == "" && m.app.VM.Error == "")
			topPad = 0
			botPad = padLines
			if emptyHistory && padLines > 1 {
				topPad = padLines / 2
				botPad = padLines - topPad
			}
			visible = append([]string(nil), bodyLines...)
			bodyStr = strings.Repeat("\n", topPad) + strings.Join(visible, "\n") + strings.Repeat("\n", max(0, botPad))
		}
	} else {
		visible = append([]string(nil), bodyLines...)
		bodyStr = strings.Join(visible, "\n")
	}

	base := footStr
	if bodyStr != "" {
		base = bodyStr + "\n" + footStr
	}

	modalBox := ""
	rendered := base
	if m.modal != modalNone {
		modalBox = m.renderModalBox()
		rendered = compositeModalCached(m.modalBgCache, base, modalBox, m.width, m.height, t)
	} else {
		rendered = clampFrame(base, m.width, m.height)
	}

	return &FrameSnapshot{
		Stamp:        m.currentStamp(),
		Width:        m.width,
		Height:       m.height,
		ViewportH:    vpH,
		TotalLines:   len(bodyLines),
		MaxScroll:    maxOff,
		VisibleRows:  visible,
		TopPad:       topPad,
		BotPad:       botPad,
		StatusLine:   statusLine,
		Footer:       footStr,
		ModalBox:     modalBox,
		BodyRendered: bodyStr,
		Rendered:     rendered,
	}
}

// countJoinedLines returns the total number of lines produced by joining parts
// with "\n".
func countJoinedLines(parts []string) int {
	total := 0
	for _, p := range parts {
		total += strings.Count(p, "\n") + 1
	}
	return total
}

// composerLineCount returns the exact line height of renderComposerAnimated
// without allocating or styling strings. The scroll indicator shares the single
// status bar row above the input card, so height depends only on input/cursor/width.
func composerLineCount(input string, cursor, width int) int {
	return composerLineCountWithHeight(input, cursor, width, 0)
}

func composerLineCountWithHeight(input string, cursor, width, height int) int {
	if width < 24 {
		width = 24
	}
	padX := composerPadX(width)
	innerW := width - 2 - padX*2
	if innerW < 12 {
		innerW = 12
	}
	cardLines := 1
	if input != "" {
		cardLines = len(visibleComposerLinesCapped(input, cursor, max(4, innerW-2), composerMaxVisibleRows(height)))
	}
	// 1 status bar + (cardLines + 2 border lines) + 1 mode/hints row.
	return cardLines + 4
}

// clampFrame enforces global terminal width and height invariants on any
// rendered frame so no line can wrap or scroll the terminal buffer (critical
// on Windows PowerShell 5.1 / ConPTY).
func clampFrame(rendered string, width, height int) string {
	if width <= 0 && height <= 0 {
		return rendered
	}
	lines := strings.Split(rendered, "\n")
	if height > 0 && len(lines) > height {
		// Keep the bottom `height` lines so the anchored composer/footer stays visible.
		lines = lines[len(lines)-height:]
	}
	if width > 0 {
		for i, ln := range lines {
			if ansi.StringWidth(ln) > width {
				lines[i] = ansi.Truncate(ln, width, "")
			}
		}
	}
	return strings.Join(lines, "\n")
}

// clampExactFrame enforces exact height lines (padding with blank rows if short
// and truncating if tall) and width <= w on every line.
func clampExactFrame(rendered string, width, height int) string {
	lines := strings.Split(rendered, "\n")
	if height > 0 {
		if len(lines) > height {
			lines = lines[:height]
		}
		for len(lines) < height {
			lines = append(lines, "")
		}
	}
	if width > 0 {
		for i, ln := range lines {
			if ansi.StringWidth(ln) > width {
				lines[i] = ansi.Truncate(ln, width, "")
			}
		}
	}
	return strings.Join(lines, "\n")
}
