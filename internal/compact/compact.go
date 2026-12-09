// Package compact implements session compaction: summarizer windowing,
// /compact, auto-compact (80% threshold) and the deterministic
// truncation fallback.
package compact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/google/uuid"
)

// AUTO_COMPACT_THRESHOLD is the fraction of the context window at which
// auto-compact triggers.
const AUTO_COMPACT_THRESHOLD = 0.80

// RecoveryLevels bounds how many escalating compactions the agent attempts
// before giving up on a turn whose prompt does not fit the context window.
const RecoveryLevels = 2

// SummaryMarker prefixes the stored compaction summary message.
const SummaryMarker = "[Conversation Summary]"

const (
	charsPerToken    = 4
	minWindowChars   = 16000
	perMessageCutoff = 8000 // head + tail chars kept per message
	// shrinkingRetries halves the transcript again when the summarizer
	// request itself overflows the model context window.
	shrinkingRetries = 2
	// shrinkMinChars stops the fold before the digest loses the recent turns.
	shrinkMinChars = 4000
)

// Summarizer condenses a transcript into a short summary. It is
// typically backed by an LLM call made by the caller.
type Summarizer func(ctx context.Context, transcript string) (string, error)

// EstimateTokens approximates token count at 4 chars/token.
func EstimateTokens(s string) int64 {
	if s == "" {
		return 0
	}
	return int64((len(s) + charsPerToken - 1) / charsPerToken)
}

// Window is the result of BuildSummarizerWindow.
type Window struct {
	Transcript   string
	Kept         []schema.Message
	Dropped      []schema.Message
	DroppedCount int
}

// messageChars renders one message as flat text, capping each message at
// perMessageCutoff head + perMessageCutoff tail characters.
func messageChars(msg schema.Message) string {
	var parts []string
	for _, p := range msg.Parts {
		switch p.Type {
		case schema.PartText, schema.PartContext:
			parts = append(parts, p.Text)
		case schema.PartReasoning:
			// reasoning is never replayed; skip
		case schema.PartToolCall:
			args := p.Args
			if args == nil && p.InvalidArgs != "" {
				args = p.InvalidArgs
			}
			b, _ := json.Marshal(args)
			parts = append(parts, fmt.Sprintf("[tool_call %s(%s)]", p.Tool, string(b)))
		case schema.PartToolResult:
			parts = append(parts, fmt.Sprintf("[tool_result %s]: %s", p.CallID, p.Output))
		case schema.PartAttachment:
			parts = append(parts, fmt.Sprintf("[attachment %s] %s", p.Path, p.Text))
		}
	}
	text := string(msg.Role) + ": " + strings.Join(parts, "\n")
	if len(text) <= perMessageCutoff*2 {
		return text
	}
	return utf8Prefix(text, perMessageCutoff) + "\n[... truncated ...]\n" + utf8Suffix(text, perMessageCutoff)
}

