package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/charmbracelet/x/ansi"
)

const (
	SubagentRunning   = "running"
	SubagentDone      = "done"
	SubagentFailed    = "failed"
	SubagentCancelled = "cancelled"
)

// SubagentSession holds the live state and independent chat ViewModel for one
// dispatched subagent.
type SubagentSession struct {
	ID          string
	CallID      string
	BatchID     string
	Label       string
	Description string
	Prompt      string
	Model       string
	Status      string // running | done | failed | cancelled
	StartedAt   time.Time
	FinishedAt  time.Time
	ToolCalls   int
	ActiveTool  string
	Tokens      int64
	Summary     string
	ErrText     string
	Cancel      context.CancelFunc
	VM          *ViewModel
	renderCache *RenderCache
}

// SubagentSnapshot is a race-free value copy of a SubagentSession's metadata
// for rendering the inline agents tree and switcher panel.
type SubagentSnapshot struct {
	ID          string
	CallID      string
	BatchID     string
	Label       string
	Description string
	Prompt      string
	Model       string
	Status      string
	StartedAt   time.Time
	FinishedAt  time.Time
	ToolCalls   int
	ActiveTool  string
	Tokens      int64
	Summary     string
	ErrText     string
}

// Duration returns the elapsed duration of the subagent run.
func (s SubagentSnapshot) Duration(now time.Time) time.Duration {
	if s.StartedAt.IsZero() {
		return 0
	}
	end := s.FinishedAt
	if end.IsZero() {
		end = now
	}
	if end.Before(s.StartedAt) {
		return 0
	}
	return end.Sub(s.StartedAt)
}

// IsActive reports whether the subagent is still running.
func (s SubagentSnapshot) IsActive() bool {
	return s.Status == SubagentRunning
}

// SubagentRegistry tracks all subagents dispatched during the TUI session.
// All methods are safe for concurrent access from background subagent goroutines
// and the Bubble Tea render/update goroutine.
type SubagentRegistry struct {
	mu    sync.RWMutex
	root  string
	order []string
	byID  map[string]*SubagentSession
	rev   uint64
}

// NewSubagentRegistry creates an empty subagent tracker rooted at root.
func NewSubagentRegistry(root string) *SubagentRegistry {
	return &SubagentRegistry{
		root: root,
		byID: map[string]*SubagentSession{},
	}
}

// Rev returns a monotonic revision incremented on every subagent state update.
func (r *SubagentRegistry) Rev() uint64 {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rev
}

// Count returns the total number of tracked subagent sessions.
func (r *SubagentRegistry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.order)
}

// HasRunning reports whether any tracked subagent is currently running.
func (r *SubagentRegistry) HasRunning() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.byID {
		if s.Status == SubagentRunning {
			return true
		}
	}
	return false
}

// Reset clears all tracked subagent sessions (e.g. when switching sessions).
func (r *SubagentRegistry) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = nil
	r.byID = map[string]*SubagentSession{}
	r.rev++
}

