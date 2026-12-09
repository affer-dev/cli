package tui

import (
	"fmt"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// ArchiveSession archives the specified session (or the active session when id is empty)
// and switches to another active session or opens a fresh one if the active session was archived.
func (a *App) ArchiveSession(id string) error {
	if id == "" {
		id = a.sessionID
	}
	if id == a.sessionID && a.IsRunning() {
		return fmt.Errorf("cannot archive active session while response is running")
	}
	if id == a.sessionID && a.isSessionDeferred() {
		return fmt.Errorf("no saved conversation yet")
	}
	if _, err := a.Store.ArchiveSession(id); err != nil {
		return err
	}
	if id == a.sessionID {
		remaining := a.ListSessions()
		if len(remaining) > 0 {
			return a.ResumeSession(remaining[0].ID)
		}
		a.NewSession()
	}
	return nil
}

// UnarchiveSession restores an archived session by ID or name.
func (a *App) UnarchiveSession(idOrName string) error {
	sess, err := a.Store.ResolveSession(idOrName, a.Root, true)
	if err != nil {
		return err
	}
	_, err = a.Store.UnarchiveSession(sess.ID)
	return err
}

// TogglePinSession toggles pin state on the active session (or given id) and returns the new pinned status.
func (a *App) TogglePinSession(id string) (bool, error) {
	if id == "" {
		id = a.sessionID
	}
	if id == a.sessionID && a.isSessionDeferred() {
		return false, fmt.Errorf("no saved conversation yet")
	}
	sess, err := a.Store.GetSession(id)
	if err != nil {
		return false, err
	}
	updated, err := a.Store.PinSession(id, !sess.IsPinned)
	if err != nil {
		return false, err
	}
	return updated.IsPinned, nil
}

// refreshQueuedCount synchronizes the cached pending queue count for status hints.
func (a *App) refreshQueuedCount() {
	if a.Store == nil {
		return
	}
	items, err := a.Store.ListQueue(a.sessionID, "pending")
	a.mu.Lock()
	if err == nil {
		a.queuedCount = len(items)
	}
	a.mu.Unlock()
}

// QueuedCount returns the number of pending queued prompts for the active session.
func (a *App) QueuedCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.queuedCount
}

// EnqueuePrompt queues a follow-up prompt on the active session.
func (a *App) EnqueuePrompt(prompt string) (*schema.QueuedItem, error) {
	if _, err := a.ensureSessionPersisted(); err != nil {
		return nil, err
	}
	qi, err := a.Store.EnqueueItem(a.sessionID, prompt, "followup")
	if err == nil {
		a.refreshQueuedCount()
	}
	return qi, err
}

// ListQueuedPrompts lists queued prompts on the active session.
func (a *App) ListQueuedPrompts() ([]*schema.QueuedItem, error) {
	return a.Store.ListQueue(a.sessionID, "")
}

// ClearQueuedPrompts clears pending queued prompts on the active session.
func (a *App) ClearQueuedPrompts() (int64, error) {
	n, err := a.Store.ClearQueue(a.sessionID)
	if err == nil {
		a.refreshQueuedCount()
	}
	return n, err
}

// TurnsSummary renders the projected turns for the active session.
func (a *App) TurnsSummary() string {
	page, err := a.Store.ListTurns(a.sessionID, 50, 0)
	if err != nil {
		return "turns lookup failed: " + err.Error()
	}
	if len(page.Turns) == 0 {
		return "no projected turns yet"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "turns (%d total):\n", page.Total)
	for _, t := range page.Turns {
		fmt.Fprintf(&b, "  #%d [%s] %s — %s\n", t.Ordinal, t.Status, t.TurnID, previewLine(t.UserInput, 60))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// RevertBeforeTurn reverts the active session starting at turnID (keeping workspace files intact)
// and reloads the view model from the remaining history.
func (a *App) RevertBeforeTurn(turnID string) (int64, error) {
	if a.IsRunning() {
		return 0, fmt.Errorf("cannot revert while generation is running")
	}
	n, err := a.Store.RevertSession(a.sessionID, turnID)
	if err != nil {
		return 0, err
	}
	_ = a.ResumeSession(a.sessionID)
	return n, nil
}

// BackfillRollouts reconciles rollout files on disk into SQLite.
func (a *App) BackfillRollouts() (string, error) {
	rep, err := a.Store.BackfillFromRollouts()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("backfill complete: scanned=%d imported=%d turns=%d items=%d",
		rep.SessionsScanned, rep.SessionsImported, rep.TurnsProjected, rep.ItemsProjected), nil
}

// SessionInfoExtended populates extended fields safely without altering standard titles.
func (a *App) ListSessionsWithOptions(allProjects, includeArchived bool) []SessionInfo {
	return a.ListSessionsScoped(allProjects)
}
