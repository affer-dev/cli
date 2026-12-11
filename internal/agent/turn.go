package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/compact"
	afercontext "github.com/affer-dev/affer/internal/context"
	repoindex "github.com/affer-dev/affer/internal/context/index"
	"github.com/affer-dev/affer/internal/harness"
	"github.com/affer-dev/affer/internal/hooks"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/telemetry"
)

// runTurn executes one model round and returns true if the session loop should
// proceed to the next round, or false when the session has terminated.
func (a *Agent) runTurn(ctx context.Context, st *sessionRunState, round int) bool {
	if ctx.Err() != nil {
		st.turnStatus = "aborted"
		a.finishAborted(ctx, st.ch, st.sessionID, st.ev)
		return false
	}
	opts := st.opts
	store := opts.Store
	ev := st.ev
	sessionID := st.sessionID

	st.turnRounds++
	roundStart := time.Now()
	retries := 0
	st.resetRoundDenied()
	ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating})

	// Load root memory and repo map once; when both are needed on round 1, run
	// them concurrently to trim turn-start latency.
	needMem := !st.memoryLoaded && opts.Hooks.MemoryLoader != nil
	needMap := !st.repoMapLoaded && st.effMapBudget > 0 && strings.TrimSpace(opts.ProjectDir) != ""
	if needMem && needMap {
		st.memoryLoaded = true
		st.repoMapLoaded = true
		recent := a.recentFiles(sessionID)
		var (
			wg         sync.WaitGroup
			memText    string
			rootMemory map[string]bool
			repoText   string
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			if files, merr := opts.Hooks.MemoryLoader(opts.ProjectDir); merr == nil {
				memText = afercontext.Render(files, st.memBudget)
				rootMemory = make(map[string]bool, len(files))
				for _, f := range files {
					rootMemory[memoryKey(f.Path)] = true
				}
			}
		}()
		go func() {
			defer wg.Done()
			if rm, rerr := repoindex.Build(ctx, repoindex.Options{
				Root:         opts.ProjectDir,
				DataDir:      opts.DataDir,
				BudgetTokens: st.effMapBudget,
				RecentFiles:  recent,
			}); rerr == nil {
				repoText = rm.Rendered
			}
		}()
		wg.Wait()
		st.memText = memText
		st.rootMemory = rootMemory
		st.repoMapText = repoText
	} else {
		if needMem {
			st.memoryLoaded = true
			if files, merr := opts.Hooks.MemoryLoader(opts.ProjectDir); merr == nil {
				st.memText = afercontext.Render(files, st.memBudget)
				st.rootMemory = make(map[string]bool, len(files))
				for _, f := range files {
					st.rootMemory[memoryKey(f.Path)] = true
				}
			}
		}
		if needMap {
			st.repoMapLoaded = true
			if rm, rerr := repoindex.Build(ctx, repoindex.Options{
				Root:         opts.ProjectDir,
				DataDir:      opts.DataDir,
				BudgetTokens: st.effMapBudget,
				RecentFiles:  a.recentFiles(sessionID),
			}); rerr == nil {
				st.repoMapText = rm.Rendered
			}
		}
	}

	// The system prompt and tool definitions depend only on configuration,
	// harness files, root memory, plan mode, and deferred tool count, so cache
	// them across rounds while preserving byte-identical prefix caching.
	planMode := a.isPlanMode()
	deferredDefs := a.opts.Registry.DeferredDefs()
	if !st.cachedPromptReady || st.cachedPlanMode != planMode || st.cachedDeferredCount != len(deferredDefs) {
		sysAppend := opts.SystemAppend
		if a.isToolAllowed("skill") {
			if index := skillIndex(opts.Skills); index != "" {
				if sysAppend != "" {
					sysAppend += "\n\n"
				}
				sysAppend += index
			}
		}
		if st.localHint != "" {
			if sysAppend != "" {
				sysAppend += "\n\n" + st.localHint
			} else {
				sysAppend = st.localHint
			}
		}
		composeOpts := harness.ComposeOptions{
			Model:        opts.Model,
			PlanMode:     planMode,
			BaseOverride: opts.System,
			Append:       sysAppend,
			Memory:       st.memText,
			RepoMap:      st.repoMapText,
		}
		var sys string
		if st.spec != nil {
			composeOpts.IncludeDefault = true
			sys = st.spec.Compose(composeOpts)
		} else {
			sys = harness.DefaultSpec().Compose(composeOpts)
		}
		if idx := deferredToolIndex(deferredDefs); idx != "" {
			if sys != "" {
				sys += "\n\n" + idx
			} else {
				sys = idx
			}
		}
		st.cachedSystem = sys
		st.cachedTools = a.toolDefs()
		st.cachedPlanMode = planMode
		st.cachedDeferredCount = len(deferredDefs)
		st.cachedPromptReady = true
	}
	system := st.cachedSystem
	if c, cerr := store.MessageCount(sessionID); cerr == nil && c != st.histCount {
		st.reloadHistory()
	}
	msgs := ai.PruneToolHistory(st.histMsgs, st.price.ContextWindow)
	outboundChars := compact.EstimateMessagesChars(system, msgs)
	if st.price.ContextWindow > 0 {
		estTokens := st.calibrator.EstimateChars(outboundChars)
		softCap := 0.60 * float64(st.price.ContextWindow)
		if float64(estTokens) >= softCap || float64(st.contextTokens) >= softCap {
			var mcStats compact.MicroCompactStats
			msgs, mcStats = compact.MicroCompact(msgs, compact.MicroCompactOptions{
				KeepRecentTurns: 2,
				MinResultBytes:  1024,
			})
			if mcStats.CompactedParts > 0 {
				outboundChars = compact.EstimateMessagesChars(system, msgs)
			}
		}
	}
	// The round-budget warning rides on the newest message (request only,
	// never stored) so the cached system prompt and history prefix stay
	// byte-identical between rounds.
	if remaining := opts.MaxRounds - round + 1; remaining <= 3 {
		msgs = appendRequestContext(msgs, fmt.Sprintf("[Turn budget: %d model round(s) remain, including this one. Finish with a useful final answer; clearly identify any unfinished work.]", remaining))
	}
	if threshold := effectiveStagnationThreshold(opts.StagnationThreshold); threshold > 0 && st.readOnlyStreak >= threshold && !st.scopeGuardFired {
		st.scopeGuardFired = true
		reminder := fmt.Sprintf("[scope guard]: You have spent %d consecutive rounds on read-only/search tools without making edits or running verification commands. Original goal: %q. Apply the needed change/command now, or summarize what is blocking progress.", st.readOnlyStreak, st.initialPrompt)
		msgs = appendRequestContext(msgs, reminder)
		ev(schema.AgentEvent{Type: "notice", Message: fmt.Sprintf("[scope guard]: read-only streak reached %d rounds; injected course-correction reminder", st.readOnlyStreak)})
	}

	req := ai.ChatRequest{
		Model:           st.modelID,
		Messages:        msgs,
		System:          system,
		Tools:           st.cachedTools,
		MaxTokens:       st.maxTokens,
		ReasoningEffort: opts.ReasoningEffort,
		ThinkingBudget:  ai.ThinkingBudget(opts.ReasoningEffort, st.maxTokens),
		CacheKey:        sessionCacheKey(sessionID, st.summaryID),
		OnRetry: func(info ai.RetryInfo) {
			retries++
			waitStr := info.Wait.Round(100 * time.Millisecond).String()
			if info.Wait >= time.Second {
				waitStr = info.Wait.Round(time.Second).String()
			}
			msg := fmt.Sprintf("retrying (%s) in %s · attempt %d/%d", info.Reason, waitStr, info.Attempt, info.MaxAttempts)
			ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating, Message: msg})
		},
		OnStatus: func(msg string) {
			ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating, Message: msg})
		},
	}

	stream, err := st.provider.Chat(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			a.finishAborted(ctx, st.ch, sessionID, ev)
			return false
		}
		if ai.IsSessionTurnLimit(err.Error()) || ai.IsContextOverflow(err.Error()) {
			return a.recoverTurnContext(ctx, st, ai.IsSessionTurnLimit(err.Error()), 0, retries, roundStart)
		}
		st.recoveryLevel = 0
		st.turnLimitStreak = 0
		opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
			ModelRef:   opts.Model,
			ErrorKind:  telemetry.ClassifyProviderErrorKind(0, err.Error()),
			RetryCount: retries,
			LatencyMs:  time.Since(roundStart).Milliseconds(),
		})
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return false
	}

	var text strings.Builder
	var streamedParts []schema.Part
	var calls []schema.ToolCallData
	var usage *schema.Usage
	stopReason := schema.StopEndTurn
	var errMsg string
	lastErrStatus := 0
	status413 := false
	curPhase := schema.PhaseGenerating

