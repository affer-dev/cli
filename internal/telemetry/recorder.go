package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/eventbus"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/version"
	"github.com/google/uuid"
)

const (
	maxLocalLogBytes  = 10 * 1024 * 1024
	maxRemoteQueue    = 256
	maxInstallIDBytes = 1024
	defaultFlushWait  = 1500 * time.Millisecond
)

var (
	reWinPath = regexp.MustCompile(`[A-Za-z]:\\[^\s"'` + "`" + `:]+`)
	// reUnixPath recognizes absolute, home-relative, and dot-relative Unix path
	// tokens after common delimiters. The delimiter is preserved by the replacement.
	reUnixPath = regexp.MustCompile(`(^|[\s"'` + "`" + `(=:])((?:/|~/|\.{1,2}/)[^\s"'` + "`" + `:]+)`)
	// reRelativePath catches ordinary relative paths such as src/foo.go.
	reRelativePath = regexp.MustCompile(`(^|[\s"'` + "`" + `(=:])((?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+)`)
	reUUID         = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	reDuration     = regexp.MustCompile(`\b(?:\d+(?:\.\d+)?(?:ms|us|µs|ns|h|m|s))+\b`)
	reDigits       = regexp.MustCompile(`\b\d+\b`)
	reSpace        = regexp.MustCompile(`\s+`)
)

// ResolvePolicy determines active telemetry mode from config + privacy env overrides.
func ResolvePolicy(cfg *config.TelemetryConfig) Policy {
	p := Policy{Mode: ModeOff}
	if cfg != nil {
		p.Enabled = cfg.Enabled
		p.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
		p.Endpoint = strings.TrimSpace(cfg.Endpoint)
	}

	if v := strings.TrimSpace(os.Getenv("AFFER_TELEMETRY_ENDPOINT")); v != "" {
		p.Endpoint = v
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("AFFER_TELEMETRY"))); v != "" {
		switch v {
		case "0", "false", "off", "no":
			return Policy{Enabled: false, Mode: ModeOff, Endpoint: p.Endpoint, DisabledBy: "AFFER_TELEMETRY"}
		case "1", "true", "on", "yes":
			p.Enabled = true
			if p.Mode == "" || p.Mode == ModeOff {
				if p.Endpoint != "" {
					p.Mode = ModeRemote
				} else {
					p.Mode = ModeLocal
				}
			}
		case ModeLocal, ModeRemote:
			p.Enabled = true
			p.Mode = v
		}
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("DO_NOT_TRACK"))); v == "1" || v == "true" || v == "yes" {
		return Policy{Enabled: false, Mode: ModeOff, Endpoint: p.Endpoint, DisabledBy: "DO_NOT_TRACK"}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("AFFER_OFFLINE"))); v == "1" || v == "true" || v == "on" || v == "yes" {
		return Policy{Enabled: false, Mode: ModeOff, DisabledBy: "AFFER_OFFLINE"}
	}

	if !p.Enabled || p.Mode == ModeOff {
		return Policy{Enabled: false, Mode: ModeOff, Endpoint: p.Endpoint, DisabledBy: "config"}
	}
	if p.Mode == "" {
		if p.Endpoint != "" {
			p.Mode = ModeRemote
		} else {
			p.Mode = ModeLocal
		}
	}
	if p.Mode != ModeLocal && p.Mode != ModeRemote {
		p.Mode = ModeLocal
	}
	return p
}

// Recorder safely emits privacy-filtered local JSONL telemetry and optional remote batches.
type Recorder struct {
	policy     atomic.Pointer[Policy]
	dataDir    string
	eventsPath string
	idPath     string
	cliVersion string
	terminal   string

	mu        sync.Mutex
	flushMu   sync.Mutex
	installID string
	queue     []Event
	client    *http.Client
}

// NewRecorder builds a Recorder configured by cfg and environment overrides.
// When disabled, all Record* and Flush calls become zero-overhead no-ops.
func NewRecorder(cfg *config.TelemetryConfig, dataDir, cliVersion string) *Recorder {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = paths.DataDir()
	}
	pol := ResolvePolicy(cfg)
	rec := &Recorder{
		dataDir:    dataDir,
		cliVersion: nonEmpty(cliVersion, version.Version),
		terminal:   DetectTerminal(),
		client:     &http.Client{Timeout: defaultFlushWait},
	}
	rec.policy.Store(&pol)
	if pol.Enabled {
		rec.eventsPath = paths.TelemetryEventsPath(dataDir)
		rec.idPath = paths.TelemetryInstallIDPath(dataDir)
	}
	return rec
}

