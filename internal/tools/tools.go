// Package tools implements affer's 15 built-in tools plus the registry.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/sandbox"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
)

// MaxOutputBytes is the most text a tool or helper may produce before it is
// shortened. Registry.Run returns at most ReplaySafeBytes and saves anything
// longer to OutputDir.
const MaxOutputBytes = 64 * 1024

// Result is a tool execution outcome.
type Result struct {
	Attachments []schema.AttachmentData
	Output      string
	IsErr       bool
}

// Def is a tool JSON-Schema definition.
type Def struct {
	Name        string
	Server      string
	Description string
	Params      map[string]any
	Deferred    bool
}

// Context carries per-run state and host callbacks a tool may need.
// TaskRequest carries the structured parameters for a delegated subagent call.
type TaskRequest struct {
	CallID      string
	Description string
	Prompt      string
	Model       string
	Agent       string
}

const internalCallIDArg = "__affer_call_id"

type Context struct {
	SupportsImages bool
	encodings      map[string]string
	CanReadPath    func(string) bool
	// ReadPolicy is an optional pre-compiled workspace confinement and read-rule
	// policy (e.g. from permissions.Engine.CompileReadPolicy). When nil, tools
	// compile one per walk from Root, AdditionalDirs, and CanReadPath.
	ReadPolicy *paths.PathPolicy
	// Walker optionally overrides the WorkspaceWalker used by glob, grep, ls,
	// and repomap; nil uses paths.DefaultWalker().
	Walker           paths.WorkspaceWalker
	ExecutionContext context.Context
	OutputDir        string
	Root             string // project root (absolute)
	SessionID        string
	Cwd              *string // persisted bash cwd
	// Ask prompts the user interactively; nil in headless mode.
	Ask func(questions []AskQuestion) ([]AskAnswer, error)
	// Task spawns a subagent; nil disables the tool.
	Task func(req TaskRequest) (string, error)
	// Diagnostics gathers LSP diagnostics; nil disables the tool.
	Diagnostics func(path string) (string, error)
	// OnBeforeFileWrite is called immediately before any file mutation with
	// this context's session ID (checkpoint pre-edit snapshot hook). It must
	// run before mkdir/write/remove.
	OnBeforeFileWrite func(sessionID, path string)
	// OnFileWrite is called after any mutating tool with the active session ID
	// (checkpoint/LSP hook).
	OnFileWrite func(sessionID, path string)
	// OnFileTouch is called when a tool reads/touches a path.
	OnFileTouch func(path string)
	// AdditionalDirs are extra directories outside Root where mutations are
	// allowed (mirrors permissions.additionalDirectories).
	AdditionalDirs []string
	dirsMu         sync.RWMutex
	workspaceMu    sync.RWMutex
	// CheckRedirect re-validates a fetch redirect target; nil allows any
	// target the network layer permits.
	CheckRedirect func(rawURL string) error
	// Todos persists todo state; nil disables persistence.
	Todos func(todosJSON string) error

	// ShellPath overrides the shell binary (e.g. bash.exe on Windows).
	ShellPath string
	// ShellArgs are inserted before -c when ShellPath is configured.
	ShellArgs []string
	// Banned overrides the default banned-command list.
	Banned []string
	// BashDefaultTimeoutMs and BashMaxTimeoutMs override shell timeouts.
	BashDefaultTimeoutMs int
	BashMaxTimeoutMs     int
	// Shells tracks background shells (auto-initialized by bash).
	Shells *ShellTable

	// OS sandbox settings for command execution (internal/sandbox).
	SandboxMode      string
	SandboxAllowNet  bool
	SandboxExtraDirs []string
	Sandbox          sandbox.Sandbox
	OnSandboxEvent   func(level, source, message string)
	Stderr           io.Writer
	sandboxWarnOnce  sync.Once

	// Repo map configuration & session recency (internal/context/index).
	DataDir       string
	MapBudget     int
	Offline       bool
	RecentFilesFn func() []string

	// Skills returns the installed SKILL.md modules for the skill tool; nil
	// disables the tool.
	Skills func() []skills.Skill

	mtimesMu sync.Mutex
	mtimes   map[string]int64 // last-seen read mtimes (stale-edit guard)
}

