package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	if info, err := os.Stat(path); err == nil && info.Size() > MaxSnapshotBytes {
		return nil, nil
	}
	content, exists, err := readFileIfExists(path)
	if err != nil {
		return nil, err
	}
	// Only text is checkpointed: editing tools operate on text, and storing
	// binary blobs in the snapshot column would bloat and corrupt rewinds.
	if len(content) > MaxSnapshotBytes || !utf8.ValidString(content) {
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

	if doCode {
		if err := rewindFiles(st, root, sessionID, snaps, cutoffIdx); err != nil {
			return err
		}
	}
	if doConv {
		if cutoffMsg == "" && checkpointID != "" && cutoffIdx < len(snaps) && snaps[cutoffIdx].MessageID != "" {
			cutoffMsg = snaps[cutoffIdx].MessageID
		}
		if cutoffMsg == "" {
			return fmt.Errorf("checkpoint: conversation rewind requires a message cutoff")
		}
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

	for relPath, t := range targets {
		full := resolvePath(root, relPath)
		if !t.exists {
			if _, err := os.Lstat(full); err == nil {
				if err := os.Remove(full); err != nil {
					_ = os.Chmod(full, 0o644)
					if err2 := os.Remove(full); err2 != nil {
						return fmt.Errorf("checkpoint: delete %s: %w", full, err2)
					}
				}
			}
			continue
		}
		if cur, _, err := readFileIfExists(full); err == nil && cur == t.content {
			continue // already in target state
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("checkpoint: mkdir %s: %w", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(t.content), 0o644); err != nil {
			_ = os.Chmod(full, 0o644)
			if err2 := os.WriteFile(full, []byte(t.content), 0o644); err2 != nil {
				return fmt.Errorf("checkpoint: write %s: %w", full, err2)
			}
		}
	}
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

func readFileIfExists(path string) (string, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("checkpoint: read %s: %w", path, err)
	}
	return string(b), true, nil
}

func shortPath(p string) string {
	sum := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(p))))
	return hex.EncodeToString(sum[:6])
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}
