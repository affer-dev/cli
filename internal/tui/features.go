package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	afercontext "github.com/affer-dev/affer/internal/context"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

// btwMsg carries a completed /btw side-question answer back to the UI loop.
type btwMsg struct {
	text      string
	err       error
	sessionID string
	question  string
}

// Feature commands ported from competitor UX research (see analysis/comparison.md):
// /effort, /copy, /goal, /loop, /btw, /recap, /feedback, /rename (alias).

// --- /effort ---

var validEfforts = map[string]bool{
	"minimal": true, "low": true, "medium": true, "high": true,
	"xhigh": true, "max": true, "ultra": true,
}

func (a *App) modelPriceFor(ref string) schema.ModelPrice {
	if ref == "" {
		return schema.ModelPrice{}
	}
	a.catalogMu.RLock()
	price, ok := a.catalog[ref]
	a.catalogMu.RUnlock()
	if ok {
		return price
	}
	if builtin, ok := ai.AllBuiltinCatalog()[ref]; ok {
		return builtin
	}
	return schema.ModelPrice{}
}

// SupportedEfforts returns the reasoning effort levels supported by the
// currently active model, or nil if the model does not support reasoning effort.
func (a *App) SupportedEfforts() []string {
	ref := a.ModelRef()
	if ref == "" {
		return nil
	}
	prov, mod := ai.ParseModelRef(ref)
	return ai.SupportedEfforts(prov, mod, a.modelPriceFor(ref))
}

// EffectiveEffort returns the active model's effective reasoning effort,
// clamping unsupported levels (including "ultra") to the model's real contract.
func (a *App) EffectiveEffort() string {
	a.mu.Lock()
	eff, ref := a.effort, a.modelRef
	a.mu.Unlock()
	if eff == "" {
		return ""
	}
	if ref == "" {
		if eff == "ultra" {
			return "max"
		}
		return eff
	}
	prov, mod := ai.ParseModelRef(ref)
	return ai.EffectiveEffort(prov, mod, eff, a.modelPriceFor(ref))
}

// CurrentEffort returns the effective session reasoning effort ("" means provider default or unsupported).
func (a *App) CurrentEffort() string {
	return a.EffectiveEffort()
}

// EffortDefault returns the configured default effort for this workspace.
func (a *App) EffortDefault() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.effortDefault
}

// SetEffort applies a session reasoning-effort override, clamping to the active
// model's supported effort contract. "default"/"auto"/"reset" restore the
// configured default.
func (a *App) SetEffort(level string) {
	a.mu.Lock()
	l := strings.ToLower(strings.TrimSpace(level))
	var raw string
	if l == "default" || l == "auto" || l == "reset" || l == "" {
		raw = a.effortDefault
	} else {
		raw = l
	}
	ref := a.modelRef
	a.mu.Unlock()

	cur := raw
	if ref != "" && raw != "" {
		prov, mod := ai.ParseModelRef(ref)
		cur = ai.EffectiveEffort(prov, mod, raw, a.modelPriceFor(ref))
	}

	a.mu.Lock()
	a.effort = cur
	a.mu.Unlock()
	if a.Agent != nil {
		a.Agent.SetReasoningEffort(cur)
	}
}

// effortHint renders " (config default: X)" when a non-empty default exists.
func effortHint(def string) string {
	if def == "" {
		return ""
	}
	return " (config default: " + def + ")"
}

// --- /copy ---

// CopyAssistantText copies the Nth-latest assistant response (1 = latest) to the
// system clipboard. Returns the number of runes copied.
func (a *App) CopyAssistantText(n int) (int, error) {
	if n < 1 {
		n = 1
	}
	if a.VM == nil {
		return 0, fmt.Errorf("no conversation yet")
	}
	seen := 0
	for i := len(a.VM.Messages) - 1; i >= 0; i-- {
		m := a.VM.Messages[i]
		if m.Role != schema.RoleAssistant || strings.TrimSpace(m.Text) == "" {
			continue
		}
		seen++
		if seen != n {
			continue
		}
		if err := writeClipboard(m.Text); err != nil {
			return 0, err
		}
		return len([]rune(m.Text)), nil
	}
	return 0, fmt.Errorf("no assistant response #%d to copy", n)
}

