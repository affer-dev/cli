package tui

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/schema"
)

// ToolRowState is the lifecycle state of one tool call row.
type ToolRowState string

const (
	ToolPending ToolRowState = "pending"
	ToolRunning ToolRowState = "running"
	ToolDone    ToolRowState = "done"
	ToolFailed  ToolRowState = "failed"
)

// ToolRow is the view-model for one tool call: icon + name + short arg
// summary, plus the collapsed result preview.
type ToolRow struct {
	CallID     string
	Tool       string
	Args       string
	Summary    string   // compact header summary, e.g. "src/main.go" or "npm test"
	DiffPath   string   // shortened diff target for the folded inline diff header
	TaskDesc   string   // task tool: short subagent description
	TaskModel  string   // task tool: optional requested provider/model
	TaskAgent  string   // task tool: optional subagent profile/label
	Preview    []string // write tool: capped content lines for the inline +N view
	State      ToolRowState
	Result     string
	FullResult string
	IsError    bool
	Expanded   bool
	owner      *MessageView
}

// ThinkingBlock is a collapsible reasoning block.
type ThinkingBlock struct {
	Text     string
	Expanded bool
	// buf accumulates streamed reasoning deltas so Text stays a cheap
	// zero-copy view of the builder's buffer instead of an O(n²) concat.
	buf strings.Builder
}

// MessageView is a rendered conversation entry.
type MessageView struct {
	ID        string
	Role      schema.Role // "user", "assistant" or "" for status/notice rows
	Text      string      // final/stitched text (assistant accumulates deltas)
	QueuedID  string      // non-empty for temporary queued-prompt notice rows
	Usage     *schema.Usage
	ToolRows  []*ToolRow
	Thinking  *ThinkingBlock
	Interrupt bool // completion was aborted
	// textBuf accumulates streamed text deltas; Text mirrors buf.String()
	// (zero-copy) so each delta is O(delta) rather than O(message).
	textBuf strings.Builder
}

// ViewModel is the pure stitched state of the conversation.
type ViewModel struct {
	rev          uint64
	Messages     []*MessageView // ordered chronologically
	Status       schema.AgentPhase
	StatusDetail string
	Done         bool
	Error        string
	Notice       string
	ExpandedAll  bool // sticky Ctrl+O global expand/collapse state

	// Cost/tokens accumulated across rounds (for /cost, /tokens).
	InputTokens, OutputTokens, CacheTokens int64
	PricingUnknown                         bool
	turnOutputTokens                       int64
	CompleteReason                         schema.CompletionReason

	// openAssistant indexes the in-flight assistant message, -1 if none.
	openAssistant  int
	noticeEmbedded bool
	rows           map[string]*ToolRow
	// shellRows maps a background shell id ("shell_3") to the bash row that
	// started it; pollRows maps a bash_output call id to the row it polls so
	// polls fold into the original bash row instead of adding new rows.
	shellRows map[string]*ToolRow
	pollRows  map[string]*ToolRow
	// Root shortens absolute tool paths in row summaries.
	Root string
	// Subagents tracks live subagent sessions for grouped inline agents tree rendering.
	Subagents *SubagentRegistry
	// MainModel is the active parent model ref (used to hide redundant model tags on subagents).
	MainModel string
}

// NewViewModel returns an empty view model.
func NewViewModel() *ViewModel {
	return &ViewModel{
		openAssistant: -1,
		rows:          map[string]*ToolRow{},
		shellRows:     map[string]*ToolRow{},
		pollRows:      map[string]*ToolRow{},
	}
}

// AddNotice records a notice chronologically in Messages so subsequent
// assistant responses always appear below it at the bottom of the chat.
func (vm *ViewModel) AddNotice(msg string) {
	vm.rev++
	vm.Notice = msg
	if strings.TrimSpace(msg) == "" {
		vm.noticeEmbedded = false
		return
	}
	vm.closeAssistant()
	vm.Messages = append(vm.Messages, &MessageView{Role: "", Text: msg})
	vm.noticeEmbedded = true
}

// AddQueuedNotice records a temporary queued-prompt notice tagged with queuedID
// so it can be removed from Messages once that queued item is sent.
func (vm *ViewModel) AddQueuedNotice(queuedID, msg string) {
	vm.rev++
	vm.Notice = msg
	if strings.TrimSpace(msg) == "" {
		vm.noticeEmbedded = false
		return
	}
	vm.closeAssistant()
	vm.Messages = append(vm.Messages, &MessageView{Role: "", Text: msg, QueuedID: queuedID})
	vm.noticeEmbedded = true
}