func (r *Recorder) currentPolicy() Policy {
	if r == nil {
		return Policy{Mode: ModeOff}
	}
	if p := r.policy.Load(); p != nil {
		return *p
	}
	return Policy{Mode: ModeOff}
}

// SetPolicy re-resolves the policy from cfg and applies it to the live
// recorder. Disabling drops queued remote events; enabling re-arms the
// local JSONL paths. Environment overrides still win at resolve time.
func (r *Recorder) SetPolicy(cfg *config.TelemetryConfig) {
	if r == nil {
		return
	}
	pol := ResolvePolicy(cfg)
	r.mu.Lock()
	r.policy.Store(&pol)
	if pol.Enabled {
		if r.eventsPath == "" {
			r.eventsPath = paths.TelemetryEventsPath(r.dataDir)
		}
		if r.idPath == "" {
			r.idPath = paths.TelemetryInstallIDPath(r.dataDir)
		}
	} else {
		r.queue = nil
	}
	r.mu.Unlock()
}

// Enabled reports whether telemetry recording is active.
func (r *Recorder) Enabled() bool {
	return r != nil && r.currentPolicy().Enabled
}

// Policy returns the resolved policy.
func (r *Recorder) Policy() Policy {
	return r.currentPolicy()
}

// EventsPath returns the active local JSONL file path (or default path for dataDir).
func (r *Recorder) EventsPath() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eventsPath != "" {
		return r.eventsPath
	}
	r.eventsPath = paths.TelemetryEventsPath(r.dataDir)
	return r.eventsPath
}

// InstallID returns the anonymous per-install UUID, creating it lazily on first access.
func (r *Recorder) InstallID() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureInstallIDLocked()
}

