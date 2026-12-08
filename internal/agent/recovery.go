package agent

import (
	"context"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/compact"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/telemetry"
)

// recoverTurnContext attempts context compaction when the provider rejects a
// round due to context overflow or a per-session model-turn cap. Returns true
// when the round should be retried.
func (a *Agent) recoverTurnContext(ctx context.Context, st *sessionRunState, turnLimit bool, errStatus, retries int, roundStart time.Time) bool {
	opts := st.opts
	ev := st.ev
	httpStatus := 413
	errKind := "context_overflow"
	if turnLimit {
		httpStatus = errStatus
		if httpStatus == 0 {
			httpStatus = 400
		}
		errKind = "session_turn_limit"
	}
	opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
		ModelRef:   opts.Model,
		HTTPStatus: httpStatus,
		ErrorKind:  errKind,
		RetryCount: retries,
		LatencyMs:  time.Since(roundStart).Milliseconds(),
	})
	if turnLimit {
		if st.turnLimitStreak >= 1 {
			msg := "session turn limit exceeded again after compaction; start a new session with /new"
			ev(schema.AgentEvent{Type: "error", Message: msg})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
			return false
		}
		ev(schema.AgentEvent{Type: "notice", Message: "session turn limit reached; compacting context"})
		summ := opts.Hooks.CompactSummarizer
		if summ == nil {
			summ = func(context.Context, string) (string, error) { return "", nil }
		}
		prevSummaryID := st.summaryID
		newSummaryID, cerr := compact.RecoverContext(ctx, compact.Options{
			Store: opts.Store, SessionID: st.sessionID, ContextWindow: st.price.ContextWindow,
			Summarizer: summ, Price: st.price, SummarizeActiveTurn: true,
		})
		if ctx.Err() != nil {
			a.finishAborted(ctx, st.ch, st.sessionID, ev)
			return false
		}
		if cerr != nil {
			ev(schema.AgentEvent{Type: "error", Message: "context recovery failed: " + cerr.Error()})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: cerr.Error()})
			return false
		}
		if newSummaryID == "" || newSummaryID == prevSummaryID {
			msg := "session turn limit exceeded; compaction did not rotate session state"
			ev(schema.AgentEvent{Type: "error", Message: msg})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
			return false
		}
		st.turnLimitStreak++
		ev(schema.AgentEvent{Type: "compact", Message: "session turn limit reached; older turns replaced with a summary"})
		st.reloadHistory() // compaction moved the summary boundary and rotated summary_message_id
		return true
	}
	if st.recoveryLevel == 0 {
		ev(schema.AgentEvent{Type: "notice", Message: "context exhausted; recovering context"})
	}
	if st.recoveryLevel >= compact.RecoveryLevels {
		msg := "context window exhausted again after recovery"
		ev(schema.AgentEvent{Type: "error", Message: msg})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
		return false
	}
	// The first pass keeps the active turn so the retry round still
	// sees its tool results; later passes fold everything because the
	// kept turn was itself too large.
	summ := opts.Hooks.CompactSummarizer
	if summ == nil {
		summ = func(context.Context, string) (string, error) { return "", nil }
	}
	_, cerr := compact.RecoverContext(ctx, compact.Options{
		Store: opts.Store, SessionID: st.sessionID, ContextWindow: st.price.ContextWindow,
		Summarizer: summ, Price: st.price, NoKeepLastUserTurn: st.recoveryLevel > 0,
	})
	if ctx.Err() != nil {
		a.finishAborted(ctx, st.ch, st.sessionID, ev)
		return false
	}
	if cerr != nil {
		ev(schema.AgentEvent{Type: "error", Message: "context recovery failed: " + cerr.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: cerr.Error()})
		return false
	}
	st.recoveryLevel++
	ev(schema.AgentEvent{Type: "compact", Message: "context exhausted; older turns replaced with a summary"})
	st.reloadHistory() // compaction moved the summary boundary and re-appended the kept turn
	return true
}

func (a *Agent) finishAborted(ctx context.Context, ch chan<- schema.AgentEvent, sessionID string, ev func(schema.AgentEvent)) {
	a.opts.Store.RepairTrailingToolCalls(sessionID, time.Now().UnixMilli())
	ev(schema.AgentEvent{Type: "status", Status: schema.PhaseDone})
	ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteAborted, Message: "canceled"})
}

// holdHookContext keeps hook output for the session's next stored user
// message (used when no message is being built, e.g. after the final round).
func (a *Agent) holdHookContext(sessionID string, notes ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.stateLocked(sessionID)
	for _, n := range notes {
		if n != "" {
			st.hookContext = append(st.hookContext, n)
		}
	}
}