func utf8Prefix(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func utf8Suffix(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// isSummary reports whether the message is a prior compaction summary.
func isSummary(msg schema.Message) bool {
	return msg.Role == schema.RoleAssistant && strings.HasPrefix(textOf(msg), SummaryMarker)
}

func textOf(msg schema.Message) string {
	var texts []string
	for _, p := range msg.Parts {
		if p.Type == schema.PartText {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// summarizerWindowMaxChars converts 50% of a token context window into a
// character budget at charsPerToken, clamped to at least minWindowChars and
// guarded against integer overflow.
func summarizerWindowMaxChars(contextWindow int) int {
	if contextWindow <= 0 {
		return minWindowChars
	}
	const maxSafeTokens = math.MaxInt / charsPerToken
	var maxChars int
	if contextWindow > maxSafeTokens {
		if contextWindow/2 > maxSafeTokens {
			maxChars = math.MaxInt
		} else {
			maxChars = (contextWindow / 2) * charsPerToken
		}
	} else {
		maxChars = (contextWindow * charsPerToken) / 2
	}
	if maxChars < minWindowChars {
		maxChars = minWindowChars
	}
	return maxChars
}

// BuildSummarizerWindow renders the transcript, capping the input at 50%
// of the token context window converted to characters at charsPerToken
// (min 16000 chars) with an 8000-char head+tail cap per message. Prior
// [Conversation Summary] messages are always retained. When earlier
// messages are dropped the transcript is prepended with an honest
// omission notice.
func BuildSummarizerWindow(msgs []schema.Message, contextWindow int) Window {
	return buildSummarizerWindowWithin(msgs, summarizerWindowMaxChars(contextWindow))
}

// buildSummarizerWindowWithin honors an explicit byte budget, including on
// windows smaller than the default minimum and on a single large message.
func buildSummarizerWindowWithin(msgs []schema.Message, maxChars int) Window {
	if maxChars < 1 {
		maxChars = 1
	}

	// Walk backwards, keeping as many recent messages as fit. Prior
	// summaries are always retained regardless of budget.
	used := 0
	cutoff := len(msgs)
	hasNonSummaryKept := false
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if isSummary(msg) {
			used += len(messageChars(msg))
			continue
		}
		c := len(messageChars(msg))
		if used+c > maxChars && hasNonSummaryKept {
			break
		}
		used += c
		cutoff = i
		hasNonSummaryKept = true
	}

	var kept []schema.Message
	var dropped []schema.Message
	for i := 0; i < cutoff; i++ {
		if isSummary(msgs[i]) {
			kept = append(kept, msgs[i])
		} else {
			dropped = append(dropped, msgs[i])
		}
	}
	kept = append(kept, msgs[cutoff:]...)

	var b strings.Builder
	if len(dropped) > 0 {
		fmt.Fprintf(&b, "[Omitted context notice] %d earlier message(s) were dropped before this summary window. "+
			"They are NOT included below; the digest may be incomplete.\n\n", len(dropped))
	}
	for i, msg := range kept {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(messageChars(msg))
	}
	w := Window{Transcript: b.String(), Kept: kept, Dropped: dropped, DroppedCount: len(dropped)}
	if len(kept) == 0 {
		w.Transcript = "(no messages)"
	}
	w.Transcript = boundTranscript(w.Transcript, maxChars)
	return w
}

// boundTranscript keeps the prior summary at the front and the latest context
// at the end when whole messages alone cannot satisfy the budget.
func boundTranscript(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	const marker = "\n[... truncated ...]\n"
	if maxBytes <= len(marker) {
		return utf8Prefix(text, maxBytes)
	}
	remaining := maxBytes - len(marker)
	return utf8Prefix(text, (remaining+1)/2) + marker + utf8Suffix(text, remaining/2)
}

// TruncateSessionContext builds a deterministic digest of the dropped
// messages: dropped user prompts, tool call counts, touched files and a
// flattened rendering of the most recent kept turns.
func TruncateSessionContext(dropped, recent []schema.Message) string {
	var b strings.Builder
	b.WriteString("Context was truncated. Digest of dropped messages:\n")

	var prompts []string
	toolCounts := map[string]int{}
	touchedFiles := map[string]bool{}
	for _, msg := range dropped {
		for _, p := range msg.Parts {
			switch p.Type {
			case schema.PartText:
				if msg.Role == schema.RoleUser && strings.TrimSpace(p.Text) != "" {
					t := p.Text
					if len(t) > 200 {
						t = utf8Prefix(t, 200) + "..."
					}
					prompts = append(prompts, t)
				}
			case schema.PartToolCall:
				toolCounts[p.Tool]++
				collectPaths(p.Args, touchedFiles)
			}
		}
	}

	if len(prompts) > 0 {
		b.WriteString("\nDropped user prompts:\n")
		if len(prompts) > 20 {
			prompts = prompts[len(prompts)-20:]
		}
		for _, p := range prompts {
			b.WriteString("- " + strings.ReplaceAll(p, "\n", " ") + "\n")
		}
	}
	if len(toolCounts) > 0 {
		b.WriteString("\nTool calls in dropped messages:\n")
		names := make([]string, 0, len(toolCounts))
		for n := range toolCounts {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(&b, "- %s: %d call(s)\n", n, toolCounts[n])
		}
	}
	if len(touchedFiles) > 0 {
		b.WriteString("\nFiles touched:\n")
		paths := make([]string, 0, len(touchedFiles))
		for p := range touchedFiles {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			b.WriteString("- " + p + "\n")
		}
	}
	if len(recent) > 0 {
		b.WriteString("\nMost recent turns:\n")
		for _, msg := range recent {
			if len(msg.Parts) == 0 {
				continue
			}
			b.WriteString(messageChars(msg) + "\n")
		}
	}
	return b.String()
}

func collectPaths(args any, into map[string]bool) {
	m, ok := args.(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"path", "file_path", "filePath"} {
		if v, ok := m[k].(string); ok && v != "" {
			into[v] = true
		}
	}
	if v, ok := m["patch"].(string); ok && v != "" {
		for _, line := range strings.Split(v, "\n") {
			for _, pfx := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "} {
				if strings.HasPrefix(line, pfx) {
					if fp := strings.TrimSpace(strings.TrimPrefix(line, pfx)); fp != "" {
						into[fp] = true
					}
				}
			}
		}
	}
	if v, ok := m["command"].(string); ok {
		_ = v // commands are not scanned for paths
	}
}

// Options configure Compact / RecoverContext.
type Options struct {
	Store           *store.Store
	SessionID       string
	ContextWindow   int
	Summarizer      Summarizer
	SummarizerUsage *schema.Usage // optional token usage of the summarizer LLM call
	Price           schema.ModelPrice
	// NoKeepLastUserTurn folds the whole thread instead of holding the active
	// turn back, so the next round sends only the summary and new prompt.
	NoKeepLastUserTurn bool
	// SummarizeActiveTurn includes the active tool exchange in the summary,
	// then re-appends only its user request to reset history-based turn counts.
	SummarizeActiveTurn bool
	// ActiveGoal optionally carries the session's active /goal objective so
	// compaction preserves it even if no user turn has re-injected it yet.
	ActiveGoal string
}

// Compact summarizes the session history, stores the summary as an
// assistant message starting with [Conversation Summary], updates
// summary_message_id, records summarizer usage with updateLastInput=false
// and sets last_input_tokens to the summary token estimate.
// Returns the summary message ID.
func Compact(ctx context.Context, opts Options) (string, error) {
	msgs, err := opts.Store.History(opts.SessionID, true)
	if err != nil {
		return "", err
	}
	return compactMessages(ctx, opts, msgs)
}

// isUserTurn reports whether m carries user input. A user-role message that
// holds only tool results, attachments returned by tools, and/or host context
// (PartContext: runtime snapshot, hook output, subtree memory) is not a turn.
func isUserTurn(m schema.Message) bool {
	if m.Role != schema.RoleUser {
		return false
	}
	hasResult, hasAttachment := false, false
	for _, p := range m.Parts {
		switch p.Type {
		case schema.PartText:
			if strings.TrimSpace(p.Text) != "" {
				return true
			}
		case schema.PartToolResult:
			hasResult = true
		case schema.PartAttachment:
			hasAttachment = true
		}
	}
	return hasAttachment && !hasResult
}

// RecoverContext compacts everything except the last user turn
// (keepLastUserTurn=true), skipping messages that hold only tool results or
// host context. After compaction those trailing messages are re-appended so
// the next provider round still sees the full active turn.
func RecoverContext(ctx context.Context, opts Options) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	msgs, err := opts.Store.History(opts.SessionID, true)
	if err != nil {
		return "", err
	}
	if opts.NoKeepLastUserTurn {
		return compactMessages(ctx, opts, msgs)
	}
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if isUserTurn(msgs[i]) {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == schema.RoleUser {
				lastUser = i
				break
			}
		}
	}
	if lastUser < 0 {
		return compactMessages(ctx, opts, msgs)
	}
	toSummarize, trailing := msgs[:lastUser], msgs[lastUser:]
	if opts.SummarizeActiveTurn {
		toSummarize, trailing = msgs, msgs[lastUser:lastUser+1]
	}
	id, err := compactMessages(ctx, opts, toSummarize)
	if err != nil {
		return "", err
	}
	// Re-append the trailing turn (fresh IDs) so the retry round has valid pairs.
	now := time.Now().UnixMilli()
	for _, src := range trailing {
		parts := make([]schema.Part, len(src.Parts))
		for i, p := range src.Parts {
			p.ID = newID("part")
			parts[i] = p
		}
		msg := &schema.Message{ID: newID("msg"), SessionID: opts.SessionID, Role: src.Role, TimeCreated: now, Parts: parts}
		if err := opts.Store.AppendMessage(msg); err != nil {
			return id, err
		}
	}
	return id, nil
}

// summarizeWithRetry asks the summarizer to condense the transcript. When the
// summarizer request itself no longer fits the model context window (a long
// session compacted late), the transcript is folded again at half width so
// compaction still yields a summary instead of falling back immediately.
func summarizeWithRetry(ctx context.Context, opts Options, msgs []schema.Message, w Window) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	summary, err := opts.Summarizer(ctx, w.Transcript)
	for i := 0; err != nil && i < shrinkingRetries; i++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !ai.IsContextOverflow(err.Error()) {
			break
		}
		chars := len(w.Transcript) / 2
		if chars < shrinkMinChars {
			break
		}
		w = buildSummarizerWindowWithin(msgs, chars)
		summary, err = opts.Summarizer(ctx, w.Transcript)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return summary, err
}

