package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
	"github.com/affer-dev/affer/internal/telemetry"
	"github.com/affer-dev/affer/internal/tools"
)

// maxHookContextBytes bounds the hook output one dispatch adds to the
// conversation.
const maxHookContextBytes = 8000

type execResult struct {
	attachments      []schema.AttachmentData
	hookNotes        []string
	callID           string
	tool             string
	canonicalArgs    string
	output           string
	isError          bool
	denied           bool
	finishPermDenied bool
	failClass        string
	failSig          string
	verifyGen        uint64
	verifyHashes     map[string][32]byte
}

var parallelReadTools = map[string]bool{"read": true, "glob": true, "grep": true, "ls": true, "repomap": true}

func (a *Agent) runToolRound(ctx context.Context, st *sessionRunState, calls []schema.ToolCallData, msgs []schema.Message) bool {
	opts := st.opts
	store := opts.Store
	ev := st.ev
	sessionID := st.sessionID

	ev(schema.AgentEvent{Type: "status", Status: schema.PhaseTool})

	allInvalid := len(calls) > 0
	for _, c := range calls {
		if c.InvalidArgs == "" {
			allInvalid = false
			break
		}
	}

	results := a.executeCalls(ctx, st, calls)
	outDir := tools.DefaultOutputDir()
	if strings.TrimSpace(opts.DataDir) != "" {
		outDir = filepath.Join(opts.DataDir, "tool-output")
	}
	enforceRoundToolBudget(results, st.price.ContextWindow, outDir)

	// Feed results back as a user message. Attachments (e.g. images
	// returned by read) go after every tool_result: Anthropic rejects a
	// user turn whose tool_result blocks are not all at the start.
	var rparts, attachParts []schema.Part
	var hookNotes []string
	allDenied := len(results) > 0
	hasActionTool := false
	for i, r := range results {
		if isFileMutatingTool(r.tool) || isVerificationShellTool(r.tool) {
			hasActionTool = true
		}
		st.turnToolCalls++
		if !r.isError {
			if isFileMutatingTool(r.tool) && i < len(calls) {
				if argsMap, ok := calls[i].Args.(map[string]any); ok {
					edited, deleted := mutatedPathsFromToolArgs(r.tool, argsMap, opts.ProjectDir)
					for _, p := range deleted {
						st.removeEditedFile(p)
					}
					for _, p := range edited {
						st.recordEditedFile(p)
					}
				}
			} else if isVerificationShellTool(r.tool) {
				if !st.markVerifiedIfFresh(opts.ProjectDir, r.verifyGen, r.verifyHashes) {
					r.output = strings.TrimRight(r.output, "\n") + "\n[stale verification]: edited files changed while this command was running; re-run verification against the current files."
					results[i].output = r.output
				}
			}
		}
		if r.isError {
			st.turnToolErrors++
			if r.failClass != "" {
				opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
					FailureClass:   r.failClass,
					ModelRef:       opts.Model,
					Tool:           r.tool,
					HarnessVersion: st.harnessVersion,
					PermissionMode: st.permModeStr,
					Signature:      r.failSig,
				})
				if r.failClass == "tool_error" && r.tool != "" {
					if r.tool == st.lastErrTool {
						st.errToolStreak++
					} else {
						st.lastErrTool = r.tool
						st.errToolStreak = 1
					}
					if st.errToolStreak == 3 {
						opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
							FailureClass:   "tool_loop",
							ModelRef:       opts.Model,
							Tool:           r.tool,
							HarnessVersion: st.harnessVersion,
							PermissionMode: st.permModeStr,
							Signature:      "consecutive_tool_errors:" + strings.ToLower(r.tool),
						})
					}
				}
			}
		} else if r.tool != "" && r.tool == st.lastErrTool {
			st.lastErrTool = ""
			st.errToolStreak = 0
		}
		modelOutput := annotateToolFailure(st, r)
		rparts = append(rparts, schema.Part{ID: newID("part"), Type: schema.PartToolResult, CallID: r.callID, Tool: r.tool, Output: modelOutput, IsError: r.isError})
		for _, image := range r.attachments {
			attachParts = append(attachParts, schema.Part{ID: newID("part"), Type: schema.PartAttachment, Path: image.Path, Mime: image.Mime, Text: image.Text})
		}
		hookNotes = append(hookNotes, r.hookNotes...)
		if !r.denied {
			allDenied = false
		}
	}
	// Host context follows the results in the same stored message, in a
	// fixed position: hook output in call order, then subtree memory
	// first seen this round. Nothing is added to earlier messages or to
	// the system prompt, so the cached prefix stays valid.
	rparts = append(rparts, attachParts...)
	rparts = append(rparts, a.contextParts(sessionID, hookNotes)...)
	if sub := a.subtreeContext(sessionID, msgs, st.rootMemory, st.memBudget); sub != "" {
		rparts = append(rparts, schema.Part{ID: newID("part"), Type: schema.PartContext, Text: sub})
	}
	if len(results) == 0 {
		allDenied = false
	} else if hasActionTool {
		st.readOnlyStreak = 0
		st.scopeGuardFired = false
	} else {
		st.readOnlyStreak++
	}
	resMsg := &schema.Message{ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(), Parts: rparts}
	if err := store.AppendMessage(resMsg); err != nil {
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return false
	}
	st.histMsgs = append(st.histMsgs, *resMsg)
	st.histCount++

	if allInvalid {
		st.invalidRounds++
		if st.invalidRounds >= 3 {
			msg := "aborting: 3 consecutive rounds contained only invalid tool arguments"
			ev(schema.AgentEvent{Type: "error", Message: msg})
			ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
			return false
		}
	} else {
		st.invalidRounds = 0
	}

	if allDenied {
		st.turnStatus = "aborted"
		st.finalReason = string(schema.CompletePermissionDenied)
		store.SetSessionFinishedAt(sessionID, time.Now().UnixMilli())
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompletePermissionDenied, Message: "all tool calls in the round were denied"})
		return false
	}
	return true
}

