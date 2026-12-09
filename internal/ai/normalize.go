package ai

import (
	"strconv"

	"github.com/affer-dev/affer/internal/schema"
)

// normalizeMessages inserts synthetic isError tool_result parts so that every
// assistant tool_call part has a matching tool_result in the immediately
// following user message. It never mutates the input slice and returns msgs
// directly with zero allocations when no synthetic parts are needed.
func normalizeMessages(msgs []schema.Message) []schema.Message {
	if !needsNormalization(msgs) {
		return msgs
	}
	out := make([]schema.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		m.Parts = append([]schema.Part(nil), m.Parts...)
		out = append(out, m)

		if m.Role != schema.RoleAssistant {
			continue
		}
		var calls []string
		for _, p := range m.Parts {
			if p.Type == schema.PartToolCall && p.CallID != "" {
				calls = append(calls, p.CallID)
			}
		}
		if len(calls) == 0 {
			continue
		}

		msgKey := syntheticMsgKey(m, i)

		// Inspect the immediately following user message, if any.
		if i+1 < len(msgs) && msgs[i+1].Role == schema.RoleUser {
			next := msgs[i+1]
			next.Parts = append([]schema.Part(nil), next.Parts...)
			hasNext := make(map[string]bool, len(next.Parts))
			for _, p := range next.Parts {
				if p.Type == schema.PartToolResult && p.CallID != "" {
					hasNext[p.CallID] = true
				}
			}
			var prepend []schema.Part
			for _, callID := range calls {
				if !hasNext[callID] {
					prepend = append(prepend, syntheticToolResult(m, msgKey, callID))
					hasNext[callID] = true
				}
			}
			if len(prepend) > 0 {
				next.Parts = append(prepend, next.Parts...)
			}
			out = append(out, next)
			i++ // consumed msgs[i+1]
			continue
		}

		// Otherwise synthesize an immediate user message with the missing results.
		syn := schema.Message{
			ID:          "syn-msg-" + msgKey,
			SessionID:   m.SessionID,
			Role:        schema.RoleUser,
			TimeCreated: m.TimeCreated + 1,
		}
		seen := make(map[string]bool, len(calls))
		for _, callID := range calls {
			if seen[callID] {
				continue
			}
			seen[callID] = true
			syn.Parts = append(syn.Parts, syntheticToolResult(m, msgKey, callID))
		}
		out = append(out, syn)
	}
	return out
}

// needsNormalization reports whether any assistant tool_call lacks a matching
// tool_result in the immediately following user message. It performs no heap
// allocations.
func needsNormalization(msgs []schema.Message) bool {
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role != schema.RoleAssistant {
			continue
		}
		for _, p := range m.Parts {
			if p.Type != schema.PartToolCall || p.CallID == "" {
				continue
			}
			if i+1 >= len(msgs) || msgs[i+1].Role != schema.RoleUser {
				return true
			}
			if !hasToolResult(msgs[i+1].Parts, p.CallID) {
				return true
			}
		}
	}
	return false
}

func hasToolResult(parts []schema.Part, callID string) bool {
	for _, p := range parts {
		if p.Type == schema.PartToolResult && p.CallID == callID {
			return true
		}
	}
	return false
}

func syntheticMsgKey(assistant schema.Message, idx int) string {
	if assistant.ID != "" {
		return assistant.ID
	}
	return strconv.Itoa(idx)
}

func syntheticToolResult(assistant schema.Message, msgKey, callID string) schema.Part {
	var tool string
	for _, p := range assistant.Parts {
		if p.Type == schema.PartToolCall && p.CallID == callID {
			tool = p.Tool
			break
		}
	}
	return schema.Part{
		ID:      "syn-tr-" + msgKey + "-" + callID,
		Type:    schema.PartToolResult,
		CallID:  callID,
		Tool:    tool,
		Output:  "(tool result missing: call was interrupted)",
		IsError: true,
	}
}
