// Package permissions implements affer's permission engine.
package permissions

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/tools"
)

// Mode is a permission mode.
type Mode string

const (
	ModeDefault     Mode = "default"
	ModePlan        Mode = "plan"
	ModeAcceptEdits Mode = "acceptEdits"
	ModeBypass      Mode = "bypassPermissions"
)

// NormalizeMode canonicalizes user-facing permission mode aliases.
func NormalizeMode(m Mode) Mode {
	return normalizeMode(m)
}

func normalizeMode(m Mode) Mode {
	switch strings.ToLower(strings.TrimSpace(string(m))) {
	case "accept-edits", "acceptedits":
		return ModeAcceptEdits
	case "bypass-permissions", "bypasspermissions":
		return ModeBypass
	case "plan":
		return ModePlan
	case "default", "":
		return ModeDefault
	default:
		return m
	}
}

// Persistence tier for an allow decision.
type Tier int

const (
	TierDeny Tier = iota
	TierAsk
	TierAllowOnce
	TierAllowSession
	TierAllowProject
	TierAllowUser
)

// Rules hold allow/ask/deny rule strings.
type Rules struct {
	Allow []string
	Ask   []string
	Deny  []string
}

// Config is the engine's input; the config package maps its affer.json
// into this struct.
type Config struct {
	Mode           Mode
	Rules          Rules
	BashAllow      []string        // bash prefix patterns considered safe
	ToolModes      map[string]Mode // per-tool fallback mode
	AdditionalDirs []string
	// Root is the canonical project root. Path rules match both the canonical
	// repo-relative and canonical absolute form, and resolved paths outside
	// Root (and AdditionalDirs) require explicit approval.
	Root string
}

// ToolCall describes what a tool wants to do.
type ToolCall struct {
	Tool string
	Args map[string]any
	// PatchPaths is filled for patch calls (parsed affected paths).
	PatchPaths []string
}

// Decision is the engine's verdict.
type Decision struct {
	Tier   Tier
	Reason string
	// AllowedPaths grants only this call access through the tool-side
	// workspace backstop. It must not be persisted as AdditionalDirs.
	AllowedPaths []string
}

// Session holds in-memory session-scoped allows.
type Session struct {
	Allowed map[string]bool
}

// Engine evaluates permission requests in strict priority order.
type Engine struct {
	mu            sync.RWMutex
	Cfg           Config
	Session       *Session
	readPolicyKey string
	readPolicy    *paths.PathPolicy
	// AskFn prompts the user; nil means non-interactive (deny).
	AskFn func(call ToolCall, preview string) (Tier, error)
}

// Mode returns the canonical active permission mode.
func (e *Engine) Mode() Mode {
	if e == nil {
		return ModeDefault
	}
	e.mu.RLock()
	m := normalizeMode(e.Cfg.Mode)
	e.mu.RUnlock()
	return m
}

// SetMode updates the engine's permission mode safely.
func (e *Engine) SetMode(m Mode) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.Cfg.Mode = normalizeMode(m)
	e.mu.Unlock()
}

// IsPlanMode reports whether the engine is currently in read-only plan mode.
func (e *Engine) IsPlanMode() bool {
	return e.Mode() == ModePlan
}

// AddSessionAllow records a tool as allowed for the remainder of the session.
func (e *Engine) AddSessionAllow(tool string) {
	if e == nil || strings.TrimSpace(tool) == "" || strings.EqualFold(tool, "bash") || strings.EqualFold(tool, "run_shell") {
		return
	}
	e.mu.Lock()
	if e.Session == nil {
		e.Session = &Session{Allowed: map[string]bool{}}
	}
	e.Session.AddSessionAllow(tool)
	e.mu.Unlock()
}

// SetSessionAllowed replaces the engine's session-scoped tool allow set.
func (e *Engine) SetSessionAllowed(allowed []string) {
	if e == nil {
		return
	}
	next := make(map[string]bool, len(allowed))
	for _, t := range allowed {
		if k := strings.ToLower(strings.TrimSpace(t)); k != "" {
			if k == "bash" || k == "run_shell" {
				continue
			}
			next[k] = true
		}
	}
	e.mu.Lock()
	if e.Session == nil {
		e.Session = &Session{}
	}
	e.Session.Allowed = next
	e.mu.Unlock()
}