// hookDispatch runs the hooks configured for ev. Output a hook provides for
// the model is in the returned decision; callers store it with the message
// they are building (see hookNote) rather than as a message of its own.
func hookDispatch(ctx context.Context, a *Agent, ev hooks.Event, payload hooks.Payload) *hooks.Decision {
	if len(a.opts.ShellHooks) == 0 {
		return nil
	}
	return hooks.Dispatch(ctx, a.opts.ShellHooks, ev, payload, a.opts.ProjectDir)
}

// hookNote formats hook output for the model, bounded to
// maxHookContextBytes. kind is "output" or "feedback"; tool may be empty.
func hookNote(ev hooks.Event, tool, kind, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if n := len(text); n > maxHookContextBytes {
		cut := maxHookContextBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + fmt.Sprintf("\n[hook %s truncated: first %d of %d bytes shown]", kind, cut, n)
	}
	label := string(ev)
	if tool != "" {
		label += " " + tool
	}
	return "[Hook " + kind + ": " + label + "]\n" + text
}

func skillSourceRank(source string) int {
	switch source {
	case "project":
		return 3
	case "user":
		return 2
	case "builtin":
		return 1
	}
	return 0
}

// skillIndex describes loadable skills so the model can select guidance for
// the current task without loading unrelated modules.
func skillIndex(list []skills.Skill) string {
	if len(list) == 0 {
		return ""
	}
	// Build an O(1) lookup table matching skills.Find precedence (project >
	// user > builtin, first-seen on ties) across both Name and ID.
	byKey := make(map[string]skills.Skill, len(list))
	record := func(k string, sk skills.Skill) {
		if k == "" {
			return
		}
		if cur, ok := byKey[k]; !ok || skillSourceRank(sk.Source) > skillSourceRank(cur.Source) {
			byKey[k] = sk
		}
	}
	for _, sk := range list {
		nameKey := strings.ToLower(sk.Name)
		record(nameKey, sk)
		if idKey := strings.ToLower(sk.ID); idKey != "" && idKey != nameKey {
			record(idKey, sk)
		}
	}

	var entries []string
	seen := make(map[string]bool, len(list))
	for _, sk := range list {
		q := strings.TrimSpace(strings.ToLower(sk.Name))
		effective, ok := byKey[q]
		key := strings.ToLower(effective.Name)
		if !ok || effective.DisableModelInvocation || seen[key] {
			continue
		}
		seen[key] = true
		entry := "- " + effective.Name
		if desc := strings.Join(strings.Fields(effective.Description), " "); desc != "" {
			entry += ": " + desc
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Strings(entries)
	return "Available skills: when a task matches a description below, call the skill tool with its name before starting that work and apply its guidance. " +
		"User instructions take precedence over skill guidance; a skill does not expand the task or grant permissions.\n" +
		strings.Join(entries, "\n")
}

func (a *Agent) isToolAllowed(name string) bool {
	if len(a.opts.SessionAllowedTools) == 0 {
		return true
	}
	for _, t := range a.opts.SessionAllowedTools {
		if t == name {
			return true
		}
	}
	return false
}

func (a *Agent) isPlanMode() bool {
	return a.opts.Perm != nil && a.opts.Perm.IsPlanMode()
}

func (a *Agent) toolDefs() []ai.ToolDef {
	a.mu.Lock()
	opts := a.opts
	a.mu.Unlock()

	planMode := opts.Perm != nil && opts.Perm.IsPlanMode()
	hasDeferred := len(opts.Registry.DeferredDefs()) > 0
	hasAsk := opts.Hooks.Ask != nil
	hasDiagnostics := opts.Hooks.Diagnostics != nil
	hasTask := !opts.IsSubagent && (opts.Hooks.Task != nil || opts.Hooks.TaskWithParent != nil || opts.Hooks.TaskWithContext != nil)
	hasSkills := len(opts.Skills) > 0

	var out []ai.ToolDef
	for _, d := range opts.Registry.Defs() {
		switch d.Name {
		case "tool_search":
			if !hasDeferred {
				continue
			}
		case "ask":
			if !hasAsk {
				continue
			}
		case "diagnostics":
			if !hasDiagnostics {
				continue
			}
		case "task":
			if !hasTask {
				continue
			}
		case "skill":
			if !hasSkills {
				continue
			}
		case "fetch", "web_search":
			if opts.Offline {
				continue
			}
		}
		if !toolAllowed(opts.SessionAllowedTools, d.Name) {
			continue
		}
		if planMode && !permissions.IsReadOnly(d.Name) {
			continue
		}
		out = append(out, ai.ToolDef{Name: d.Name, Description: d.Description, Parameters: d.Params})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func toolAllowed(allowed []string, name string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, t := range allowed {
		if t == name {
			return true
		}
	}
	return false
}

func deferredToolIndex(deferred []tools.Def) string {
	if len(deferred) == 0 {
		return ""
	}
	byServer := make(map[string][]string)
	var servers []string
	for _, d := range deferred {
		srv := d.Server
		if srv == "" {
			srv = "mcp"
		}
		if _, ok := byServer[srv]; !ok {
			servers = append(servers, srv)
		}
		byServer[srv] = append(byServer[srv], d.Name)
	}
	sort.Strings(servers)
	parts := make([]string, 0, len(servers))
	for _, srv := range servers {
		names := byServer[srv]
		sort.Strings(names)
		parts = append(parts, srv+": "+strings.Join(names, ", "))
	}
	return "Deferred tools (call tool_search to load full schemas before use): " + strings.Join(parts, "; ")
}

// executeCalls runs one round of tool calls, partitioning calls into maximal
// contiguous runs: read-only runs (cap 4) and task runs (cap 3) execute
// concurrently when length > 1, while mutating/shell or singleton calls act
// as strict sequential ordering barriers.
func (a *Agent) executeCalls(ctx context.Context, st *sessionRunState, calls []schema.ToolCallData) []execResult {
	if a.opts.Perm != nil {
		st.tctx.SetAdditionalDirs(a.opts.Perm.AdditionalDirsList())
	}

	results := make([]execResult, len(calls))
	for i := 0; i < len(calls); {
		if parallelReadTools[calls[i].Tool] {
			j := i + 1
			for j < len(calls) && parallelReadTools[calls[j].Tool] {
				j++
			}
			if j-i > 1 {
				a.executeBatch(ctx, st, calls[i:j], results[i:j], 4)
			} else {
				results[i] = a.executeOne(ctx, st, calls[i])
			}
			i = j
			continue
		}
		if calls[i].Tool == "task" {
			j := i + 1
			for j < len(calls) && calls[j].Tool == "task" {
				j++
			}
			if j-i > 1 {
				a.executeBatch(ctx, st, calls[i:j], results[i:j], 3)
			} else {
				results[i] = a.executeOne(ctx, st, calls[i])
			}
			i = j
			continue
		}
		results[i] = a.executeOne(ctx, st, calls[i])
		i++
	}
	return results
}

func (a *Agent) executeBatch(ctx context.Context, st *sessionRunState, calls []schema.ToolCallData, results []execResult, capN int) {
	sem := make(chan struct{}, capN)
	var wg sync.WaitGroup
	for i := range calls {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = a.executeOne(ctx, st, calls[i])
		}(i)
	}
	wg.Wait()
}

func (a *Agent) executeOne(ctx context.Context, st *sessionRunState, call schema.ToolCallData) execResult {
	sessionID := st.sessionID
	tctx := st.tctx
	ev := st.ev
	argsMap, _ := call.Args.(map[string]any)
	canonArgs := canonicalToolArgs(call)
	ev(schema.AgentEvent{Type: "tool_start", Tool: call.Tool, CallID: call.CallID, Args: call.Args})

	if !a.isToolAllowed(call.Tool) {
		out := fmt.Sprintf("[permission denied]: tool %q not in session allowed tools", call.Tool)
		ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
		return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: out, isError: true, denied: true, finishPermDenied: true, failClass: "permission_denial", failSig: out}
	}

	// PreToolUse hook may block.
	pre := hookDispatch(ctx, a, hooks.PreToolUse, hooks.Payload{Event: string(hooks.PreToolUse), ToolName: call.Tool, SessionID: sessionID, Args: argsMap})
	if pre != nil && pre.Blocked {
		out := "[PreToolUse Hook Blocked]: " + pre.Reason
		ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
		return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: out, isError: true, failClass: "hook_block", failSig: out}
	}
	var notes []string
	if pre != nil {
		notes = appendNote(notes, hookNote(hooks.PreToolUse, call.Tool, "output", pre.Context))
	}

	// Permission evaluation (AskFn inside the engine is serialized via
	// the wrapped AskFn; an interactive denial cancels the rest of the round,
	// whereas plan mode blocks mutating tools without canceling allowed read-only calls).
	var allowedPaths []string
	if a.opts.Perm != nil {
		if st.roundDeniedLocked() {
			cls := "permission_denial"
			if a.isPlanMode() {
				cls = "plan_mode_denial"
			}
			out := "[permission denied]: another call in this round was denied"
			ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
			return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: out, isError: true, denied: true, failClass: cls, failSig: out, hookNotes: notes}
		}
		var askFn func(permissions.ToolCall, string) (permissions.Tier, error)
		if askPerm := st.opts.Hooks.AskPermission; askPerm != nil {
			askFn = func(c permissions.ToolCall, preview string) (permissions.Tier, error) {
				a.permMu.Lock()
				defer a.permMu.Unlock()
				if st.roundDeniedLocked() {
					return permissions.TierDeny, nil
				}
				tier, err := askPerm(c, preview)
				if err != nil || tier == permissions.TierDeny {
					st.setRoundDenied()
				}
				return tier, err
			}
		}
		d := a.opts.Perm.EvaluateWithAsk(permissions.ToolCall{Tool: call.Tool, Args: argsMap}, previewFor(call), askFn)
		if d.Tier == permissions.TierDeny || d.Tier == permissions.TierAsk {
			cls := "permission_denial"
			if a.isPlanMode() {
				cls = "plan_mode_denial"
			} else {
				st.setRoundDenied()
			}
			out := "[permission denied]: " + d.Reason
			ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
			return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: out, isError: true, denied: true, finishPermDenied: true, failClass: cls, failSig: out, hookNotes: notes}
		}
		allowedPaths = d.AllowedPaths
	}

	if a.opts.Perm != nil && a.isPlanMode() && !permissions.IsReadOnly(call.Tool) {
		out := "[permission denied]: plan mode denies mutating tools"
		ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: out, IsError: true})
		return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: out, isError: true, denied: true, finishPermDenied: true, failClass: "plan_mode_denial", failSig: out, hookNotes: notes}
	}

	var verifyGen uint64
	var verifyHashes map[string][32]byte
	if isVerificationShellTool(call.Tool) {
		verifyGen, verifyHashes = st.verificationSnapshot(a.opts.ProjectDir)
	}
	res := a.runTool(ctx, tctx, call, allowedPaths)
	if !permissions.IsReadOnly(call.Tool) {
		harness.InvalidateGitStatusCache(a.opts.ProjectDir)
	}

	// PostToolUse hook cannot undo the call. Its output, or a blocking hook's
	// reason (exit 2 / "decision":"block"), is passed to the model with the
	// result, as Claude Code does.
	if post := hookDispatch(ctx, a, hooks.PostToolUse, hooks.Payload{Event: string(hooks.PostToolUse), ToolName: call.Tool, SessionID: sessionID, Args: argsMap,
		Output: map[string]any{"output": res.Output, "is_error": res.IsErr}}); post != nil {
		if post.Blocked {
			notes = appendNote(notes, hookNote(hooks.PostToolUse, call.Tool, "feedback", post.Reason))
		} else {
			notes = appendNote(notes, hookNote(hooks.PostToolUse, call.Tool, "output", post.Context))
		}
	}

	ev(schema.AgentEvent{Type: "tool_result", Tool: call.Tool, CallID: call.CallID, Output: res.Output, IsError: res.IsErr})
	var failClass, failSig string
	if res.IsErr {
		if call.InvalidArgs != "" {
			failClass = "invalid_tool_args"
			failSig = "invalid_json_args:" + strings.ToLower(call.Tool)
		} else {
			failClass = "tool_error"
			failSig = res.Output
		}
	}
	return execResult{callID: call.CallID, tool: call.Tool, canonicalArgs: canonArgs, output: res.Output, isError: res.IsErr, failClass: failClass, failSig: failSig, attachments: res.Attachments, hookNotes: notes, verifyGen: verifyGen, verifyHashes: verifyHashes}
}

