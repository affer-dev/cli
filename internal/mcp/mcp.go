// Package mcp implements affer's Model Context Protocol client.
package mcp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/procenv"
	"github.com/affer-dev/affer/internal/version"
)

const (
	protocolVersion   = "2024-11-05"
	callTimeout       = 30 * time.Second
	defaultInitBudget = 1500 * time.Millisecond
	// maxTruncate is a memory bound on one tool result. The tool registry
	// shortens results for the model and saves the full text to a file, so
	// this cap only stops pathological outputs.
	maxTruncate = 1 << 20
	// maxListPages bounds tools/list and prompts/list pagination.
	maxListPages       = 32
	maxRPCMessageBytes = 16 * 1024 * 1024
	// maxToolNameLen and the [a-zA-Z0-9_-] alphabet are what the Anthropic,
	// OpenAI and Gemini APIs all accept for tool names.
	maxToolNameLen = 64
	// stderrTailBytes is how much of a stdio server's stderr is kept for
	// error messages.
	stderrTailBytes = 2048
	// cancelNoticeTimeout bounds the best-effort notifications/cancelled send.
	cancelNoticeTimeout = 5 * time.Second
)

// ServerConfig describes one MCP server.
type ServerConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"` // "stdio" | "http" | "sse"
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
}

// PromptArgument describes one positional/named argument for an MCP prompt.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Prompt is a discovered MCP prompt exposed as a slash command (<server>:<prompt>).
type Prompt struct {
	Name        string
	Server      string
	Description string
	Arguments   []PromptArgument
}

// Tool is a discovered MCP tool.
type Tool struct {
	// Name is the prefixed, sanitized name exposed to models:
	// mcp__<server>__<tool>, matching ^[a-zA-Z0-9_-]{1,64}$.
	Name        string
	Server      string
	Description string
	Schema      map[string]any
	// OriginalName is the tool name as the server lists it.
	OriginalName string
}

// Conn is one live server connection.
type Conn struct {
	cfg        ServerConfig
	tools      []Tool
	prompts    []Prompt
	byName     map[string]string // exposed tool name -> server tool name
	pending    map[int64]chan rpcResult
	pendMu     sync.Mutex
	readErr    error // set (under pendMu) once the stdio read loop has stopped
	seq        int64
	mu         sync.Mutex
	writeMu    sync.Mutex
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	cmd        *exec.Cmd
	pg         *procenv.ProcessGroup
	stderr     tailBuffer
	sessionID  string // http/sse
	httpClient *http.Client
	reinitMu   sync.Mutex
	closed     bool
	closedCh   chan struct{}
}

// tailBuffer keeps the last stderrTailBytes written to it.
type tailBuffer struct {
	mu   sync.Mutex
	buf  []byte
	done chan struct{} // closed when the writer reaches EOF; nil if unused
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if extra := len(t.buf) - stderrTailBytes; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
	}
	return len(p), nil
}

// String returns the retained tail. When wait is set and the stream is
// still open, it first waits briefly for the writer to finish, so output a
// crashing server wrote just before exiting is included.
func (t *tailBuffer) String(wait bool) string {
	if wait && t.done != nil {
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-t.done:
		case <-timer.C:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := string(t.buf)
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:] // the cut may split a rune
	}
	return strings.TrimSpace(strings.ToValidUTF8(s, "�"))
}

// withStderr appends the server's recent stderr output to err, which is
// usually the only clue to why a stdio server failed to start or crashed.
func (c *Conn) withStderr(err error, wait bool) error {
	if err == nil || c.cmd == nil {
		return err
	}
	if tail := c.stderr.String(wait); tail != "" {
		return fmt.Errorf("%w\nserver stderr (last %d bytes max):\n%s", err, stderrTailBytes, tail)
	}
	return err
}

// Alive reports whether the connection is open and its transport has not failed.
func (c *Conn) Alive() bool {
	if c == nil {
		return false
	}
	c.pendMu.Lock()
	defer c.pendMu.Unlock()
	return !c.closed && c.readErr == nil
}

// transportError wraps a transport/EOF/broken-pipe failure so callers can
// distinguish server crashes from application RPCError or context cancellation.
type transportError struct {
	err error
}

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func isTransportCrash(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	var te *transportError
	return errors.As(err, &te)
}

type rpcResult struct {
	result  json.RawMessage
	err     *RPCError
	connErr error
}

// RPCError is a JSON-RPC error from the server.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