streamLoop:
	for {
		var ae schema.AiEvent
		select {
		case <-ctx.Done():
			a.finishAborted(ctx, st.ch, sessionID, ev)
			return false
		case next, ok := <-stream:
			if !ok {
				break streamLoop
			}
			ae = next
		}
		switch ae.Type {
		case "text_delta":
			if curPhase != schema.PhaseGenerating {
				curPhase = schema.PhaseGenerating
				ev(schema.AgentEvent{Type: "status", Status: schema.PhaseGenerating})
			}
			text.WriteString(ae.Text)
			if ae.Text != "" || ae.ExtraContent != nil {
				streamedParts = append(streamedParts, schema.Part{Type: schema.PartText, Text: ae.Text, ExtraContent: ae.ExtraContent})
			}
			ev(schema.AgentEvent{Type: "text_delta", Text: ae.Text})
		case "reasoning_delta":
			if ae.Text != "" || ae.ExtraContent != nil {
				streamedParts = append(streamedParts, schema.Part{Type: schema.PartReasoning, Text: ae.Text, ExtraContent: ae.ExtraContent})
			}
			if ae.Text != "" {
				if curPhase != schema.PhaseThinking {
					curPhase = schema.PhaseThinking
					ev(schema.AgentEvent{Type: "status", Status: schema.PhaseThinking})
				}
				ev(schema.AgentEvent{Type: "reasoning_delta", Text: ae.Text})
			}
		case "tool_call":
			calls = append(calls, schema.ToolCallData{CallID: ae.CallID, Tool: ae.Tool, Args: ae.Args, InvalidArgs: ae.InvalidArgs, ExtraContent: ae.ExtraContent})
		case "usage":
			usage = ae.Usage
		case "end":
			stopReason = ae.StopReason
		case "error":
			if ae.Status != 0 {
				lastErrStatus = ae.Status
			}
			if ae.Status == 413 {
				status413 = true
			} else if errMsg == "" {
				errMsg = ae.Message
			}
		}
	}
	if ctx.Err() != nil {
		a.finishAborted(ctx, st.ch, sessionID, ev)
		return false
	}

	// The provider reported the request does not fit or hit the upstream
	// conversation turn limit. Compact autonomously (and rotate the
	// prompt_cache_key via summary_message_id) instead of failing the turn.
	turnLimit := !status413 && errMsg != "" && ai.IsSessionTurnLimit(errMsg)
	if !status413 && !turnLimit && errMsg != "" && ai.IsContextOverflow(errMsg) {
		status413 = true
	}

	if status413 || turnLimit {
		return a.recoverTurnContext(ctx, st, turnLimit, lastErrStatus, retries, roundStart)
	}
	if errMsg != "" {
		st.recoveryLevel = 0
		st.turnLimitStreak = 0
		opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
			ModelRef:   opts.Model,
			HTTPStatus: lastErrStatus,
			ErrorKind:  telemetry.ClassifyProviderErrorKind(lastErrStatus, errMsg),
			RetryCount: retries,
			LatencyMs:  time.Since(roundStart).Milliseconds(),
		})
		opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
			FailureClass:   "finish_error",
			ModelRef:       opts.Model,
			HarnessVersion: st.harnessVersion,
			PermissionMode: st.permModeStr,
			Signature:      "finish:error",
		})
		ev(schema.AgentEvent{Type: "error", Message: errMsg})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: errMsg})
		return false
	}

	// Extract closed think tags outside fenced code blocks.
	cleanText, _ := extractThinking(text.String())
	text.Reset()
	text.WriteString(cleanText)
	hasReplayContent := false
	for _, part := range streamedParts {
		if part.ExtraContent != nil || (part.Type == schema.PartReasoning && part.Text != "") {
			hasReplayContent = true
			break
		}
	}

	if len(calls) == 0 && strings.TrimSpace(cleanText) == "" && !hasReplayContent && stopReason == schema.StopTruncated {
		st.recoveryLevel = 0
		st.turnLimitStreak = 0
		opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
			ModelRef:   opts.Model,
			ErrorKind:  "stream_drop",
			RetryCount: retries,
			LatencyMs:  time.Since(roundStart).Milliseconds(),
		})
		opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
			FailureClass:   "finish_error",
			ModelRef:       opts.Model,
			HarnessVersion: st.harnessVersion,
			PermissionMode: st.permModeStr,
			Signature:      "finish:truncated",
		})
		msg := "response stream ended before producing output — try retrying or switch /model"
		ev(schema.AgentEvent{Type: "error", Message: msg})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: msg})
		return false
	}

	st.recoveryLevel = 0
	st.turnLimitStreak = 0
	opts.Telemetry.RecordProviderCall(telemetry.ProviderCallInput{
		ModelRef:   opts.Model,
		HTTPStatus: 200,
		ErrorKind:  "ok",
		RetryCount: retries,
		LatencyMs:  time.Since(roundStart).Milliseconds(),
	})

	// Persist the assistant turn atomically.
	aparts := coalesceStreamParts(streamedParts)
	for _, c := range calls {
		aparts = append(aparts, schema.Part{ID: newID("part"), Type: schema.PartToolCall, CallID: c.CallID, Tool: c.Tool, Args: c.Args, InvalidArgs: c.InvalidArgs, ExtraContent: c.ExtraContent})
	}
	finishReason := schema.FinishEndTurn
	if len(calls) > 0 {
		finishReason = schema.FinishToolUse
	} else if stopReason == schema.StopMaxTokens {
		finishReason = schema.FinishMaxTokens
	}
	aparts = append(aparts, schema.Part{ID: newID("part"), Type: schema.PartFinish, Reason: finishReason, Time: time.Now().UnixMilli()})
	asstMsg := &schema.Message{ID: newID("msg"), SessionID: sessionID, Role: schema.RoleAssistant, TimeCreated: time.Now().UnixMilli(), Parts: aparts}
	if err := store.AppendMessage(asstMsg); err != nil {
		ev(schema.AgentEvent{Type: "error", Message: err.Error()})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteError, Message: err.Error()})
		return false
	}
	st.histMsgs = append(st.histMsgs, *asstMsg)
	st.histCount++
	if usage != nil {
		u := *usage
		u.PricingUnknown = u.PricingUnknown || st.price.PricingUnknown
		u.Cost = u.ComputeCost(st.price)
		usage = &u
	}
	ev(schema.AgentEvent{Type: "round_end", MessageID: asstMsg.ID, Usage: usage})

	// Record usage for this round (updateLastInput=true).
	if usage != nil {
		roundCost := usage.ComputeCost(st.price)
		store.AddUsageRecord(sessionID, *usage, true)
		st.contextTokens = int64(usage.ContextTokens())
		st.calibrator.Observe(outboundChars, st.contextTokens)
		st.turnInTok += int64(usage.Input)
		st.turnOutTok += int64(usage.Output)
		st.turnCacheTok += int64(usage.CacheRead)
		st.turnCostUSD += roundCost
	}

	if len(calls) == 0 {
		return a.finishTextRound(ctx, st, round, cleanText, stopReason, usage)
	}
	st.maxTokensContinuations = 0
	return a.runToolRound(ctx, st, calls, msgs)
}

