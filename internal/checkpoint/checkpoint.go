package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pathspkg "github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// Version markers for the first snapshot of a path.
const (
	VersionInitial       = "initial"
	VersionInitialAbsent = "initial:absent"

	// MaxSnapshotBytes bounds the stored size of each file snapshot. Larger
	// files are not checkpointed, so rewinds leave them untouched rather than
	// growing the SQLite database without limit.
	MaxSnapshotBytes = 2 * 1024 * 1024 // 2 MiB
)

var mu sync.Mutex // guards snapshot and rewind operations

// SnapshotBefore records the PRE-edit disk state of path for the given
// session/message. SnapshotAfter records the POST-edit state. Both use
// the same versioning: the first snapshot of a path is "initial" (file
// exists, possibly empty) or "initial:absent" (file did not exist);
// subsequent snapshots are v1, v2, ... Content identical to the latest
// snapshot is not stored again.
func SnapshotBefore(st *store.Store, sessionID, messageID, path string) (*schema.Snapshot, error) {
	mu.Lock()
	defer mu.Unlock()
	return snapshot(st, sessionID, messageID, path)
}

func SnapshotAfter(st *store.Store, sessionID, messageID, path string) (*schema.Snapshot, error) {
	mu.Lock()
	defer mu.Unlock()
	return snapshot(st, sessionID, messageID, path)
}

func snapshot(st *store.Store, sessionID, messageID, path string) (*schema.Snapshot, error) {
	path = filepath.Clean(path)
	content, exists, tooLarge, err := readFileIfExists(path, MaxSnapshotBytes)
	if err != nil {
		return nil, err
	}
	// Only text within MaxSnapshotBytes is checkpointed: editing tools operate
	// on text, and storing large or binary blobs would bloat and corrupt rewinds.
	if tooLarge || !utf8.ValidString(content) {
		return nil, nil
	}
	// Tool hooks do not need to know agent message IDs. Associate an otherwise
	// unscoped snapshot with the latest recorded message so turn rewinds can
	// find the pre-edit state for that turn.
	if messageID == "" && sessionID != "" {
		if msgs, histErr := st.History(sessionID, true); histErr == nil && len(msgs) > 0 {
			messageID = msgs[len(msgs)-1].ID
		}
	}

	existing, err := st.SnapshotsForSession(sessionID, path)
	if err != nil {
		return nil, err
	}

	// Dedupe: same content + same existence as the latest snapshot.
	if len(existing) > 0 {
		last := existing[len(existing)-1]
		lastAbsent := strings.HasSuffix(last.Version, ":absent")
		if lastAbsent {
			if !exists {
				return nil, nil // both absent: skip
			}
		} else if exists && last.Content == content {
			return nil, nil // identical content: skip
		}
	}

	version := nextVersion(existing, exists)
	sn := &schema.Snapshot{
		ID:          fmt.Sprintf("snap_%s_%s_%s_%d", sessionID, shortPath(path), strings.ReplaceAll(version, ":", "_"), len(existing)+1),
		SessionID:   sessionID,
		MessageID:   messageID,
		Path:        path,
		Content:     content,
		Version:     version,
		TimeCreated: nowMillis(),
	}
	if err := st.SnapshotInsert(sn); err != nil {
		return nil, err
	}
	return sn, nil
}

func nextVersion(existing []schema.Snapshot, exists bool) string {
	if len(existing) == 0 {
		if exists {
			return VersionInitial
		}
		return VersionInitialAbsent
	}
	// Count explicit numbered versions.
	n := 0
	for _, s := range existing {
		ver := strings.TrimSuffix(s.Version, ":absent")
		if strings.HasPrefix(ver, "v") {
			if i, err := strconv.Atoi(strings.TrimPrefix(ver, "v")); err == nil && i > n {
				n = i
			}
		}
	}
	if !exists {
		return fmt.Sprintf("v%d:absent", n+1)
	}
	return fmt.Sprintf("v%d", n+1)
}

// RewindMode selects what a rewind restores.
type RewindMode string

const (
	RewindCode         RewindMode = "code"
	RewindConversation RewindMode = "conversation"
	RewindBoth         RewindMode = "both"
)