const (
	maxRapidRestarts = 3
	restartWindow    = 60 * time.Second
)

type serverRestartState struct {
	mu             sync.Mutex // serializes reconnects per server
	recentRestarts []time.Time
}

var (
	connectServer = Connect
	closeMCPConn  = func(conn *Conn) error { return conn.Close() }
)

// Client manages all MCP servers.
type Client struct {
	mu          sync.Mutex
	closed      bool
	closeGen    uint64
	closeCtx    context.Context
	closeCancel context.CancelFunc
	conns       map[string]*Conn
	cfgs        map[string]ServerConfig
	restarts    map[string]*serverRestartState
	initBudget  time.Duration
	cachedIndex *toolIndex
	indexGen    uint64
}

// NewClient creates an empty client.
func NewClient() *Client {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Client{
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		conns:       map[string]*Conn{},
		cfgs:        map[string]ServerConfig{},
		restarts:    map[string]*serverRestartState{},
	}
}

func (c *Client) ensureLifecycleCtxLocked() context.Context {
	if c.closeCtx == nil || c.closeCtx.Err() != nil {
		c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
	}
	return c.closeCtx
}

func withLifecycleTimeout(parent, closeCtx context.Context, timeout time.Duration) (context.Context, func()) {
	cctx, cancel := context.WithTimeout(parent, timeout)
	if closeCtx.Err() != nil {
		cancel()
		return cctx, cancel
	}
	stop := context.AfterFunc(closeCtx, cancel)
	return cctx, func() {
		stop()
		cancel()
	}
}

// ConnectAll connects every enabled server with a per-server init budget.
func (c *Client) ConnectAll(ctx context.Context, cfgs []ServerConfig, initBudget time.Duration) map[string]error {
	if initBudget <= 0 {
		initBudget = defaultInitBudget
	}
	if env := os.Getenv("AFFER_MCP_INIT_BUDGET"); env != "" {
		if ms, err := strconv.Atoi(env); err == nil && ms > 0 {
			initBudget = time.Duration(ms) * time.Millisecond
		}
	}
	c.mu.Lock()
	c.closed = false
	closeCtx := c.ensureLifecycleCtxLocked()
	gen := c.closeGen
	c.initBudget = initBudget
	if c.conns == nil {
		c.conns = map[string]*Conn{}
	}
	if c.cfgs == nil {
		c.cfgs = map[string]ServerConfig{}
	}
	if c.restarts == nil {
		c.restarts = map[string]*serverRestartState{}
	}
	for _, cfg := range cfgs {
		if !cfg.Disabled {
			c.cfgs[cfg.Name] = cfg
		}
	}
	c.cachedIndex = nil
	c.indexGen++
	c.mu.Unlock()

	var wg sync.WaitGroup
	var mu sync.Mutex
	errs := map[string]error{}
	for _, cfg := range cfgs {
		if cfg.Disabled {
			continue
		}
		wg.Add(1)
		go func(cfg ServerConfig) {
			defer wg.Done()
			cctx, cancel := withLifecycleTimeout(ctx, closeCtx, initBudget)
			defer cancel()
			conn, err := connectServer(cctx, cfg)
			if err != nil {
				mu.Lock()
				errs[cfg.Name] = err
				mu.Unlock()
				return
			}
			c.mu.Lock()
			if c.closed || c.closeGen != gen {
				c.mu.Unlock()
				_ = conn.Close()
				return
			}
			prev := c.conns[cfg.Name]
			c.conns[cfg.Name] = conn
			c.cachedIndex = nil
			c.indexGen++
			c.mu.Unlock()
			if prev != nil && prev != conn {
				_ = prev.Close()
			}
		}(cfg)
	}
	wg.Wait()
	mu.Lock()
	errsCopy := errs
	mu.Unlock()
	return errsCopy
}

// Close closes all server connections managed by Client.
func (c *Client) Close() map[string]error {
	c.mu.Lock()
	c.closed = true
	c.closeGen++
	closeCancel := c.closeCancel
	c.closeCancel = nil
	conns := make(map[string]*Conn, len(c.conns))
	for k, v := range c.conns {
		conns[k] = v
	}
	c.conns = map[string]*Conn{}
	c.cachedIndex = nil
	c.indexGen++
	c.mu.Unlock()
	if closeCancel != nil {
		closeCancel()
	}
	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
	)
	errs := map[string]error{}
	for name, conn := range conns {
		if conn == nil {
			continue
		}
		wg.Add(1)
		go func(name string, conn *Conn) {
			defer wg.Done()
			if err := closeMCPConn(conn); err != nil {
				errMu.Lock()
				errs[name] = err
				errMu.Unlock()
			}
		}(name, conn)
	}
	wg.Wait()
	return errs
}