// AskQuestion / AskAnswer drive the ask tool.
type AskQuestion struct {
	Question string
	Header   string
	Options  []string
}

type AskAnswer struct {
	Answer  string `json:"answer"`
	Index   int    `json:"index"`
	Aborted bool   `json:"aborted,omitempty"`
}

// Registry holds tool implementations.
type Registry struct {
	mu   sync.RWMutex
	defs map[string]Def
	impl map[string]func(ctx *Context, args map[string]any) Result
}

// NewRegistry returns a registry with all built-in tools.
func NewRegistry() *Registry {
	r := &Registry{defs: map[string]Def{}, impl: map[string]func(*Context, map[string]any) Result{}}
	registerRead(r)
	registerWrite(r)
	registerEdit(r)
	registerPatch(r)
	registerBash(r)
	registerBashOutput(r)
	registerKillShell(r)
	registerGlob(r)
	registerGrep(r)
	registerLs(r)
	registerFetch(r)
	registerTodo(r)
	registerTask(r)
	registerDiagnostics(r)
	registerAsk(r)
	registerToolSearch(r)
	registerRepoMap(r)
	registerSkill(r)
	return r
}

// Names returns sorted active (non-deferred) tool names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.defs))
	for n, d := range r.defs {
		if !d.Deferred {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// AllNames returns sorted names of all registered tools (both active and deferred).
func (r *Registry) AllNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.defs))
	for n := range r.defs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Get returns a tool's definition.
func (r *Registry) Get(name string) (Def, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.defs[name]
	return d, ok
}

// Defs returns all active (non-deferred) definitions sorted by name.
func (r *Registry) Defs() []Def {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.defs))
	for n, d := range r.defs {
		if !d.Deferred {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]Def, 0, len(names))
	for _, n := range names {
		out = append(out, r.defs[n])
	}
	return out
}

// DeferredDefs returns all deferred definitions sorted by name.
func (r *Registry) DeferredDefs() []Def {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.defs))
	for n, d := range r.defs {
		if d.Deferred {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]Def, 0, len(names))
	for _, n := range names {
		out = append(out, r.defs[n])
	}
	return out
}

// Activate promotes deferred tools to active so they appear in Defs().
// Returns the definitions that were newly activated, sorted by name.
func (r *Registry) Activate(names ...string) []Def {
	r.mu.Lock()
	defer r.mu.Unlock()
	var activated []Def
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		d, ok := r.defs[n]
		if !ok || !d.Deferred {
			continue
		}
		d.Deferred = false
		r.defs[n] = d
		activated = append(activated, d)
	}
	sort.Slice(activated, func(i, j int) bool { return activated[i].Name < activated[j].Name })
	return activated
}

// SearchTools searches registered tools by query (case-insensitive token match
// against name, server, and description), returning matching active and deferred
// definitions up to limit (default 20 when limit <= 0).
func (r *Registry) SearchTools(query string, limit int) (active []Def, deferred []Def) {
	if limit <= 0 {
		limit = 20
	}
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(tokens) == 1 && tokens[0] == "*" {
		tokens = nil
	}

	r.mu.RLock()
	all := make([]Def, 0, len(r.defs))
	for _, d := range r.defs {
		all = append(all, d)
	}
	r.mu.RUnlock()

	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })

	for _, d := range all {
		if !toolMatchesTokens(d, tokens) {
			continue
		}
		if d.Deferred {
			if len(deferred) < limit {
				deferred = append(deferred, d)
			}
		} else {
			if len(active) < limit {
				active = append(active, d)
			}
		}
	}
	return active, deferred
}

func toolMatchesTokens(d Def, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	hay := strings.ToLower(d.Name + " " + d.Server + " " + d.Description)
	for _, tok := range tokens {
		if !strings.Contains(hay, tok) {
			return false
		}
	}
	return true
}

// Run executes a tool by name with raw JSON args.
func (r *Registry) Run(ctx *Context, name, rawArgs string) Result {
	return r.RunWithAllowedPaths(ctx, name, rawArgs, nil)
}

