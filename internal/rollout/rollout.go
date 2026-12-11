// Package rollout manages Codex-style append-only JSONL rollout logs,
// session_index.jsonl lookups, archive/unarchive file moves, and advisory locks.
package rollout

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// RecordType identifies the envelope type of a rollout JSONL line.
type RecordType string

const (
	TypeSessionMeta   RecordType = "session_meta"
	TypeTurnContext   RecordType = "turn_context"
	TypeResponseItem  RecordType = "response_item"
	TypeEventMsg      RecordType = "event_msg"
	TypeCompacted     RecordType = "compacted"
	TypeTokenUsage    RecordType = "token_usage"
	TypeDynamicTools  RecordType = "dynamic_tools"
	TypeSubagentSpawn RecordType = "subagent_spawn"
)

// Record is one append-only line in a rollout-*.jsonl file.
type Record struct {
	Timestamp string          `json:"timestamp"`
	Ordinal   int64           `json:"ordinal"`
	Type      RecordType      `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// SessionMetaPayload captures static and lifecycle metadata for a session rollout.
type SessionMetaPayload struct {
	ID                  string   `json:"id"`
	SessionID           string   `json:"session_id,omitempty"`
	ForkedFromID        string   `json:"forked_from_id,omitempty"`
	ParentID            string   `json:"parent_id,omitempty"`
	ParentSessionID     string   `json:"parent_session_id,omitempty"`
	Title               string   `json:"title,omitempty"`
	Timestamp           string   `json:"timestamp"`
	Cwd                 string   `json:"cwd,omitempty"`
	Originator          string   `json:"originator,omitempty"`
	CLIVersion          string   `json:"cli_version,omitempty"`
	Source              string   `json:"source,omitempty"`
	Model               string   `json:"model,omitempty"`
	GitBranch           string   `json:"git_branch,omitempty"`
	GitSHA              string   `json:"git_sha,omitempty"`
	AgentRole           string   `json:"agent_role,omitempty"`
	AgentNickname       string   `json:"agent_nickname,omitempty"`
	AgentDepth          int      `json:"agent_depth,omitempty"`
	DynamicTools        []string `json:"dynamic_tools,omitempty"`
	PermissionMode      string   `json:"permission_mode,omitempty"`
	SessionAllowedTools []string `json:"session_allowed_tools,omitempty"`
	HarnessVersion      string   `json:"harness_version,omitempty"`
}

// TurnContextPayload captures per-turn execution context and user prompt.
type TurnContextPayload struct {
	TurnID         string   `json:"turn_id"`
	Cwd            string   `json:"cwd,omitempty"`
	Model          string   `json:"model,omitempty"`
	Provider       string   `json:"provider,omitempty"`
	ApprovalMode   string   `json:"approval_mode,omitempty"`
	HarnessVersion string   `json:"harness_version,omitempty"`
	UserInput      string   `json:"user_input,omitempty"`
	DynamicTools   []string `json:"dynamic_tools,omitempty"`
	Timestamp      string   `json:"timestamp"`
}

// ResponseItemPayload captures one projected conversation item (message, reasoning, tool_call, tool_result).
type ResponseItemPayload struct {
	TurnID     string `json:"turn_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	ItemID     string `json:"item_id"`
	Role       string `json:"role,omitempty"`
	ItemType   string `json:"item_type"`
	CallID     string `json:"call_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Content    string `json:"content,omitempty"`
	Input      string `json:"input,omitempty"`
	Output     string `json:"output,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// EventMsgPayload captures lifecycle transitions such as turn completion, title edits, archive/unarchive, and reverts.
type EventMsgPayload struct {
	TurnID    string         `json:"turn_id,omitempty"`
	EventType string         `json:"event_type"`
	Status    string         `json:"status,omitempty"`
	Message   string         `json:"message,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

// CompactedPayload records history compaction markers and replacement summaries.
type CompactedPayload struct {
	SummaryMessageID string `json:"summary_message_id,omitempty"`
	Summary          string `json:"summary,omitempty"`
	CompactedCount   int    `json:"compacted_count,omitempty"`
}

// TokenUsagePayload captures token consumption and cost for a turn or model call.
type TokenUsagePayload struct {
	TurnID           string  `json:"turn_id,omitempty"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	LastInputTokens  int64   `json:"last_input_tokens,omitempty"`
	Cost             float64 `json:"cost,omitempty"`
}

// DynamicToolsPayload records tool names enabled for a session turn.
type DynamicToolsPayload struct {
	Tools []string `json:"tools"`
}

// SubagentSpawnPayload records parent-child subagent lineage edges.
type SubagentSpawnPayload struct {
	ParentSessionID string `json:"parent_session_id"`
	ParentTurnID    string `json:"parent_turn_id,omitempty"`
	ChildSessionID  string `json:"child_session_id"`
	AgentRole       string `json:"agent_role,omitempty"`
	AgentNickname   string `json:"agent_nickname,omitempty"`
	Depth           int    `json:"depth,omitempty"`
	Status          string `json:"status,omitempty"`
}

// IndexEntry is a line in session_index.jsonl mapping session IDs to user-facing titles.
type IndexEntry struct {
	ID         string `json:"id"`
	ThreadName string `json:"thread_name"`
	UpdatedAt  string `json:"updated_at"`
}

// DiscoveredRollout describes a rollout file found during discovery/backfill.
type DiscoveredRollout struct {
	Path      string
	SessionID string
	Archived  bool
	Meta      *SessionMetaPayload
}

var pathMuRegistry sync.Map // clean path -> *sync.Mutex

func lockForPath(p string) *sync.Mutex {
	clean := filepath.Clean(p)
	mu, _ := pathMuRegistry.LoadOrStore(clean, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// NewUUIDv7 generates a time-ordered UUIDv7 string, falling back to UUIDv4 if needed.
func NewUUIDv7() string {
	u, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return u.String()
}

var sanitizeIDReplacer = strings.NewReplacer(
	":", "-",
	"/", "-",
	"\\", "-",
	"<", "-",
	">", "-",
	`"`, "-",
	"|", "-",
	"?", "-",
	"*", "-",
	"\r", "-",
	"\n", "-",
	"\x00", "-",
	" ", "_",
)

func sanitizeIDForFilename(id string) string {
	s := sanitizeIDReplacer.Replace(strings.TrimSpace(id))
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "_")
	}
	if s == "" || s == "." {
		return "unknown"
	}
	return s
}

// NewRolloutPath returns <baseDir>/YYYY/MM/DD/rollout-YYYY-MM-DDTHH-MM-SS-<id>.jsonl.
func NewRolloutPath(baseDir, sessionID string, createdAt time.Time) string {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}
	dateDir := filepath.Join(baseDir, createdAt.Format("2006"), createdAt.Format("01"), createdAt.Format("02"))
	name := fmt.Sprintf("rollout-%s-%s.jsonl", createdAt.Format("2006-01-02T15-04-05"), sanitizeIDForFilename(sessionID))
	return filepath.Join(dateDir, name)
}