// HydrateFromStore reconstructs persisted child subagent sessions for
// parentSessionID from SQLite so resumed sessions retain full subagent history
// in both the inline agents tree and the ctrl+g Subagent Inspector.
func (r *SubagentRegistry) HydrateFromStore(st *store.Store, parentSessionID string) {
	if r == nil {
		return
	}
	if st == nil || strings.TrimSpace(parentSessionID) == "" {
		r.Reset()
		return
	}
	children, err := st.ListChildSessions(parentSessionID)
	if err != nil {
		r.Reset()
		return
	}

	sessions := make([]*SubagentSession, 0, len(children))
	for _, cs := range children {
		if cs == nil || cs.ID == "" {
			continue
		}
		msgs, _ := st.History(cs.ID, false)
		vm := buildViewModelFromHistory(msgs)
		vm.Root = r.root

		label := strings.TrimSpace(cs.AgentRole)
		if label == "" || label == "task" {
			label = "agent"
		}
		desc := strings.TrimSpace(cs.Title)
		if desc == "" {
			desc = strings.TrimSpace(cs.AgentNickname)
		}

		prompt := strings.TrimSpace(cs.FirstUserMessage)
		var summary string
		var toolCalls int
		for _, msg := range msgs {
			if msg.Role == schema.RoleUser && prompt == "" {
				for _, pt := range msg.Parts {
					if pt.Type == schema.PartText && strings.TrimSpace(pt.Text) != "" {
						prompt = strings.TrimSpace(pt.Text)
						break
					}
				}
			}
			if msg.Role == schema.RoleAssistant {
				for _, pt := range msg.Parts {
					switch pt.Type {
					case schema.PartToolCall:
						toolCalls++
					case schema.PartText:
						if s := firstNonEmptySubagentLine(pt.Text); s != "" {
							summary = s
						}
					}
				}
			}
		}
		tokens := cs.PromptTokens + cs.CompletionTokens

		var startedAt, finishedAt time.Time
		if cs.TimeCreated > 0 {
			startedAt = time.UnixMilli(cs.TimeCreated)
		}
		if cs.FinishedAt > 0 {
			finishedAt = time.UnixMilli(cs.FinishedAt)
		} else if cs.TimeUpdated > 0 {
			finishedAt = time.UnixMilli(cs.TimeUpdated)
		}

		sessions = append(sessions, &SubagentSession{
			ID:          cs.ID,
			Label:       label,
			Description: desc,
			Prompt:      prompt,
			Model:       strings.TrimSpace(cs.Model),
			Status:      SubagentDone,
			StartedAt:   startedAt,
			FinishedAt:  finishedAt,
			ToolCalls:   toolCalls,
			Tokens:      tokens,
			Summary:     summary,
			VM:          vm,
			renderCache: NewRenderCache(),
		})
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = make([]string, 0, len(sessions))
	r.byID = make(map[string]*SubagentSession, len(sessions))
	for _, s := range sessions {
		r.order = append(r.order, s.ID)
		r.byID[s.ID] = s
	}
	r.rev++
}

// ApplyEvent ingests a lifecycle or transcript event from runtime.MakeTaskFnWithContext.
func (r *SubagentRegistry) ApplyEvent(ev runtime.SubagentEvent) {
	if r == nil || ev.SessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.byID[ev.SessionID]
	if !ok {
		vm := NewViewModel()
		vm.Root = r.root
		label := strings.TrimSpace(ev.Label)
		if label == "" {
			label = "agent"
		}
		s = &SubagentSession{
			ID:          ev.SessionID,
			CallID:      strings.TrimSpace(ev.CallID),
			BatchID:     ev.ParentTurnID,
			Label:       label,
			Description: strings.TrimSpace(ev.Description),
			Prompt:      ev.Prompt,
			Model:       strings.TrimSpace(ev.Model),
			Status:      SubagentRunning,
			StartedAt:   time.Now(),
			VM:          vm,
			renderCache: NewRenderCache(),
		}
		r.byID[ev.SessionID] = s
		r.order = append(r.order, ev.SessionID)
	}

	switch ev.Kind {
	case "started":
		if cid := strings.TrimSpace(ev.CallID); cid != "" {
			s.CallID = cid
		}
		if ev.Label != "" {
			s.Label = ev.Label
		}
		if ev.Description != "" {
			s.Description = ev.Description
		}
		if ev.Prompt != "" {
			s.Prompt = ev.Prompt
		}
		if ev.Model != "" {
			s.Model = ev.Model
		}
		if ev.Cancel != nil {
			s.Cancel = ev.Cancel
		}
		s.Status = SubagentRunning
		if s.StartedAt.IsZero() {
			s.StartedAt = time.Now()
		}
	case "event":
		s.VM.Apply(ev.Event)
		switch ev.Event.Type {
		case "tool_start":
			s.ToolCalls++
			s.ActiveTool = formatSubagentActiveTool(ev.Event.Tool, ev.Event.Args, r.root)
		case "tool_result":
			if s.ActiveTool != "" && strings.HasPrefix(s.ActiveTool, ev.Event.Tool) {
				s.ActiveTool = ""
			}
		case "round_end":
			if ev.Event.Usage != nil {
				s.Tokens += int64(ev.Event.Usage.Input + ev.Event.Usage.Output)
			}
		}
	case "finished":
		if s.Status != SubagentCancelled {
			if ev.Status != "" {
				s.Status = ev.Status
			} else if ev.Err != nil {
				s.Status = SubagentFailed
			} else {
				s.Status = SubagentDone
			}
		}
		s.FinishedAt = time.Now()
		s.ActiveTool = ""
		s.Cancel = nil
		if ev.Err != nil {
			s.ErrText = strings.TrimSpace(ev.Err.Error())
		}
		if sum := firstNonEmptySubagentLine(ev.Summary); sum != "" {
			s.Summary = sum
		} else if s.ErrText != "" {
			s.Summary = firstNonEmptySubagentLine(s.ErrText)
		}
	}
	r.rev++
}

// Cancel interrupts a running subagent by session ID and marks it cancelled.
func (r *SubagentRegistry) Cancel(id string) bool {
	if r == nil || id == "" {
		return false
	}
	r.mu.Lock()
	s, ok := r.byID[id]
	if !ok || s.Status != SubagentRunning {
		r.mu.Unlock()
		return false
	}
	cancel := s.Cancel
	s.Cancel = nil
	s.Status = SubagentCancelled
	s.FinishedAt = time.Now()
	s.ActiveTool = ""
	if s.Summary == "" {
		s.Summary = "cancelled by user"
	}
	r.rev++
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return true
}

// Snapshot returns race-free snapshots of tracked subagents. When includeInactive
// is false, only running subagents are returned.
func (r *SubagentRegistry) Snapshot(includeInactive bool) []SubagentSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SubagentSnapshot, 0, len(r.order))
	for _, id := range r.order {
		s := r.byID[id]
		if s == nil {
			continue
		}
		if !includeInactive && s.Status != SubagentRunning {
			continue
		}
		out = append(out, snapshotFromSession(s))
	}
	return out
}