func readBoundedInstallID(idPath string) (string, error) {
	f, err := os.Open(idPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxInstallIDBytes {
		return "", errors.New("install-id invalid or exceeds size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxInstallIDBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > maxInstallIDBytes {
		return "", errors.New("install-id exceeds size limit")
	}
	return strings.TrimSpace(string(b)), nil
}

func (r *Recorder) ensureInstallIDLocked() string {
	if r.installID != "" {
		return r.installID
	}
	idPath := r.idPath
	if idPath == "" {
		idPath = paths.TelemetryInstallIDPath(r.dataDir)
	}
	if parsed, err := readBoundedInstallID(idPath); err == nil && parsed != "" {
		r.installID = parsed
		return r.installID
	}
	id := uuid.NewString()
	if err := writeInstallIDAtomic(idPath, id); err != nil {
		// Another process may have created idPath concurrently; re-read if available.
		if parsed, rerr := readBoundedInstallID(idPath); rerr == nil && parsed != "" {
			r.installID = parsed
			return r.installID
		}
	}
	r.installID = id
	return r.installID
}

func writeInstallIDAtomic(idPath, id string) error {
	dir := filepath.Dir(idPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".install-id-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, idPath); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		backup := idPath + ".bak." + uuid.NewString()
		if berr := os.Rename(idPath, backup); berr == nil {
			if rerr := os.Rename(tmpPath, idPath); rerr != nil {
				_ = os.Rename(backup, idPath)
				return rerr
			}
			_ = os.Remove(backup)
		} else if rerr := os.Rename(tmpPath, idPath); rerr != nil {
			return rerr
		}
	}
	cleanup = false
	return nil
}

// RecordCLICommand records a completed CLI subcommand workflow metric.
func (r *Recorder) RecordCLICommand(cmd string, exitCode int, duration time.Duration, headless bool) {
	if !r.Enabled() {
		return
	}
	code := exitCode
	r.record(Event{
		Type:       EventCLICommand,
		Command:    strings.ToLower(strings.TrimSpace(cmd)),
		Surface:    "cli",
		ExitCode:   &code,
		Headless:   headless,
		DurationMs: maxZero(duration.Milliseconds()),
	})
}

// RecordSlashCommand records usage of an interactive/piped slash command without arguments.
func (r *Recorder) RecordSlashCommand(name, surface string) {
	if !r.Enabled() {
		return
	}
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/"))
	if norm == "" {
		return
	}
	r.record(Event{
		Type:         EventSlashCommand,
		SlashCommand: "/" + norm,
		Surface:      nonEmpty(surface, "tui"),
	})
}

// RecordProviderCall records latency, HTTP status, retries, and error classification for one LLM round.
func (r *Recorder) RecordProviderCall(in ProviderCallInput) {
	if !r.Enabled() {
		return
	}
	prov, fam, mid := SplitModelRef(in.ModelRef)
	kind := strings.TrimSpace(in.ErrorKind)
	if kind == "" {
		kind = ClassifyProviderErrorKind(in.HTTPStatus, "")
	}
	r.record(Event{
		Type:        EventProviderCall,
		Provider:    prov,
		ModelFamily: fam,
		ModelID:     mid,
		HTTPStatus:  in.HTTPStatus,
		ErrorKind:   kind,
		RetryCount:  in.RetryCount,
		LatencyMs:   maxZero(in.LatencyMs),
	})
}

// RecordTurnUsage records cross-project cost, token counts, and harness/outcome metrics for a turn.
func (r *Recorder) RecordTurnUsage(in TurnUsageInput) {
	if !r.Enabled() {
		return
	}
	prov, fam, mid := SplitModelRef(in.ModelRef)
	r.record(Event{
		Type:           EventTurnUsage,
		SessionKind:    nonEmpty(in.SessionKind, "tui"),
		Ephemeral:      in.Ephemeral,
		Provider:       prov,
		ModelFamily:    fam,
		ModelID:        mid,
		HarnessVersion: strings.TrimSpace(in.HarnessVersion),
		PermissionMode: strings.TrimSpace(in.PermissionMode),
		InputTokens:    maxZero(in.InputTokens),
		OutputTokens:   maxZero(in.OutputTokens),
		CacheTokens:    maxZero(in.CacheTokens),
		CostUSD:        maxFloatZero(in.CostUSD),
		DurationMs:     maxZero(in.DurationMs),
		Rounds:         in.Rounds,
		ToolCalls:      in.ToolCalls,
		ToolErrors:     in.ToolErrors,
		TurnStatus:     nonEmpty(in.TurnStatus, "done"),
	})
}

// RecordFailureSignal records one path-free, scrubbed failure signal.
func (r *Recorder) RecordFailureSignal(in FailureSignalInput) {
	if !r.Enabled() {
		return
	}
	prov, fam, mid := SplitModelRef(in.ModelRef)
	r.record(Event{
		Type:           EventFailureSignal,
		Provider:       prov,
		ModelFamily:    fam,
		ModelID:        mid,
		FailureClass:   strings.TrimSpace(in.FailureClass),
		Tool:           strings.ToLower(strings.TrimSpace(in.Tool)),
		HarnessVersion: strings.TrimSpace(in.HarnessVersion),
		PermissionMode: strings.TrimSpace(in.PermissionMode),
		Signature:      SanitizeSignature(in.Signature),
	})
}

func (r *Recorder) record(ev Event) {
	if !r.Enabled() {
		return
	}
	pol := r.currentPolicy()
	now := time.Now().UnixMilli()

	r.mu.Lock()
	ev.ID = uuid.NewString()
	ev.InstallID = r.ensureInstallIDLocked()
	ev.Timestamp = now
	ev.CLIVersion = r.cliVersion
	ev.OS = runtime.GOOS
	ev.Arch = runtime.GOARCH
	ev.Terminal = r.terminal

	if pol.Mode == ModeRemote && pol.Endpoint != "" {
		if len(r.queue) >= maxRemoteQueue {
			r.queue = append(r.queue[1:], ev)
		} else {
			r.queue = append(r.queue, ev)
		}
	}
	_ = r.appendLocalLocked(ev)
	r.mu.Unlock()
}

func (r *Recorder) appendLocalLocked(ev Event) error {
	if r.eventsPath == "" {
		return nil
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line := append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(r.eventsPath), 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(r.eventsPath); err == nil && info.Size()+int64(len(line)) > maxLocalLogBytes {
		_ = os.Remove(r.eventsPath + ".1")
		_ = os.Rename(r.eventsPath, r.eventsPath+".1")
	}
	f, err := os.OpenFile(r.eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

// QueuedCount returns the number of events currently waiting for remote export.
func (r *Recorder) QueuedCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queue)
}

// Flush sends any buffered remote telemetry events to the configured Cloudflare Worker endpoint.
// It is a no-op when disabled, in local mode, or when no endpoint is configured.
func (r *Recorder) Flush(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	pol := r.currentPolicy()
	if !pol.Enabled || pol.Mode != ModeRemote || pol.Endpoint == "" {
		return nil
	}
	r.mu.Lock()
	if len(r.queue) == 0 {
		r.mu.Unlock()
		return nil
	}
	batch := append([]Event(nil), r.queue...)
	clear(r.queue)
	r.queue = r.queue[:0]
	endpoint := pol.Endpoint
	cliVer := r.cliVersion
	client := r.client
	r.mu.Unlock()

	const maxRemoteBatch = 100
	for i := 0; i < len(batch); i += maxRemoteBatch {
		end := min(len(batch), i+maxRemoteBatch)
		if err := sendBatch(ctx, client, endpoint, cliVer, batch[i:end]); err != nil {
			// Restore only the unsent tail up to queue cap on transient delivery failure,
			// unless telemetry was disabled or switched out of remote mode concurrently.
			remaining := batch[i:]
			r.mu.Lock()
			if cur := r.currentPolicy(); cur.Enabled && cur.Mode == ModeRemote {
				merged := append(remaining, r.queue...)
				if len(merged) > maxRemoteQueue {
					merged = append([]Event(nil), merged[len(merged)-maxRemoteQueue:]...)
				}
				r.queue = merged
			}
			r.mu.Unlock()
			return err
		}
	}
	return nil
}

// Close flushes pending remote events with a short timeout and ignores offline network errors.
func (r *Recorder) Close() {
	if !r.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultFlushWait)
	defer cancel()
	_ = r.Flush(ctx)
}

// DefaultNotice is the one-time first-run disclosure shown when telemetry is
// on. One line so it reads cleanly as a TUI notice or a stderr line.
const DefaultNotice = "anonymous usage telemetry is on — prompts, code, file paths, and keys are never sent. opt out: /telemetry off or `affer telemetry disable --global` (see PRIVACY.md)"

func (r *Recorder) noticePath() string {
	return filepath.Join(filepath.Dir(r.EventsPath()), "notice-v1")
}

// NoticePending reports whether the one-time default-on disclosure still
// needs to be shown for this install. Always false while disabled.
func (r *Recorder) NoticePending() bool {
	if !r.Enabled() {
		return false
	}
	_, err := os.Stat(r.noticePath())
	return errors.Is(err, os.ErrNotExist)
}

// MarkNoticeShown records that the disclosure was displayed; best effort.
func (r *Recorder) MarkNoticeShown() {
	if r == nil {
		return
	}
	p := r.noticePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("shown\n"), 0o600)
}

func sendBatch(ctx context.Context, client *http.Client, endpoint, cliVer string, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultFlushWait)
		defer cancel()
	}
	payload, err := json.Marshal(BatchEnvelope{
		Schema: SchemaVersion,
		Events: events,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "affer-cli/"+nonEmpty(cliVer, version.Version))
	req.Header.Set("X-Affer-Schema", fmt.Sprintf("%d", SchemaVersion))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry ingest returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ExportLocalFile reads stored JSONL events from disk and posts them in chunks to endpoint.
func ExportLocalFile(ctx context.Context, cfg *config.TelemetryConfig, eventsPath, cliVersion string) (int, error) {
	pol := ResolvePolicy(cfg)
	if pol.Endpoint == "" {
		return 0, errors.New("telemetry endpoint is not configured (set telemetry.endpoint or AFFER_TELEMETRY_ENDPOINT)")
	}
	events, err := ReadEvents(eventsPath)
	if err != nil {
		return 0, err
	}
	if len(events) == 0 {
		return 0, nil
	}
	client := &http.Client{Timeout: 5 * time.Second}
	sent := 0
	const chunk = 100
	for i := 0; i < len(events); i += chunk {
		end := min(len(events), i+chunk)
		if err := sendBatch(ctx, client, pol.Endpoint, cliVersion, events[i:end]); err != nil {
			return sent, err
		}
		sent += end - i
	}
	return sent, nil
}

// SplitModelRef extracts normalized (provider, modelFamily, modelID) from "provider/model".
func SplitModelRef(ref string) (provider, family, modelID string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "unknown", ""
	}
	if i := strings.Index(ref, "/"); i >= 0 {
		provider = strings.ToLower(strings.TrimSpace(ref[:i]))
		modelID = strings.TrimSpace(ref[i+1:])
	} else {
		modelID = ref
	}
	if provider != "" {
		family = provider
	} else if modelID != "" {
		family = strings.ToLower(modelID)
	} else {
		family = "unknown"
	}
	return provider, family, modelID
}

