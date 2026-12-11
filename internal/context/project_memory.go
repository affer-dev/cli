package context

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/paths"
)

const (
	// MaxProjectMemoryBytes caps the rendered persistent project memory block
	// injected into the static prompt prefix so prompt cache prefixes stay tight.
	MaxProjectMemoryBytes = 4096

	// MaxProjectMemoryEntries caps how many durable notes a single project stores.
	MaxProjectMemoryEntries = 50

	maxProjectMemoryReadBytes = 64 * 1024

	projectMemoryHeader = "# Project Memory\n\n"

	projectMemoryLockTimeout = 5 * time.Second
	projectMemoryLockStale   = 30 * time.Second
)

var (
	// ErrEmptyMemoryNote is returned when attempting to save a blank note.
	ErrEmptyMemoryNote = errors.New("memory note cannot be empty")
	// ErrMemoryNotFound is returned when Forget/Update matches no saved entry.
	ErrMemoryNotFound = errors.New("no matching project memory found")
	// ErrMemoryCapReached is returned when adding a note would exceed entry or byte caps.
	ErrMemoryCapReached = errors.New("project memory cap reached")
)

var projectMemoryMu sync.Mutex

// ProjectMemoryPath returns the deterministic storage path for a project's
// cross-session memories under <dataDir>/memory/<hash>.md so it never dirties
// the repository's git working tree.
func ProjectMemoryPath(dataDir, projectRoot string) string {
	base := strings.TrimSpace(dataDir)
	if base == "" {
		base = paths.DataDir()
	}
	canon := strings.TrimSpace(projectRoot)
	if canon != "" {
		if c := paths.CanonicalPath(canon); c != "" {
			canon = c
		} else if abs, err := filepath.Abs(canon); err == nil {
			canon = filepath.Clean(abs)
		}
	}
	if runtime.GOOS == "windows" {
		canon = strings.ToLower(canon)
	}
	sum := sha256.Sum256([]byte(canon))
	return filepath.Join(base, "memory", hex.EncodeToString(sum[:8])+".md")
}

// ProjectMemoryStore manages durable cross-session notes for one project.
type ProjectMemoryStore struct {
	path string
}

// NewProjectMemoryStore constructs a project-scoped memory store.
func NewProjectMemoryStore(dataDir, projectRoot string) *ProjectMemoryStore {
	return &ProjectMemoryStore{path: ProjectMemoryPath(dataDir, projectRoot)}
}