// Conn returns a named server connection, or nil if absent.
func (c *Client) Conn(name string) *Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conns[name]
}

// Tools returns all discovered MCP tools across all connected servers,
// ordered by server name. Names are unique across servers.
func (c *Client) Tools() []Tool {
	idx := c.index()
	out := make([]Tool, len(idx.tools))
	copy(out, idx.tools)
	return out
}

type toolRoute struct {
	server   string
	conn     *Conn
	original string
}

type toolIndex struct {
	tools []Tool
	route map[string]toolRoute
}

// index lists tools server by server in name order and caches the result until
// connections change (ConnectAll, reconnect, or Close).
func (c *Client) index() toolIndex {
	c.mu.Lock()
	if c.cachedIndex != nil {
		idx := *c.cachedIndex
		c.mu.Unlock()
		return idx
	}
	gen := c.indexGen
	servers := make([]string, 0, len(c.conns))
	for name := range c.conns {
		servers = append(servers, name)
	}
	conns := make(map[string]*Conn, len(c.conns))
	for k, v := range c.conns {
		conns[k] = v
	}
	c.mu.Unlock()

	sort.Strings(servers)
	idx := toolIndex{route: map[string]toolRoute{}}
	for _, server := range servers {
		conn := conns[server]
		for _, t := range conn.Tools() {
			if _, taken := idx.route[t.Name]; taken {
				t.Name = uniqueToolName(t.Name, func(n string) bool { _, ok := idx.route[n]; return ok })
			}
			idx.route[t.Name] = toolRoute{server: server, conn: conn, original: t.OriginalName}
			idx.tools = append(idx.tools, t)
		}
	}

	c.mu.Lock()
	if c.indexGen == gen {
		copyIdx := idx
		c.cachedIndex = &copyIdx
	}
	c.mu.Unlock()
	return idx
}

func (c *Client) restartStateFor(server string) *serverRestartState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restarts == nil {
		c.restarts = map[string]*serverRestartState{}
	}
	rs, ok := c.restarts[server]
	if !ok {
		rs = &serverRestartState{}
		c.restarts[server] = rs
	}
	return rs
}

func (c *Client) resetRestartCounter(server string) {
	rs := c.restartStateFor(server)
	rs.mu.Lock()
	rs.recentRestarts = nil
	rs.mu.Unlock()
}

// reconnectServer closes deadConn and establishes a fresh connection for server
// from retained config. Concurrent callers serialize per server so only one
// subprocess is spawned.
func (c *Client) reconnectServer(ctx context.Context, server string, deadConn *Conn) (*Conn, error) {
	rs := c.restartStateFor(server)
	rs.mu.Lock()
	defer rs.mu.Unlock()

	// Double-check if client was closed or another goroutine already replaced deadConn.
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp: client closed")
	}
	closeCtx := c.ensureLifecycleCtxLocked()
	gen := c.closeGen
	if cur := c.conns[server]; cur != nil && cur != deadConn && cur.Alive() {
		c.mu.Unlock()
		return cur, nil
	}
	cfg, hasCfg := c.cfgs[server]
	budget := c.initBudget
	c.mu.Unlock()

	if !hasCfg {
		return nil, fmt.Errorf("mcp: server %q has no stored configuration for reconnect", server)
	}
	if budget <= 0 {
		budget = defaultInitBudget
	}

	now := time.Now()
	cutoff := now.Add(-restartWindow)
	kept := rs.recentRestarts[:0]
	for _, ts := range rs.recentRestarts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	rs.recentRestarts = kept
	if len(rs.recentRestarts) >= maxRapidRestarts {
		if deadConn != nil {
			_ = deadConn.Close()
		}
		return nil, fmt.Errorf("mcp: server %q crashed repeatedly; restart throttled (%d restarts in %s)", server, maxRapidRestarts, restartWindow)
	}
	rs.recentRestarts = append(rs.recentRestarts, now)

	if deadConn != nil {
		_ = deadConn.Close()
	}

	cctx, cancel := withLifecycleTimeout(ctx, closeCtx, budget)
	defer cancel()
	fresh, err := connectServer(cctx, cfg)
	if err != nil {
		c.mu.Lock()
		if c.conns[server] == deadConn {
			delete(c.conns, server)
		}
		c.cachedIndex = nil
		c.indexGen++
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp: reconnect server %q failed: %w", server, err)
	}

	c.mu.Lock()
	if c.closed || c.closeGen != gen {
		c.mu.Unlock()
		_ = fresh.Close()
		return nil, fmt.Errorf("mcp: client closed")
	}
	prev := c.conns[server]
	c.conns[server] = fresh
	c.cachedIndex = nil
	c.indexGen++
	c.mu.Unlock()
	if prev != nil && prev != deadConn && prev != fresh {
		_ = prev.Close()
	}
	return fresh, nil
}