func (vm *ViewModel) removeQueuedNotice(queuedID, prompt string) {
	vm.rev++
	removeAt := func(i int) {
		removed := vm.Messages[i]
		vm.Messages = append(vm.Messages[:i], vm.Messages[i+1:]...)
		if vm.openAssistant == i {
			vm.openAssistant = -1
		} else if vm.openAssistant > i {
			vm.openAssistant--
		}
		if vm.Notice == removed.Text {
			vm.Notice = ""
			vm.noticeEmbedded = false
		}
	}
	if queuedID != "" {
		for i, m := range vm.Messages {
			if m.Role == "" && m.QueuedID == queuedID {
				removeAt(i)
				return
			}
		}
	}
	preview := previewLine(prompt, 48)
	for i, m := range vm.Messages {
		if m.Role != "" || m.QueuedID != "" || !strings.HasPrefix(m.Text, "queued prompt ") {
			continue
		}
		if (queuedID != "" && strings.Contains(m.Text, queuedID)) ||
			(preview != "" && strings.HasPrefix(m.Text, "queued prompt "+preview+" (")) {
			removeAt(i)
			return
		}
	}
}

// Stitch converts a slice of agent events into a view model (pure).
func Stitch(events []schema.AgentEvent) *ViewModel {
	vm := NewViewModel()
	for _, ev := range events {
		vm.Apply(ev)
	}
	return vm
}