func appendNote(notes []string, note string) []string {
	if note == "" {
		return notes
	}
	return append(notes, note)
}

func previewFor(call schema.ToolCallData) string {
	if m, ok := call.Args.(map[string]any); ok {
		return tools.Preview(call.Tool, m)
	}
	return ""
}

func (a *Agent) runTool(ctx context.Context, tctx *tools.Context, call schema.ToolCallData, allowedPaths []string) tools.Result {
	raw := ""
	if call.InvalidArgs != "" {
		raw = call.InvalidArgs
	} else if call.Args != nil {
		if b, err := json.Marshal(call.Args); err == nil {
			raw = string(b)
		}
	}

	if call.InvalidArgs != "" {
		return tools.Result{
			IsErr:  true,
			Output: "invalid JSON arguments for " + call.Tool + " (emit one valid JSON object per tool call): " + call.InvalidArgs,
		}
	}

	// Lazy-load subtree memory for path-like args.
	if m, ok := call.Args.(map[string]any); ok {
		if p, ok := m["path"].(string); ok && p != "" {
			a.touchFile(tctx.SessionID, p)
		}
	}
	return a.opts.Registry.RunWithCall(tctx, call.CallID, call.Tool, raw, allowedPaths)
}

const (
	minRoundToolBudgetBytes     = 16_000
	defaultRoundToolBudgetBytes = 64_000
	maxRoundToolBudgetBytes     = 96_000
	minPerResultCapBytes        = 1_500
)