// CallTool routes a prefixed `mcp__<server>__<tool>` invocation to the matching server.
func (c *Client) CallTool(ctx context.Context, fullName string, args map[string]any) (string, error) {
	result, err := c.CallToolResult(ctx, fullName, args)
	return result.Text(), err
}

// CallToolResult routes a call without flattening its multimodal content,
// auto-reconnecting dead servers before send and restarting on mid-call crashes
// without re-executing potentially non-idempotent calls.
func (c *Client) CallToolResult(ctx context.Context, fullName string, args map[string]any) (ToolResult, error) {
	var server, original string
	var conn *Conn
	if r, ok := c.index().route[fullName]; ok && r.original != "" {
		server, conn, original = r.server, r.conn, r.original
	} else {
		if !strings.HasPrefix(fullName, "mcp__") {
			return ToolResult{}, fmt.Errorf("mcp: invalid prefixed tool name %q", fullName)
		}
		rest := strings.TrimPrefix(fullName, "mcp__")
		sep := strings.Index(rest, "__")
		if sep <= 0 {
			return ToolResult{}, fmt.Errorf("mcp: invalid prefixed tool name %q", fullName)
		}
		server = rest[:sep]
		conn = c.Conn(server)
		if conn == nil {
			var err error
			conn, err = c.reconnectServer(ctx, server, nil)
			if err != nil {
				return ToolResult{}, fmt.Errorf("mcp: server %q not connected: %w", server, err)
			}
		}
	}

	// Dead before send: transparently reconnect once before executing.
	if !conn.Alive() {
		fresh, err := c.reconnectServer(ctx, server, conn)
		if err != nil {
			return ToolResult{}, err
		}
		conn = fresh
	}

	var (
		res ToolResult
		err error
	)
	if original != "" {
		res, err = conn.callToolResult(ctx, original, args)
	} else {
		res, err = conn.CallToolResult(ctx, fullName, args)
	}
	if err == nil {
		c.resetRestartCounter(server)
		return res, nil
	}

	// Crash mid-call: do NOT blindly re-execute; restart for the next call.
	if isTransportCrash(err) && ctx.Err() == nil {
		if _, rerr := c.reconnectServer(ctx, server, conn); rerr != nil {
			return ToolResult{}, fmt.Errorf("mcp: server %q crashed mid-call (reconnect failed: %v): %w", server, rerr, err)
		}
		return ToolResult{}, fmt.Errorf("mcp: server %q crashed mid-call and was restarted (call was not retried): %w", server, err)
	}
	return ToolResult{}, err
}

// exposedToolName returns mcp__<server>__<tool> restricted to
// [a-zA-Z0-9_-]{1,64}. Other characters become '_'. When the name had to be
// changed or shortened, a hash of the original pair is appended so that
// distinct tools keep distinct names (e.g. "a.b" vs "a_b").
func exposedToolName(server, tool string) string {
	raw := "mcp__" + server + "__" + tool
	name := "mcp__" + cleanToolNamePart(server) + "__" + cleanToolNamePart(tool)
	if name == raw && len(name) <= maxToolNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(server + "\x00" + tool))
	suffix := "_" + hex.EncodeToString(sum[:4])
	if len(name) > maxToolNameLen-len(suffix) {
		name = name[:maxToolNameLen-len(suffix)]
	}
	return name + suffix
}

func cleanToolNamePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '_' || r == '-', 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// uniqueToolName appends _2, _3, ... (shortening the base to stay within
// maxToolNameLen) until taken reports the name free.
func uniqueToolName(base string, taken func(string) bool) string {
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("_%d", i)
		stem := base
		if len(stem) > maxToolNameLen-len(suffix) {
			stem = stem[:maxToolNameLen-len(suffix)]
		}
		if name := stem + suffix; !taken(name) {
			return name
		}
	}
}