// --- /goal ---

// noteGoalContext re-arms the active goal reminder on the session's next user
// message. Called once per submitted prompt (fresh and queued).
func (a *App) noteGoalContext(sessionID string) {
	a.mu.Lock()
	text, paused := a.goalText, a.goalPaused
	a.mu.Unlock()
	if text == "" || paused || a.Agent == nil {
		return
	}
	a.Agent.NoteContext(sessionID, "[Active session goal: "+text+
		" — keep working toward it across turns; briefly note progress toward the goal in your replies.]")
}

// SetGoal records or replaces the session goal objective.
func (a *App) SetGoal(objective string) {
	a.mu.Lock()
	a.goalText = strings.TrimSpace(objective)
	a.goalPaused = false
	a.mu.Unlock()
}

// GoalStatus describes the current goal for /goal status.
func (a *App) GoalStatus() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goalText == "" {
		return "no active goal (set one with /goal <objective>)"
	}
	state := "active"
	if a.goalPaused {
		state = "paused"
	}
	return fmt.Sprintf("goal %s: %s", state, a.goalText)
}

// PauseGoal / ResumeGoal / ClearGoal implement /goal subcommands.
func (a *App) PauseGoal() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goalText == "" {
		return false
	}
	a.goalPaused = true
	return true
}

func (a *App) ResumeGoal() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goalText == "" {
		return false
	}
	a.goalPaused = false
	return true
}

func (a *App) ClearGoal() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goalText == "" {
		return false
	}
	a.goalText = ""
	a.goalPaused = false
	return true
}

// --- /loop ---

var loopIntervalRe = regexp.MustCompile(`^(?:every\s+)?(\d+(?:\.\d+)?)\s*([smhd])$`)

// ParseLoopSpec parses "/loop" arguments into (interval, prompt, action).
// action is "status", "stop" or "set".
func ParseLoopSpec(args string) (every time.Duration, prompt, action string, err error) {
	args = strings.TrimSpace(args)
	if args == "" {
		return 0, "", "status", nil
	}
	fields := strings.Fields(args)
	if len(fields) == 1 {
		switch strings.ToLower(fields[0]) {
		case "stop", "off", "cancel", "clear", "pause":
			return 0, "", "stop", nil
		case "status", "list":
			return 0, "", "status", nil
		}
	}
	// Interval may be "30m" or "every 30m"; it can also be split as two fields.
	rest := args
	if strings.HasPrefix(strings.ToLower(rest), "every ") {
		rest = strings.TrimSpace(rest[len("every"):])
	}
	parts := strings.Fields(rest)
	if len(parts) < 2 {
		return 0, "", "", fmt.Errorf("usage: /loop <interval> <prompt>   (interval like 30m, 1h, 2d; or /loop stop)")
	}
	every, prompt, action, err = parseLoopInterval(parts[0])
	if err != nil {
		return 0, "", "", err
	}
	return every, strings.Join(parts[1:], " "), "set", nil
}

// ParseLoopInterval parses a loop interval token (e.g. "30s", "15m", "1h", "2d", "every 5m")
// enforcing the safe [10s, 7d] bounds shared by TUI /loop and headless `affer run --loop`.
func ParseLoopInterval(tok string) (time.Duration, error) {
	d, _, _, err := parseLoopInterval(strings.TrimSpace(tok))
	return d, err
}

func parseLoopInterval(tok string) (time.Duration, string, string, error) {
	m := loopIntervalRe.FindStringSubmatch(strings.ToLower(tok))
	if m == nil {
		return 0, "", "", fmt.Errorf("invalid interval %q (use forms like 30s, 15m, 1h, 2d, or 'every 30m')", tok)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, "", "", fmt.Errorf("invalid interval %q", tok)
	}
	var d time.Duration
	switch m[2] {
	case "s":
		d = time.Duration(n * float64(time.Second))
	case "m":
		d = time.Duration(n * float64(time.Minute))
	case "h":
		d = time.Duration(n * float64(time.Hour))
	case "d":
		d = time.Duration(n * float64(24*time.Hour))
	}
	if d < 10*time.Second {
		return 0, "", "", fmt.Errorf("interval too small (minimum 10s)")
	}
	if d > 7*24*time.Hour {
		return 0, "", "", fmt.Errorf("interval too large (maximum 7d)")
	}
	return d, "", "", nil
}

