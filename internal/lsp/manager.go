package lsp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	lspMaxRapidRestarts = 3
	lspRestartWindow    = 60 * time.Second
	lspRestartTimeout   = 5 * time.Second
)

type lspRestartState struct {
	mu             sync.Mutex
	recentRestarts []time.Time
}

var (
	startServerWithRoot = StartWithRoot
	closeServerConn     = func(c *Conn) error { return c.Close() }
)

// Manager holds multiple named LSP server connections with bounded auto-restart.
type Manager struct {
	mu          sync.Mutex
	closed      bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
	conns       map[string]*Conn
	cfgs        map[string]ServerConfig
	restarts    map[string]*lspRestartState
	docLangs    map[string]string
	root        string
}

// NewManager creates an empty manager rooted at root.
func NewManager(root string) *Manager {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Manager{
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		conns:       map[string]*Conn{},
		cfgs:        map[string]ServerConfig{},
		restarts:    map[string]*lspRestartState{},
		docLangs:    map[string]string{},
		root:        root,
	}
}

func (m *Manager) lifecycleCtxLocked() context.Context {
	if m.closeCtx == nil {
		m.closeCtx, m.closeCancel = context.WithCancel(context.Background())
		if m.closed {
			m.closeCancel()
		}
	}
	return m.closeCtx
}

// StartAll connects every configured server concurrently.
func (m *Manager) StartAll(ctx context.Context, cfgs []ServerConfig) map[string]error {
	if ctx == nil {
		ctx = context.Background()
	}
	var wg sync.WaitGroup
	m.mu.Lock()
	if m.conns == nil {
		m.conns = map[string]*Conn{}
	}
	if m.cfgs == nil {
		m.cfgs = map[string]ServerConfig{}
	}
	if m.restarts == nil {
		m.restarts = map[string]*lspRestartState{}
	}
	if m.closed {
		m.mu.Unlock()
		return map[string]error{}
	}
	lifeCtx := m.lifecycleCtxLocked()
	for _, cfg := range cfgs {
		m.cfgs[cfg.Name] = cfg
	}
	root := m.root
	m.mu.Unlock()

	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lifeCtx, cancel)
	defer stop()

	var errMu sync.Mutex
	errs := map[string]error{}
	for _, cfg := range cfgs {
		wg.Add(1)
		go func(cfg ServerConfig) {
			defer wg.Done()
			conn, err := startServerWithRoot(startCtx, cfg, root)
			if err != nil {
				errMu.Lock()
				errs[cfg.Name] = err
				errMu.Unlock()
				return
			}
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				_ = conn.Close()
				return
			}
			prev := m.conns[cfg.Name]
			m.conns[cfg.Name] = conn
			m.mu.Unlock()
			if prev != nil && prev != conn {
				_ = prev.Close()
			}
		}(cfg)
	}
	wg.Wait()
	return errs
}

func (m *Manager) restartStateFor(name string) *lspRestartState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restarts == nil {
		m.restarts = map[string]*lspRestartState{}
	}
	rs, ok := m.restarts[name]
	if !ok {
		rs = &lspRestartState{}
		m.restarts[name] = rs
	}
	return rs
}

// ensureAlive returns a live connection for name, transparently restarting a
// crashed server from its stored ServerConfig within the bounded restart cap.
func (m *Manager) ensureAlive(name string, cur *Conn) (*Conn, bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false
	}
	m.mu.Unlock()
	if cur != nil && cur.Alive() {
		return cur, false
	}
	rs := m.restartStateFor(name)
	rs.mu.Lock()
	defer rs.mu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false
	}
	if latest := m.conns[name]; latest != nil && latest != cur && latest.Alive() {
		m.mu.Unlock()
		return latest, true
	}
	cfg, ok := m.cfgs[name]
	root := m.root
	baseCtx := m.lifecycleCtxLocked()
	m.mu.Unlock()
	if !ok {
		return cur, false
	}

	now := time.Now()
	cutoff := now.Add(-lspRestartWindow)
	kept := rs.recentRestarts[:0]
	for _, ts := range rs.recentRestarts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	rs.recentRestarts = kept
	if len(rs.recentRestarts) >= lspMaxRapidRestarts {
		if cur != nil {
			_ = cur.Close()
		}
		return nil, false
	}
	rs.recentRestarts = append(rs.recentRestarts, now)

	if cur != nil {
		_ = cur.Close()
	}

	ctx, cancel := context.WithTimeout(baseCtx, lspRestartTimeout)
	defer cancel()
	fresh, err := startServerWithRoot(ctx, cfg, root)
	if err != nil {
		m.mu.Lock()
		if m.conns[name] == cur {
			delete(m.conns, name)
		}
		m.mu.Unlock()
		return nil, false
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = fresh.Close()
		return nil, false
	}
	if prev := m.conns[name]; prev != nil && prev != cur && prev != fresh {
		if prev.Alive() {
			m.mu.Unlock()
			_ = fresh.Close()
			return prev, true
		}
		defer func(old *Conn) { _ = old.Close() }(prev)
	}
	m.conns[name] = fresh
	m.mu.Unlock()
	return fresh, true
}