// RunWithAllowedPaths applies an approval only while this call executes.
// Ordinary calls can run concurrently. A scoped grant runs exclusively so
// another call cannot observe its temporary workspace access.
func (r *Registry) RunWithAllowedPaths(ctx *Context, name, rawArgs string, allowedPaths []string) Result {
	return r.RunWithCall(ctx, "", name, rawArgs, allowedPaths)
}

// RunWithCall executes a tool with optional per-call CallID metadata (used to
// deterministically correlate delegated subagent sessions with their parent
// tool call without mutating shared Context state across parallel calls).
func (r *Registry) RunWithCall(ctx *Context, callID, name, rawArgs string, allowedPaths []string) Result {
	if ctx == nil {
		return r.run(ctx, callID, name, rawArgs)
	}
	if len(allowedPaths) == 0 {
		ctx.workspaceMu.RLock()
		defer ctx.workspaceMu.RUnlock()
	} else {
		ctx.workspaceMu.Lock()
		defer ctx.workspaceMu.Unlock()
		ctx.dirsMu.RLock()
		original := append([]string(nil), ctx.AdditionalDirs...)
		ctx.dirsMu.RUnlock()
		ctx.SetAdditionalDirs(append(append([]string(nil), original...), allowedPaths...))
		defer ctx.SetAdditionalDirs(original)
	}
	return r.run(ctx, callID, name, rawArgs)
}

func (r *Registry) run(ctx *Context, callID, name, rawArgs string) Result {
	if err := ctx.GoContext().Err(); err != nil {
		return Result{IsErr: true, Output: "tool canceled: " + err.Error()}
	}
	r.mu.RLock()
	impl, ok := r.impl[name]
	d, hasDef := r.defs[name]
	r.mu.RUnlock()
	if !ok {
		return Result{IsErr: true, Output: fmt.Sprintf("unknown tool %q", name)}
	}
	if hasDef && d.Deferred {
		r.Activate(name)
	}
	args, err := parseArgs(rawArgs)
	if err != nil {
		return Result{IsErr: true, Output: fmt.Sprintf("invalid arguments: %v", err)}
	}
	if callID != "" && name == "task" {
		args[internalCallIDArg] = callID
	}
	result := impl(ctx, args)
	result.Output = ctx.replaySafe(name, strings.ToValidUTF8(result.Output, "\uFFFD"))
	return result
}

func (c *Context) GoContext() context.Context {
	if c != nil && c.ExecutionContext != nil {
		return c.ExecutionContext
	}
	return context.Background()
}

func (c *Context) SetAdditionalDirs(dirs []string) {
	c.dirsMu.Lock()
	c.AdditionalDirs = append([]string(nil), dirs...)
	c.dirsMu.Unlock()
}

// Add registers an external or dynamic tool (for example from MCP servers).
func (r *Registry) Add(d Def, impl func(*Context, map[string]any) Result) {
	r.add(d, impl)
}

// AddDeferred registers a tool whose full schema is deferred until activated via tool_search.
func (r *Registry) AddDeferred(d Def, impl func(*Context, map[string]any) Result) {
	d.Deferred = true
	r.add(d, impl)
}

func (r *Registry) add(d Def, impl func(*Context, map[string]any) Result) {
	r.mu.Lock()
	r.defs[d.Name] = d
	r.impl[d.Name] = impl
	r.mu.Unlock()
}

// ShouldDeferMCPTools reports whether MCP tool schemas should be registered as
// deferred (loaded on demand via tool_search) rather than eagerly.
func ShouldDeferMCPTools(total int) bool {
	if v := strings.TrimSpace(os.Getenv("AFFER_LAZY_MCP")); v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	return total > 6
}