// SetLoop arms a recurring prompt. Fires at most once per interval; skipped
// fires while the session is busy are dropped (the schedule still advances).
func (a *App) SetLoop(every time.Duration, prompt string) {
	a.mu.Lock()
	a.loopOn = true
	a.loopEvery = every
	a.loopPrompt = prompt
	a.loopNext = time.Now().Add(every)
	a.mu.Unlock()
}

// StopLoop disables the recurring prompt. Reports whether one was active.
func (a *App) StopLoop() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	was := a.loopOn
	a.loopOn = false
	return was
}

// LoopStatus describes the active loop for /loop status.
func (a *App) LoopStatus() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.loopOn {
		return "no active loop (set one with /loop <interval> <prompt>)"
	}
	return fmt.Sprintf("loop every %s: %s (next in %s)",
		a.loopEvery.Round(time.Second), previewLine(a.loopPrompt, 60),
		time.Until(a.loopNext).Round(time.Second))
}

// LoopDue reports the prompt to fire when the loop is due, advancing the
// schedule. Returns ok=false when disabled, not yet due, or while the session
// is busy (skipped fires are dropped while the schedule still advances).
func (a *App) LoopDue() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.loopOn || a.loopPrompt == "" {
		return "", false
	}
	now := time.Now()
	if now.Before(a.loopNext) {
		return "", false
	}
	a.loopNext = now.Add(a.loopEvery)
	if a.running || a.compacting || a.expanding {
		return "", false
	}
	return a.loopPrompt, true
}

// --- /btw ---

// SetPendingBtw queues a side question for the Bubble Tea loop to answer.
func (a *App) SetPendingBtw(question string) {
	a.mu.Lock()
	a.pendingBtw = question
	a.mu.Unlock()
}