// RenderTranscript renders the selected subagent's independent ViewModel lines
// using its per-session RenderCache under a write lock so unchanged messages
// are O(1) and concurrent ApplyEvent + RenderTranscript calls are race-free.
func (r *SubagentRegistry) RenderTranscript(id string, t Theme, width int, spin string, rawMode, hideThinking bool) []string {
	if r == nil || id == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.byID[id]
	if !ok || s.VM == nil {
		return nil
	}
	if s.renderCache == nil {
		s.renderCache = NewRenderCache()
	}
	return RenderConversationLinesCached(s.VM, t, width, spin, s.renderCache, rawMode, hideThinking)
}

// matchTaskRows pairs a batch of consecutive main-chat task ToolRows with their
// tracked SubagentSnapshots. It performs exact deterministic CallID matching
// first, falling back to description/order matching only when CallID is absent
// (such as sessions hydrated from older persisted history).
func (r *SubagentRegistry) matchTaskRows(rows []*ToolRow) []*SubagentSnapshot {
	out := make([]*SubagentSnapshot, len(rows))
	if r == nil || len(rows) == 0 {
		return out
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	used := make(map[string]bool, len(rows))

	// Pass 1: exact 1-to-1 match by parent tool CallID.
	for i, row := range rows {
		cid := strings.TrimSpace(row.CallID)
		if cid == "" {
			continue
		}
		for j := len(r.order) - 1; j >= 0; j-- {
			id := r.order[j]
			if used[id] {
				continue
			}
			s := r.byID[id]
			if s != nil && s.CallID != "" && s.CallID == cid {
				snap := snapshotFromSession(s)
				out[i] = &snap
				used[id] = true
				break
			}
		}
	}

	// Pass 2: fallback by description for rows/sessions without CallID correlation.
	for i, row := range rows {
		if out[i] != nil {
			continue
		}
		desc := strings.TrimSpace(row.TaskDesc)
		if desc == "" {
			desc = strings.TrimSpace(row.Summary)
		}
		if desc == "" {
			continue
		}
		for j := len(r.order) - 1; j >= 0; j-- {
			id := r.order[j]
			if used[id] {
				continue
			}
			s := r.byID[id]
			if s == nil || (s.CallID != "" && row.CallID != "") {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(s.Description), desc) {
				snap := snapshotFromSession(s)
				out[i] = &snap
				used[id] = true
				break
			}
		}
	}
	return out
}

func snapshotFromSession(s *SubagentSession) SubagentSnapshot {
	return SubagentSnapshot{
		ID:          s.ID,
		CallID:      s.CallID,
		BatchID:     s.BatchID,
		Label:       s.Label,
		Description: s.Description,
		Prompt:      s.Prompt,
		Model:       s.Model,
		Status:      s.Status,
		StartedAt:   s.StartedAt,
		FinishedAt:  s.FinishedAt,
		ToolCalls:   s.ToolCalls,
		ActiveTool:  s.ActiveTool,
		Tokens:      s.Tokens,
		Summary:     s.Summary,
		ErrText:     s.ErrText,
	}
}

func formatSubagentActiveTool(tool string, args any, root string) string {
	tool = strings.TrimSpace(tool)
	if tool == "" {
		return ""
	}
	var m map[string]any
	if am, ok := args.(map[string]any); ok {
		m = am
	}
	sum := toolSummary(tool, m, args, root)
	if sum == "" {
		return tool
	}
	return truncate(tool+" "+sum, 64)
}

func firstNonEmptySubagentLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			return truncate(ln, 96)
		}
	}
	return ""
}

func formatSubagentDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	secs := int(d.Round(time.Second).Seconds())
	if secs < 1 {
		secs = 1
	}
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%ds", secs/60, secs%60)
}

func formatCompactTokens(n int64) string {
	if n <= 0 {
		return ""
	}
	if n < 1000 {
		return fmt.Sprintf("%d tokens", n)
	}
	if n < 10000 {
		return fmt.Sprintf("%.1fk tokens", float64(n)/1000.0)
	}
	return fmt.Sprintf("%dk tokens", n/1000)
}

// renderAgentsTree renders a batch of consecutive task ToolRows in the main
// chat as a clean grouped inline `agents` tree.
func renderAgentsTree(rows []*ToolRow, reg *SubagentRegistry, mainModel string, t Theme, spinnerFrame string, width int) string {
	if len(rows) == 0 {
		return ""
	}
	if width < 24 {
		width = 24
	}
	matches := reg.matchTaskRows(rows)
	now := time.Now()

	type item struct {
		label      string
		desc       string
		model      string
		status     string
		toolCalls  int
		activeTool string
		dur        time.Duration
		tokens     int64
		summary    string
	}

	items := make([]item, len(rows))
	var runningN, doneN, failedN, cancelledN int
	var totalTokens int64
	var maxDur time.Duration

	for i, row := range rows {
		it := item{
			label: row.TaskAgent,
			desc:  row.TaskDesc,
			model: row.TaskModel,
		}
		if it.desc == "" {
			it.desc = row.Summary
		}
		if it.label == "" || it.label == "task" {
			it.label = "agent"
		}
		switch row.State {
		case ToolRunning, ToolPending:
			it.status = SubagentRunning
		case ToolFailed:
			it.status = SubagentFailed
		default:
			it.status = SubagentDone
		}
		if row.Result != "" {
			it.summary = firstNonEmptySubagentLine(row.Result)
		}
		if snap := matches[i]; snap != nil {
			if snap.Label != "" {
				it.label = snap.Label
			}
			if snap.Description != "" {
				it.desc = snap.Description
			}
			if snap.Model != "" {
				it.model = snap.Model
			}
			if snap.Status != "" {
				it.status = snap.Status
			}
			it.toolCalls = snap.ToolCalls
			it.activeTool = snap.ActiveTool
			it.dur = snap.Duration(now)
			it.tokens = snap.Tokens
			if snap.Summary != "" {
				it.summary = snap.Summary
			}
		}
		switch it.status {
		case SubagentRunning:
			runningN++
		case SubagentFailed:
			failedN++
		case SubagentCancelled:
			cancelledN++
		default:
			doneN++
		}
		totalTokens += it.tokens
		if it.dur > maxDur {
			maxDur = it.dur
		}
		items[i] = it
	}

	spinGlyph := "◌"
	if spinnerFrame != "" && !t.NoColor {
		spinGlyph = spinnerFrame
	}

	var b strings.Builder
	if runningN > 0 {
		// While running header: <spinner> agents  2 of 3 running
		header := t.Accent.Render(spinGlyph) + " " + t.ToolName.Render("agents") + "  " +
			t.Text.Render(fmt.Sprintf("%d of %d running", runningN, len(items)))
		b.WriteString(ansi.Truncate(header, width, "…") + "\n")

		// Compute label column width so descriptions align cleanly.
		labelW := 0
		for _, it := range items {
			if w := ansi.StringWidth(it.label); w > labelW {
				labelW = w
			}
		}
		if labelW > 14 {
			labelW = 14
		}

		for i, it := range items {
			isLast := i == len(items)-1
			branch := " ├ "
			cont := " │  "
			if isLast {
				branch = " └ "
				cont = "    "
			}
			var glyph string
			switch it.status {
			case SubagentRunning:
				glyph = t.Accent.Render(spinGlyph)
			case SubagentFailed:
				glyph = t.Error.Render("✗")
			case SubagentCancelled:
				glyph = t.Warning.Render("⏹")
			default:
				glyph = t.Success.Render("●")
			}
			lbl := ansi.Truncate(it.label, labelW, "…")
			lblPad := strings.Repeat(" ", max(0, labelW-ansi.StringWidth(lbl)))
			line1 := t.Dim.Render(branch) + glyph + " " + t.Accent.Render(lbl) + lblPad
			if it.desc != "" {
				line1 += "  " + t.Text.Render(it.desc)
			}
			if it.model != "" && mainModel != "" && !strings.EqualFold(it.model, mainModel) {
				line1 += "  " + t.Dim.Render("["+it.model+"]")
			}
			b.WriteString(ansi.Truncate(line1, width, "…") + "\n")

			// Detail line beneath each subagent branch.
			var detailParts []string
			switch it.status {
			case SubagentRunning:
				if it.activeTool != "" {
					detailParts = append(detailParts, it.activeTool)
				} else {
					detailParts = append(detailParts, "thinking")
				}
				if it.dur > 0 {
					detailParts = append(detailParts, formatSubagentDuration(it.dur))
				}
			case SubagentDone:
				detailParts = append(detailParts, "done")
				if it.toolCalls > 0 {
					word := "calls"
					if it.toolCalls == 1 {
						word = "call"
					}
					detailParts = append(detailParts, fmt.Sprintf("%d %s", it.toolCalls, word))
				}
				if it.dur > 0 {
					detailParts = append(detailParts, formatSubagentDuration(it.dur))
				}
			case SubagentCancelled:
				detailParts = append(detailParts, "cancelled")
				if it.dur > 0 {
					detailParts = append(detailParts, formatSubagentDuration(it.dur))
				}
			default:
				detailParts = append(detailParts, "failed")
				if it.dur > 0 {
					detailParts = append(detailParts, formatSubagentDuration(it.dur))
				}
			}
			line2 := t.Dim.Render(cont) + t.Dim.Render(" "+strings.Join(detailParts, " · "))
			b.WriteString(ansi.Truncate(line2, width, "…") + "\n")
		}
		return strings.TrimSuffix(b.String(), "\n")
	}

	// Finished header: ● agents  3 done · 34s · 41k tokens · ctrl+g
	headGlyph := t.Success.Render("●")
	if failedN > 0 && doneN == 0 {
		headGlyph = t.Error.Render("✗")
	} else if cancelledN > 0 && doneN == 0 && failedN == 0 {
		headGlyph = t.Warning.Render("⏹")
	}
	var statusParts []string
	if doneN > 0 {
		statusParts = append(statusParts, fmt.Sprintf("%d done", doneN))
	}
	if failedN > 0 {
		statusParts = append(statusParts, fmt.Sprintf("%d failed", failedN))
	}
	if cancelledN > 0 {
		statusParts = append(statusParts, fmt.Sprintf("%d cancelled", cancelledN))
	}
	if len(statusParts) == 0 {
		statusParts = append(statusParts, fmt.Sprintf("%d done", len(items)))
	}
	meta := []string{strings.Join(statusParts, ", ")}
	if maxDur > 0 {
		meta = append(meta, formatSubagentDuration(maxDur))
	}
	if tokStr := formatCompactTokens(totalTokens); tokStr != "" {
		meta = append(meta, tokStr)
	}
	meta = append(meta, "ctrl+g")

	header := headGlyph + " " + t.ToolName.Render("agents") + "  " + t.Dim.Render(strings.Join(meta, " · "))
	b.WriteString(ansi.Truncate(header, width, "…") + "\n")

	for i, it := range items {
		branch := " ├ "
		if i == len(items)-1 {
			branch = " └ "
		}
		text := it.summary
		if text == "" {
			text = it.desc
		}
		if text == "" {
			text = it.status
		}
		if it.model != "" && mainModel != "" && !strings.EqualFold(it.model, mainModel) {
			text += " [" + it.model + "]"
		}
		style := t.Dim
		if it.status == SubagentFailed {
			style = t.Error
		} else if it.status == SubagentCancelled {
			style = t.Warning
		}
		line := t.Dim.Render(branch) + style.Render(text)
		b.WriteString(ansi.Truncate(line, width, "…") + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}