// Prompts returns all discovered MCP prompts across all connected servers,
// ordered by server name.
func (c *Client) Prompts() []Prompt {
	c.mu.Lock()
	servers := make([]string, 0, len(c.conns))
	for name := range c.conns {
		servers = append(servers, name)
	}
	sort.Strings(servers)
	conns := make([]*Conn, 0, len(servers))
	for _, name := range servers {
		conns = append(conns, c.conns[name])
	}
	c.mu.Unlock()
	var out []Prompt
	for _, conn := range conns {
		out = append(out, conn.Prompts()...)
	}
	return out
}

// GetPrompt resolves an MCP prompt into expanded message text on the named server.
func (c *Client) GetPrompt(ctx context.Context, server, name string, args map[string]string) (string, error) {
	conn := c.Conn(server)
	if conn == nil {
		var err error
		conn, err = c.reconnectServer(ctx, server, nil)
		if err != nil {
			return "", fmt.Errorf("mcp: server %q not connected: %w", server, err)
		}
	}
	if !conn.Alive() {
		fresh, err := c.reconnectServer(ctx, server, conn)
		if err != nil {
			return "", err
		}
		conn = fresh
	}
	out, err := conn.GetPrompt(ctx, name, args)
	if err == nil {
		c.resetRestartCounter(server)
		return out, nil
	}
	if isTransportCrash(err) && ctx.Err() == nil {
		if _, rerr := c.reconnectServer(ctx, server, conn); rerr != nil {
			return "", fmt.Errorf("mcp: server %q crashed mid-call (reconnect failed: %v): %w", server, rerr, err)
		}
		return "", fmt.Errorf("mcp: server %q crashed mid-call and was restarted: %w", server, err)
	}
	return "", err
}

// Connect opens one server connection and performs the initialize handshake.
func Connect(ctx context.Context, cfg ServerConfig) (*Conn, error) {
	conn := &Conn{
		cfg:      cfg,
		pending:  map[int64]chan rpcResult{},
		closedCh: make(chan struct{}),
	}
	var err error
	switch cfg.Transport {
	case "", "stdio":
		err = conn.startStdio()
	case "http", "sse":
		err = conn.startHTTP()
	default:
		err = fmt.Errorf("unknown transport %q", cfg.Transport)
	}
	if err != nil {
		return nil, err
	}
	// initialize handshake
	initParams := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "affer", "version": version.Version},
	}
	initRaw, err := conn.rpc(ctx, "initialize", initParams)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if err := conn.notifyContext(ctx, "notifications/initialized", map[string]any{}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialized: %w", err)
	}
	if err := conn.listTools(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("tools/list: %w", err)
	}
	// Best-effort prompts/list only when server advertises prompts capability.
	var initInfo struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if json.Unmarshal(initRaw, &initInfo) == nil && initInfo.Capabilities["prompts"] != nil {
		_ = conn.listPrompts(ctx)
	}
	return conn, nil
}

func (c *Conn) startStdio() error {
	cmd := exec.Command(c.cfg.Command, c.cfg.Args...)
	cmd.Env = procenv.Merge(os.Environ(), c.cfg.Env)
	procenv.PrepareTree(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return err
	}
	c.cmd = cmd
	c.pg = procenv.AssignProcessGroup(cmd)
	c.stdin = stdin
	c.stdout = bufio.NewReaderSize(stdout, 1024*1024)
	c.stderr.done = make(chan struct{})
	go func() {
		defer close(c.stderr.done)
		_, _ = io.Copy(&c.stderr, stderr)
	}()
	go c.readLoop()
	return nil
}

func (c *Conn) readLoop() {
	for {
		line, err := readStdioMessage(c.stdout)
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  *RPCError       `json:"error"`
			}
			if json.Unmarshal([]byte(trimmed), &msg) == nil {
				rawID := strings.TrimSpace(string(msg.ID))
				hasID := len(rawID) > 0 && rawID != "null"
				if msg.Method == "ping" && hasID {
					reply, rerr := json.Marshal(struct {
						JSONRPC string          `json:"jsonrpc"`
						ID      json.RawMessage `json:"id"`
						Result  map[string]any  `json:"result"`
					}{
						JSONRPC: "2.0",
						ID:      json.RawMessage(rawID),
						Result:  map[string]any{},
					})
					if rerr == nil {
						c.sendPingReplyAsync(reply)
					}
				} else if msg.Method == "" && hasID {
					if id, perr := strconv.ParseInt(rawID, 10, 64); perr == nil {
						c.pendMu.Lock()
						ch, ok := c.pending[id]
						delete(c.pending, id)
						c.pendMu.Unlock()
						if ok {
							ch <- rpcResult{result: msg.Result, err: msg.Error}
						}
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.failPending(err)
			} else {
				c.failPending(io.EOF)
			}
			return
		}
	}
}