// SessionAllowedList returns the sorted list of tools explicitly allowed for this session.
func (e *Engine) SessionAllowedList() []string {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.Session == nil || len(e.Session.Allowed) == 0 {
		return nil
	}
	out := make([]string, 0, len(e.Session.Allowed))
	for k, v := range e.Session.Allowed {
		if v && k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// AddAdditionalDir appends a directory to AdditionalDirs under lock.
func (e *Engine) AddAdditionalDir(absDir string) {
	if e == nil || absDir == "" {
		return
	}
	e.mu.Lock()
	e.Cfg.AdditionalDirs = append(e.Cfg.AdditionalDirs, absDir)
	e.readPolicy = nil
	e.readPolicyKey = ""
	e.mu.Unlock()
}

var aliasMap = map[string]string{
	"webfetch":        "fetch",
	"websearch":       "web_search",
	"todowrite":       "todo",
	"agent":           "task",
	"askuserquestion": "ask",
	"view":            "read",
	"run_shell":       "bash",
}

func canonicalTool(tool string) string {
	tool = strings.ToLower(strings.TrimSpace(tool))
	if alias, ok := aliasMap[tool]; ok {
		return alias
	}
	return tool
}

// parseRule splits `Tool(spec)` and applies case-insensitive aliases.
func parseRule(rule string) (tool, spec string) {
	rule = strings.TrimSpace(rule)
	if i := strings.Index(rule, "("); i >= 0 && strings.HasSuffix(rule, ")") {
		tool = strings.ToLower(rule[:i])
		spec = rule[i+1 : len(rule)-1]
	} else {
		tool = strings.ToLower(rule)
	}
	return canonicalTool(tool), spec
}

// matchEnv carries the canonical workspace roots used when evaluating path
// rules.
type matchEnv struct {
	root    string
	addDirs []string
}

func newMatchEnv(root string, addDirs []string) matchEnv {
	env := matchEnv{}
	if root != "" {
		env.root = paths.CanonicalPath(root)
	}
	for _, d := range addDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		env.addDirs = append(env.addDirs, paths.CanonicalPath(d))
	}
	return env
}

// pathForms returns every representation a path rule may legitimately match:
// the cleaned input, the canonical absolute path, and the canonical
// repo-relative path. Canonicalization resolves symlinks (and the nearest
// existing ancestor for paths that do not exist yet), so ././.env,
// dir/../.env, absolute paths and symlinked escapes all hit the same rule.
func (m matchEnv) pathForms(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	forms := []string{filepath.ToSlash(filepath.Clean(raw))}
	canon := tools.ResolvePath(m.root, raw)
	canon = paths.CanonicalPath(canon)
	forms = append(forms, filepath.ToSlash(canon))
	if m.root != "" {
		if rel, err := filepath.Rel(m.root, canon); err == nil && !isOutsideRel(rel) {
			forms = append(forms, filepath.ToSlash(rel))
		}
	}
	return forms
}

func (m matchEnv) globAny(pattern string, raws []string) bool {
	for _, raw := range raws {
		for _, form := range m.pathForms(raw) {
			if globMatch(pattern, form) {
				return true
			}
		}
	}
	return false
}

func isOutsideRel(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

// inside reports whether canonical p is inside canonical base.
func inside(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && !isOutsideRel(rel)
}

func (m matchEnv) allowsPath(canon string) bool {
	if inside(m.root, canon) {
		return true
	}
	for _, d := range m.addDirs {
		if inside(d, canon) {
			return true
		}
	}
	return false
}

// boundaryPaths lists the path arguments a call touches.
func boundaryPaths(call ToolCall) []string {
	var out []string
	if p := argStr(call.Args, "path"); p != "" {
		out = append(out, p)
	}
	if strings.EqualFold(call.Tool, "patch") {
		out = append(out, patchPathsForCall(call)...)
	}
	if canonicalTool(call.Tool) == "glob" {
		if base, _ := tools.SplitAbsoluteGlob(argStr(call.Args, "pattern")); base != "" {
			out = append(out, base)
		}
	}
	return out
}

// outsidePaths returns every path argument that resolves outside the
// workspace (Root plus AdditionalDirs).
func (e *Engine) outsidePaths(call ToolCall, env matchEnv) []string {
	if env.root == "" {
		return nil
	}
	var outside []string
	seen := map[string]bool{}
	for _, raw := range boundaryPaths(call) {
		canon := tools.ResolvePath(env.root, raw)
		if canonicalTool(call.Tool) == "read" && tools.IsToolOutputFile(canon) {
			continue
		}
		canon = paths.CanonicalPath(canon)
		if !env.allowsPath(canon) && !seen[canon] {
			outside = append(outside, canon)
			seen[canon] = true
		}
	}
	return outside
}

// matchRule reports whether a rule applies to the call and, when the rule
// has a spec, whether the spec matched.
func matchRule(env matchEnv, ruleTool, ruleSpec string, call ToolCall) (applies bool, specMatched bool) {
	callLower := canonicalTool(call.Tool)
	if ruleTool == strings.ToLower(strings.TrimSpace(call.Tool)) || ruleTool == callLower {
		if ruleSpec == "" {
			return true, true
		}
		return true, specMatches(env, ruleTool, ruleSpec, call)
	}
	// mcp__server prefix matching
	if strings.HasPrefix(ruleTool, "mcp__") && strings.HasPrefix(callLower, strings.TrimSuffix(ruleTool, "__")+"__") {
		return true, true
	}
	return false, false
}
func hasBashChain(cmd string) bool {
	var inS, inD bool
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case c == '\'' && !inD:
			inS = !inS
		case c == '"' && !inS:
			inD = !inD
		case c == '\\' && !inS:
			i++
		case (c == ';' || c == '|' || c == '&' || c == '\n' || c == '\r') && !inS && !inD:
			return true
		}
	}
	return false
}