// SideQuestion runs a one-shot question against the current model outside the
// session transcript (no history, no store writes).
func (a *App) SideQuestion(ctx context.Context, question string) (string, error) {
	modelRef := a.ModelRef()
	prov, price, err := a.resolveProv(modelRef)
	if err != nil {
		return "", err
	}
	defer prov.Close()
	_, modelID := ai.ParseModelRef(modelRef)
	maxTokens := price.DefaultMaxTokens
	if maxTokens <= 0 || maxTokens > 2048 {
		maxTokens = 2048
	}
	stream, err := prov.Chat(ctx, ai.ChatRequest{
		Model: modelID,
		System: "You answer quick side questions about the user's coding session. " +
			"Be concise and concrete. Do not call tools; answer from the question alone " +
			"unless it clearly needs repository facts you can infer.",
		Messages: []schema.Message{{
			ID: newID("msg"), Role: schema.RoleUser, TimeCreated: time.Now().UnixMilli(),
			Parts: []schema.Part{{ID: newID("part"), Type: schema.PartText, Text: question}},
		}},
		MaxTokens: maxTokens,
	})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for ae := range stream {
		if ae.Type == "text_delta" {
			b.WriteString(ae.Text)
		} else if ae.Type == "error" {
			return "", fmt.Errorf("%s", ae.Message)
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// btwCmd runs a side question off the UI thread and reports back as btwMsg.
func btwCmd(a *App, question string) func() tea.Msg {
	sid := a.SessionID()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		text, err := a.SideQuestion(ctx, question)
		return btwMsg{text: text, err: err, sessionID: sid, question: question}
	}
}

// --- /recap ---

// RecapSummary renders a deterministic one-line session recap.
func (a *App) RecapSummary() string {
	effort := a.EffectiveEffort()
	a.mu.Lock()
	title, sid, model := a.sessionTitle, a.sessionID, a.modelRef
	in, out, cache, cost := a.inTok, a.outTok, a.cacheTok, a.cost
	unknown := a.pricingUnknown
	goal, paused := a.goalText, a.goalPaused
	loopOn, loopEvery, loopPrompt := a.loopOn, a.loopEvery, a.loopPrompt
	a.mu.Unlock()

	turns := 0
	if a.VM != nil {
		for _, m := range a.VM.Messages {
			if m.Role == schema.RoleUser {
				turns++
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "recap: %s · %s · %s", nonEmptyOr(title, "(untitled)"), sid, model)
	if effort != "" {
		fmt.Fprintf(&b, " · effort %s", effort)
	}
	fmt.Fprintf(&b, " · %d turn(s) · in %s out %s cache %s", turns,
		humanTokens(in), humanTokens(out), humanTokens(cache))
	if cache > 0 {
		fmt.Fprintf(&b, " (%d%% hit)", schema.CacheHitPercent(cache, in+cache))
	}
	if unknown {
		fmt.Fprintf(&b, " · cost ≥$%.4f (partial rates)", cost)
	} else {
		fmt.Fprintf(&b, " · $%.4f", cost)
	}
	if goal != "" {
		state := "goal active"
		if paused {
			state = "goal paused"
		}
		fmt.Fprintf(&b, " · %s: %s", state, previewLine(goal, 50))
	}
	if loopOn {
		fmt.Fprintf(&b, " · loop %s: %s", loopEvery, previewLine(loopPrompt, 40))
	}
	return b.String()
}

// --- /feedback ---

// FeedbackPath returns where /feedback reports are appended.
func (a *App) FeedbackPath() string {
	return filepath.Join(paths.GlobalConfigDir(), "feedback.jsonl")
}

// AppendFeedback appends a user report to the local feedback log.
func (a *App) AppendFeedback(text string) (string, error) {
	path := a.FeedbackPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	entry := map[string]any{
		"ts":      time.Now().UTC().Format(time.RFC3339),
		"session": a.SessionID(),
		"text":    text,
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return "", err
	}
	return path, nil
}

// --- /review ---

const maxReviewDiffBytes = 24000

// BuildReviewPrompt gathers a bounded git diff for target ("", "staged",
// "unstaged", or a base ref such as "main" / "HEAD~1") and builds a focused
// code-review prompt to submit through the normal turn pipeline (DECISIONS D3).
// Returns ("", nil) when there are no matching changes to review.
func (a *App) BuildReviewPrompt(target string) (string, error) {
	root := a.Root
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	target = strings.TrimSpace(target)
	var diffArgs []string
	var scopeLabel string
	switch strings.ToLower(target) {
	case "":
		scopeLabel = "working tree + staged changes (git diff HEAD)"
		diffArgs = []string{"diff", "HEAD"}
	case "staged", "--staged", "cached":
		scopeLabel = "staged changes (git diff --cached)"
		diffArgs = []string{"diff", "--cached"}
	case "unstaged", "working":
		scopeLabel = "unstaged working-tree changes (git diff)"
		diffArgs = []string{"diff"}
	default:
		if strings.HasPrefix(target, "-") {
			return "", fmt.Errorf("invalid review target %q (expected staged, unstaged, or a git ref)", target)
		}
		scopeLabel = fmt.Sprintf("branch diff (%s...HEAD)", target)
		diffArgs = []string{"diff", target + "...HEAD"}
	}

	runGit := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	diffText, err := runGit(diffArgs...)
	if err != nil && target == "" {
		// Unborn HEAD (brand-new repo with no commits yet): combine cached + unstaged.
		cached, cerr := runGit("diff", "--cached")
		unstaged, uerr := runGit("diff")
		if cerr == nil || uerr == nil {
			diffText = strings.TrimSpace(cached + "\n" + unstaged)
			err = nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("%s", strings.TrimSpace(diffText))
	}
	diffText = strings.TrimSpace(diffText)
	if diffText == "" {
		return "", nil
	}

	statArgs := append([]string(nil), diffArgs...)
	statArgs = append(statArgs, "--stat")
	statText, _ := runGit(statArgs...)
	statText = strings.TrimSpace(statText)

	truncated := false
	if len(diffText) > maxReviewDiffBytes {
		cut := maxReviewDiffBytes
		for cut > 0 && !utf8.RuneStart(diffText[cut]) {
			cut--
		}
		diffText = diffText[:cut]
		truncated = true
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Review the following %s for:\n", scopeLabel)
	b.WriteString("1. Correctness bugs, edge cases, and logic regressions\n")
	b.WriteString("2. Concurrency and race conditions\n")
	b.WriteString("3. Security, trust-boundary, or sandbox issues\n")
	b.WriteString("4. Performance regressions\n")
	b.WriteString("5. Missing or weak tests\n\n")
	b.WriteString("Prioritize findings by severity with exact file paths and line numbers. If no issues are found, say so clearly.\n")
	if statText != "" {
		b.WriteString("\nDiff summary:\n```\n")
		b.WriteString(statText)
		b.WriteString("\n```\n")
	}
	b.WriteString("\nDiff:\n```diff\n")
	b.WriteString(diffText)
	if truncated {
		b.WriteString("\n[... diff truncated at 24 KiB; use read or git diff to inspect remaining files ...]")
	}
	b.WriteString("\n```")
	return b.String(), nil
}

// --- /memory & /remember ---

func (a *App) projectMemoryStore() *afercontext.ProjectMemoryStore {
	return afercontext.NewProjectMemoryStore(a.dataDir, a.Root)
}

func (a *App) ProjectMemoryList() ([]string, string, error) {
	st := a.projectMemoryStore()
	items, err := st.List()
	return items, st.Path(), err
}

func (a *App) ProjectMemoryAdd(note string) (int, error) {
	return a.projectMemoryStore().Add(note)
}

func (a *App) ProjectMemoryForget(selector string) (string, error) {
	return a.projectMemoryStore().Forget(selector)
}

func (a *App) ProjectMemoryClear() (int, error) {
	return a.projectMemoryStore().Clear()
}

// --- /verify ---

func (a *App) RunVerifyCommand(cmdOverride string) (string, bool, error) {
	cmdText := strings.TrimSpace(cmdOverride)
	var timeoutMs int
	var shellPath string
	var shellArgs []string
	if a.Cfg != nil {
		if cmdText == "" {
			cmdText = strings.TrimSpace(a.Cfg.Verify.Command)
		}
		timeoutMs = a.Cfg.Verify.TimeoutMs
		shellPath = a.Cfg.Shell.Path
		shellArgs = a.Cfg.Shell.Args
	}
	res, err := runtime.RunVerify(context.Background(), runtime.VerifyOptions{
		Root:      a.Root,
		Command:   cmdText,
		ShellPath: shellPath,
		ShellArgs: shellArgs,
		Timeout:   runtime.EffectiveVerifyTimeout(timeoutMs),
	})
	if err != nil {
		return "", false, err
	}
	origin := ""
	if res.AutoDetected {
		origin = " (auto-detected)"
	}
	if res.Passed {
		a.mu.Lock()
		a.lastVerifyCmd = ""
		a.lastVerifyOutput = ""
		a.mu.Unlock()
		return fmt.Sprintf("verify PASS%s: `%s` (%s)", origin, res.Command, res.Duration.Round(time.Millisecond)), true, nil
	}
	a.mu.Lock()
	a.lastVerifyCmd = res.Command
	a.lastVerifyOutput = res.Output
	a.mu.Unlock()
	status := fmt.Sprintf("exit %d", res.ExitCode)
	if res.TimedOut {
		status = "timed out"
	}
	out := res.Output
	if out == "" {
		out = "(no output)"
	}
	return fmt.Sprintf("verify FAIL%s: `%s` (%s, %s)\n%s", origin, res.Command, status, res.Duration.Round(time.Millisecond), out), false, nil
}

func (a *App) LastVerifyFailure() (string, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastVerifyCmd == "" {
		return "", "", false
	}
	return a.lastVerifyCmd, a.lastVerifyOutput, true
}