// AppendRecord writes one JSONL record to path at the given ordinal and returns (nextOrdinal, nextByteOffset, err).
// Handles are closed immediately after write so Windows moves/archives never fail on open file handles.
func AppendRecord(path string, ordinal int64, typ RecordType, payload any) (int64, int64, error) {
	_, nextOrd, nextOff, err := AppendRecordDetail(path, ordinal, typ, payload)
	return nextOrd, nextOff, err
}

// AppendRecordDetail writes one JSONL record and returns the written Record along with next ordinal and byte offset.
func AppendRecordDetail(path string, ordinal int64, typ RecordType, payload any) (Record, int64, int64, error) {
	recs, nextOrd, endOffset, err := AppendRecordsBatch(path, ordinal, typ, []any{payload})
	if err != nil || len(recs) == 0 {
		return Record{}, ordinal, 0, err
	}
	return recs[0], nextOrd, endOffset, nil
}

// AppendRecordsBatch writes one or more JSONL records to path with consecutive
// ordinals starting at startOrdinal in a single file open/write/stat/close
// cycle. Returns (records, nextOrdinal, nextByteOffset, err).
func AppendRecordsBatch(path string, startOrdinal int64, typ RecordType, payloads []any) ([]Record, int64, int64, error) {
	if path == "" || len(payloads) == 0 {
		return nil, startOrdinal, 0, nil
	}
	recs := make([]Record, 0, len(payloads))
	var buf bytes.Buffer
	for i, payload := range payloads {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, startOrdinal, 0, fmt.Errorf("rollout marshal payload: %w", err)
		}
		rec := Record{
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Ordinal:   startOrdinal + int64(i),
			Type:      typ,
			Payload:   raw,
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return nil, startOrdinal, 0, fmt.Errorf("rollout marshal record: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
		recs = append(recs, rec)
	}

	mu := lockForPath(path)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, startOrdinal, 0, fmt.Errorf("rollout mkdir: %w", err)
	}
	if info, statErr := os.Stat(path); statErr == nil && info.Size() > 0 {
		if rf, openErr := os.Open(path); openErr == nil {
			var last [1]byte
			_, readErr := rf.ReadAt(last[:], info.Size()-1)
			_ = rf.Close()
			if readErr == nil && last[0] != '\n' {
				if _, repErr := repairTornTailLocked(path); repErr != nil {
					return nil, startOrdinal, 0, repErr
				}
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, startOrdinal, 0, fmt.Errorf("rollout open: %w", err)
	}
	defer f.Close()

	if _, err := f.Write(buf.Bytes()); err != nil {
		return nil, startOrdinal, 0, fmt.Errorf("rollout write: %w", err)
	}
	info, err := f.Stat()
	var endOffset int64
	if err == nil {
		endOffset = info.Size()
	}
	return recs, startOrdinal + int64(len(recs)), endOffset, nil
}

// RepairTornTail inspects a rollout JSONL file and cleanly truncates any torn
// or corrupt trailing line left behind by a mid-write crash. Valid records are
// never truncated. Missing or empty files are a fast no-op returning (0, nil).
func RepairTornTail(path string) (truncatedBytes int64, err error) {
	if path == "" {
		return 0, nil
	}
	mu := lockForPath(path)
	mu.Lock()
	defer mu.Unlock()
	return repairTornTailLocked(path)
}

func repairTornTailLocked(path string) (int64, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("rollout repair open: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("rollout repair stat: %w", err)
	}
	origSize := info.Size()
	if origSize == 0 {
		return 0, nil
	}

	targetSize := origSize
	var last [1]byte
	if _, err := f.ReadAt(last[:], origSize-1); err != nil {
		return 0, fmt.Errorf("rollout repair read tail: %w", err)
	}
	if last[0] != '\n' {
		nlIdx, err := findLastNewline(f, origSize)
		if err != nil {
			return 0, fmt.Errorf("rollout repair scan newline: %w", err)
		}
		if nlIdx < 0 {
			targetSize = 0
		} else {
			targetSize = nlIdx + 1
		}
	}

	// Verify the final newline-terminated line is valid JSON; if corrupt/torn,
	// truncate that trailing line cleanly as well.
	if targetSize > 0 {
		prevNL, err := findLastNewline(f, targetSize-1)
		if err != nil {
			return 0, fmt.Errorf("rollout repair scan final line: %w", err)
		}
		lineStart := prevNL + 1
		lineLen := (targetSize - 1) - lineStart
		if lineLen > 0 && lineLen <= int64(maxRolloutLineBytes) {
			lineBuf := make([]byte, lineLen)
			if _, err := f.ReadAt(lineBuf, lineStart); err != nil {
				return 0, fmt.Errorf("rollout repair read final line: %w", err)
			}
			trimmed := bytes.TrimSpace(lineBuf)
			if len(trimmed) > 0 && !json.Valid(trimmed) {
				targetSize = lineStart
			}
		}
	}

	if targetSize == origSize {
		return 0, nil
	}
	if err := f.Truncate(targetSize); err != nil {
		return 0, fmt.Errorf("rollout repair truncate: %w", err)
	}
	if err := f.Sync(); err != nil {
		return 0, fmt.Errorf("rollout repair sync: %w", err)
	}
	return origSize - targetSize, nil
}

// findLastNewline scans backward from end (exclusive) in bounded chunks and
// returns the byte offset of the last '\n' in [0, end), or -1 if none exists.
func findLastNewline(f *os.File, end int64) (int64, error) {
	const chunkSize int64 = 64 * 1024
	buf := make([]byte, chunkSize)
	pos := end
	for pos > 0 {
		start := pos - chunkSize
		if start < 0 {
			start = 0
		}
		n := int(pos - start)
		if _, err := f.ReadAt(buf[:n], start); err != nil && !errors.Is(err, io.EOF) {
			return -1, err
		}
		if idx := bytes.LastIndexByte(buf[:n], '\n'); idx >= 0 {
			return start + int64(idx), nil
		}
		pos = start
	}
	return -1, nil
}

// maxRolloutLineBytes bounds per-line memory in ReadFromOffset.
var maxRolloutLineBytes = 16 * 1024 * 1024

// ReadFromOffset tails complete newline-terminated JSONL records starting at byte offset.
// Any trailing incomplete line is left unconsumed so concurrent appends are never torn.
func ReadFromOffset(path string, offset int64, defaultStartOrdinal int64) ([]Record, int64, int64, error) {
	mu := lockForPath(path)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil, offset, defaultStartOrdinal, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, offset, defaultStartOrdinal, err
	}
	if offset < 0 {
		offset = 0
	}
	if offset > info.Size() {
		// Truncated/rewritten file: start cleanly from 0.
		offset = 0
		defaultStartOrdinal = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, defaultStartOrdinal, err
	}

	var (
		out         []Record
		cursor      int64
		nextOrdinal = defaultStartOrdinal
		br          = bufio.NewReaderSize(f, 64*1024)
		maxLine     = int64(maxRolloutLineBytes)
	)
	for {
		frag, readErr := br.ReadSlice('\n')
		var (
			lineBytes int64
			rawLine   []byte
			oversized bool
		)
		switch {
		case readErr == nil:
			lineBytes = int64(len(frag))
			if maxLine > 0 && lineBytes > maxLine {
				oversized = true
			} else {
				rawLine = bytes.TrimSpace(frag[:len(frag)-1])
			}
		case errors.Is(readErr, io.EOF):
			// Trailing partial line without newline (or clean EOF): stop without
			// advancing cursor past any incomplete record.
			return out, offset + cursor, nextOrdinal, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			lineBytes = int64(len(frag))
			var lineBuf []byte
			if maxLine > 0 && lineBytes > maxLine {
				oversized = true
			} else {
				lineBuf = append(make([]byte, 0, len(frag)*2), frag...)
			}
			for {
				nextFrag, nextErr := br.ReadSlice('\n')
				lineBytes += int64(len(nextFrag))
				if !oversized {
					if maxLine > 0 && lineBytes > maxLine {
						oversized = true
						lineBuf = nil
					} else {
						lineBuf = append(lineBuf, nextFrag...)
					}
				}
				if nextErr == nil {
					break
				}
				if errors.Is(nextErr, bufio.ErrBufferFull) {
					continue
				}
				if errors.Is(nextErr, io.EOF) {
					// Trailing partial multi-chunk line without newline: do not advance cursor.
					return out, offset + cursor, nextOrdinal, nil
				}
				return nil, offset, defaultStartOrdinal, nextErr
			}
			if !oversized && len(lineBuf) > 0 {
				rawLine = bytes.TrimSpace(lineBuf[:len(lineBuf)-1])
			}
		default:
			return nil, offset, defaultStartOrdinal, readErr
		}

		cursor += lineBytes
		if oversized || len(rawLine) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(rawLine, &rec); err != nil {
			continue
		}
		if rec.Ordinal >= nextOrdinal {
			nextOrdinal = rec.Ordinal + 1
		} else {
			nextOrdinal++
		}
		out = append(out, rec)
	}
}

// ReadAll reads all complete records in a rollout file from offset 0.
func ReadAll(path string) ([]Record, int64, int64, error) {
	return ReadFromOffset(path, 0, 0)
}

// ArchiveFile moves a rollout file from sessionsDir to archivedDir, preserving YYYY/MM/DD subdirectories.
func ArchiveFile(sessionsDir, archivedDir, rolloutPath string) (string, error) {
	return moveRolloutFile(sessionsDir, archivedDir, rolloutPath)
}

// UnarchiveFile moves a rollout file from archivedDir back into sessionsDir, preserving YYYY/MM/DD subdirectories.
func UnarchiveFile(sessionsDir, archivedDir, rolloutPath string) (string, error) {
	return moveRolloutFile(archivedDir, sessionsDir, rolloutPath)
}

func moveRolloutFile(fromBase, toBase, srcPath string) (string, error) {
	if srcPath == "" || toBase == "" {
		return srcPath, nil
	}
	cleanSrc := filepath.Clean(srcPath)
	cleanFrom := filepath.Clean(fromBase)

	var rel string
	if cleanFrom != "" {
		if r, err := filepath.Rel(cleanFrom, cleanSrc); err == nil && r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			rel = r
		}
	}
	if rel == "" {
		now := time.Now().UTC()
		rel = filepath.Join(now.Format("2006"), now.Format("01"), now.Format("02"), filepath.Base(cleanSrc))
	}
	dstPath := filepath.Join(toBase, rel)
	cleanDst := filepath.Clean(dstPath)
	if cleanDst == cleanSrc {
		return dstPath, nil
	}

	first, second := cleanSrc, cleanDst
	if second < first {
		first, second = second, first
	}
	muFirst := lockForPath(first)
	muSecond := lockForPath(second)
	muFirst.Lock()
	defer muFirst.Unlock()
	muSecond.Lock()
	defer muSecond.Unlock()

	if _, err := os.Stat(cleanSrc); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// If destination already exists, treat as idempotent.
			if _, dstErr := os.Stat(dstPath); dstErr == nil {
				return dstPath, nil
			}
			return "", err
		}
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return "", fmt.Errorf("rollout move mkdir: %w", err)
	}
	if err := os.Rename(cleanSrc, dstPath); err == nil {
		return dstPath, nil
	}
	// Cross-volume fallback: copy + remove.
	_, statErr := os.Lstat(dstPath)
	dstExisted := statErr == nil
	if err := copyFile(cleanSrc, dstPath); err != nil {
		// Don't leave a truncated copy we created; the source is intact.
		if !dstExisted {
			_ = os.Remove(dstPath)
		}
		return "", err
	}
	if err := os.Remove(cleanSrc); err != nil {
		return "", err
	}
	return dstPath, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".rollout-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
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
	if err := os.Rename(tmpName, dst); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		backup := dst + ".bak." + uuid.NewString()
		if berr := os.Rename(dst, backup); berr == nil {
			if rerr := os.Rename(tmpName, dst); rerr != nil {
				_ = os.Rename(backup, dst)
				return rerr
			}
			_ = os.Remove(backup)
		} else if rerr := os.Rename(tmpName, dst); rerr != nil {
			return rerr
		}
	}
	renamed = true
	return nil
}