// Rewind rolls the workspace files and/or conversation back to the
// state captured at the checkpoint identified by checkpointID, or by
// the message cutoffMessageID. root is the workspace directory that
// relative snapshot paths are resolved against.
//
// A message cutoff restores each file to the state at the end of that turn:
// the turn's own edits are kept and only later turns are undone. Unknown
// checkpoint and message IDs are reported as errors rather than ignored.
func Rewind(st *store.Store, root string, mode RewindMode, checkpointID, sessionID, cutoffMessageID string) error {
	switch mode {
	case RewindCode, RewindConversation, RewindBoth:
	default:
		return fmt.Errorf("checkpoint: invalid rewind mode %q", mode)
	}

	mu.Lock()
	defer mu.Unlock()

	snaps, err := st.AllSessionSnapshots(sessionID)
	if err != nil {
		return err
	}

	// Locate the cutoff index in the chronological snapshot list.
	cutoffIdx := len(snaps)
	if checkpointID != "" {
		found := false
		for i, s := range snaps {
			if s.ID == checkpointID {
				cutoffIdx = i
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("checkpoint: unknown checkpoint %s", checkpointID)
		}
	} else if cutoffMessageID != "" {
		msgs, herr := st.History(sessionID, true)
		if herr != nil {
			return fmt.Errorf("checkpoint: history for cutoff: %w", herr)
		}
		// Messages recorded after the selected one identify the turns whose
		// edits must be undone. Snapshots are ordered by insertion, and each
		// carries the message that was active when it was taken, so the first
		// snapshot belonging to a later turn marks the cutoff position.
		afterCutoff := map[string]bool{}
		past := false
		for _, m := range msgs {
			if past {
				afterCutoff[m.ID] = true
			}
			if m.ID == cutoffMessageID {
				past = true
			}
		}
		if !past {
			return fmt.Errorf("checkpoint: unknown message checkpoint %s", cutoffMessageID)
		}
		for i, s := range snaps {
			if s.MessageID != "" && afterCutoff[s.MessageID] {
				cutoffIdx = i
				break
			}
		}
	}
	cutoffMsg := cutoffMessageID

	doCode := mode == RewindCode || mode == RewindBoth
	doConv := mode == RewindConversation || mode == RewindBoth

	if doConv {
		if cutoffMsg == "" && checkpointID != "" && cutoffIdx < len(snaps) && snaps[cutoffIdx].MessageID != "" {
			cutoffMsg = snaps[cutoffIdx].MessageID
		}
		if cutoffMsg == "" {
			return fmt.Errorf("checkpoint: conversation rewind requires a message cutoff")
		}
	}

	if doCode {
		if err := rewindFiles(st, root, sessionID, snaps, cutoffIdx); err != nil {
			return err
		}
	}
	if doConv {
		if err := st.DeleteMessagesAfter(sessionID, cutoffMsg); err != nil {
			return err
		}
		if doCode && cutoffIdx < len(snaps) {
			if err := st.DeleteSnapshotsFrom(sessionID, snaps[cutoffIdx].ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func rewindFiles(st *store.Store, root, sessionID string, snaps []schema.Snapshot, cutoffIdx int) error {
	paths, err := st.AllSessionPaths(sessionID)
	if err != nil {
		return err
	}

	// Every snapshot records the on-disk state when it was taken: a pre-edit
	// snapshot before each mutation and a post-edit snapshot after it. The
	// state at the cutoff is therefore the most recent snapshot recorded at or
	// before the cutoff index. (Taking the first snapshot after the cutoff
	// would be wrong: dedupe drops a pre-edit snapshot identical to the last
	// stored state, so it can be a post-edit snapshot of a later turn.)
	// A path with no snapshot at/before the cutoff was first touched later;
	// its first snapshot is the pre-edit state at the cutoff, which restores
	// the file to how it looked then or deletes it if it did not exist.
	targets := map[string]snapshotTarget{}
	for _, p := range paths {
		var chosen *schema.Snapshot
		for i := cutoffIdx - 1; i >= 0; i-- {
			if snaps[i].Path == p {
				chosen = &snaps[i]
				break
			}
		}
		if chosen == nil {
			for i := cutoffIdx; i < len(snaps); i++ {
				if snaps[i].Path == p {
					chosen = &snaps[i]
					break
				}
			}
		}
		if chosen == nil {
			continue // nothing recorded for this path
		}
		targets[p] = snapshotTarget{
			exists:  !strings.HasSuffix(chosen.Version, ":absent"),
			content: chosen.Content,
		}
	}

	// 1. Deterministic lexicographical ordering.
	ordered := make([]string, 0, len(targets))
	for relPath := range targets {
		ordered = append(ordered, relPath)
	}
	sort.Strings(ordered)

	// 2. Pre-flight validation before mutating any file on disk.
	rootCanon := ""
	if strings.TrimSpace(root) != "" {
		rootCanon = pathspkg.CanonicalPath(root)
	}
	resolved := make([]string, len(ordered))
	for i, relPath := range ordered {
		full := resolvePath(root, relPath)
		resolved[i] = full
		if rootCanon != "" {
			targetCanon := pathspkg.CanonicalPath(full)
			if !isStrictlyWithinRoot(rootCanon, targetCanon) {
				return fmt.Errorf("checkpoint: target path %q escapes workspace root", relPath)
			}
		}
		if info, err := os.Lstat(full); err == nil && info.IsDir() {
			return fmt.Errorf("checkpoint: target path %q collides with existing directory", relPath)
		}
	}

	// 3. Apply deletions (with bounded empty-dir pruning) and atomic permission-preserving writes.
	for i, relPath := range ordered {
		t := targets[relPath]
		full := resolved[i]
		if !t.exists {
			if _, err := os.Lstat(full); err == nil {
				if err := os.Remove(full); err != nil {
					chmodIfRegular(full, 0o644)
					if err2 := os.Remove(full); err2 != nil {
						return fmt.Errorf("checkpoint: delete %s: %w", full, err2)
					}
				}
				if rootCanon != "" {
					pruneEmptyParents(filepath.Dir(full), rootCanon)
				}
			}
			continue
		}
		if cur, exists, tooLarge, err := readFileIfExists(full, MaxSnapshotBytes); err == nil && exists && !tooLarge && cur == t.content {
			continue // already in target state
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("checkpoint: mkdir %s: %w", filepath.Dir(full), err)
		}
		if err := writeFileAtomicPreservePerm(full, []byte(t.content)); err != nil {
			return fmt.Errorf("checkpoint: write %s: %w", full, err)
		}
	}
	return nil
}

func isStrictlyWithinRoot(rootCanon, targetCanon string) bool {
	if rootCanon == "" || targetCanon == "" {
		return false
	}
	r, t := rootCanon, targetCanon
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func pruneEmptyParents(dir, rootCanon string) {
	cur := filepath.Clean(dir)
	for {
		if !isStrictlyWithinRoot(rootCanon, pathspkg.CanonicalPath(cur)) {
			return
		}
		if filepath.Base(cur) == ".git" {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return
		}
		cur = parent
	}
}

func writeFileAtomicPreservePerm(full string, data []byte) error {
	perm := os.FileMode(0o644)
	if info, err := os.Lstat(full); err == nil && info.Mode().IsRegular() {
		perm = info.Mode().Perm()
	}
	dir := filepath.Dir(full)
	tmp, err := os.CreateTemp(dir, ".affer-rewind-*.tmp")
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
	if _, err := tmp.Write(data); err != nil {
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
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, full); err != nil {
		chmodIfRegular(full, 0o644)
		if runtime.GOOS == "windows" {
			// Windows os.Rename cannot replace an existing destination. Move
			// the existing file aside instead of deleting it so a failed rename
			// of tmpPath can roll back without data loss.
			bak := fmt.Sprintf("%s.affer-rewind-%d.bak", full, time.Now().UnixNano())
			if bakErr := os.Rename(full, bak); bakErr == nil {
				if err2 := os.Rename(tmpPath, full); err2 != nil {
					_ = os.Rename(bak, full)
					return err2
				}
				_ = os.Remove(bak)
				cleanup = false
				return nil
			}
		}
		if err2 := os.Rename(tmpPath, full); err2 != nil {
			return err2
		}
	}
	cleanup = false
	return nil
}

type snapshotTarget struct {
	exists  bool
	content string
}

func resolvePath(root, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(root, p)
}

func chmodIfRegular(full string, mode os.FileMode) {
	if info, err := os.Lstat(full); err == nil && info.Mode().IsRegular() {
		_ = os.Chmod(full, mode)
	}
}

func readFileIfExists(path string, maxBytes int64) (content string, exists bool, tooLarge bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, false, nil
		}
		return "", false, false, fmt.Errorf("checkpoint: read %s: %w", path, err)
	}
	defer f.Close()
	info, statErr := f.Stat()
	if statErr != nil {
		return "", true, false, fmt.Errorf("checkpoint: stat %s: %w", path, statErr)
	}
	if !info.Mode().IsRegular() {
		return "", true, false, fmt.Errorf("checkpoint: %s is not a regular file", path)
	}
	if maxBytes >= 0 {
		if info.Size() > maxBytes {
			return "", true, true, nil
		}
		b, readErr := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if readErr != nil {
			return "", true, false, fmt.Errorf("checkpoint: read %s: %w", path, readErr)
		}
		if int64(len(b)) > maxBytes {
			return "", true, true, nil
		}
		return string(b), true, false, nil
	}
	b, readErr := io.ReadAll(f)
	if readErr != nil {
		return "", true, false, fmt.Errorf("checkpoint: read %s: %w", path, readErr)
	}
	return string(b), true, false, nil
}

func shortPath(p string) string {
	sum := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(p))))
	return hex.EncodeToString(sum[:6])
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}
