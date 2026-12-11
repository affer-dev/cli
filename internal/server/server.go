// Package server implements the local HTTP API (SPEC §9/§11.3).
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/version"
)

// ErrPermissionRequired is returned by headless Server runners when a tool requires interactive approval.
var ErrPermissionRequired = errors.New("permission_required")

// AgentRunner is the agent seam tests and the CLI inject.
type AgentRunner interface {
	RunSession(ctx context.Context, sessionID, prompt string) (<-chan schema.AgentEvent, error)
}

// RealAgent adapts *agent.Agent (whose RunSession takes attachments).
type RealAgent struct {
	A AgentLike
}

// AgentLike is the subset of *agent.Agent the server needs.
type AgentLike interface {
	RunSession(ctx context.Context, sessionID, prompt string, attachments []schema.AttachmentData) (<-chan schema.AgentEvent, error)
}

// RunSession implements AgentRunner.
func (r RealAgent) RunSession(ctx context.Context, sessionID, prompt string) (<-chan schema.AgentEvent, error) {
	return r.A.RunSession(ctx, sessionID, prompt, nil)
}

// ServerDeps wires the server's collaborators.
type ServerDeps struct {
	// Runner executes one prompt against a session.
	Runner AgentRunner
	// Store lists sessions and reads history; may be nil for tests.
	Store *store.Store
	// ProjectDir restricts visible sessions; sessions owned by other
	// directories are rejected with 403.
	ProjectDir string
	// TokenPath overrides the bearer-token file (tests); empty uses the
	// standard global config dir location.
	TokenPath string
}

// Server is the local HTTP API.
type Server struct {
	deps    ServerDeps
	token   atomic.Value // string
	tokenMu sync.Mutex
	handler http.Handler
}

// NewServerDeps constructs deps (used by the CLI).
func NewServerDeps(runner AgentRunner, st *store.Store, projectDir, tokenPath string) ServerDeps {
	return ServerDeps{Runner: runner, Store: st, ProjectDir: projectDir, TokenPath: tokenPath}
}

// New builds a Server, generating the bearer token if missing.
func New(deps ServerDeps) *Server {
	s := &Server{deps: deps}
	s.token.Store("")
	s.handler = s.routes()
	return s
}

// TokenPath resolves the token file location.
func (s *Server) TokenPath() string {
	if s.deps.TokenPath != "" {
		return s.deps.TokenPath
	}
	return defaultTokenPath()
}

const maxTokenFileBytes = 4 << 10 // 4 KiB

// loadToken reads (or creates with 0600) the bearer token file atomically.
func (s *Server) loadToken() (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if cur, _ := s.token.Load().(string); cur != "" {
		return cur, nil
	}
	path := s.TokenPath()
	readExisting := func() (string, bool, error) {
		info, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		if !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("server token path %s is not a regular file", path)
		}
		if info.Size() > maxTokenFileBytes {
			return "", false, fmt.Errorf("server token file %s exceeds %d bytes", path, maxTokenFileBytes)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			if err := os.Chmod(path, 0o600); err != nil {
				return "", false, err
			}
		}
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		defer f.Close()
		if fi, err := f.Stat(); err != nil {
			return "", false, err
		} else if !fi.Mode().IsRegular() {
			return "", false, fmt.Errorf("server token path %s is not a regular file", path)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes+1))
		if err != nil {
			return "", false, err
		}
		if len(data) > maxTokenFileBytes {
			return "", false, fmt.Errorf("server token file %s exceeds %d bytes", path, maxTokenFileBytes)
		}
		tok := strings.TrimSpace(string(data))
		if tok == "" {
			return "", false, nil
		}
		s.token.Store(tok)
		return tok, true, nil
	}
	if tok, ok, err := readExisting(); err != nil {
		return "", err
	} else if ok {
		return tok, nil
	}
	tok, err := newToken()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if existing, ok, rerr := readExisting(); rerr != nil {
				return "", rerr
			} else if ok {
				return existing, nil
			}
			// Empty/corrupt existing token file: overwrite safely.
			if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
				return "", err
			}
			s.token.Store(tok)
			return tok, nil
		}
		return "", err
	}
	_, werr := f.WriteString(tok + "\n")
	cerr := f.Close()
	if werr != nil {
		return "", werr
	}
	if cerr != nil {
		return "", cerr
	}
	s.token.Store(tok)
	return tok, nil
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/sessions", s.auth(s.handleSessions))
	mux.HandleFunc("/run", s.auth(s.handleRun))
	mux.HandleFunc("/sessions/", s.auth(s.handleSessionSub))
	return mux
}