func (c *Conn) sendPingReplyAsync(reply []byte) {
	go func() {
		if c.closedCh != nil {
			select {
			case <-c.closedCh:
				return
			default:
			}
		}
		c.pendMu.Lock()
		closed := c.closed
		c.pendMu.Unlock()
		if closed {
			return
		}
		_ = c.write(context.Background(), 0, reply, false)
	}()
}

// Bound a single stdio frame before JSON decoding, including base64 payloads.
func readStdioMessage(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		part, err := r.ReadSlice('\n')
		if b.Len()+len(part) > maxRPCMessageBytes {
			return "", fmt.Errorf("MCP stdio message exceeds %d bytes", maxRPCMessageBytes)
		}
		_, _ = b.Write(part)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return b.String(), err
		}
	}
}

func (c *Conn) failPending(err error) {
	c.pendMu.Lock()
	if c.readErr == nil {
		c.readErr = err
	}
	for id, ch := range c.pending {
		ch <- rpcResult{connErr: err}
		delete(c.pending, id)
	}
	c.pendMu.Unlock()
}

func (c *Conn) nextID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	return c.seq
}

func (c *Conn) reinitializeHTTP(ctx context.Context) error {
	c.reinitMu.Lock()
	defer c.reinitMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// If another concurrent caller already re-established a fresh session ID,
	// skip duplicate initialize handshakes and let this caller retry directly.
	c.mu.Lock()
	alreadyReinit := c.sessionID != ""
	c.mu.Unlock()
	if alreadyReinit {
		return nil
	}
	initParams := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "affer", "version": version.Version},
	}
	if _, err := c.rpcOnce(ctx, "initialize", initParams); err != nil {
		return fmt.Errorf("re-initialize: %w", err)
	}
	if err := c.notifyContext(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("re-initialized: %w", err)
	}
	return nil
}

func (c *Conn) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	res, err := c.rpcOnce(ctx, method, params)
	if err != nil && method != "initialize" && errors.Is(err, errMCPSessionExpired) && ctx.Err() == nil {
		if rerr := c.reinitializeHTTP(ctx); rerr != nil {
			return nil, rerr
		}
		return c.rpcOnce(ctx, method, params)
	}
	return res, err
}

func (c *Conn) rpcOnce(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	id := c.nextID()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan rpcResult, 1)
	c.pendMu.Lock()
	if c.closed {
		c.pendMu.Unlock()
		return nil, fmt.Errorf("connection closed")
	}
	if c.readErr != nil {
		err := c.readErr
		c.pendMu.Unlock()
		return nil, &transportError{err: c.withStderr(err, true)}
	}
	c.pending[id] = ch
	c.pendMu.Unlock()
	defer func() {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		if ctx.Err() != nil && method != "initialize" {
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), cancelNoticeTimeout)
				defer cancel()
				_ = c.notifyContext(cancelCtx, "notifications/cancelled", map[string]any{"requestId": id, "reason": ctx.Err().Error()})
			}()
		}
	}()
	// HTTP writes include reading the response, and a stopped stdio server
	// can block a pipe write. Neither may prevent cancellation or Close.
	written := make(chan error, 1)
	go func() { written <- c.write(ctx, id, body, true) }()
	for {
		select {
		case r := <-ch:
			if r.connErr != nil {
				return nil, &transportError{err: c.withStderr(r.connErr, true)}
			}
			if r.err != nil {
				return nil, r.err
			}
			return r.result, nil
		case err := <-written:
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, &transportError{err: c.withStderr(err, true)}
			}
			written = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.closedCh:
			return nil, fmt.Errorf("connection closed")
		}
	}
}