// liveConns returns all connections, restarting any dead configured servers
// within the bounded restart cap.
func (m *Manager) liveConns() (map[string]*Conn, map[string]bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil
	}
	names := make(map[string]*Conn, len(m.conns)+len(m.cfgs))
	for k := range m.cfgs {
		names[k] = m.conns[k]
	}
	for k, v := range m.conns {
		names[k] = v
	}
	m.mu.Unlock()

	live := make(map[string]*Conn, len(names))
	restarted := map[string]bool{}
	type deadEntry struct {
		name string
		conn *Conn
	}
	var dead []deadEntry
	for name, conn := range names {
		if conn != nil && conn.Alive() {
			live[name] = conn
			continue
		}
		dead = append(dead, deadEntry{name: name, conn: conn})
	}
	if len(dead) == 1 {
		if c, wasRestarted := m.ensureAlive(dead[0].name, dead[0].conn); c != nil {
			live[dead[0].name] = c
			if wasRestarted {
				restarted[dead[0].name] = true
			}
		}
	} else if len(dead) > 1 {
		type restartResult struct {
			name         string
			conn         *Conn
			wasRestarted bool
		}
		results := make([]restartResult, len(dead))
		var wg sync.WaitGroup
		wg.Add(len(dead))
		for i, d := range dead {
			go func(idx int, de deadEntry) {
				defer wg.Done()
				c, wr := m.ensureAlive(de.name, de.conn)
				results[idx] = restartResult{name: de.name, conn: c, wasRestarted: wr}
			}(i, d)
		}
		wg.Wait()
		for _, r := range results {
			if r.conn != nil {
				live[r.name] = r.conn
				if r.wasRestarted {
					restarted[r.name] = true
				}
			}
		}
	}
	return live, restarted
}

// Conn returns the named connection, or nil.
func (m *Manager) Conn(name string) *Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conns[name]
}

// Conns returns all live connections.
func (m *Manager) Conns() map[string]*Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]*Conn, len(m.conns))
	for k, v := range m.conns {
		out[k] = v
	}
	return out
}

func (m *Manager) rememberLanguageID(uri, languageID string) {
	if uri == "" || languageID == "" {
		return
	}
	m.mu.Lock()
	if m.docLangs == nil {
		m.docLangs = map[string]string{}
	}
	m.docLangs[uri] = languageID
	m.mu.Unlock()
}

func (m *Manager) languageIDFor(uri string) string {
	m.mu.Lock()
	lang := m.docLangs[uri]
	m.mu.Unlock()
	if lang != "" {
		return lang
	}
	return inferLanguageID(uri)
}

// DidOpenAll broadcasts didOpen to every server, restarting dead ones first.
func (m *Manager) DidOpenAll(uri, languageID, text string) {
	if languageID != "" {
		m.rememberLanguageID(uri, languageID)
	} else {
		languageID = m.languageIDFor(uri)
	}
	conns, _ := m.liveConns()
	for _, c := range conns {
		_ = c.DidOpen(uri, languageID, text)
	}
}

// DidChangeAll broadcasts didChange to every server, restarting dead ones and
// re-opening the document on freshly restarted servers so diagnostics stay in sync.
func (m *Manager) DidChangeAll(uri, newText string) {
	conns, restarted := m.liveConns()
	lang := ""
	if len(restarted) > 0 {
		lang = m.languageIDFor(uri)
	}
	for name, c := range conns {
		if restarted[name] {
			_ = c.DidOpen(uri, lang, newText)
			continue
		}
		_ = c.DidChange(uri, newText)
	}
}

// DidSaveAll broadcasts didSave to every server, restarting dead ones first.
func (m *Manager) DidSaveAll(uri string) {
	conns, _ := m.liveConns()
	for _, c := range conns {
		_ = c.DidSave(uri)
	}
}

// Close shuts down every connection and prevents future restarts.
func (m *Manager) Close() map[string]error {
	m.mu.Lock()
	m.closed = true
	cancel := m.closeCancel
	snap := m.conns
	m.conns = map[string]*Conn{}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
	)
	errs := map[string]error{}
	for name, c := range snap {
		if c == nil {
			continue
		}
		wg.Add(1)
		go func(name string, c *Conn) {
			defer wg.Done()
			if err := closeServerConn(c); err != nil {
				errMu.Lock()
				errs[name] = err
				errMu.Unlock()
			}
		}(name, c)
	}
	wg.Wait()
	return errs
}