// Handler returns the HTTP handler (for httptest).
func (s *Server) Handler() http.Handler { return s.handler }

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// auth enforces the bearer token; missing/invalid = 401.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, _ := s.token.Load().(string)
		if tok == "" {
			t, err := s.loadToken()
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "token_unavailable")
				return
			}
			tok = t
		}
		got := bearerToken(r)
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

func sameProjectDir(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return a == b
	}
	ca := paths.CanonicalPath(a)
	cb := paths.CanonicalPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// allowsProject reports whether the server is permitted to access a session
// belonging to sessionProjectDir. An unbound server (ProjectDir == "", e.g.
// `serve --no-project`) may access sessions from any project; a project-scoped
// server may only access sessions matching its configured ProjectDir.
func (s *Server) allowsProject(sessionProjectDir string) bool {
	return s.deps.ProjectDir == "" || sameProjectDir(sessionProjectDir, s.deps.ProjectDir)
}

func clampLimit(n, def int) int {
	if n <= 0 {
		return def
	}
	if n > 200 {
		return 200
	}
	return n
}

func clampOffset(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusBadRequest, "body_too_large")
		} else {
			writeErr(w, http.StatusBadRequest, "invalid_json")
		}
		return false
	}
	return true
}

// handleHealth is unauthenticated.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "affer-server", "version": version.Version})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if s.deps.Store == nil {
		writeErr(w, http.StatusServiceUnavailable, "no_store")
		return
	}
	q := r.URL.Query()
	includeArch := q.Get("archived") == "1" || q.Get("archived") == "true"
	archivedOnly := q.Get("archived_only") == "1" || q.Get("archived_only") == "true"
	pinnedOnly := q.Get("pinned") == "1" || q.Get("pinned") == "true"
	// ?all=1 is only meaningful for the unbound (serve --no-project) mode; a
	// project-scoped server must not leak sessions from other workspaces.
	allProj := s.deps.ProjectDir == "" && (q.Get("all") == "1" || q.Get("all") == "true")
	limit := 100
	if l := q.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			if n > 200 {
				n = 200
			}
			limit = n
		}
	}
	sessions, err := s.deps.Store.ListSessionsWithFilter(store.ListSessionsFilter{
		ProjectDir:      s.deps.ProjectDir,
		AllProjects:     allProj,
		IncludeArchived: includeArch || archivedOnly,
		ArchivedOnly:    archivedOnly,
		PinnedOnly:      pinnedOnly,
		Limit:           limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sessions == nil {
		sessions = []*schema.Session{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sessions)
}

// handleSessionSub serves /sessions/{id} and subresources (messages, turns, items, queue, archive, unarchive, pin, fork).
func (s *Server) handleSessionSub(w http.ResponseWriter, r *http.Request) {
	if s.deps.Store == nil {
		writeErr(w, http.StatusServiceUnavailable, "no_store")
		return
	}
	// Every POST body here is a small JSON document; cap it so a client cannot
	// exhaust memory before decoding.
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	}
	rest := strings.TrimPrefix(r.URL.Path, "/sessions/")
	id := rest
	sub := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		id = rest[:i]
		sub = rest[i+1:]
	}
	if id == "" {
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	switch sub {
	case "", "messages", "turns", "items", "queue", "archive", "unarchive", "pin", "fork":
	default:
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}

	sess, err := s.deps.Store.GetSession(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found")
		} else {
			writeErr(w, http.StatusInternalServerError, "session_lookup_failed")
		}
		return
	}
	if !s.allowsProject(sess.ProjectDir) {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}

	q := r.URL.Query()
	parseIntParam := func(key string, def int) int {
		if v := q.Get(key); v != "" {
			if n, convErr := strconv.Atoi(v); convErr == nil {
				return n
			}
		}
		return def
	}

	switch sub {
	case "", "messages":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		history, err := s.deps.Store.History(id, true)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := map[string]any{"session": sess, "messages": history}
		if sub == "" {
			if st, serr := s.deps.Store.GetProjectionState(id); serr == nil {
				resp["projection"] = st
			}
			if children, cerr := s.deps.Store.ListSpawnChildren(id); cerr == nil && len(children) > 0 {
				resp["spawn_children"] = children
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)

	case "turns":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		page, err := s.deps.Store.ListTurns(id, clampLimit(parseIntParam("limit", 50), 50), clampOffset(parseIntParam("offset", 0)))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)

	case "items":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		page, err := s.deps.Store.ListItems(id, q.Get("turn_id"), clampLimit(parseIntParam("limit", 100), 100), clampOffset(parseIntParam("offset", 0)))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)

	case "queue":
		switch r.Method {
		case http.MethodGet:
			items, err := s.deps.Store.ListQueue(id, q.Get("status"))
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if items == nil {
				items = []*schema.QueuedItem{}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(items)
		case http.MethodPost:
			var body struct {
				Prompt string `json:"prompt"`
				Mode   string `json:"mode"`
			}
			if !decodeJSONBody(w, r, &body) {
				return
			}
			qi, err := s.deps.Store.EnqueueItem(id, body.Prompt, body.Mode)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(qi)
		case http.MethodDelete:
			n, err := s.deps.Store.ClearQueue(id)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cleared": n})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		}

	case "archive", "unarchive":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		var updated *schema.Session
		if sub == "archive" {
			updated, err = s.deps.Store.ArchiveSession(id)
		} else {
			updated, err = s.deps.Store.UnarchiveSession(id)
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updated)

	case "pin":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		var body struct {
			Pinned bool `json:"pinned"`
		}
		if !decodeJSONBody(w, r, &body) {
			return
		}
		updated, err := s.deps.Store.PinSession(id, body.Pinned)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(updated)

	case "fork":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		var body struct {
			BeforeTurnID string `json:"before_turn_id"`
			Title        string `json:"title"`
		}
		if !decodeJSONBody(w, r, &body) {
			return
		}
		forked, err := s.deps.Store.ForkSessionAt(id, store.NewUUIDv7(), body.BeforeTurnID, body.Title)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(forked)
	}
}

// handleRun streams NDJSON AgentEvent envelopes for POST /run.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		SessionID string `json:"session_id"`
		Prompt    string `json:"prompt"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if body.SessionID == "" || body.Prompt == "" {
		writeErr(w, http.StatusBadRequest, "session_id and prompt are required")
		return
	}
	if s.deps.Runner == nil {
		writeErr(w, http.StatusServiceUnavailable, "no_runner")
		return
	}
	// Session ownership check.
	if s.deps.Store != nil && body.SessionID != "" {
		sess, err := s.deps.Store.GetSession(body.SessionID)
		switch {
		case err == nil && sess != nil:
			if !s.allowsProject(sess.ProjectDir) {
				writeErr(w, http.StatusForbidden, "forbidden")
				return
			}
		case errors.Is(err, store.ErrNotFound):
			// A new session id: the agent creates it under this project.
		default:
			// A failed lookup must not skip the ownership check (fail closed).
			writeErr(w, http.StatusInternalServerError, "session_lookup_failed")
			return
		}
	}
	evs, err := s.deps.Runner.RunSession(r.Context(), body.SessionID, body.Prompt)
	if err != nil {
		if errors.Is(err, ErrPermissionRequired) || strings.Contains(err.Error(), "permission_required") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":      "permission_required",
				"session_id": body.SessionID,
			})
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		go func() {
			for range evs {
			}
		}()
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	// Drain remaining events asynchronously if the HTTP client disconnects early.
	streamClosed := false
	defer func() {
		if streamClosed {
			return
		}
		go func() {
			for range evs {
			}
		}()
	}()
	wroteHeader := false
	enc := json.NewEncoder(w)
	reqCtx := r.Context()
	for {
		select {
		case <-reqCtx.Done():
			return
		case ev, ok := <-evs:
			if !ok {
				streamClosed = true
				goto streamDone
			}
			if !wroteHeader {
				if ev.Type == "complete" && ev.Reason == schema.CompletePermissionDenied {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"error":      "permission_required",
						"session_id": body.SessionID,
					})
					return
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				wroteHeader = true
			}
			if err := enc.Encode(ev); err != nil {
				return
			}
			fl.Flush()
		}
	}
streamDone:
	if !wroteHeader {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
	}
}

// Serve runs the server on 127.0.0.1:port until SIGTERM/SIGINT.
func (s *Server) Serve(port int) error {
	if _, err := s.loadToken(); err != nil {
		return fmt.Errorf("server: token: %w", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt, syscall.SIGINT)
	defer stop()
	return s.ServeContext(ctx, ln)
}

// ServeContext serves HTTP on ln until ctx is cancelled or the server stops.
// When ctx is cancelled, active request contexts (including streaming /run
// handlers) are cancelled immediately before Graceful Shutdown runs.
func (s *Server) ServeContext(ctx context.Context, ln net.Listener) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.loadToken(); err != nil {
		return fmt.Errorf("server: token: %w", err)
	}
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return reqCtx
		},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	cancelReqs()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	<-errCh
	return nil
}

func defaultTokenPath() string { return paths.ServerTokenPath() }