// contextParts drains held hook output, appends notes, and returns them as
// one PartContext part (nil when there is nothing to add).
func (a *Agent) contextParts(sessionID string, notes []string) []schema.Part {
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	all := st.hookContext
	st.hookContext = nil
	a.mu.Unlock()
	for _, n := range notes {
		if n != "" {
			all = append(all, n)
		}
	}
	if len(all) == 0 {
		return nil
	}
	return []schema.Part{{ID: newID("part"), Type: schema.PartContext, Text: strings.Join(all, "\n\n")}}
}

// subtreeMarker opens each memory file section rendered by afercontext.Render
// for Source "subtree"; deliveredSubtrees uses it to find files already sent.
const subtreeMarker = "<!-- subtree: "

// touchFile records the subtree memory (AFFER.md/CLAUDE.md between the
// project root and path) for delivery with the session's next tool results.
func (a *Agent) touchFile(sessionID, path string) {
	if path == "" {
		return
	}
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	if st.touchedPaths == nil {
		st.touchedPaths = map[string]bool{}
	}
	st.touchedPaths[path] = true
	a.mu.Unlock()

	if a.opts.Hooks.SubtreeLoader == nil {
		return
	}
	files := a.opts.Hooks.SubtreeLoader(a.opts.ProjectDir, path)
	if len(files) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st = a.stateLocked(sessionID)
	if st.subtrees == nil {
		st.subtrees = map[string]afercontext.MemoryFile{}
	}
	for _, f := range files {
		if key := memoryKey(f.Path); key != "" {
			if _, ok := st.subtrees[key]; !ok {
				st.subtrees[key] = f
			}
		}
	}
}

func (a *Agent) recentFiles(sessionID string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.sessions[sessionID]
	if st == nil || len(st.touchedPaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(st.touchedPaths))
	for p := range st.touchedPaths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// subtreeContext renders the subtree memory discovered since the last call
// that is not already in history or root memory, then clears the pending
// set. history is the request history (messages since the last compaction),
// so memory a compaction dropped is delivered again on the next touch.
func (a *Agent) subtreeContext(sessionID string, history []schema.Message, rootMemory map[string]bool, budget int) string {
	a.mu.Lock()
	st := a.stateLocked(sessionID)
	pending := st.subtrees
	st.subtrees = nil
	a.mu.Unlock()
	if len(pending) == 0 {
		return ""
	}
	delivered := deliveredSubtrees(history)
	var files []afercontext.MemoryFile
	for key, f := range pending {
		if !delivered[key] && !rootMemory[key] && strings.TrimSpace(f.Content) != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return ""
	}
	// Root-most first, then by path: parallel tool calls touch files in any
	// order, but the stored text must not depend on it.
	sort.Slice(files, func(i, j int) bool {
		di, dj := pathDepth(files[i].Path), pathDepth(files[j].Path)
		if di != dj {
			return di < dj
		}
		return files[i].Path < files[j].Path
	})
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Path
		files[i].Source = "subtree"
	}
	a.publish("agent", "loaded subtree memory: "+strings.Join(names, ", "))
	return "[Directory instructions: memory files for directories the tools above touched. Follow them for work in those directories.]\n\n" +
		afercontext.Render(files, budget)
}

// deliveredSubtrees returns the memory keys of subtree files already present
// in history's context parts.
func deliveredSubtrees(history []schema.Message) map[string]bool {
	out := map[string]bool{}
	for _, m := range history {
		if m.Role != schema.RoleUser {
			continue
		}
		for _, p := range m.Parts {
			if p.Type != schema.PartContext || !strings.Contains(p.Text, subtreeMarker) {
				continue
			}
			for _, line := range strings.Split(p.Text, "\n") {
				if rest, ok := strings.CutPrefix(line, subtreeMarker); ok {
					if path, ok := strings.CutSuffix(strings.TrimRight(rest, "\r"), " -->"); ok {
						out[memoryKey(path)] = true
					}
				}
			}
		}
	}
	return out
}

// memoryKey normalizes a memory file path for de-duplication; Windows paths
// are case-insensitive.
func memoryKey(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

func pathDepth(p string) int {
	return strings.Count(filepath.ToSlash(p), "/")
}

// --- per-session round-denied coordination (isolated per sessionRunState) ---

func (st *sessionRunState) setRoundDenied() {
	st.roundDeniedMu.Lock()
	st.roundDenied = true
	st.roundDeniedMu.Unlock()
}

func (st *sessionRunState) roundDeniedLocked() bool {
	st.roundDeniedMu.Lock()
	defer st.roundDeniedMu.Unlock()
	return st.roundDenied
}

func (st *sessionRunState) resetRoundDenied() {
	st.roundDeniedMu.Lock()
	st.roundDenied = false
	st.roundDeniedMu.Unlock()
}