func (c *Conn) write(ctx context.Context, reqID int64, body []byte, expectReply bool) error {
	if c.cfg.Transport == "" || c.cfg.Transport == "stdio" {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.stdin == nil {
			return fmt.Errorf("connection closed")
		}
		if _, err := c.stdin.Write(body); err != nil {
			return err
		}
		_, err := c.stdin.Write([]byte("\n"))
		return err
	}
	return c.httpWrite(ctx, reqID, body, expectReply)
}
func (c *Conn) notifyContext(ctx context.Context, method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal notify %s: %w", method, err)
	}
	return c.write(ctx, 0, body, false)
}

// Tools returns discovered tools.
func (c *Conn) Tools() []Tool { return c.tools }

// Prompts returns discovered MCP prompts on this connection.
func (c *Conn) Prompts() []Prompt { return c.prompts }

// GetPrompt fetches and concatenates text messages for a named MCP prompt.
func (c *Conn) GetPrompt(ctx context.Context, name string, args map[string]string) (string, error) {
	params := map[string]any{"name": name}
	if len(args) > 0 {
		params["arguments"] = args
	}
	res, err := c.rpc(ctx, "prompts/get", params)
	if err != nil {
		return "", err
	}
	var out struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, m := range out.Messages {
		switch content := m.Content.(type) {
		case string:
			appendPromptText(&b, content)
		case map[string]any:
			appendPromptBlock(&b, content)
		case []any:
			for _, item := range content {
				switch elem := item.(type) {
				case string:
					appendPromptText(&b, elem)
				case map[string]any:
					appendPromptBlock(&b, elem)
				}
			}
		}
	}
	return strings.TrimSpace(b.String()), nil
}

func appendPromptText(b *strings.Builder, s string) {
	if s == "" {
		return
	}
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString(s)
}

func appendPromptBlock(b *strings.Builder, m map[string]any) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	var block ContentBlock
	if json.Unmarshal(raw, &block) == nil {
		appendPromptText(b, block.text())
	}
}

// CallTool invokes an MCP tool and returns the text output.
func (c *Conn) CallTool(ctx context.Context, toolName string, args map[string]any) (string, error) {
	result, err := c.CallToolResult(ctx, toolName, args)
	return result.Text(), err
}

func (c *Conn) CallToolResult(ctx context.Context, toolName string, args map[string]any) (ToolResult, error) {
	if original, ok := c.byName[toolName]; ok {
		return c.callToolResult(ctx, original, args)
	}
	// strip the mcp__server__ prefix cleanly even if the tool name contains "__"
	local := toolName
	if pfx := "mcp__" + c.cfg.Name + "__"; c.cfg.Name != "" && strings.HasPrefix(toolName, pfx) {
		local = strings.TrimPrefix(toolName, pfx)
	} else if strings.HasPrefix(toolName, "mcp__") {
		rest := strings.TrimPrefix(toolName, "mcp__")
		if idx := strings.Index(rest, "__"); idx >= 0 {
			local = rest[idx+2:]
		}
	}
	return c.callToolResult(ctx, local, args)
}

func (c *Conn) callToolResult(ctx context.Context, local string, args map[string]any) (ToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := c.rpc(ctx, "tools/call", map[string]any{"name": local, "arguments": args})
	if err != nil {
		return ToolResult{}, err
	}
	var out ToolResult
	if err := json.Unmarshal(res, &out); err != nil {
		return ToolResult{}, err
	}
	if out.IsError {
		return out, fmt.Errorf("tool error: %s", out.Text())
	}
	return out, nil
}

func utf8CutPrefix(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func utf8CutSuffix(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// Close rejects all in-flight pending RPCs BEFORE killing the child process.
func (c *Conn) Close() error {
	c.pendMu.Lock()
	if c.closed {
		c.pendMu.Unlock()
		return nil
	}
	c.closed = true
	c.pendMu.Unlock()
	c.failPending(fmt.Errorf("connection closed"))
	if c.closedCh != nil {
		close(c.closedCh)
	}
	c.writeMu.Lock()
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	c.writeMu.Unlock()
	var err error
	if c.cmd != nil {
		waitDone := make(chan error, 1)
		go func() { waitDone <- c.cmd.Wait() }()
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case err = <-waitDone:
		case <-timer.C:
			c.pg.Kill(c.cmd)
			err = <-waitDone
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		c.pg.Release()
	}
	if c.stderr.done != nil {
		stderrTimer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-c.stderr.done:
		case <-stderrTimer.C:
		}
		if !stderrTimer.Stop() {
			select {
			case <-stderrTimer.C:
			default:
			}
		}
	}
	return err
}