func (a *Agent) finishTextRound(ctx context.Context, st *sessionRunState, round int, cleanText string, stopReason schema.StopReason, usage *schema.Usage) bool {
	opts := st.opts
	store := opts.Store
	ev := st.ev
	sessionID := st.sessionID

	// Stop hook may continue the loop.
	d := hookDispatch(ctx, a, hooks.Stop, hooks.Payload{Event: string(hooks.Stop), SessionID: sessionID, Prompt: cleanText, StopHookActive: st.stopHookActive})
	if d != nil && d.Blocked {
		st.stopHookActive = true
		opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
			FailureClass:   "hook_block",
			ModelRef:       opts.Model,
			HarnessVersion: st.harnessVersion,
			PermissionMode: st.permModeStr,
			Signature:      "[Stop Hook Feedback]: " + d.Reason,
		})
		fb := &schema.Message{
			ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser,
			TimeCreated: time.Now().UnixMilli(),
			Parts: append([]schema.Part{{ID: newID("part"), Type: schema.PartText, Text: "[Stop Hook Feedback]: " + d.Reason}},
				a.contextParts(sessionID, nil)...),
		}
		if aerr := store.AppendMessage(fb); aerr == nil {
			st.histMsgs = append(st.histMsgs, *fb)
			st.histCount++
		}
		ev(schema.AgentEvent{Type: "notice", Message: "[Stop Hook Feedback]: " + d.Reason})
		return true
	} else if d != nil {
		a.holdHookContext(sessionID, hookNote(hooks.Stop, "", "output", d.Context))
	}

	// Auto-compact check.
	if usage != nil {
		st.contextTokens = int64(usage.ContextTokens())
	}
	if sess, err := store.GetSession(sessionID); err == nil && sess.LastInputTokens > st.contextTokens {
		st.contextTokens = sess.LastInputTokens
	}
	if st.contextTokens == 0 && st.price.ContextWindow > 0 {
		st.contextTokens = st.calibrator.EstimateChars(compact.EstimateMessagesChars(st.cachedSystem, st.histMsgs))
	}
	if opts.AutoCompact && !opts.IsSubagent && st.price.ContextWindow > 0 &&
		float64(st.contextTokens) >= st.compactRatio*float64(st.price.ContextWindow) && opts.Hooks.CompactSummarizer != nil {
		ev(schema.AgentEvent{Type: "status", Status: schema.PhaseThinking})
		if _, cerr := compact.Compact(ctx, compact.Options{
			Store: store, SessionID: sessionID, ContextWindow: st.price.ContextWindow,
			Summarizer: opts.Hooks.CompactSummarizer, Price: st.price,
			KeepTailTurns: 1,
		}); cerr != nil {
			ev(schema.AgentEvent{Type: "error", Message: "auto-compact failed: " + cerr.Error()})
		} else {
			ev(schema.AgentEvent{Type: "compact", Message: "session compacted"})
			st.reloadHistory()
		}
	}

	if stopReason == schema.StopMaxTokens {
		if st.maxTokensContinuations < 3 && round < opts.MaxRounds {
			st.maxTokensContinuations++
			contMsg := &schema.Message{
				ID: newID("msg"), SessionID: sessionID, Role: schema.RoleUser,
				TimeCreated: time.Now().UnixMilli(),
				Parts: append([]schema.Part{{
					ID:   newID("part"),
					Type: schema.PartText,
					Text: "Continue from where you left off. If you were about to invoke a tool or write a large file, issue the tool call now (or split large edits into smaller steps).",
				}}, a.contextParts(sessionID, nil)...),
			}
			if aerr := store.AppendMessage(contMsg); aerr == nil {
				st.histMsgs = append(st.histMsgs, *contMsg)
				st.histCount++
			}
			return true
		}
		st.turnStatus = "completed"
		st.finalReason = string(schema.CompleteMaxTokens)
		opts.Telemetry.RecordFailureSignal(telemetry.FailureSignalInput{
			FailureClass:   "finish_error",
			ModelRef:       opts.Model,
			HarnessVersion: st.harnessVersion,
			PermissionMode: st.permModeStr,
			Signature:      "finish:max_tokens",
		})
		msg := "generation truncated: max_tokens reached"
		ev(schema.AgentEvent{Type: "error", Message: msg})
		ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteMaxTokens, Message: msg})
		return false
	}
	st.maxTokensContinuations = 0

	if a.runPreCompleteGate(ctx, st, cleanText, stopReason) {
		return true
	}

	// Mark session finished.
	st.turnStatus = "completed"
	st.finalReason = string(schema.CompleteDone)
	store.SetSessionFinishedAt(sessionID, time.Now().UnixMilli())
	if d := hookDispatch(ctx, a, hooks.SessionEnd, hooks.Payload{Event: string(hooks.SessionEnd), SessionID: sessionID}); d != nil {
		a.holdHookContext(sessionID, hookNote(hooks.SessionEnd, "", "output", d.Context))
	}
	ev(schema.AgentEvent{Type: "status", Status: schema.PhaseDone})
	ev(schema.AgentEvent{Type: "complete", Reason: schema.CompleteDone})
	return false
}