// bashDenyMatches reports whether any single command in a shell chain matches
// a Bash(...) deny prefix. Deny rules must catch "echo ok && rm -rf /" even
// though Allow rules deliberately refuse chained commands.
func bashDenyMatches(prefix, cmd string) bool {
	for _, argv := range tools.ShellInvocations(cmd) {
		// argv is already split into a single command, with quotes removed.
		// Re-running the chain check on the joined words would treat a quoted
		// metacharacter (rm -rf / "x;y") as a chain and let it evade the deny.
		if bashPrefixMatchesWords(prefix, strings.Join(argv, " ")) {
			return true
		}
	}
	return false
}
func bashPrefixMatches(prefix, cmd string) bool {
	if hasBashChain(strings.TrimSpace(cmd)) {
		return false
	}
	return bashPrefixMatchesWords(prefix, cmd)
}

// bashPrefixMatchesWords is the word-boundary prefix match without the
// chain rejection; callers must have split chains already.
func bashPrefixMatchesWords(prefix, cmd string) bool {
	prefix = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(prefix, ":*"), "*"))
	pNorm := strings.Join(strings.Fields(strings.ToLower(prefix)), " ")
	if pNorm == "" {
		return false
	}
	cNorm := strings.Join(strings.Fields(strings.ToLower(cmd)), " ")
	if cNorm == pNorm {
		return true
	}
	return len(cNorm) > len(pNorm) && strings.HasPrefix(cNorm, pNorm) && cNorm[len(pNorm)] == ' '
}
func patchPathsForCall(call ToolCall) []string {
	if len(call.PatchPaths) > 0 {
		return call.PatchPaths
	}
	txt := argStr(call.Args, "patch_text")
	if txt == "" {
		txt = argStr(call.Args, "patch")
	}
	if txt == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(txt, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		for _, pfx := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "} {
			if strings.HasPrefix(line, pfx) {
				add(strings.TrimPrefix(line, pfx))
				break
			}
		}
	}
	return out
}