func registerToolSearch(r *Registry) {
	r.add(Def{
		Name:        "tool_search",
		Description: "Search and activate deferred tools (e.g. MCP) for subsequent rounds.",
		Params: objSchema(map[string]any{
			"query": strP("Search query (optional if names given)"),
			"names": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Exact tool names to activate",
			},
			"activate": map[string]any{
				"type":        "boolean",
				"description": "Activate matches (default true)",
			},
		}),
	}, func(_ *Context, args map[string]any) Result {
		activate := true
		if v, ok := args["activate"].(bool); ok {
			activate = v
		}
		var exactNames []string
		switch raw := args["names"].(type) {
		case []any:
			for _, item := range raw {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					exactNames = append(exactNames, strings.TrimSpace(s))
				}
			}
		case []string:
			for _, s := range raw {
				if strings.TrimSpace(s) != "" {
					exactNames = append(exactNames, strings.TrimSpace(s))
				}
			}
		case string:
			for _, s := range strings.Split(raw, ",") {
				if t := strings.TrimSpace(s); t != "" {
					exactNames = append(exactNames, t)
				}
			}
		}

		var matched []Def
		var toActivate []string
		if len(exactNames) > 0 {
			seen := make(map[string]bool, len(exactNames))
			for _, name := range exactNames {
				if seen[name] {
					continue
				}
				seen[name] = true
				if d, ok := r.Get(name); ok {
					matched = append(matched, d)
					if d.Deferred {
						toActivate = append(toActivate, d.Name)
					}
				}
			}
		} else {
			query := argStr(args, "query")
			active, deferred := r.SearchTools(query, 20)
			for _, d := range deferred {
				matched = append(matched, d)
				toActivate = append(toActivate, d.Name)
			}
			matched = append(matched, active...)
		}

		var activatedCount int
		if activate && len(toActivate) > 0 {
			activated := r.Activate(toActivate...)
			activatedCount = len(activated)
		}

		if len(matched) == 0 {
			deferred := r.DeferredDefs()
			if len(deferred) == 0 {
				return Result{Output: "No matching tools found (no deferred tools are registered)."}
			}
			names := make([]string, 0, len(deferred))
			for _, d := range deferred {
				names = append(names, d.Name)
			}
			return Result{Output: "No matching tools found. Available deferred tools: " + strings.Join(names, ", ")}
		}

		var b strings.Builder
		fmt.Fprintf(&b, "Found %d tool(s)", len(matched))
		if activate {
			fmt.Fprintf(&b, " (%d newly activated)", activatedCount)
		}
		b.WriteString(":\n")
		for _, d := range matched {
			fmt.Fprintf(&b, "\n### %s", d.Name)
			if d.Server != "" {
				fmt.Fprintf(&b, " (server: %s)", d.Server)
			}
			b.WriteByte('\n')
			if d.Description != "" {
				b.WriteString(d.Description)
				b.WriteByte('\n')
			}
			if d.Params != nil {
				if schemaBytes, err := json.MarshalIndent(d.Params, "", "  "); err == nil {
					b.WriteString("Parameters:\n")
					b.Write(schemaBytes)
					b.WriteByte('\n')
				}
			}
		}
		return Result{Output: strings.TrimSpace(b.String())}
	})
}

func strP(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func objSchema(props map[string]any, required ...string) map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   toAny(required),
	}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// argStr / argInt / argBool helpers with aliases.
func argStr(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k].(string); ok {
			return v
		}
	}
	return ""
}

func argInt(args map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := args[k].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		}
	}
	return 0, false
}

func argBool(args map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := args[k].(bool); ok && v {
			return true
		}
	}
	return false
}

func argAny(args map[string]any, key string) any { return args[key] }

// utf8Prefix truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func utf8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// utf8Suffix keeps the trailing at most maxBytes of s without splitting a multi-byte UTF-8 rune.
func utf8Suffix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// truncatedOutput cuts long output with an explicit marker on UTF-8 rune boundaries.
func truncatedOutput(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	marker := fmt.Sprintf("\n[... %d bytes truncated; narrow the request or save output to a file ...]\n", len(s))
	if len(marker) >= limit {
		return utf8Prefix(marker, limit)
	}
	budget := limit - len(marker)
	head := budget * 2 / 3
	tail := budget - head
	prefix := utf8Prefix(s, head)
	suffix := utf8Suffix(s, tail)
	dropped := len(s) - len(prefix) - len(suffix)
	if dropped <= 0 {
		return s
	}
	return prefix + fmt.Sprintf("\n[... %d bytes truncated; narrow the request or save output to a file ...]\n", dropped) + suffix
}