// appendRequestContext adds host context to the newest message of an
// outgoing request without mutating the stored transcript. A trailing user
// message gains a context part; otherwise a new user message is appended.
func appendRequestContext(msgs []schema.Message, text string) []schema.Message {
	part := schema.Part{ID: newID("part"), Type: schema.PartContext, Text: text}
	out := append([]schema.Message(nil), msgs...)
	if n := len(out); n > 0 && out[n-1].Role == schema.RoleUser {
		out[n-1].Parts = append(append([]schema.Part(nil), out[n-1].Parts...), part)
		return out
	}
	return append(out, schema.Message{ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(), Parts: []schema.Part{part}})
}

// --- think-tag extraction ---

var thinkTagNames = []string{"think", "thinking", "thought"}

// thinkTagRes are precompiled per tag name. Go RE2 has no backreferences,
// so each pattern matches one literal tag name for both open and close.
var thinkTagRes = func() []*regexp.Regexp {
	res := make([]*regexp.Regexp, len(thinkTagNames))
	for i, name := range thinkTagNames {
		res[i] = regexp.MustCompile(`(?s)<` + name + `>(.*?)</` + name + `>`)
	}
	return res
}()

// extractThinking pulls closed <think>/<thinking>/<thought> blocks out
// of text into reasoning parts, but only outside fenced code blocks.
// Unclosed tags are left in the text.
func extractThinking(text string) (string, []string) {
	fences := fenceIntervals(text)
	type span struct {
		start, end int
		body       string
	}
	var spans []span
	for _, re := range thinkTagRes {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			if inAny(fences, m[0]) {
				continue // inside a code fence: keep verbatim
			}
			spans = append(spans, span{m[0], m[1], strings.TrimSpace(text[m[2]:m[3]])})
		}
	}
	if len(spans) == 0 {
		return text, nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var reasoning []string
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.start < last {
			continue
		}
		reasoning = append(reasoning, s.body)
		b.WriteString(text[last:s.start])
		last = s.end
	}
	b.WriteString(text[last:])
	return strings.TrimSpace(b.String()), reasoning
}