// GetDiagnostics returns an XML blob of diagnostics for path ("" for the
// whole project): <file_diagnostics> entries (path, severity, text), a
// <project_diagnostics> section listing all files with diagnostics, and a
// <diagnostic_summary> count line.
func (m *Manager) GetDiagnostics(path string) string {
	conns, _ := m.liveConns()
	names := make([]string, 0, len(conns))
	for name := range conns {
		names = append(names, name)
	}
	sort.Strings(names)

	type entry struct {
		server       string
		path         string
		severity     int
		text         string
		line, column int
	}
	byPath := map[string][]entry{}
	var pending []string
	selectedPath := ""
	if path != "" {
		selectedPath = NormalizeToRel(m.root, path)
	}
	for _, name := range names {
		c := conns[name]
		diagnostics, statuses := c.diagnosticSnapshot()
		if path != "" {
			if _, ok := statuses[selectedPath]; !ok {
				pending = append(pending, fmt.Sprintf("<diagnostic_status server=\"%s\" path=\"%s\">No diagnostic recheck received for this file; its state is unknown.</diagnostic_status>\n", xmlEscape(name), xmlEscape(selectedPath)))
			}
		} else if len(statuses) == 0 {
			pending = append(pending, fmt.Sprintf("<diagnostic_status server=\"%s\">No diagnostic results received; project state is unknown.</diagnostic_status>\n", xmlEscape(name)))
		}
		var statusPaths []string
		for rel := range statuses {
			statusPaths = append(statusPaths, rel)
		}
		sort.Strings(statusPaths)
		for _, rel := range statusPaths {
			s := statuses[rel]
			if s.fresh || path != "" && rel != selectedPath {
				continue
			}
			message := fmt.Sprintf("Awaiting diagnostic recheck for document version %d; do not infer that the file is error-free.", s.version)
			if s.received {
				message = fmt.Sprintf("Unversioned diagnostics received for document version %d; freshness is unverified. Recheck before inferring that the file is error-free.", s.version)
			}
			pending = append(pending, fmt.Sprintf("<diagnostic_status server=\"%s\" path=\"%s\">%s</diagnostic_status>\n", xmlEscape(name), xmlEscape(rel), message))
		}
		for rel, diags := range diagnostics {
			for _, d := range diags {
				byPath[rel] = append(byPath[rel], entry{name, rel, d.Severity, d.Message, d.Range.Start.Line + 1, d.Range.Start.Character + 1})
			}
		}
	}

	// Paths with diagnostics, sorted.
	allPaths := make([]string, 0, len(byPath))
	for p := range byPath {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	var b strings.Builder
	if len(conns) == 0 {
		pending = append(pending, "<diagnostic_status>No language servers are connected; diagnostic state is unknown.</diagnostic_status>\n")
	}
	for _, status := range pending {
		b.WriteString(status)
	}
	total := 0

	// Include actionable locations and messages for the requested file, or
	// every affected file when inspecting the whole project.
	fileTotal := 0
	selected := allPaths
	if path != "" {
		selected = []string{selectedPath}
	}
	for _, rel := range selected {
		if entries, ok := byPath[rel]; ok {
			for _, e := range entries {
				fmt.Fprintf(&b, "<file_diagnostics>\n<path>%s</path>\n<line>%d</line>\n<column>%d</column>\n<severity>%s</severity>\n<text>%s</text>\n</file_diagnostics>\n",
					xmlEscape(e.path), e.line, e.column, severityName(e.severity), xmlEscape(e.text))
			}
			fileTotal = len(entries)
		}
	}

	b.WriteString("<project_diagnostics>\n")
	if len(allPaths) == 0 {
		if len(pending) > 0 {
			b.WriteString("(no verified current diagnostics available)\n")
		} else {
			b.WriteString("(no diagnostics)\n")
		}
	} else {
		for _, p := range allPaths {
			n := len(byPath[p])
			fmt.Fprintf(&b, "<file path=\"%s\" count=\"%d\"/>\n", xmlEscape(p), n)
		}
	}
	b.WriteString("</project_diagnostics>\n")
	if path == "" {
		total = 0
		for _, p := range allPaths {
			total += len(byPath[p])
		}
	} else {
		total = fileTotal
	}

	statusNote := ""
	if len(pending) > 0 {
		statusNote = "; recheck pending or unverified"
	}
	fmt.Fprintf(&b, "<diagnostic_summary>%d diagnostic(s)%s%s</diagnostic_summary>\n",
		total, diagScope(path), statusNote)
	return b.String()
}

func diagScope(path string) string {
	if path == "" {
		return " across the project"
	}
	return ""
}

func severityName(s int) string {
	switch s {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "information"
	case 4:
		return "hint"
	default:
		return "unknown"
	}
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func xmlEscape(s string) string {
	return xmlEscaper.Replace(s)
}