func specMatches(env matchEnv, tool, spec string, call ToolCall) bool {
	switch {
	case tool == "bash" || tool == "run_shell":
		// Bash(prefix:*) enforces a word boundary and rejects chained commands.
		return bashPrefixMatches(spec, argStr(call.Args, "command"))
	case tool == "patch":
		// any path matching for deny/ask; caller decides allow semantics
		return env.globAny(spec, patchPathsForCall(call))
	case tool == "fetch":
		domain := normalizeDomainSpec(spec)
		return hostMatchesDomain(domain, argStr(call.Args, "url"))
	case tool == "web_search":
		domain := normalizeDomainSpec(spec)
		if domain == "" {
			return false
		}
		if hostMatchesDomain(domain, argStr(call.Args, "url")) || hostMatchesDomain(domain, argStr(call.Args, "domain")) {
			return true
		}
		for _, d := range argStrSlice(call.Args, "domains") {
			if hostMatchesDomain(domain, d) {
				return true
			}
		}
		return false
	case tool == "glob":
		var raws []string
		if p := argStr(call.Args, "path"); p != "" {
			raws = append(raws, p)
		}
		if pat := argStr(call.Args, "pattern"); pat != "" {
			if base, _ := tools.SplitAbsoluteGlob(pat); base != "" {
				raws = append(raws, base)
			}
			if filepath.IsAbs(pat) {
				raws = append(raws, pat)
			}
		}
		return env.globAny(spec, raws)
	case tool == "read":
		return env.globAny(spec, []string{argStr(call.Args, "path")})
	default:
		return env.globAny(spec, []string{argStr(call.Args, "path")})
	}
}
func normalizeDomainSpec(spec string) string {
	d := strings.ToLower(strings.TrimSpace(spec))
	d = strings.TrimPrefix(d, "domain:")
	return strings.TrimRight(strings.TrimSpace(d), ".")
}

func argStr(args map[string]any, k string) string {
	if args == nil {
		return ""
	}
	s, _ := args[k].(string)
	return s
}

