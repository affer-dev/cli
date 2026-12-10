package context

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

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
)

var (
	// ErrEmptyMemoryNote is returned when attempting to save a blank note.
	ErrEmptyMemoryNote = errors.New("memory note cannot be empty")
	// ErrMemoryNotFound is returned when Forget matches no saved entry.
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

// Add appends a normalized single-line note (deduplicating exact matches) and
// atomically persists the store. Returns the 1-based index of the note.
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

	entries, err := s.readLocked()
	if err != nil {
		return 0, err
	}
	for i, existing := range entries {
		if existing == clean {
			return i + 1, nil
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

	entries, err := s.readLocked()
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", ErrMemoryNotFound
	}

	idx := -1
	if n, nerr := strconv.Atoi(sel); nerr == nil && n >= 1 && n <= len(entries) {
		idx = n - 1
	} else {
		needle := strings.ToLower(sel)
		for i, e := range entries {
			if strings.Contains(strings.ToLower(e), needle) {
				idx = i
				break
			}
		}
	}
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

// Render returns the capped, deterministic Markdown section for prompt-prefix
// injection, or "" when no memories are stored.
func (s *ProjectMemoryStore) Render() string {
	entries, err := s.List()
	if err != nil || len(entries) == 0 {
		return ""
	}
	if len(entries) > MaxProjectMemoryEntries {
		entries = entries[:MaxProjectMemoryEntries]
	}
	out := formatProjectMemory(entries)
	if len(out) <= MaxProjectMemoryBytes {
		return strings.TrimSpace(out)
	}
	// Trim at a valid UTF-8 line boundary if file was manually edited past cap.
	cut := MaxProjectMemoryBytes
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	trimmed := out[:cut]
	if nl := strings.LastIndexByte(trimmed, '\n'); nl > len(projectMemoryHeader) {
		trimmed = trimmed[:nl]
	}
	return strings.TrimSpace(trimmed)
}

func (s *ProjectMemoryStore) readLocked() ([]string, error) {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("project memory path %q is not a regular file", s.path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxProjectMemoryReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxProjectMemoryReadBytes {
		raw = trimIncompleteTrailingUTF8(raw[:maxProjectMemoryReadBytes])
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
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".project-memory-*.tmp")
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
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, s.path); err != nil {
		// Windows os.Rename may fail if destination exists; move existing file
		// to a backup path first so a failed retry never loses user memories.
		if runtime.GOOS == "windows" {
			backupPath := s.path + ".bak"
			_ = os.Remove(backupPath)
			backedUp := os.Rename(s.path, backupPath) == nil
			if rerr := os.Rename(tmpPath, s.path); rerr == nil {
				if backedUp {
					_ = os.Remove(backupPath)
				}
				cleanup = false
				return nil
			}
			if backedUp {
				_ = os.Rename(backupPath, s.path)
			}
		}
		return err
	}
	cleanup = false
	return nil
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