// DiscoverRollouts walks dir recursively and collects rollout-*.jsonl files plus their SessionMetaPayload if present.
func DiscoverRollouts(dir string, archived bool) ([]DiscoveredRollout, error) {
	if dir == "" {
		return nil, nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []DiscoveredRollout
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		dr := DiscoveredRollout{
			Path:      path,
			SessionID: parseSessionIDFromFilename(name),
			Archived:  archived,
		}
		if meta, readErr := readSessionMeta(path); readErr == nil && meta != nil {
			dr.Meta = meta
			dr.SessionID = meta.ID
		}
		out = append(out, dr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out, nil
}

const (
	maxSessionMetaScanLines = 64
	maxSessionMetaScanBytes = 2 * 1024 * 1024
)

// readSessionMeta streams a rollout file line-by-line until it finds the first
// TypeSessionMeta record with a non-empty ID, avoiding reading large rollout files in full.
func readSessionMeta(path string) (*SessionMetaPayload, error) {
	mu := lockForPath(path)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 8*1024)
	totalBytes := 0
	for lineNum := 0; lineNum < maxSessionMetaScanLines && totalBytes < maxSessionMetaScanBytes; lineNum++ {
		line, n, complete, tooLong, err := readBoundedJSONLLine(br, maxSessionMetaScanBytes-totalBytes)
		totalBytes += n
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if !complete {
			break
		}
		if !tooLong {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var rec Record
				if json.Unmarshal(trimmed, &rec) == nil && rec.Type == TypeSessionMeta {
					var meta SessionMetaPayload
					if json.Unmarshal(rec.Payload, &meta) == nil && meta.ID != "" {
						return &meta, nil
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return nil, nil
}

// readBoundedJSONLLine reads up to the next '\n' without allocating past maxBytes.
// If a line exceeds maxBytes, it discards the remainder up to maxBytes and marks tooLong.
func readBoundedJSONLLine(br *bufio.Reader, maxBytes int) (line []byte, readBytes int, complete bool, tooLong bool, err error) {
	if maxBytes <= 0 {
		return nil, 0, false, true, nil
	}
	for {
		frag, rerr := br.ReadSlice('\n')
		readBytes += len(frag)
		if !tooLong {
			if len(line)+len(frag) > maxBytes {
				tooLong = true
				line = nil
			} else if rerr == nil && len(line) == 0 {
				// Fast path: single-chunk complete line without extra copy.
				return frag[:len(frag)-1], readBytes, true, false, nil
			} else {
				line = append(line, frag...)
			}
		}
		if rerr == nil {
			if !tooLong && len(line) > 0 && line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
			}
			return line, readBytes, true, tooLong, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			if readBytes >= maxBytes {
				return nil, readBytes, false, true, nil
			}
			continue
		}
		// EOF or read error before newline: treat partial trailing line as incomplete.
		if errors.Is(rerr, io.EOF) && !tooLong {
			return line, readBytes, false, false, rerr
		}
		return nil, readBytes, false, tooLong, rerr
	}
}

func parseSessionIDFromFilename(name string) string {
	// Expected: rollout-YYYY-MM-DDTHH-MM-SS-<id>.jsonl
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "rollout-"), ".jsonl")
	const tsPrefixLen = len("2006-01-02T15-04-05-")
	if len(trimmed) > tsPrefixLen && trimmed[10] == 'T' && trimmed[tsPrefixLen-1] == '-' {
		return trimmed[tsPrefixLen:]
	}
	return trimmed
}

// AppendIndex appends an entry to session_index.jsonl mapping a session ID to its latest title.
func AppendIndex(indexPath, id, threadName string, updatedAt time.Time) error {
	if indexPath == "" || id == "" {
		return nil
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	entry := IndexEntry{
		ID:         id,
		ThreadName: threadName,
		UpdatedAt:  updatedAt.UTC().Format(time.RFC3339Nano),
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	mu := lockForPath(indexPath)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(indexPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(line)
	return err
}

const maxIndexLineBytes = 64 << 10 // 64 KiB

// ReadIndex reads session_index.jsonl and returns both raw entries and the latest entry per session ID.
func ReadIndex(indexPath string) ([]IndexEntry, map[string]IndexEntry, error) {
	if indexPath == "" {
		return nil, nil, nil
	}
	mu := lockForPath(indexPath)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.Open(indexPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, map[string]IndexEntry{}, nil
		}
		return nil, nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 8*1024)
	var entries []IndexEntry
	latest := make(map[string]IndexEntry)
	for {
		line, _, complete, tooLong, rerr := readBoundedJSONLLine(br, maxIndexLineBytes)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, nil, rerr
		}
		if tooLong {
			if !complete {
				for {
					_, derr := br.ReadSlice('\n')
					if derr == nil {
						break
					}
					if !errors.Is(derr, bufio.ErrBufferFull) {
						if errors.Is(derr, io.EOF) {
							return entries, latest, nil
						}
						return nil, nil, derr
					}
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var e IndexEntry
			if uerr := json.Unmarshal(trimmed, &e); uerr == nil && e.ID != "" {
				entries = append(entries, e)
				latest[e.ID] = e
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
	}
	return entries, latest, nil
}

// FindByNameInIndex returns the most recently updated entry matching threadName (exact, case-sensitive then fold).
func FindByNameInIndex(indexPath, name string) (IndexEntry, bool, error) {
	_, latest, err := ReadIndex(indexPath)
	if err != nil || len(latest) == 0 {
		return IndexEntry{}, false, err
	}
	var match IndexEntry
	found := false
	for _, e := range latest {
		if e.ThreadName == name {
			if !found || newerTimestamp(e.UpdatedAt, match.UpdatedAt) {
				match = e
				found = true
			}
		}
	}
	if found {
		return match, true, nil
	}
	for _, e := range latest {
		if strings.EqualFold(e.ThreadName, name) {
			if !found || newerTimestamp(e.UpdatedAt, match.UpdatedAt) {
				match = e
				found = true
			}
		}
	}
	return match, found, nil
}

func newerTimestamp(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		return ta.After(tb)
	}
	return a > b
}

// ErrSessionLocked indicates another writer currently holds the advisory lock file.
var ErrSessionLocked = errors.New("session is locked")

type lockFilePayload struct {
	PID        int    `json:"pid"`
	AcquiredAt string `json:"acquired_at"`
}

// Lock represents an acquired advisory lock file for a session ID.
type Lock struct {
	mu   sync.Mutex
	path string
	info os.FileInfo
}

// AcquireLock creates <locksDir>/<sessionID>.lock exclusively, failing with ErrSessionLocked if already held.
// If staleAfter > 0 and an existing lock file's mtime is older than staleAfter, it replaces the stale lock.
func AcquireLock(locksDir, sessionID string, staleAfter time.Duration) (*Lock, error) {
	if locksDir == "" || sessionID == "" {
		return &Lock{}, nil
	}
	if err := os.MkdirAll(locksDir, 0o755); err != nil {
		return nil, err
	}
	p := filepath.Join(locksDir, sanitizeIDForFilename(sessionID)+".lock")
	payload, _ := json.Marshal(lockFilePayload{
		PID:        os.Getpid(),
		AcquiredAt: time.Now().UTC().Format(time.RFC3339Nano),
	})

	mu := lockForPath(p)
	mu.Lock()
	defer mu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, werr := f.Write(payload); werr != nil {
				_ = f.Close()
				_ = os.Remove(p)
				return nil, fmt.Errorf("rollout lock write: %w", werr)
			}
			info, _ := f.Stat()
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(p)
				return nil, fmt.Errorf("rollout lock close: %w", cerr)
			}
			return &Lock{path: p, info: info}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if staleAfter > 0 {
			if info, statErr := os.Stat(p); statErr == nil && time.Since(info.ModTime()) > staleAfter {
				// Re-verify before removal so a concurrently replaced fresh lock is not deleted.
				if info2, statErr2 := os.Stat(p); statErr2 == nil && os.SameFile(info, info2) &&
					info2.ModTime().Equal(info.ModTime()) && time.Since(info2.ModTime()) > staleAfter {
					_ = os.Remove(p)
					continue
				}
			}
		}
		return nil, ErrSessionLocked
	}
	return nil, ErrSessionLocked
}

// Release removes the advisory lock file if it is still owned by this Lock.
// Safe to call concurrently, multiple times, or on a nil Lock.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	p := l.path
	info := l.info
	l.path = ""
	l.info = nil
	l.mu.Unlock()
	if p == "" {
		return nil
	}
	mu := lockForPath(p)
	mu.Lock()
	defer mu.Unlock()
	if info != nil {
		curInfo, statErr := os.Stat(p)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
			return statErr
		}
		if !os.SameFile(info, curInfo) {
			return nil
		}
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