// Apply folds one agent event into the view model.
func (vm *ViewModel) Apply(ev schema.AgentEvent) {
	vm.rev++
	switch ev.Type {
	case "user_message":
		vm.closeAssistant()
		vm.Error = "" // a new turn clears the previous error banner
		vm.Notice = ""
		vm.StatusDetail = ""
		vm.turnOutputTokens = 0
		vm.noticeEmbedded = false
		vm.Done = false
		// The UI applies its own user_message on submit; skip the
		// agent's duplicate echo of the same text.
		if n := len(vm.Messages); n > 0 && vm.Messages[n-1].Role == schema.RoleUser && vm.Messages[n-1].Text == ev.Text {
			return
		}
		vm.Messages = append(vm.Messages, &MessageView{Role: schema.RoleUser, Text: ev.Text})
	case "text_delta":
		vm.StatusDetail = ""
		if vm.openAssistant >= 0 && vm.openAssistant < len(vm.Messages) {
			if len(vm.Messages[vm.openAssistant].ToolRows) > 0 {
				vm.closeAssistant()
			}
		}
		m := vm.openOrNewAssistant()
		if ev.MessageID != "" && m.ID == "" {
			m.ID = ev.MessageID
		}
		if m.textBuf.Len() == 0 && m.Text != "" {
			m.textBuf.WriteString(m.Text)
		}
		m.textBuf.WriteString(ev.Text)
		m.Text = m.textBuf.String()
	case "reasoning_delta":
		vm.StatusDetail = ""
		if vm.openAssistant >= 0 && vm.openAssistant < len(vm.Messages) {
			cur := vm.Messages[vm.openAssistant]
			if len(cur.ToolRows) > 0 || (cur.Text != "" && ev.MessageID != "" && cur.ID != "" && cur.ID != ev.MessageID) {
				vm.closeAssistant()
			}
		}
		m := vm.openOrNewAssistant()
		if ev.MessageID != "" && m.ID == "" {
			m.ID = ev.MessageID
		}
		if m.Thinking == nil {
			m.Thinking = &ThinkingBlock{Expanded: vm.ExpandedAll}
		}
		if m.Thinking.buf.Len() == 0 && m.Thinking.Text != "" {
			m.Thinking.buf.WriteString(m.Thinking.Text)
		}
		m.Thinking.buf.WriteString(ev.Text)
		m.Thinking.Text = m.Thinking.buf.String()
	case "tool_start":
		vm.StatusDetail = ""
		// Keep consecutive parallel tool calls grouped in one message; only
		// start a new assistant block if the open one already holds text/thinking.
		if vm.openAssistant >= 0 && vm.openAssistant < len(vm.Messages) {
			cur := vm.Messages[vm.openAssistant]
			if cur.Text != "" || (cur.Thinking != nil && cur.Thinking.Text != "") {
				vm.closeAssistant()
			}
		}
		argsMap, _ := ev.Args.(map[string]any)
		if ev.Tool == "bash_output" {
			// Fold background-shell polls into the bash row that spawned the
			// shell; unknown ids still get their own row via the fallback.
			if target, ok := vm.shellRows[argStrAny(argsMap, "shell_id")]; ok {
				vm.pollRows[ev.CallID] = target
				return
			}
		}
		row := &ToolRow{
			CallID:   ev.CallID,
			Tool:     ev.Tool,
			Args:     shortArgs(ev.Args),
			Summary:  toolSummary(ev.Tool, argsMap, ev.Args, vm.Root),
			State:    ToolRunning,
			Expanded: vm.ExpandedAll,
		}
		if ev.Tool == "write" {
			row.Preview = previewLines(argStrAny(argsMap, "content"), 5000)
		}
		if ev.Tool == "bash" && argBoolAny(argsMap, "run_in_background") {
			row.Summary += " · background"
		}
		if ev.Tool == "task" {
			row.TaskDesc = strings.TrimSpace(argStrAny(argsMap, "description"))
			row.TaskModel = strings.TrimSpace(argStrAny(argsMap, "model"))
			row.TaskAgent = strings.TrimSpace(argStrAny(argsMap, "agent"))
			if row.TaskAgent == "" {
				row.TaskAgent = strings.TrimSpace(argStrAny(argsMap, "subagent_type"))
			}
		}
		vm.rows[ev.CallID] = row
		m := vm.openOrNewAssistant()
		if ev.MessageID != "" && m.ID == "" {
			m.ID = ev.MessageID
		}
		row.owner = m
		m.ToolRows = append(m.ToolRows, row)
	case "tool_result":
		if target, ok := vm.pollRows[ev.CallID]; ok {
			delete(vm.pollRows, ev.CallID)
			vm.applyPollResult(target, ev)
			return
		}
		row, ok := vm.rows[ev.CallID]
		if !ok {
			// Result without a start (e.g. replayed history): synthesize.
			row = &ToolRow{CallID: ev.CallID, Tool: ev.Tool, State: ToolPending, Expanded: vm.ExpandedAll}
			vm.rows[ev.CallID] = row
			m := vm.openOrNewAssistant()
			row.owner = m
			m.ToolRows = append(m.ToolRows, row)
		}
		row.Result = previewLine(ev.Output, 120)
		row.FullResult = ev.Output
		row.IsError = ev.IsError
		if ev.IsError {
			row.State = ToolFailed
		} else {
			row.State = ToolDone
		}
		if !ev.IsError {
			if id := bgShellID(ev.Output); id != "" {
				vm.shellRows[id] = row
			}
			if p := diffTargetPath(ev.Output); p != "" {
				row.DiffPath = shortenPath(p, vm.Root)
			}
		}
	case "round_end":
		if ev.Usage != nil {
			vm.PricingUnknown = vm.PricingUnknown || ev.Usage.PricingUnknown
			m := vm.assistantByID(ev.MessageID)
			if m != nil {
				m.Usage = ev.Usage
			}
			vm.InputTokens += int64(ev.Usage.Input)
			vm.OutputTokens += int64(ev.Usage.Output)
			vm.turnOutputTokens += int64(ev.Usage.Output)
			vm.CacheTokens += int64(ev.Usage.CacheRead)
		}
		vm.closeAssistant()
	case "status":
		vm.Status = ev.Status
		vm.StatusDetail = ev.Message
		if ev.Status == schema.PhaseDone {
			vm.Done = true
			vm.StatusDetail = ""
		}
	case "notice":
		vm.AddNotice(ev.Message)
	case "queued_sent":
		vm.removeQueuedNotice(ev.MessageID, ev.Text)
	case "error":
		vm.StatusDetail = ""
		vm.Error = ev.Message
	case "compact":
		vm.AddNotice(ev.Message)
	case "complete":
		vm.Done = true
		vm.Status = schema.PhaseDone // clear the stale running/thinking status
		vm.StatusDetail = ""
		vm.CompleteReason = ev.Reason
		if ev.Reason == schema.CompleteAborted {
			if m := vm.openOrNewAssistant(); m != nil {
				m.Interrupt = true
			}
		}
		if ev.Message != "" && ev.Reason != schema.CompleteDone {
			vm.Error = ev.Message
		}
		vm.closeAssistant()
	}
}

func (vm *ViewModel) assistantByID(id string) *MessageView {
	if id != "" {
		for i := len(vm.Messages) - 1; i >= 0; i-- {
			if vm.Messages[i].Role == schema.RoleAssistant && vm.Messages[i].ID == id {
				return vm.Messages[i]
			}
		}
	}
	if vm.openAssistant >= 0 && vm.openAssistant < len(vm.Messages) {
		if m := vm.Messages[vm.openAssistant]; m.Role == schema.RoleAssistant {
			return m
		}
	}
	for i := len(vm.Messages) - 1; i >= 0; i-- {
		if vm.Messages[i].Role == schema.RoleAssistant {
			return vm.Messages[i]
		}
	}
	return nil
}