func compactMessages(ctx context.Context, opts Options, msgs []schema.Message) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if opts.Summarizer == nil {
		return "", fmt.Errorf("compact: no summarizer configured")
	}
	stateBlock := FormatWorkingState(extractWorkingState(opts, msgs))
	w := BuildSummarizerWindow(msgs, opts.ContextWindow)
	if stateBlock != "" {
		maxChars := summarizerWindowMaxChars(opts.ContextWindow)
		w.Transcript = boundTranscript(stateBlock+"\n\n"+w.Transcript, maxChars)
	}

	summary, err := summarizeWithRetry(ctx, opts, msgs, w)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	if err != nil || strings.TrimSpace(summary) == "" {
		summary = TruncateSessionContext(w.Dropped, w.Kept)
	}
	summary = stripPreservedState(strings.TrimSpace(summary))
	if summary == "" {
		summary = "(empty session)"
	}
	if stateBlock != "" {
		summary = summary + "\n\n" + stateBlock
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	now := time.Now().UnixMilli()
	msg := &schema.Message{
		ID:          newID("msg"),
		SessionID:   opts.SessionID,
		Role:        schema.RoleAssistant,
		TimeCreated: now,
		Parts:       []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: SummaryMarker + "\n" + summary}},
	}
	if err := opts.Store.AppendMessage(msg); err != nil {
		return "", err
	}
	// Update only summary_message_id so model, todos, and finished_at remain untouched.
	if err := opts.Store.SetSessionSummary(opts.SessionID, msg.ID); err != nil {
		return msg.ID, err
	}
	if opts.SummarizerUsage != nil {
		u := *opts.SummarizerUsage
		u.PricingUnknown = u.PricingUnknown || opts.Price.PricingUnknown
		u.Cost = u.ComputeCost(opts.Price)
		opts.Store.AddUsageRecord(opts.SessionID, u, false)
	}
	opts.Store.SetLastInputTokens(opts.SessionID, EstimateTokens(summary))
	return msg.ID, nil
}

func newID(prefix string) string {
	return prefix + "_" + uuid.NewString()
}