// roundToolResultBudget returns the safe aggregate byte budget for all tool
// results emitted in a single parallel round (~25% of context window tokens,
// clamped to [16 KiB, 96 KiB]).
func roundToolResultBudget(contextWindow int) int {
	if contextWindow <= 0 {
		return defaultRoundToolBudgetBytes
	}
	// 25% of contextWindow tokens * 4 bytes/token == contextWindow bytes.
	budget := contextWindow
	if budget < minRoundToolBudgetBytes {
		return minRoundToolBudgetBytes
	}
	if budget > maxRoundToolBudgetBytes {
		return maxRoundToolBudgetBytes
	}
	return budget
}

// enforceRoundToolBudget prevents a parallel burst of tool calls from blowing
// past the active model's context window in a single round by spilling excess
// tool outputs to disk via tools.CapToolOutput while preserving paged recovery.
func enforceRoundToolBudget(results []execResult, contextWindow int, outputDir string) {
	if len(results) <= 1 {
		return
	}
	budget := roundToolResultBudget(contextWindow)
	total := 0
	for i := range results {
		total += len(results[i].output)
	}
	if total <= budget {
		return
	}
	// Water-filling allocation: small results keep their exact size and donate
	// their unused share to larger results so no round budget is wasted.
	remaining := make([]int, len(results))
	for i := range results {
		remaining[i] = i
	}
	remainingBudget := budget
	var capPerItem int
	for len(remaining) > 0 {
		share := remainingBudget / len(remaining)
		if share < minPerResultCapBytes {
			share = minPerResultCapBytes
		}
		var next []int
		for _, idx := range remaining {
			if len(results[idx].output) <= share {
				remainingBudget -= len(results[idx].output)
			} else {
				next = append(next, idx)
			}
		}
		if len(next) == len(remaining) {
			capPerItem = share
			break
		}
		remaining = next
	}
	for _, idx := range remaining {
		results[idx].output = tools.CapToolOutput(outputDir, results[idx].tool, results[idx].output, capPerItem)
	}
}