func argStrSlice(args map[string]any, k string) []string {
	if args == nil {
		return nil
	}
	switch v := args[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func hostMatchesDomain(domain, rawURL string) bool {
	if rawURL == "" || domain == "" {
		return false
	}
	host := extractHost(rawURL)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func globMatch(pattern, path string) bool {
	if pattern == "" || path == "" {
		return false
	}
	p := strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	t := strings.TrimPrefix(filepath.ToSlash(path), "./")
	if runtime.GOOS == "windows" {
		p, t = strings.ToLower(p), strings.ToLower(t)
	}
	ok, _ := matchesDoublestar(p, t)
	return ok
}

// matchesDoublestar delegates to doublestar.
func matchesDoublestar(pattern, path string) (bool, error) {
	return doublestar.Match(pattern, path)
}

func extractHost(u string) string {
	raw := strings.TrimSpace(u)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
}

// AdditionalDirsList returns a copy of the configured additional directories.
func (e *Engine) AdditionalDirsList() []string {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]string(nil), e.Cfg.AdditionalDirs...)
}

// PathWithinWorkspace reports whether path resolves inside Root or an
// additional directory. It is used for user-selected content that is not
// itself a mutating tool call.
func (e *Engine) PathWithinWorkspace(path string) bool {
	if e == nil {
		return false
	}
	e.mu.RLock()
	root := e.Cfg.Root
	addDirs := append([]string(nil), e.Cfg.AdditionalDirs...)
	e.mu.RUnlock()
	canon := paths.CanonicalPath(path)
	inside := func(base string) bool {
		if strings.TrimSpace(base) == "" {
			return false
		}
		rel, err := filepath.Rel(paths.CanonicalPath(base), canon)
		return err == nil && !isOutsideRel(rel)
	}
	if inside(root) {
		return true
	}
	for _, dir := range addDirs {
		if inside(dir) {
			return true
		}
	}
	return false
}

// CompileReadPolicy compiles workspace confinement (Root + AdditionalDirs) and
// all Read(...) deny/ask rules once into an immutable paths.PathPolicy. When no
// read deny/ask rules exist, the compiled policy takes a zero-cost fast path.
func readPolicyFingerprint(root string, addDirs, deny, ask []string) string {
	var b strings.Builder
	b.WriteString(root)
	b.WriteByte(0)
	for _, d := range addDirs {
		b.WriteString(d)
		b.WriteByte(1)
	}
	b.WriteByte(0)
	for _, r := range deny {
		b.WriteString(r)
		b.WriteByte(1)
	}
	b.WriteByte(0)
	for _, r := range ask {
		b.WriteString(r)
		b.WriteByte(1)
	}
	return b.String()
}

func (e *Engine) CompileReadPolicy() *paths.PathPolicy {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	key := readPolicyFingerprint(e.Cfg.Root, e.Cfg.AdditionalDirs, e.Cfg.Rules.Deny, e.Cfg.Rules.Ask)
	if e.readPolicy != nil && e.readPolicyKey == key {
		pol := e.readPolicy
		e.mu.RUnlock()
		return pol
	}
	root := e.Cfg.Root
	addDirs := append([]string(nil), e.Cfg.AdditionalDirs...)
	rules := append(append([]string(nil), e.Cfg.Rules.Deny...), e.Cfg.Rules.Ask...)
	e.mu.RUnlock()

	var readSpecs []string
	for _, rule := range rules {
		tool, spec := parseRule(rule)
		if tool == "read" {
			readSpecs = append(readSpecs, spec)
		}
	}
	pol := paths.CompilePathPolicy(paths.PathPolicyConfig{
		Root:             root,
		AdditionalDirs:   addDirs,
		ReadDenyPatterns: readSpecs,
	})
	e.mu.Lock()
	if readPolicyFingerprint(e.Cfg.Root, e.Cfg.AdditionalDirs, e.Cfg.Rules.Deny, e.Cfg.Rules.Ask) == key {
		e.readPolicyKey = key
		e.readPolicy = pol
	}
	e.mu.Unlock()
	return pol
}

// ReadPathAllowed applies read restrictions to each file selected by a search.
func (e *Engine) ReadPathAllowed(path string) bool {
	if e == nil {
		return true
	}
	return e.CompileReadPolicy().AllowPath(path)
}

// CheckFetchRedirect re-validates a redirect target against deny and ask
// rules. Redirects are never separately approved by the user, so both block.
func (e *Engine) CheckFetchRedirect(rawURL string) error {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	rules := e.Cfg.Rules
	root := e.Cfg.Root
	addDirs := append([]string(nil), e.Cfg.AdditionalDirs...)
	e.mu.RUnlock()
	env := newMatchEnv(root, addDirs)
	call := ToolCall{Tool: "fetch", Args: map[string]any{"url": rawURL}}
	for _, r := range rules.Deny {
		rt, rs := parseRule(r)
		if applies, matched := matchRule(env, rt, rs, call); applies && (rs == "" || matched) {
			return fmt.Errorf("blocked by deny rule %q", r)
		}
	}
	for _, r := range rules.Ask {
		rt, rs := parseRule(r)
		if applies, matched := matchRule(env, rt, rs, call); applies && (rs == "" || matched) {
			return fmt.Errorf("redirect requires approval (%s) and cannot prompt", r)
		}
	}
	return nil
}

// Evaluate runs the engine for one call.
func (e *Engine) Evaluate(call ToolCall, preview string) Decision {
	return e.evaluate(call, preview, true, nil)
}

// EvaluateWithAsk runs the engine for one call using askOverride for
// interactive prompts when non-nil (falling back to e.AskFn otherwise).
func (e *Engine) EvaluateWithAsk(call ToolCall, preview string, askOverride func(call ToolCall, preview string) (Tier, error)) Decision {
	return e.evaluate(call, preview, true, askOverride)
}

// EvaluateNonInteractive evaluates call without prompting via AskFn.
func (e *Engine) EvaluateNonInteractive(call ToolCall, preview string) Decision {
	return e.evaluate(call, preview, false, nil)
}

type evalAskFunc func(call ToolCall, preview string) (Tier, error)

type evalPolicy struct {
	mode           Mode
	rules          Rules
	bashAllow      []string
	toolModes      map[string]Mode
	root           string
	sessionAllowed bool
	askFn          evalAskFunc
	env            matchEnv
}

func (e *Engine) snapshotPolicy(call ToolCall, allowAsk bool, askOverride evalAskFunc) evalPolicy {
	e.mu.RLock()
	pol := evalPolicy{
		mode:      normalizeMode(e.Cfg.Mode),
		rules:     e.Cfg.Rules,
		bashAllow: e.Cfg.BashAllow,
		toolModes: e.Cfg.ToolModes,
		root:      e.Cfg.Root,
		askFn:     e.AskFn,
	}
	addDirs := append([]string(nil), e.Cfg.AdditionalDirs...)
	if e.Session != nil {
		pol.sessionAllowed = e.Session.Allowed[sessionCallKey(call)]
	}
	e.mu.RUnlock()

	if askOverride != nil {
		pol.askFn = askOverride
	}
	if !allowAsk {
		pol.askFn = nil
	}
	pol.env = newMatchEnv(pol.root, addDirs)
	return pol
}

func (e *Engine) evaluate(call ToolCall, preview string, allowAsk bool, askOverride func(call ToolCall, preview string) (Tier, error)) (decision Decision) {
	call.Tool = canonicalTool(call.Tool)
	var allowedPaths []string
	defer func() {
		if decision.Tier >= TierAllowOnce && !readOnly(call.Tool) && e.IsPlanMode() {
			decision = Decision{Tier: TierDeny, Reason: "plan mode denies mutating tools"}
			return
		}
		if decision.Tier >= TierAllowOnce {
			decision.AllowedPaths = allowedPaths
		}
	}()
	pol := e.snapshotPolicy(call, allowAsk, askOverride)

	// 1. Explicit deny rules always apply, including bypassPermissions.
	if dec, ok := matchDenyRules(pol.env, pol.rules.Deny, call); ok {
		return dec
	}
	// A boundary prompt must never turn a plan-mode mutation into an allow.
	if pol.mode == ModePlan && !readOnly(call.Tool) {
		return Decision{Tier: TierDeny, Reason: "plan mode denies mutating tools"}
	}

	// 1b. Workspace boundary runs before bypassPermissions: bypass removes
	// prompts, it does not widen the workspace.
	if pathsOut, dec, decided := e.checkWorkspaceBoundary(call, preview, pol.env, pol.askFn); decided {
		allowedPaths = pathsOut
		return dec
	} else if len(pathsOut) > 0 {
		allowedPaths = pathsOut
	}

	// 2. Mode short-circuits (bypass and plan).
	if pol.mode == ModeBypass {
		return Decision{Tier: TierAllowUser, Reason: "bypassPermissions mode"}
	}
	if pol.mode == ModePlan {
		if readOnly(call.Tool) {
			return Decision{Tier: TierAllowSession, Reason: "plan mode read-only"}
		}
		return Decision{Tier: TierDeny, Reason: "plan mode denies mutating tools"}
	}

	injection := call.Tool == "bash" && tools.HasBashInjection(argStr(call.Args, "command"))

	// 3. Explicit ask rules and saved tool-output fast path.
	if dec, ok := e.matchAskRules(pol.env, pol.rules.Ask, call, preview, injection, pol.askFn); ok {
		return dec
	}
	if call.Tool == "read" && tools.IsToolOutputFile(tools.ResolvePath(pol.root, argStr(call.Args, "path"))) {
		return Decision{Tier: TierAllowOnce, Reason: "saved tool output"}
	}
	if dec, ok := matchAllowRules(pol.env, pol.rules.Allow, call, injection); ok {
		return dec
	}

	// 4. Shell injection forces interactive prompt or denial.
	if injection {
		if pol.askFn == nil {
			return Decision{Tier: TierDeny, Reason: "shell injection detected and non-interactive"}
		}
		return e.askInteractive(pol.askFn, call, preview, "injection prompt")
	}

	// 5. Session allow, mode fallbacks, per-tool mode, and bashAllow patterns.
	if dec, ok := matchFallbackPolicy(pol, call); ok {
		return dec
	}

	// 6. Interactive ask.
	if pol.askFn == nil {
		return Decision{Tier: TierDeny, Reason: "non-interactive: no AskFn"}
	}
	return e.askInteractive(pol.askFn, call, preview, "user decision")
}

func matchDenyRules(env matchEnv, denyRules []string, call ToolCall) (Decision, bool) {
	for _, r := range denyRules {
		rt, rs := parseRule(r)
		rt = restrictedTool(rt, call.Tool)
		if applies, _ := matchRule(env, rt, "", call); !applies {
			continue
		}
		if rs == "" {
			return Decision{Tier: TierDeny, Reason: "matched deny rule: " + r}, true
		}
		// Bash deny rules inspect every segment of a chained command; path
		// deny rules match canonical relative and absolute forms.
		if rt == "bash" || rt == "run_shell" {
			if bashDenyMatches(rs, argStr(call.Args, "command")) {
				return Decision{Tier: TierDeny, Reason: "matched deny rule: " + r}, true
			}
			continue
		}
		if specMatches(env, rt, rs, call) {
			return Decision{Tier: TierDeny, Reason: "matched deny rule: " + r}, true
		}
	}
	return Decision{}, false
}

func (e *Engine) allOutsidePathsGranted(tool string, outside []string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.Session == nil {
		return false
	}
	for _, path := range outside {
		if !e.Session.Allowed[outsidePathKey(tool, path)] {
			return false
		}
	}
	return true
}

func (e *Engine) checkWorkspaceBoundary(call ToolCall, preview string, env matchEnv, askFn evalAskFunc) (allowedPaths []string, dec Decision, decided bool) {
	outside := e.outsidePaths(call, env)
	if len(outside) == 0 {
		return nil, Decision{}, false
	}
	if e.allOutsidePathsGranted(call.Tool, outside) {
		return outside, Decision{}, false
	}
	if askFn == nil {
		return nil, Decision{Tier: TierDeny, Reason: "path outside workspace: " + outside[0]}, true
	}
	tier, err := askFn(call, preview)
	if err != nil || tier < TierAllowOnce {
		return nil, Decision{Tier: TierDeny, Reason: "path outside workspace: " + outside[0]}, true
	}
	if !readOnly(call.Tool) && e.IsPlanMode() {
		return nil, Decision{Tier: TierDeny, Reason: "plan mode denies mutating tools"}, true
	}
	if tier == TierAllowSession {
		for _, path := range outside {
			e.AddSessionAllow(outsidePathKey(call.Tool, path))
		}
		e.AllowSessionCall(call)
	}
	return outside, Decision{Tier: tier, Reason: "outside workspace (approved for this call): " + outside[0]}, true
}

func (e *Engine) matchAskRules(env matchEnv, askRules []string, call ToolCall, preview string, injection bool, askFn evalAskFunc) (Decision, bool) {
	if injection {
		return Decision{}, false
	}
	for _, r := range askRules {
		rt, rs := parseRule(r)
		rt = restrictedTool(rt, call.Tool)
		applies, matched := matchRule(env, rt, rs, call)
		if applies && rs != "" && (rt == "bash" || rt == "run_shell") {
			// Like deny, an ask rule must fire for a matching command anywhere
			// in a chain ("echo ok && rm x"); only allow rules refuse chains.
			matched = bashDenyMatches(rs, argStr(call.Args, "command"))
		}
		if !applies || (rs != "" && !matched) {
			continue
		}
		if askFn != nil {
			return e.askInteractive(askFn, call, preview, "matched ask rule: "+r), true
		}
		return Decision{Tier: TierAsk, Reason: "matched ask rule: " + r}, true
	}
	return Decision{}, false
}

func matchAllowRules(env matchEnv, allowRules []string, call ToolCall, injection bool) (Decision, bool) {
	if injection {
		return Decision{}, false // injection forces a prompt, bypassing allow rules
	}
	for _, r := range allowRules {
		rt, rs := parseRule(r)
		applies, matched := matchRule(env, rt, rs, call)
		if !applies || (rs != "" && !matched) {
			continue
		}
		if rt == "patch" && len(patchPathsForCall(call)) > 0 {
			if allPatchPathsAllowed(env, r, call) {
				return Decision{Tier: TierAllowOnce, Reason: "matched allow rule (all paths): " + r}, true
			}
			continue
		}
		return Decision{Tier: TierAllowOnce, Reason: "matched allow rule: " + r}, true
	}
	return Decision{}, false
}

func matchFallbackPolicy(pol evalPolicy, call ToolCall) (Decision, bool) {
	if pol.sessionAllowed {
		return Decision{Tier: TierAllowSession, Reason: "session-allowed tool"}, true
	}
	if pol.mode == ModeAcceptEdits && acceptEditTool(call.Tool) {
		return Decision{Tier: TierAllowSession, Reason: "acceptEdits mode"}, true
	}
	if m, ok := pol.toolModes[strings.ToLower(call.Tool)]; ok {
		switch normalizeMode(m) {
		case ModeBypass, ModeAcceptEdits:
			return Decision{Tier: TierAllowSession, Reason: "per-tool mode " + string(m)}, true
		case ModePlan:
			return Decision{Tier: TierDeny, Reason: "per-tool plan mode"}, true
		}
	}
	if call.Tool == "bash" {
		cmd := argStr(call.Args, "command")
		for _, pat := range pol.bashAllow {
			if bashPrefixMatches(pat, cmd) {
				return Decision{Tier: TierAllowSession, Reason: "bashAllow pattern " + pat}, true
			}
		}
	}
	return Decision{}, false
}

// Restrictive capability rules cover alternate tools for the same operation.
func restrictedTool(rule, actual string) string {
	if rule == "edit" && (actual == "write" || actual == "patch") ||
		rule == "read" && (actual == "grep" || actual == "glob" || actual == "ls" || actual == "repomap") {
		return actual
	}
	return rule
}

func (e *Engine) askInteractive(askFn func(call ToolCall, preview string) (Tier, error), call ToolCall, preview, reason string) Decision {
	tier, err := askFn(call, preview)
	if err != nil {
		return Decision{Tier: TierDeny, Reason: "ask failed: " + err.Error()}
	}
	if tier >= TierAllowOnce && !readOnly(call.Tool) && e.IsPlanMode() {
		return Decision{Tier: TierDeny, Reason: "plan mode denies mutating tools"}
	}
	if tier == TierAllowSession {
		e.AllowSessionCall(call)
	}
	return Decision{Tier: tier, Reason: reason}
}

// allPatchPathsAllowed parses the rule's glob and requires EVERY patch path match.
func sessionCallKey(call ToolCall) string {
	tool := canonicalTool(call.Tool)
	if tool == "bash" || tool == "run_shell" {
		sum := sha256.Sum256([]byte(argStr(call.Args, "command")))
		return fmt.Sprintf("bash:%x", sum[:])
	}
	return tool
}

func outsidePathKey(tool, path string) string {
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	sum := sha256.Sum256([]byte(path))
	return fmt.Sprintf("outside:%s:%x", canonicalTool(tool), sum[:])
}

// AllowSessionCall persists the exact shell command, never a global bash grant.
func (e *Engine) AllowSessionCall(call ToolCall) {
	e.AddSessionAllow(sessionCallKey(call))
}

func allPatchPathsAllowed(env matchEnv, rule string, call ToolCall) bool {
	_, spec := parseRule(rule)
	paths := patchPathsForCall(call)
	for _, p := range paths {
		if !env.globAny(spec, []string{p}) {
			return false
		}
	}
	return len(paths) > 0
}

// IsReadOnly reports whether tool is permitted in read-only plan mode.
func IsReadOnly(tool string) bool {
	return readOnly(tool)
}

func readOnly(tool string) bool {
	switch strings.ToLower(tool) {
	case "read", "glob", "grep", "ls", "repomap", "diagnostics", "todo", "ask", "task", "bash_output", "tool_search", "skill":
		return true
	}
	return false
}

func acceptEditTool(tool string) bool {
	switch strings.ToLower(tool) {
	case "read", "write", "edit", "patch", "ls", "glob", "grep", "repomap", "todo", "diagnostics", "skill":
		return true
	}
	return false
}

// AddSessionAllow records a session-scoped allow.
func (s *Session) AddSessionAllow(tool string) {
	if s.Allowed == nil {
		s.Allowed = map[string]bool{}
	}
	s.Allowed[strings.ToLower(tool)] = true
}
