package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

const snapshotSelectCols = `f.id, f.session_id, f.message_id, f.path,
	CASE WHEN f.content_hash IS NOT NULL AND b.content IS NOT NULL THEN b.content ELSE f.content END,
	f.version, f.time_created`

// SnapshotInsert stores a file snapshot row with content-addressed deduplication
// in file_blobs.
func (s *Store) SnapshotInsert(snap *schema.Snapshot) error {
	mu := s.sessionMu(snap.SessionID)
	mu.Lock()
	defer mu.Unlock()

	sum := sha256.Sum256([]byte(snap.Content))
	hash := hex.EncodeToString(sum[:])

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin snapshot tx: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO file_blobs(hash, content) VALUES(?, ?)`, hash, snap.Content); err != nil {
		tx.Rollback()
		return fmt.Errorf("store: insert file blob: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO files(id, session_id, message_id, path, content, content_hash, version, time_created)
		VALUES(?,?,?,?,?,?,?,?)`,
		snap.ID, snap.SessionID, nullString(snap.MessageID), snap.Path, "", hash, snap.Version, snap.TimeCreated); err != nil {
		tx.Rollback()
		return fmt.Errorf("store: insert snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit snapshot tx: %w", err)
	}
	return nil
}

// PruneOrphanFileBlobs deletes unreferenced rows from file_blobs and returns
// the number of pruned blobs.
func (s *Store) PruneOrphanFileBlobs() (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(`DELETE FROM file_blobs
		WHERE hash NOT IN (SELECT content_hash FROM files WHERE content_hash IS NOT NULL)`)
	if err != nil {
		return 0, fmt.Errorf("store: prune orphan file blobs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteSnapshotsFrom deletes snapshots for sessionID starting at fromSnapshotID
// (inclusive by insertion rowid). When fromSnapshotID is empty, all snapshots
// for sessionID are deleted.
func (s *Store) DeleteSnapshotsFrom(sessionID, fromSnapshotID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	mu := s.sessionMu(sessionID)
	mu.Lock()
	var err error
	if fromSnapshotID == "" {
		_, err = s.db.Exec(`DELETE FROM files WHERE session_id = ?`, sessionID)
	} else {
		_, err = s.db.Exec(`DELETE FROM files
			WHERE session_id = ?
			  AND rowid >= (SELECT rowid FROM files WHERE id = ? AND session_id = ?)`,
			sessionID, fromSnapshotID, sessionID)
	}
	mu.Unlock()
	if err != nil {
		return err
	}
	_, _ = s.PruneOrphanFileBlobs()
	return nil
}

// SnapshotsForSession returns all snapshots for a session and path,
// ordered chronologically (rowid).
func (s *Store) SnapshotsForSession(sessionID, path string) ([]schema.Snapshot, error) {
	rows, err := s.db.Query(`SELECT `+snapshotSelectCols+`
		FROM files f
		LEFT JOIN file_blobs b ON b.hash = f.content_hash
		WHERE f.session_id = ? AND f.path = ? ORDER BY f.rowid`, sessionID, path)
	if err != nil {
		return nil, err
	}
	return scanSnapshots(rows)
}

// LatestSnapshotSummary returns the most recent snapshot (including content)
// for (sessionID, path), along with the total snapshot count and highest
// numbered vN version across all snapshots for that path, without loading
// content blobs for historical rows.
func (s *Store) LatestSnapshotSummary(sessionID, path string) (last *schema.Snapshot, count int, maxVer int, err error) {
	row := s.db.QueryRow(`SELECT `+snapshotSelectCols+`
		FROM files f
		LEFT JOIN file_blobs b ON b.hash = f.content_hash
		WHERE f.session_id = ? AND f.path = ? ORDER BY f.rowid DESC LIMIT 1`, sessionID, path)
	last, err = scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, 0, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	rows, err := s.db.Query(`SELECT version FROM files WHERE session_id = ? AND path = ?`, sessionID, path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var ver string
		if err := rows.Scan(&ver); err != nil {
			return nil, 0, 0, err
		}
		count++
		trimmed := strings.TrimSuffix(ver, ":absent")
		if strings.HasPrefix(trimmed, "v") {
			if n, convErr := strconv.Atoi(strings.TrimPrefix(trimmed, "v")); convErr == nil && n > maxVer {
				maxVer = n
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, err
	}
	return last, count, maxVer, nil
}

// AllSessionPaths returns the distinct paths snapshotted in a session.
func (s *Store) AllSessionPaths(sessionID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT path FROM files WHERE session_id = ? ORDER BY path`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SnapshotGet returns one snapshot by ID.
func (s *Store) SnapshotGet(id string) (*schema.Snapshot, error) {
	row := s.db.QueryRow(`SELECT `+snapshotSelectCols+`
		FROM files f
		LEFT JOIN file_blobs b ON b.hash = f.content_hash
		WHERE f.id = ?`, id)
	snap, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// AllSessionSnapshots returns every snapshot of a session ordered
// chronologically.
func (s *Store) AllSessionSnapshots(sessionID string) ([]schema.Snapshot, error) {
	rows, err := s.db.Query(`SELECT `+snapshotSelectCols+`
		FROM files f
		LEFT JOIN file_blobs b ON b.hash = f.content_hash
		WHERE f.session_id = ? ORDER BY f.rowid`, sessionID)
	if err != nil {
		return nil, err
	}
	return scanSnapshots(rows)
}

func scanSnapshot(row interface{ Scan(...any) error }) (*schema.Snapshot, error) {
	var sn schema.Snapshot
	var msgID sql.NullString
	err := row.Scan(&sn.ID, &sn.SessionID, &msgID, &sn.Path, &sn.Content, &sn.Version, &sn.TimeCreated)
	if err != nil {
		return nil, err
	}
	sn.MessageID = msgID.String
	return &sn, nil
}

func scanSnapshots(rows *sql.Rows) ([]schema.Snapshot, error) {
	defer rows.Close()
	var out []schema.Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sn)
	}
	return out, rows.Err()
}