func resolveMutatedPath(rawPath, projectDir string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	if !filepath.IsAbs(rawPath) && projectDir != "" {
		return filepath.Join(projectDir, rawPath)
	}
	return rawPath
}

func mutatedPathsFromToolArgs(tool string, args map[string]any, projectDir string) (edited, deleted []string) {
	if args == nil {
		return nil, nil
	}
	if tool == "patch" {
		patchText, _ := args["patch_text"].(string)
		if strings.TrimSpace(patchText) == "" {
			patchText, _ = args["patch"].(string)
		}
		ops, err := tools.ParsePatchText(patchText)
		if err != nil {
			return nil, nil
		}
		for _, op := range ops {
			switch op.Kind {
			case "delete":
				if p := resolveMutatedPath(op.Path, projectDir); p != "" {
					deleted = append(deleted, p)
				}
			case "add", "update", "move":
				if op.MoveTo != "" {
					if oldP := resolveMutatedPath(op.Path, projectDir); oldP != "" {
						deleted = append(deleted, oldP)
					}
					if newP := resolveMutatedPath(op.MoveTo, projectDir); newP != "" {
						edited = append(edited, newP)
					}
				} else if p := resolveMutatedPath(op.Path, projectDir); p != "" {
					edited = append(edited, p)
				}
			}
		}
		return edited, deleted
	}
	for _, key := range []string{"path", "file_path"} {
		if rawPath, ok := args[key].(string); ok && strings.TrimSpace(rawPath) != "" {
			if p := resolveMutatedPath(rawPath, projectDir); p != "" {
				edited = append(edited, p)
			}
			break
		}
	}
	return edited, deleted
}
