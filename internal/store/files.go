package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/affer-dev/affer/internal/schema"
)

// SnapshotInsert stores a file snapshot row.
func (s *Store) SnapshotInsert(snap *schema.Snapshot) error {
	mu := s.sessionMu(snap.SessionID)
	mu.Lock()
	defer mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO files(id, session_id, message_id, path, content, version, time_created)
		VALUES(?,?,?,?,?,?,?)`,
		snap.ID, snap.SessionID, nullString(snap.MessageID), snap.Path, snap.Content, snap.Version, snap.TimeCreated)
	if err != nil {
		return fmt.Errorf("store: insert snapshot: %w", err)
	}
	return nil
}

// DeleteSnapshotsFrom deletes snapshots for sessionID starting at fromSnapshotID
// (inclusive by insertion rowid). When fromSnapshotID is empty, all snapshots
// for sessionID are deleted.
func (s *Store) DeleteSnapshotsFrom(sessionID, fromSnapshotID string) error {
	mu := s.sessionMu(sessionID)
	mu.Lock()
	defer mu.Unlock()
	if fromSnapshotID == "" {
		_, err := s.db.Exec(`DELETE FROM files WHERE session_id = ?`, sessionID)
		return err
	}
	var cutoff int64
	err := s.db.QueryRow(`SELECT rowid FROM files WHERE id = ? AND session_id = ?`, fromSnapshotID, sessionID).Scan(&cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM files WHERE session_id = ? AND rowid >= ?`, sessionID, cutoff)
	return err
}

// SnapshotsForSession returns all snapshots for a session and path,
// ordered chronologically (rowid).
func (s *Store) SnapshotsForSession(sessionID, path string) ([]schema.Snapshot, error) {
	rows, err := s.db.Query(`SELECT id, session_id, message_id, path, content, version, time_created
		FROM files WHERE session_id = ? AND path = ? ORDER BY rowid`, sessionID, path)
	if err != nil {
		return nil, err
	}
	return scanSnapshots(rows)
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
	row := s.db.QueryRow(`SELECT id, session_id, message_id, path, content, version, time_created
		FROM files WHERE id = ?`, id)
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
	rows, err := s.db.Query(`SELECT id, session_id, message_id, path, content, version, time_created
		FROM files WHERE session_id = ? ORDER BY rowid`, sessionID)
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