// Path returns the backing markdown file path.
func (s *ProjectMemoryStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// List returns all saved notes in deterministic insertion order.
func (s *ProjectMemoryStore) List() ([]string, error) {
	if s == nil || s.path == "" {
		return nil, nil
	}
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()
	return s.readLocked()
}

// Add appends a normalized single-line note (with case-insensitive deduplication
// and structured "<prefix>: <value>" in-place superseding) and atomically
// persists the store under a cross-process lock file. Returns the 1-based index.
func (s *ProjectMemoryStore) Add(note string) (int, error) {
	if s == nil || s.path == "" {
		return 0, errors.New("project memory store not configured")
	}
	clean := normalizeMemoryNote(note)
	if clean == "" {
		return 0, ErrEmptyMemoryNote
	}
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()

	release, err := fsutil.AcquireLockFile(s.path+".lock", projectMemoryLockTimeout, projectMemoryLockStale)
	if err != nil {
		return 0, err
	}
	defer release()

	entries, err := s.readLocked()
	if err != nil {
		return 0, err
	}

	canonNew := canonicalMemoryKey(clean)
	for i, existing := range entries {
		if canonicalMemoryKey(existing) == canonNew {
			return i + 1, nil
		}
	}

	// Structured key-prefix superseding: "<prefix>: <value>" replaces an
	// existing entry with the same scope and case-insensitive prefix in place.
	newScope, newBody, newScoped := parseScopedMemory(clean)
	keyTarget := clean
	if newScoped {
		keyTarget = newBody
	}
	if prefix := extractMemoryKeyPrefix(keyTarget); prefix != "" {
		for i, existing := range entries {
			exScope, exBody, exScoped := parseScopedMemory(existing)
			if exScoped != newScoped || (newScoped && !scopeEqual(exScope, newScope)) {
				continue
			}
			exTarget := existing
			if exScoped {
				exTarget = exBody
			}
			if existingPrefix := extractMemoryKeyPrefix(exTarget); existingPrefix != "" && strings.EqualFold(existingPrefix, prefix) {
				updated := append([]string(nil), entries...)
				updated[i] = clean
				rendered := formatProjectMemory(updated)
				if len(rendered) > MaxProjectMemoryBytes {
					return 0, fmt.Errorf("%w (max %d bytes; shorten note or remove old notes with /memory forget)", ErrMemoryCapReached, MaxProjectMemoryBytes)
				}
				if err := s.writeAtomicLocked(rendered); err != nil {
					return 0, err
				}
				return i + 1, nil
			}
		}
	}

	if len(entries) >= MaxProjectMemoryEntries {
		return 0, fmt.Errorf("%w (max %d entries; use /memory forget to remove old notes)", ErrMemoryCapReached, MaxProjectMemoryEntries)
	}
	next := append(entries, clean)
	rendered := formatProjectMemory(next)
	if len(rendered) > MaxProjectMemoryBytes {
		return 0, fmt.Errorf("%w (max %d bytes; shorten note or remove old notes with /memory forget)", ErrMemoryCapReached, MaxProjectMemoryBytes)
	}
	if err := s.writeAtomicLocked(rendered); err != nil {
		return 0, err
	}
	return len(next), nil
}

// Update replaces an existing note matched by 1-based index or case-insensitive
// substring atomically, returning (1-based index, previousNote, nil).
func (s *ProjectMemoryStore) Update(selector, newNote string) (int, string, error) {
	if s == nil || s.path == "" {
		return 0, "", errors.New("project memory store not configured")
	}
	clean := normalizeMemoryNote(newNote)
	if clean == "" {
		return 0, "", ErrEmptyMemoryNote
	}
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return 0, "", ErrMemoryNotFound
	}
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()

	release, err := fsutil.AcquireLockFile(s.path+".lock", projectMemoryLockTimeout, projectMemoryLockStale)
	if err != nil {
		return 0, "", err
	}
	defer release()

	entries, err := s.readLocked()
	if err != nil {
		return 0, "", err
	}
	idx := findMemoryIndex(entries, sel)
	if idx < 0 {
		return 0, "", ErrMemoryNotFound
	}
	old := entries[idx]
	updated := append([]string(nil), entries...)
	updated[idx] = clean
	rendered := formatProjectMemory(updated)
	if len(rendered) > MaxProjectMemoryBytes {
		return 0, "", fmt.Errorf("%w (max %d bytes; shorten note or remove old notes with /memory forget)", ErrMemoryCapReached, MaxProjectMemoryBytes)
	}
	if err := s.writeAtomicLocked(rendered); err != nil {
		return 0, "", err
	}
	return idx + 1, old, nil
}

// Forget removes a note by 1-based index or case-insensitive substring match
// and returns the removed note text.
func (s *ProjectMemoryStore) Forget(selector string) (string, error) {
	if s == nil || s.path == "" {
		return "", errors.New("project memory store not configured")
	}
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return "", ErrMemoryNotFound
	}
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()

	release, err := fsutil.AcquireLockFile(s.path+".lock", projectMemoryLockTimeout, projectMemoryLockStale)
	if err != nil {
		return "", err
	}
	defer release()

	entries, err := s.readLocked()
	if err != nil {
		return "", err
	}
	idx := findMemoryIndex(entries, sel)
	if idx < 0 {
		return "", ErrMemoryNotFound
	}
	removed := entries[idx]
	remaining := make([]string, 0, len(entries)-1)
	remaining = append(remaining, entries[:idx]...)
	remaining = append(remaining, entries[idx+1:]...)
	if len(remaining) == 0 {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		return removed, nil
	}
	if err := s.writeAtomicLocked(formatProjectMemory(remaining)); err != nil {
		return "", err
	}
	return removed, nil
}

// Clear deletes all saved project memories and returns the number removed.
func (s *ProjectMemoryStore) Clear() (int, error) {
	if s == nil || s.path == "" {
		return 0, nil
	}
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()

	release, err := fsutil.AcquireLockFile(s.path+".lock", projectMemoryLockTimeout, projectMemoryLockStale)
	if err != nil {
		return 0, err
	}
	defer release()

	entries, err := s.readLocked()
	if err != nil {
		return 0, err
	}
	count := len(entries)
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	return count, nil
}

