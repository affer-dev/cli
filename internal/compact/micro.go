package compact

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

const (
	defaultMicroKeepRecentTurns = 2
	defaultMicroMinResultBytes  = 1024
)

// MicroCompactOptions configures zero-LLM micro-compaction of stale tool outputs.
type MicroCompactOptions struct {
	// KeepRecentTurns protects the most recent N user turns (and all assistant/tool
	// messages within them) from compaction. Defaults to 2 when <= 0.
	KeepRecentTurns int
	// MinResultBytes is the minimum non-error tool output length (in bytes)
	// eligible for size-based compaction. Defaults to 1024 when <= 0.
	MinResultBytes int
}

// MicroCompactStats summarizes savings from a single MicroCompact pass.
type MicroCompactStats struct {
	CompactedParts       int
	BytesSaved           int
	EstimatedTokensSaved int64
}

type toolCallMeta struct {
	tool       string
	target     string
	filePath   string
	callMsgIdx int
}

// MicroCompact replaces stale or oversized tool result payloads in turns older
// than opts.KeepRecentTurns with concise 1-line stubs without calling an LLM.
//
// Invariants:
//   - Pure function: never mutates msgs or any Message/Part slice in place.
//   - Preserves every PartToolCall / PartToolResult CallID pairing.
//   - Preserves Part.IsError tool results untouched so diagnostics are never lost.
func MicroCompact(msgs []schema.Message, opts MicroCompactOptions) ([]schema.Message, MicroCompactStats) {
	if len(msgs) == 0 {
		return msgs, MicroCompactStats{}
	}
	keepRecent := opts.KeepRecentTurns
	if keepRecent <= 0 {
		keepRecent = defaultMicroKeepRecentTurns
	}
	minBytes := opts.MinResultBytes
	if minBytes <= 0 {
		minBytes = defaultMicroMinResultBytes
	}

	// Identify user-turn boundaries; messages at or after cutoffIdx belong to
	// the most recent KeepRecentTurns turns and are never modified.
	var userIndices []int
	for i, m := range msgs {
		if isUserTurn(m) {
			userIndices = append(userIndices, i)
		}
	}
	if len(userIndices) <= keepRecent {
		return msgs, MicroCompactStats{}
	}
	cutoffIdx := userIndices[len(userIndices)-keepRecent]

	// Index tool calls by CallID and track the latest message index that read
	// or mutated each normalized file path across the full conversation.
	callMeta := make(map[string]toolCallMeta)
	latestTouchIdx := make(map[string]int)
	for i, m := range msgs {
		for _, p := range m.Parts {
			if p.Type != schema.PartToolCall || p.CallID == "" {
				continue
			}
			target, fp := extractToolTarget(p.Tool, p.Args)
			callMeta[p.CallID] = toolCallMeta{
				tool:       p.Tool,
				target:     target,
				filePath:   fp,
				callMsgIdx: i,
			}
			if fp != "" && (isReadTool(p.Tool) || isFileMutationTool(p.Tool)) {
				latestTouchIdx[fp] = i
			}
		}
	}

	var out []schema.Message
	var stats MicroCompactStats

	for i := 0; i < cutoffIdx; i++ {
		m := msgs[i]
		var clonedParts []schema.Part
		for j, p := range m.Parts {
			if p.Type != schema.PartToolResult || p.IsError || len(p.Output) == 0 {
				continue
			}
			meta := callMeta[p.CallID]
			toolName := meta.tool
			if toolName == "" {
				toolName = p.Tool
			}
			if toolName == "" {
				toolName = "tool"
			}

			superseded := meta.filePath != "" && isReadTool(toolName) && latestTouchIdx[meta.filePath] > meta.callMsgIdx
			oversized := len(p.Output) >= minBytes && (isMicroCompactableTool(toolName) || len(p.Output) >= minBytes*2)
			if !superseded && !oversized {
				continue
			}

			stub := formatMicroCompactStub(toolName, meta.target, len(p.Output))
			if len(stub) >= len(p.Output) {
				continue
			}

			if out == nil {
				out = make([]schema.Message, len(msgs))
				copy(out, msgs)
			}
			if clonedParts == nil {
				clonedParts = make([]schema.Part, len(m.Parts))
				copy(clonedParts, m.Parts)
			}
			clonedParts[j].Output = stub
			stats.CompactedParts++
			stats.BytesSaved += len(p.Output) - len(stub)
		}
		if clonedParts != nil {
			out[i].Parts = clonedParts
		}
	}

	if out == nil {
		return msgs, MicroCompactStats{}
	}
	if stats.BytesSaved > 0 {
		stats.EstimatedTokensSaved = int64((stats.BytesSaved + charsPerToken - 1) / charsPerToken)
	}
	return out, stats
}

func formatMicroCompactStub(tool, target string, origBytes int) string {
	target = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(target, "\r", " "), "\n", " "))
	if len(target) > 64 {
		target = utf8Prefix(target, 61) + "..."
	}
	if target != "" {
		return fmt.Sprintf("[compacted %s output (%s, %d bytes omitted; re-run if needed)]", tool, target, origBytes)
	}
	return fmt.Sprintf("[compacted %s output (%d bytes omitted; re-run if needed)]", tool, origBytes)
}

func isReadTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "read", "read_file":
		return true
	default:
		return false
	}
}

func isFileMutationTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "edit", "edit_file", "write", "write_file", "patch", "patch_file", "apply_patch":
		return true
	default:
		return false
	}
}

func isMicroCompactableTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "read", "read_file", "grep", "glob", "find", "ls", "list_dir", "shell", "bash", "web_fetch", "web_search":
		return true
	default:
		return false
	}
}

func extractToolTarget(tool string, args any) (target string, filePath string) {
	m := argsToMap(args)
	if len(m) == 0 {
		return "", ""
	}
	for _, k := range []string{"path", "file_path", "filePath", "file"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(v)))
			return strings.TrimSpace(v), clean
		}
	}
	for _, k := range []string{"pattern", "command", "cmd", "url", "query"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), ""
		}
	}
	return "", ""
}

func argsToMap(args any) map[string]any {
	switch v := args.(type) {
	case map[string]any:
		return v
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		var out map[string]any
		if json.Unmarshal([]byte(v), &out) == nil {
			return out
		}
	case json.RawMessage:
		var out map[string]any
		if json.Unmarshal(v, &out) == nil {
			return out
		}
	}
	return nil
}

// EstimateMessagesChars returns an approximate character count across system
// prompt and outbound messages for token budget estimation and calibration.
func EstimateMessagesChars(system string, msgs []schema.Message) int {
	total := len(system)
	for _, m := range msgs {
		total += len(m.Role) + 4
		for _, p := range m.Parts {
			switch p.Type {
			case schema.PartText, schema.PartContext:
				total += len(p.Text)
			case schema.PartToolCall:
				total += len(p.Tool) + len(p.CallID) + len(p.InvalidArgs) + 16
				if p.Args != nil {
					if b, err := json.Marshal(p.Args); err == nil {
						total += len(b)
					}
				}
			case schema.PartToolResult:
				total += len(p.CallID) + len(p.Output) + 16
			case schema.PartAttachment:
				total += len(p.Path) + len(p.Text) + 16
			}
		}
	}
	return total
}