func (vm *ViewModel) openOrNewAssistant() *MessageView {
	// Only reuse the open assistant message if it is still the latest entry
	// in Messages; if a notice or other entry was appended after it, start a
	// fresh assistant entry at the bottom of the chat.
	if vm.openAssistant >= 0 && vm.openAssistant == len(vm.Messages)-1 {
		return vm.Messages[vm.openAssistant]
	}
	m := &MessageView{Role: schema.RoleAssistant}
	vm.Messages = append(vm.Messages, m)
	vm.openAssistant = len(vm.Messages) - 1
	return m
}

func (vm *ViewModel) closeAssistant() {
	if vm.openAssistant >= 0 {
		// Re-order tool rows into the message they belong to (already
		// appended there); just close the streaming window.
		vm.openAssistant = -1
	}
}

// LatestUserPrompt returns the last user message text ("" if none).
func (vm *ViewModel) LatestUserPrompt() string {
	for i := len(vm.Messages) - 1; i >= 0; i-- {
		if vm.Messages[i].Role == schema.RoleUser {
			return vm.Messages[i].Text
		}
	}
	return ""
}

// LatestAssistantText returns the final text of the last assistant
// message ("" if none) — used to collect subagent output.
func (vm *ViewModel) LatestAssistantText() string {
	for i := len(vm.Messages) - 1; i >= 0; i-- {
		if vm.Messages[i].Role == schema.RoleAssistant {
			return vm.Messages[i].Text
		}
	}
	return ""
}

// shortArgs renders a compact one-line summary of tool arguments.
func shortArgs(args any) string {
	if args == nil {
		return ""
	}
	m, ok := args.(map[string]any)
	if !ok {
		b, err := json.Marshal(args)
		if err != nil {
			return ""
		}
		return truncate(string(b), 60)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		v := m[k]
		switch tv := v.(type) {
		case string:
			s := strings.ReplaceAll(tv, "\n", "\\n")
			parts = append(parts, k+"="+truncate(s, 40))
		default:
			b, err := json.Marshal(v)
			if err != nil {
				continue
			}
			parts = append(parts, k+"="+truncate(string(b), 40))
		}
	}
	return truncate(strings.Join(parts, " "), 80)
}