// Render returns the capped, deterministic Markdown section of unscoped core
// project memories for static prompt-prefix injection, or "" when none exist.
func (s *ProjectMemoryStore) Render() string {
	entries, err := s.List()
	if err != nil || len(entries) == 0 {
		return ""
	}
	core := make([]string, 0, len(entries))
	for _, e := range entries {
		if _, _, scoped := parseScopedMemory(e); !scoped {
			core = append(core, e)
		}
	}
	if len(core) == 0 {
		return ""
	}
	if len(core) > MaxProjectMemoryEntries {
		core = core[:MaxProjectMemoryEntries]
	}
	return capRenderedMemory(formatProjectMemory(core), len(projectMemoryHeader))
}

// ScopedEntriesForPath returns the bodies of all [path:<prefix>] entries whose
// prefix matches relPath (exact match or directory-boundary prefix match).
func (s *ProjectMemoryStore) ScopedEntriesForPath(relPath string) []string {
	matched, _ := s.matchedScopedEntries(relPath)
	return matched
}

// RenderForPath returns a compact, capped Markdown block for any [path:<prefix>]
// memories matching relPath, or "" if no scoped entries match.
func (s *ProjectMemoryStore) RenderForPath(relPath string) string {
	matched, prefixes := s.matchedScopedEntries(relPath)
	if len(matched) == 0 {
		return ""
	}
	// Use the most specific (longest) matched prefix in the section header.
	label := prefixes[0]
	for _, p := range prefixes[1:] {
		if len(p) > len(label) {
			label = p
		}
	}
	header := fmt.Sprintf("# Scoped Project Memory (%s)\n\n", label)
	var b strings.Builder
	b.WriteString(header)
	for _, body := range matched {
		b.WriteString("- ")
		b.WriteString(body)
		b.WriteByte('\n')
	}
	return capRenderedMemory(b.String(), len(header))
}

func (s *ProjectMemoryStore) matchedScopedEntries(relPath string) (bodies []string, prefixes []string) {
	normRel := normalizeScopePath(relPath)
	if normRel == "" {
		return nil, nil
	}
	entries, err := s.List()
	if err != nil || len(entries) == 0 {
		return nil, nil
	}
	seenPrefix := map[string]bool{}
	for _, e := range entries {
		prefix, body, scoped := parseScopedMemory(e)
		if !scoped || !scopePathMatches(normRel, prefix) {
			continue
		}
		bodies = append(bodies, body)
		pKey := prefix
		if runtime.GOOS == "windows" {
			pKey = strings.ToLower(pKey)
		}
		if !seenPrefix[pKey] {
			seenPrefix[pKey] = true
			prefixes = append(prefixes, prefix)
		}
	}
	return bodies, prefixes
}

func capRenderedMemory(out string, headerLen int) string {
	if len(out) <= MaxProjectMemoryBytes {
		return strings.TrimSpace(out)
	}
	// Trim at a valid UTF-8 line boundary if file was manually edited past cap.
	cut := MaxProjectMemoryBytes
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	trimmed := out[:cut]
	if nl := strings.LastIndexByte(trimmed, '\n'); nl > headerLen {
		trimmed = trimmed[:nl]
	}
	return strings.TrimSpace(trimmed)
}

// parseScopedMemory parses "[path:<relprefix>] <note>" entries.
func parseScopedMemory(entry string) (scopePrefix, body string, scoped bool) {
	trimmed := strings.TrimSpace(entry)
	if len(trimmed) < 8 || trimmed[0] != '[' {
		return "", "", false
	}
	if !strings.EqualFold(trimmed[1:6], "path:") {
		return "", "", false
	}
	closeIdx := strings.IndexByte(trimmed, ']')
	if closeIdx <= 6 {
		return "", "", false
	}
	scopePrefix = normalizeScopePath(trimmed[6:closeIdx])
	body = strings.TrimSpace(trimmed[closeIdx+1:])
	if scopePrefix == "" || body == "" {
		return "", "", false
	}
	return scopePrefix, body, true
}

func normalizeScopePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "/" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func scopeEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func scopePathMatches(relPath, prefix string) bool {
	if relPath == "" || prefix == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		relPath = strings.ToLower(relPath)
		prefix = strings.ToLower(prefix)
	}
	return relPath == prefix || strings.HasPrefix(relPath, prefix+"/")
}

