package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/rollout"
	"github.com/affer-dev/affer/internal/schema"
)

// BackfillFromRollouts scans sessions/ and archived_sessions/ + session_index.jsonl,
// imports any rollout missing from SQLite, reconstructs messages/parts, and projects turns/items.
func (s *Store) BackfillFromRollouts() (*schema.BackfillReport, error) {
	dataDir := s.DataDir()
	report := &schema.BackfillReport{Status: "complete"}
	if dataDir == "" {
		return report, nil
	}

	_, indexLatest, _ := rollout.ReadIndex(paths.SessionIndexPath(dataDir))

	active, err := rollout.DiscoverRollouts(paths.SessionsDir(dataDir), false)
	if err != nil {
		return nil, err
	}
	archived, err := rollout.DiscoverRollouts(paths.ArchivedSessionsDir(dataDir), true)
	if err != nil {
		return nil, err
	}
	all := append(active, archived...)
	report.SessionsScanned = len(all)

	var errs []error
	for _, dr := range all {
		id := dr.SessionID
		if id == "" {
			continue
		}
		existing, getErr := s.GetSession(id)
		imported := false
		if getErr != nil {
			meta := dr.Meta
			if meta == nil {
				meta = &rollout.SessionMetaPayload{ID: id}
			}
			now := time.Now().UnixMilli()
			created := parseRolloutTimestampMs(meta.Timestamp)
			if created == 0 {
				created = now
			}
			title := meta.Title
			if title == "" {
				if idx, ok := indexLatest[id]; ok && idx.ThreadName != "" {
					title = idx.ThreadName
				}
			}
			rootID := meta.SessionID
			if rootID == "" {
				rootID = id
			}
			archVal := 0
			archAt := int64(0)
			if dr.Archived {
				archVal = 1
				archAt = now
			}
			res, insErr := s.db.Exec(
				`INSERT OR IGNORE INTO sessions (
					id, parent_id, title, project_dir, time_created, time_updated,
					parent_session_id, summary_message_id, model,
					prompt_tokens, completion_tokens, cache_read_tokens, cost, pricing_unknown, finished_at,
					todos_json, last_input_tokens,
					session_id, forked_from_id, rollout_path, history_mode,
					source, originator, cli_version, first_user_message, preview,
					archived, archived_at, is_pinned, recency_at,
					git_branch, git_sha, agent_role, agent_nickname, agent_depth, ephemeral,
					permission_mode, session_allowed_tools
				) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, 0, 0, 0, 0, 0, NULL, NULL, 0, ?, ?, ?, 'paginated', ?, ?, ?, '', '', ?, ?, 0, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
				id, nullString(meta.ParentID), title, meta.Cwd, created, created,
				nullString(meta.ParentSessionID), nullString(meta.Model),
				rootID, meta.ForkedFromID, dr.Path,
				meta.Source, meta.Originator, meta.CLIVersion,
				archVal, archAt, created,
				meta.GitBranch, meta.GitSHA, meta.AgentRole, meta.AgentNickname, meta.AgentDepth,
				meta.PermissionMode, encodeAllowedTools(meta.SessionAllowedTools),
			)
			if insErr != nil {
				return nil, insErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				imported = true
				report.SessionsImported++
				report.SessionIDs = append(report.SessionIDs, id)
			}
		} else {
			archVal := 0
			if dr.Archived {
				archVal = 1
			}
			if existing.RolloutPath != dr.Path || existing.Archived != dr.Archived {
				if _, updErr := s.db.Exec(
					`UPDATE sessions SET rollout_path = ?, archived = ?, history_mode = 'paginated' WHERE id = ?`,
					dr.Path, archVal, id,
				); updErr != nil {
					errs = append(errs, fmt.Errorf("session %s update: %w", id, updErr))
				}
			}
		}

		st, projErr := s.ProjectSession(id)
		if projErr != nil {
			errs = append(errs, fmt.Errorf("session %s project: %w", id, projErr))
		} else if st != nil {
			report.TurnsProjected += st.TotalTurns
			report.ItemsProjected += st.TotalItems
		}

		var msgCount int64
		if cntErr := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, id).Scan(&msgCount); cntErr != nil {
			errs = append(errs, fmt.Errorf("session %s count messages: %w", id, cntErr))
		} else if msgCount == 0 && (imported || st != nil) {
			if rebErr := s.rebuildMessagesFromRollout(id, dr.Path); rebErr != nil {
				errs = append(errs, fmt.Errorf("session %s rebuild messages: %w", id, rebErr))
			}
		}
	}

	lastErrStr := ""
	var joinedErr error
	if len(errs) > 0 {
		report.Status = "partial"
		joinedErr = errors.Join(errs...)
		lastErrStr = joinedErr.Error()
	}
	now := time.Now().UnixMilli()
	_, _ = s.db.Exec(
		`INSERT INTO backfill_state (id, status, last_run_at, sessions_scanned, sessions_imported, turns_projected, items_projected, last_error)
		 VALUES (1, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
			status = excluded.status,
			last_run_at = excluded.last_run_at,
			sessions_scanned = excluded.sessions_scanned,
			sessions_imported = excluded.sessions_imported,
			turns_projected = excluded.turns_projected,
			items_projected = excluded.items_projected,
			last_error = excluded.last_error`,
		report.Status, now, report.SessionsScanned, report.SessionsImported, report.TurnsProjected, report.ItemsProjected, lastErrStr,
	)
	return report, joinedErr
}

func (s *Store) rebuildMessagesFromRollout(sessionID, rolloutPath string) error {
	recs, _, _, err := rollout.ReadAll(rolloutPath)
	if err != nil {
		return err
	}
	var order []string
	byID := make(map[string]*schema.Message)
	synthIdx := 0

	for _, rec := range recs {
		if rec.Type != rollout.TypeResponseItem {
			continue
		}
		var p rollout.ResponseItemPayload
		if json.Unmarshal(rec.Payload, &p) != nil {
			continue
		}
		mid := p.MessageID
		if mid == "" {
			synthIdx++
			mid = fmt.Sprintf("msg_%s_%d", sessionID, synthIdx)
		}
		msg, ok := byID[mid]
		if !ok {
			role := schema.Role(p.Role)
			if role == "" {
				role = schema.RoleAssistant
			}
			msg = &schema.Message{
				ID:          mid,
				SessionID:   sessionID,
				Role:        role,
				TimeCreated: parseRolloutTimestampMs(rec.Timestamp),
			}
			byID[mid] = msg
			order = append(order, mid)
		}
		ptID := p.ItemID
		if ptID == "" {
			ptID = fmt.Sprintf("%s#%d", mid, len(msg.Parts))
		}
		nowMs := parseRolloutTimestampMs(rec.Timestamp)
		var pt schema.Part
		switch p.ItemType {
		case "context":
			pt = schema.Part{ID: ptID, Type: schema.PartContext, Text: p.Content, Time: nowMs}
		case "reasoning":
			pt = schema.Part{ID: ptID, Type: schema.PartReasoning, Text: p.Content, Time: nowMs}
		case "tool_call":
			var parsedArgs any
			var invalidArgs string
			if p.Input != "" {
				if err := json.Unmarshal([]byte(p.Input), &parsedArgs); err != nil {
					parsedArgs = nil
					invalidArgs = p.Input
				}
			}
			pt = schema.Part{ID: ptID, Type: schema.PartToolCall, CallID: p.CallID, Tool: p.Name, Args: parsedArgs, InvalidArgs: invalidArgs, Time: nowMs}
		case "tool_result":
			pt = schema.Part{ID: ptID, Type: schema.PartToolResult, CallID: p.CallID, Tool: p.Name, Output: p.Output, IsError: p.IsError, Time: nowMs}
		case "attachment":
			pt = schema.Part{ID: ptID, Type: schema.PartAttachment, Path: p.Content, Mime: p.Name, Time: nowMs}
		case "finish":
			pt = schema.Part{ID: ptID, Type: schema.PartFinish, Reason: schema.FinishReason(p.Content), Time: nowMs}
		default:
			if p.Content == "" && len(msg.Parts) > 0 {
				continue
			}
			pt = schema.Part{ID: ptID, Type: schema.PartText, Text: p.Content, Time: nowMs}
		}
		msg.Parts = append(msg.Parts, pt)
	}

	for _, mid := range order {
		if err := s.appendMessageInternal(byID[mid], false); err != nil {
			return err
		}
	}
	return nil
}

// GetBackfillState returns the last recorded backfill run summary.
func (s *Store) GetBackfillState() (*schema.BackfillReport, error) {
	var r schema.BackfillReport
	var lastRun int64
	var lastErr string
	err := s.db.QueryRow(
		`SELECT status, last_run_at, sessions_scanned, sessions_imported, turns_projected, items_projected, last_error
		 FROM backfill_state WHERE id = 1`,
	).Scan(&r.Status, &lastRun, &r.SessionsScanned, &r.SessionsImported, &r.TurnsProjected, &r.ItemsProjected, &lastErr)
	if errors.Is(err, sql.ErrNoRows) {
		return &schema.BackfillReport{Status: "idle"}, nil
	}
	return &r, err
}

// MigrateRollouts inspects or converts legacy sessions into JSONL rollout + SQLite paginated projection.
// When apply == false it performs a non-mutating dry run reporting candidates.
func (s *Store) MigrateRollouts(apply bool, sessionIDs []string) (*schema.MigrationReport, error) {
	report := &schema.MigrationReport{Applied: apply}
	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT %s FROM sessions WHERE ephemeral = 0 ORDER BY time_created ASC`, sessionColsAll),
	)
	if err != nil {
		return nil, err
	}
	var all []*schema.Session
	for rows.Next() {
		sess, err := scanSessionFull(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, sess)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	filterSet := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		if strings.TrimSpace(id) != "" {
			filterSet[strings.TrimSpace(id)] = true
		}
	}

	var candidates []*schema.Session
	for _, sess := range all {
		if len(filterSet) > 0 && !filterSet[sess.ID] {
			continue
		}
		needsMigration := sess.HistoryMode != "paginated" || (s.DataDir() != "" && sess.RolloutPath == "")
		if !needsMigration && sess.RolloutPath != "" {
			if _, statErr := os.Stat(sess.RolloutPath); errors.Is(statErr, os.ErrNotExist) {
				needsMigration = true
			}
		}
		if !needsMigration {
			report.Skipped++
			continue
		}
		candidates = append(candidates, sess)
		report.SessionIDs = append(report.SessionIDs, sess.ID)
	}
	report.Candidates = len(candidates)
	if !apply {
		return report, nil
	}

	dataDir := s.DataDir()
	for _, sess := range candidates {
		fromMode := sess.HistoryMode
		if fromMode == "" {
			fromMode = "legacy"
		}
		rp := sess.RolloutPath
		if rp == "" && dataDir != "" {
			rp = s.ensureSessionRolloutPath(sess)
		}
		var recCount int64
		if rp != "" {
			if _, statErr := os.Stat(rp); errors.Is(statErr, os.ErrNotExist) {
				var ord int64
				created := time.UnixMilli(sess.TimeCreated).UTC()
				if sess.TimeCreated == 0 {
					created = time.Now().UTC()
				}
				ord, _, err = rollout.AppendRecord(rp, ord, rollout.TypeSessionMeta, rollout.SessionMetaPayload{
					ID:                  sess.ID,
					SessionID:           sess.SessionID,
					ForkedFromID:        sess.ForkedFromID,
					ParentID:            sess.ParentID,
					ParentSessionID:     sess.ParentSessionID,
					Title:               sess.Title,
					Timestamp:           created.Format(time.RFC3339Nano),
					Cwd:                 sess.ProjectDir,
					Source:              sess.Source,
					Originator:          sess.Originator,
					CLIVersion:          sess.CLIVersion,
					Model:               sess.Model,
					GitBranch:           sess.GitBranch,
					GitSHA:              sess.GitSHA,
					AgentRole:           sess.AgentRole,
					AgentNickname:       sess.AgentNickname,
					AgentDepth:          sess.AgentDepth,
					PermissionMode:      sess.PermissionMode,
					SessionAllowedTools: sess.SessionAllowedTools,
					HarnessVersion:      sess.HarnessVersion,
				})
				if err != nil {
					return nil, err
				}
				recCount++

				msgs, histErr := s.History(sess.ID, true)
				if histErr == nil {
					turnNum := 0
					var activeTurnID string
					for _, m := range msgs {
						mTime := time.UnixMilli(m.TimeCreated).UTC().Format(time.RFC3339Nano)
						if m.Role == schema.RoleUser || activeTurnID == "" {
							if activeTurnID != "" {
								ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeEventMsg, rollout.EventMsgPayload{
									TurnID:    activeTurnID,
									EventType: "turn_completed",
									Status:    "completed",
								})
								recCount++
							}
							turnNum++
							activeTurnID = fmt.Sprintf("turn_%s_%d", sess.ID, turnNum)
							var userPrompt string
							for _, pt := range m.Parts {
								if pt.Type == schema.PartText {
									userPrompt += pt.Text
								}
							}
							ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeTurnContext, rollout.TurnContextPayload{
								TurnID:    activeTurnID,
								Cwd:       sess.ProjectDir,
								Model:     sess.Model,
								UserInput: userPrompt,
								Timestamp: mTime,
							})
							recCount++
						}
						for idx, pt := range m.Parts {
							ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeResponseItem, partToRolloutPayload(activeTurnID, m.ID, m.Role, idx, pt))
							recCount++
						}
					}
					if activeTurnID != "" {
						// The updated ordinal is consumed by the next message iteration.
						//lint:ignore SA4006 ordinal sequencing intentionally carries forward
						ord, _, _ = rollout.AppendRecord(rp, ord, rollout.TypeEventMsg, rollout.EventMsgPayload{
							TurnID:    activeTurnID,
							EventType: "turn_completed",
							Status:    "completed",
						})
						recCount++
					}
				}
			}
			_, _ = s.ProjectSession(sess.ID)
			s.syncSessionIndex(sess)
		}

		_, err = s.db.Exec(
			`UPDATE sessions SET history_mode = 'paginated', rollout_path = ? WHERE id = ?`,
			rp, sess.ID,
		)
		if err != nil {
			return nil, err
		}
		_, _ = s.db.Exec(
			`INSERT OR REPLACE INTO rollout_migration_state (session_id, from_mode, to_mode, migrated_at, rollout_path, record_count)
			 VALUES (?, ?, 'paginated', ?, ?, ?)`,
			sess.ID, fromMode, time.Now().UnixMilli(), rp, recCount,
		)
		report.Migrated++
	}
	return report, nil
}