// normalizeMSYSDrive translates MSYS/Git-Bash paths like "/c/Users/foo" or "/c"
// into Windows drive paths ("C:\Users\foo", "C:\"). Non-matching paths are returned unchanged.
func normalizeMSYSDrive(p string) string {
	if len(p) < 2 || p[0] != '/' {
		return p
	}
	drive := p[1]
	isASCIIAlpha := (drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')
	if !isASCIIAlpha {
		return p
	}
	if len(p) == 2 {
		return strings.ToUpper(string(drive)) + `:\`
	}
	if p[2] != '/' {
		return p
	}
	rest := strings.ReplaceAll(p[3:], "/", `\`)
	return strings.ToUpper(string(drive)) + `:\` + rest
}

// snapshotBefore records the current on-disk state before a mutation. Like
// OnFileWrite, snapshot failures are advisory: hooks are best-effort and must
// not change the tool's result (the permission engine still gates the edit).
func (c *Context) snapshotBefore(path string) {
	if c != nil && c.OnBeforeFileWrite != nil {
		c.OnBeforeFileWrite(c.SessionID, path)
	}
}

// CheckWorkspace returns an error when p resolves outside Root and every
// AdditionalDirs entry. The permission engine gates such paths before a tool
// runs; this is the tool-side backstop, so a resolver bug cannot write out of
// bounds.
func (c *Context) CheckWorkspace(p string) error {
	if c == nil || c.Root == "" || p == "" {
		return nil
	}
	root := paths.CanonicalPath(c.Root)
	canon := p
	if !filepath.IsAbs(canon) {
		canon = filepath.Join(root, canon)
	}
	canon = paths.CanonicalPath(canon)
	if pathInside(root, canon) {
		return nil
	}
	c.dirsMu.RLock()
	dirs := append([]string(nil), c.AdditionalDirs...)
	c.dirsMu.RUnlock()
	for _, d := range dirs {
		if strings.TrimSpace(d) != "" && pathInside(paths.CanonicalPath(d), canon) {
			return nil
		}
	}
	return fmt.Errorf("path %q escapes the workspace root %q", p, c.Root)
}

func pathInside(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func absPath(ctx *Context, p string) string {
	root := ""
	if ctx != nil && ctx.Root != "" {
		root = filepath.Clean(ctx.Root)
	}
	if p == "" {
		return root
	}
	if runtime.GOOS == "windows" {
		if converted := normalizeMSYSDrive(p); converted != p {
			return filepath.Clean(converted)
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	rel := filepath.FromSlash(p)
	if root == "" {
		return filepath.Clean(rel)
	}
	return filepath.Join(root, rel)
}

func (c *Context) walker() paths.WorkspaceWalker {
	if c != nil && c.Walker != nil {
		return c.Walker
	}
	return paths.DefaultWalker()
}

// compilePathPolicy returns a compiled PathPolicy for a single traversal.
// When ReadPolicy was pre-compiled by the permission engine and no custom
// CanReadPath override differs from it, ReadPolicy is reused directly; when
// AdditionalDirs was updated dynamically (e.g. RunWithAllowedPaths), a fresh
// compiled policy incorporates the active directories once for the whole walk.
func (c *Context) compilePathPolicy() *paths.PathPolicy {
	if c == nil {
		return nil
	}
	c.dirsMu.RLock()
	dirs := append([]string(nil), c.AdditionalDirs...)
	c.dirsMu.RUnlock()
	if c.ReadPolicy != nil {
		return c.ReadPolicy.WithAdditionalDirs(dirs)
	}
	return paths.CompilePathPolicy(paths.PathPolicyConfig{
		Root:           c.Root,
		AdditionalDirs: dirs,
		FallbackCheck:  c.CanReadPath,
	})
}

// ResolvePath applies the tool path conventions for permission checks too.
func ResolvePath(root, p string) string {
	return absPath(&Context{Root: root}, p)
}