func (s *ProjectMemoryStore) readLocked() ([]string, error) {
	raw, _, err := fsutil.ReadBoundedRegularFile(s.path, maxProjectMemoryReadBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		if errors.Is(err, fsutil.ErrNotRegularFile) {
			return nil, fmt.Errorf("project memory path %q is not a regular file", s.path)
		}
		if !errors.Is(err, fsutil.ErrFileTooLarge) {
			return nil, err
		}
		// Manually edited file exceeded maxProjectMemoryReadBytes; ReadBoundedRegularFile
		// already verified it is a regular file, so read a bounded UTF-8 prefix cleanly.
		f, oerr := os.Open(s.path)
		if oerr != nil {
			return nil, oerr
		}
		defer f.Close()
		info, serr := f.Stat()
		if serr != nil {
			return nil, serr
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("project memory path %q is not a regular file", s.path)
		}
		raw, err = io.ReadAll(io.LimitReader(f, maxProjectMemoryReadBytes))
		if err != nil {
			return nil, err
		}
		raw = trimIncompleteTrailingUTF8(raw)
		if nl := bytes.LastIndexByte(raw, '\n'); nl >= 0 {
			raw = raw[:nl]
		}
	}
	var entries []string
	norm := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	for _, line := range strings.Split(norm, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") {
			note := normalizeMemoryNote(strings.TrimPrefix(trimmed, "- "))
			if note != "" {
				entries = append(entries, note)
			}
		}
	}
	return entries, nil
}

func (s *ProjectMemoryStore) writeAtomicLocked(content string) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.path, []byte(content), 0o600)
}

func findMemoryIndex(entries []string, sel string) int {
	if len(entries) == 0 || sel == "" {
		return -1
	}
	if n, nerr := strconv.Atoi(sel); nerr == nil && n >= 1 && n <= len(entries) {
		return n - 1
	}
	needle := strings.ToLower(sel)
	for i, e := range entries {
		if strings.Contains(strings.ToLower(e), needle) {
			return i
		}
	}
	return -1
}

func canonicalMemoryKey(note string) string {
	return strings.ToLower(normalizeMemoryNote(note))
}

// extractMemoryKeyPrefix returns the structured "<prefix>" when note starts
// with "<prefix>: <value>" (prefix 2..40 chars, no newlines, not a URL scheme).
func extractMemoryKeyPrefix(note string) string {
	idx := strings.IndexByte(note, ':')
	if idx < 2 || idx > 40 {
		return ""
	}
	// Require ": " separator (which also naturally excludes URLs like "https://...").
	if idx+1 >= len(note) || note[idx+1] != ' ' {
		return ""
	}
	prefix := strings.TrimSpace(note[:idx])
	if len(prefix) < 2 || len(prefix) > 40 || strings.ContainsAny(prefix, "\r\n") {
		return ""
	}
	switch strings.ToLower(prefix) {
	case "http", "https", "ftp", "ftps", "file", "ssh", "mailto":
		return ""
	}
	if strings.TrimSpace(note[idx+2:]) == "" {
		return ""
	}
	return prefix
}

func formatProjectMemory(entries []string) string {
	var b strings.Builder
	b.WriteString(projectMemoryHeader)
	for _, e := range entries {
		b.WriteString("- ")
		b.WriteString(e)
		b.WriteByte('\n')
	}
	return b.String()
}

func normalizeMemoryNote(note string) string {
	note = strings.ReplaceAll(note, "\r\n", " ")
	note = strings.ReplaceAll(note, "\n", " ")
	note = strings.ReplaceAll(note, "\r", " ")
	return strings.TrimSpace(strings.Join(strings.Fields(note), " "))
}

// trimIncompleteTrailingUTF8 removes an incomplete trailing UTF-8 rune split by
// a byte-cap truncation in O(1) time (inspecting at most utf8.UTFMax-1 bytes)
// without scanning or discarding earlier bytes in the buffer.
func trimIncompleteTrailingUTF8(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	start := len(raw) - 1
	minStart := len(raw) - (utf8.UTFMax - 1)
	if minStart < 0 {
		minStart = 0
	}
	for start > minStart && !utf8.RuneStart(raw[start]) {
		start--
	}
	if utf8.RuneStart(raw[start]) && !utf8.FullRune(raw[start:]) {
		return raw[:start]
	}
	return raw
}