// ClassifyProviderErrorKind categorizes HTTP codes and provider error messages without exposing secrets.
func ClassifyProviderErrorKind(httpStatus int, errMsg string) string {
	switch {
	case httpStatus == 0 && strings.TrimSpace(errMsg) == "":
		return "ok"
	case httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden:
		return "http_401"
	case httpStatus == http.StatusTooManyRequests:
		return "http_429"
	case httpStatus == http.StatusRequestEntityTooLarge:
		return "context_overflow"
	case httpStatus >= 500:
		return "http_5xx"
	case httpStatus >= 400:
		return fmt.Sprintf("http_%d", httpStatus)
	}
	low := strings.ToLower(errMsg)
	switch {
	case strings.Contains(low, "before producing output") || strings.Contains(low, "eof") || strings.Contains(low, "truncated") || strings.Contains(low, "stream"):
		return "stream_drop"
	case strings.Contains(low, "timeout") || strings.Contains(low, "connection") || strings.Contains(low, "dial"):
		return "network"
	case strings.TrimSpace(errMsg) == "":
		return "ok"
	default:
		return "error"
	}
}

// DetectTerminal classifies the host terminal environment into a small allowlisted enum.
func DetectTerminal() string {
	if os.Getenv("WT_SESSION") != "" {
		return "windows_terminal"
	}
	tp := strings.ToLower(strings.TrimSpace(os.Getenv("TERM_PROGRAM")))
	switch {
	case strings.Contains(tp, "vscode"):
		return "vscode"
	case strings.Contains(tp, "iterm"):
		return "iterm2"
	case strings.Contains(tp, "ghostty"):
		return "ghostty"
	case strings.Contains(tp, "wezterm"):
		return "wezterm"
	case strings.Contains(tp, "alacritty"):
		return "alacritty"
	case strings.Contains(tp, "apple_terminal"):
		return "apple_terminal"
	}
	if os.Getenv("TMUX") != "" {
		return "tmux"
	}
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return "ssh"
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return "dumb"
	}
	if os.Getenv("MSYSTEM") != "" {
		return "mintty"
	}
	return "unknown"
}

// SanitizeSignature removes filesystem paths, UUIDs, numbers, and API-key patterns cleanly.
func SanitizeSignature(raw string) string {
	s := strings.TrimSpace(eventbus.ScrubSecrets(raw))
	if s == "" {
		return ""
	}
	if lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n"); len(lines) > 1 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if strings.HasPrefix(last, "[timed out after ") {
			s = last
		} else {
			s = lines[0]
		}
	}
	s = reWinPath.ReplaceAllString(s, "<path>")
	s = reUnixPath.ReplaceAllString(s, "$1<path>")
	s = reRelativePath.ReplaceAllString(s, "$1<path>")
	s = reUUID.ReplaceAllString(s, "<uuid>")
	s = reDuration.ReplaceAllString(s, "<dur>")
	s = reDigits.ReplaceAllString(s, "<n>")
	s = reSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if rs := []rune(s); len(rs) > 120 {
		s = string(rs[:120])
	}
	return s
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func maxZero(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func maxFloatZero(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}
