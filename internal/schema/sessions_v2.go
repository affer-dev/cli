package schema

// SessionTurn represents a projected turn row for paginated session inspection and fork/revert boundaries.
type SessionTurn struct {
	SessionID      string `json:"sessionID"`
	TurnID         string `json:"turnID"`
	Ordinal        int64  `json:"ordinal"`
	Status         string `json:"status"` // in_progress | completed | aborted | reverted
	UserInput      string `json:"userInput,omitempty"`
	Model          string `json:"model,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	HarnessVersion string `json:"harnessVersion,omitempty"`
	StartedAt      int64  `json:"startedAt"`
	EndedAt        int64  `json:"endedAt,omitempty"`
}

// SessionItem represents a projected message/reasoning/tool item inside a session turn.
type SessionItem struct {
	SessionID      string `json:"sessionID"`
	TurnID         string `json:"turnID"`
	MessageID      string `json:"messageID,omitempty"`
	ItemID         string `json:"itemID"`
	Ordinal        int64  `json:"ordinal"`
	RolloutOrdinal int64  `json:"rolloutOrdinal"`
	Role           string `json:"role,omitempty"`
	ItemType       string `json:"itemType"` // message | reasoning | tool_call | tool_result | summary
	CallID         string `json:"callID,omitempty"`
	Name           string `json:"name,omitempty"`
	Content        string `json:"content,omitempty"`
	Input          string `json:"input,omitempty"`
	Output         string `json:"output,omitempty"`
	IsError        bool   `json:"isError,omitempty"`
	DurationMs     int64  `json:"durationMs,omitempty"`
	CreatedAt      int64  `json:"createdAt"`
}

// ProjectionState tracks incremental JSONL rollout ingestion progress in SQLite.
type ProjectionState struct {
	SessionID             string `json:"sessionID"`
	NextRolloutByteOffset int64  `json:"nextRolloutByteOffset"`
	NextRolloutOrdinal    int64  `json:"nextRolloutOrdinal"`
	TotalTurns            int64  `json:"totalTurns"`
	TotalItems            int64  `json:"totalItems"`
	UpdatedAt             int64  `json:"updatedAt"`
}

// QueuedItem represents a persisted queued prompt waiting to run against a session.
type QueuedItem struct {
	ID           string `json:"id"`
	SessionID    string `json:"sessionID"`
	Prompt       string `json:"prompt"`
	Mode         string `json:"mode"`   // followup | steer
	Status       string `json:"status"` // pending | dispatched | done | cancelled
	Revision     int64  `json:"revision"`
	CreatedAt    int64  `json:"createdAt"`
	DispatchedAt int64  `json:"dispatchedAt,omitempty"`
}

// SpawnEdge records parent-child subagent lineage across sessions.
type SpawnEdge struct {
	ParentSessionID string `json:"parentSessionID"`
	ParentTurnID    string `json:"parentTurnID,omitempty"`
	ChildSessionID  string `json:"childSessionID"`
	AgentRole       string `json:"agentRole,omitempty"`
	AgentNickname   string `json:"agentNickname,omitempty"`
	Depth           int    `json:"depth"`
	Status          string `json:"status"` // running | completed | failed
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}

// TurnPage returns paginated turns for a session.
type TurnPage struct {
	SessionID string         `json:"sessionID"`
	Total     int64          `json:"total"`
	Offset    int            `json:"offset"`
	Limit     int            `json:"limit"`
	Turns     []*SessionTurn `json:"turns"`
}

// ItemPage returns paginated items for a session or turn.
type ItemPage struct {
	SessionID string         `json:"sessionID"`
	TurnID    string         `json:"turnID,omitempty"`
	Total     int64          `json:"total"`
	Offset    int            `json:"offset"`
	Limit     int            `json:"limit"`
	Items     []*SessionItem `json:"items"`
}

// BackfillReport summarizes discovering rollout files and reconciling SQLite state.
type BackfillReport struct {
	Status           string   `json:"status"`
	SessionsScanned  int      `json:"sessionsScanned"`
	SessionsImported int      `json:"sessionsImported"`
	TurnsProjected   int64    `json:"turnsProjected"`
	ItemsProjected   int64    `json:"itemsProjected"`
	SessionIDs       []string `json:"sessionIDs,omitempty"`
}

// MigrationReport summarizes legacy-to-paginated rollout migration (dry-run or apply).
type MigrationReport struct {
	Applied    bool     `json:"applied"`
	Candidates int      `json:"candidates"`
	Migrated   int      `json:"migrated"`
	Skipped    int      `json:"skipped"`
	SessionIDs []string `json:"sessionIDs,omitempty"`
}