func previewLine(s string, max int) string {
	s = strings.ReplaceAll(s, "\r", "")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	return truncate(strings.TrimSpace(s), max)
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

// applyPollResult folds a bash_output result into the bash row that owns the
// shell: the preview line shows the latest "shell_N: status" header and the
// new output accumulates (capped) in FullResult for the expanded view.
func (vm *ViewModel) applyPollResult(row *ToolRow, ev schema.AgentEvent) {
	row.Result = previewLine(ev.Output, 120)
	if ev.IsError {
		return
	}
	const maxPollBytes = 256 * 1024
	combined := ev.Output
	if row.FullResult != "" {
		combined = row.FullResult + "\n── poll ──\n" + ev.Output
	}
	if len(combined) > maxPollBytes {
		start := len(combined) - maxPollBytes
		for start < len(combined) && !utf8.RuneStart(combined[start]) {
			start++
		}
		combined = combined[start:]
	}
	row.FullResult = combined
	// Reflect the shell's liveness on the row glyph: "shell_N: running" keeps
	// the spinner alive, "exited" settles it back to done.
	if first := strings.TrimSpace(firstLine(ev.Output)); strings.HasSuffix(first, ": running") {
		row.State = ToolRunning
	} else if strings.Contains(first, ": exited") {
		row.State = ToolDone
	}
}

// bgShellID extracts the shell id from a successful background bash result
// ("started in background as shell_3 (use bash_output to poll)").
func bgShellID(output string) string {
	const marker = "started in background as "
	i := strings.Index(output, marker)
	if i < 0 {
		return ""
	}
	rest := output[i+len(marker):]
	if j := strings.IndexAny(rest, " \t\n("); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

// diffTargetPath extracts the "+++ b/<path>" target from a unified diff so
// the folded inline view can name the file without parsing ANSI output.
func diffTargetPath(output string) string {
	for _, ln := range strings.Split(output, "\n") {
		if strings.HasPrefix(ln, "+++ ") {
			p := strings.TrimSpace(strings.TrimPrefix(ln, "+++ "))
			p = strings.TrimPrefix(p, "b/")
			p = strings.Trim(p, `"`)
			if p != "" && p != "/dev/null" {
				return p
			}
		}
	}
	return ""
}

// argStrAny reads a string arg tolerating the common alias spellings.
func argStrAny(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return ""
}

func argBoolAny(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := m[k].(bool); ok {
			return b
		}
	}
	return false
}

func argNumAny(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return v, true
		case int:
			return float64(v), true
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

// toolSummary builds the compact one-line arg summary shown next to the tool
// name: a path for file tools, the command for bash, the pattern for search
// tools. Falls back to the raw key=value summary for unknown tools.
func toolSummary(tool string, args map[string]any, raw any, root string) string {
	if args == nil {
		return shortArgs(raw)
	}
	str := func(keys ...string) string { return argStrAny(args, keys...) }
	oneLine := func(s string, max int) string {
		s = strings.Join(strings.Fields(s), " ")
		return truncate(s, max)
	}
	switch tool {
	case "read":
		p := shortenPath(str("path"), root)
		off, hasOff := argNumAny(args, "offset")
		lim, hasLim := argNumAny(args, "limit")
		if p == "" {
			return ""
		}
		start := int(off)
		if !hasOff || start < 1 {
			start = 1
		}
		end := start - 1 + 2000
		if hasLim && lim >= 1 && lim <= 2000 {
			end = start - 1 + int(lim)
		}
		if hasOff && off > 1 || hasLim && lim < 2000 {
			return p + " " + strconv.Itoa(start) + "-" + strconv.Itoa(end)
		}
		return p
	case "write", "edit":
		return shortenPath(str("path"), root)
	case "patch":
		var paths []string
		for _, ln := range strings.Split(str("patch_text", "patch"), "\n") {
			ln = strings.TrimSpace(ln)
			for _, pre := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: "} {
				if strings.HasPrefix(ln, pre) {
					paths = append(paths, shortenPath(strings.TrimSpace(strings.TrimPrefix(ln, pre)), root))
				}
			}
			if strings.HasPrefix(ln, "*** Move to: ") {
				paths = append(paths, shortenPath(strings.TrimSpace(strings.TrimPrefix(ln, "*** Move to: ")), root))
			}
		}
		if len(paths) == 0 {
			return ""
		}
		return truncate(strings.Join(paths, ", "), 80)
	case "bash":
		cmd := oneLine(str("command"), 80)
		if cmd == "" {
			cmd = oneLine(str("description"), 60)
		}
		return cmd
	case "bash_output", "kill_shell":
		return str("shell_id")
	case "glob":
		pat := str("pattern")
		if p := shortenPath(str("path"), root); p != "" {
			return truncate(pat+" in "+p, 80)
		}
		return pat
	case "grep":
		pat := str("pattern")
		if p := shortenPath(str("path"), root); p != "" {
			return truncate(pat+" in "+p, 80)
		}
		return pat
	case "ls":
		return shortenPath(str("path"), root)
	case "fetch":
		return str("url")
	case "web_search":
		return str("query")
	case "task":
		return oneLine(str("description", "prompt", "task"), 60)
	case "skill":
		return str("name", "skill")
	}
	return shortArgs(raw)
}

func hasWinDrivePrefix(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

// shortenPath makes an absolute tool path relative to the project root when
// possible, strips quotes, and truncates overlong results.
func shortenPath(p, root string) string {
	p = strings.Trim(strings.TrimSpace(p), `"`)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, `\`, "/")
	if root != "" {
		r := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(root), `\`, "/"), "/")
		if r != "" {
			caseFold := runtime.GOOS == "windows" || (hasWinDrivePrefix(p) && hasWinDrivePrefix(r))
			prefix := r + "/"
			if caseFold {
				if len(p) >= len(prefix) && strings.EqualFold(p[:len(prefix)], prefix) {
					p = p[len(prefix):]
				} else if strings.EqualFold(p, r) {
					p = "."
				}
			} else {
				if strings.HasPrefix(p, prefix) {
					p = p[len(prefix):]
				} else if p == r {
					p = "."
				}
			}
		}
	}
	return truncate(p, 80)
}

// previewLines splits s into at most max lines for the folded write view.
func previewLines(s string, max int) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if len(lines) > max {
		lines = lines[:max]
	}
	return lines
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// humanTokens renders a token count compactly: 0-999 verbatim, then 1k, 1.2k,
// 12.5k, and 1.1M with at most one decimal so meter widths stay stable.
func humanTokens(n int64) string {
	if n < 1_000 {
		return fmt.Sprintf("%d", n)
	}
	val, suffix := float64(n)/1e3, "k"
	if n >= 1_000_000 {
		val, suffix = float64(n)/1e6, "M"
	}
	s := fmt.Sprintf("%.1f", val)
	if strings.HasSuffix(s, ".0") {
		s = strings.TrimSuffix(s, ".0")
	}
	return s + suffix
}