// fenceIntervals returns byte ranges of ``` fenced code blocks.
func fenceIntervals(text string) [][2]int {
	var out [][2]int
	var start = -1
	offset := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if start < 0 {
				start = offset
			} else {
				out = append(out, [2]int{start, offset + len(line)})
				start = -1
			}
		}
		offset += len(line)
	}
	if start >= 0 {
		out = append(out, [2]int{start, len(text)})
	}
	return out
}

func inAny(ranges [][2]int, pos int) bool {
	for _, r := range ranges {
		if pos >= r[0] && pos < r[1] {
			return true
		}
	}
	return false
}

// GenerateTitle produces a short conversation title from the first user
// prompt using the title model's own provider (resolved separately via
// factory), with a 3-second deadline. Returns "" on any failure.
func GenerateTitle(ctx context.Context, factory func(modelRef string) (ai.Provider, schema.ModelPrice, error), model, firstPrompt string) string {
	if factory == nil || model == "" || strings.TrimSpace(firstPrompt) == "" {
		return ""
	}
	if ctx.Err() != nil {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	provider, _, err := factory(model)
	if err != nil {
		return ""
	}
	defer provider.Close()
	providerName, modelID := ai.ParseModelRef(model)
	if modelID == "" {
		return ""
	}
	_ = providerName
	stream, err := provider.Chat(tctx, ai.ChatRequest{
		Model:  modelID,
		System: "You generate concise chat session titles. Reply with the title only: max 6 words, no quotes, no punctuation at the end.",
		Messages: []schema.Message{{
			ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
			Parts: []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: firstPrompt}},
		}},
		MaxTokens: 32,
	})
	if err != nil {
		return ""
	}
	var b strings.Builder
	for {
		select {
		case <-tctx.Done():
			goto done
		case ae, ok := <-stream:
			if !ok {
				goto done
			}
			if ae.Type == "text_delta" {
				b.WriteString(ae.Text)
			}
		}
	}
done:
	title := strings.ReplaceAll(b.String(), "\r\n", " ")
	title = strings.ReplaceAll(title, "\r", " ")
	title = strings.ReplaceAll(title, "\n", " ")
	title = strings.TrimSpace(title)
	title = strings.Trim(title, "\"'` \t\r\n.")
	if len(title) > 80 {
		end := 80
		for end > 0 && !utf8.RuneStart(title[end]) {
			end--
		}
		title = strings.TrimSpace(title[:end])
	}
	return title
}

// sessionCacheKey derives the provider prompt-cache key. The summary boundary
// is part of the key because compaction rewrites the prompt prefix: rotating
// the key on compaction keeps the provider from matching a stale cache entry
// (and, on gateways that meter turns per cache key, starts a fresh turn
// counter).
func sessionCacheKey(sessionID, summaryID string) string {
	key := "affer-" + sessionID
	if summaryID != "" {
		key += "-" + summaryID
	}
	if summaryID != "" || len(key) > 64 {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	}
	return key
}
