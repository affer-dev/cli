package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

type toolErrorKind string

const (
	errKindInvalidArgs      toolErrorKind = "invalid_args"
	errKindPermissionDenied toolErrorKind = "permission_denied"
	errKindNotFound         toolErrorKind = "not_found"
	errKindEditMismatch     toolErrorKind = "edit_mismatch"
	errKindTimeout          toolErrorKind = "timeout"
	errKindOther            toolErrorKind = "other"

	// repeatedFailureThreshold is the number of consecutive identical failing
	// tool calls before the loop guard injects a stop-repeating directive.
	repeatedFailureThreshold = 2
)

// classifyToolError maps a failing tool result to a coarse error category and
// a concise, actionable recovery hint for the model.
func classifyToolError(tool, output string, denied, invalidArgs bool) (toolErrorKind, string) {
	if invalidArgs {
		return errKindInvalidArgs, "Fix the JSON arguments to match the tool schema and retry with valid parameters."
	}
	low := strings.ToLower(output)
	if denied || strings.HasPrefix(low, "[permission denied]:") {
		return errKindPermissionDenied, "Do not retry the same denied call; choose an allowed alternative or ask the user."
	}
	if strings.Contains(low, "invalid json arguments") ||
		strings.Contains(low, "missing required") ||
		strings.Contains(low, "empty command") ||
		strings.Contains(low, "empty pattern") {
		return errKindInvalidArgs, "Fix the tool arguments to satisfy required fields and retry."
	}
	if strings.Contains(low, "timed out") ||
		strings.Contains(low, "timeout") ||
		strings.Contains(low, "deadline exceeded") {
		return errKindTimeout, "Narrow the scope, run in background, or increase timeout instead of repeating the same command."
	}
	if strings.Contains(low, "no such file or directory") ||
		strings.Contains(low, "cannot find the file") ||
		strings.Contains(low, "does not exist") ||
		strings.Contains(low, "file not found") {
		if strings.Contains(low, "did you mean:") || strings.Contains(low, "available in ") {
			return errKindNotFound, "Retry directly with one of the suggested paths above, or use glob if none match."
		}
		return errKindNotFound, "Verify the path with ls or glob before retrying."
	}
	toolLow := strings.ToLower(strings.TrimSpace(tool))
	if (toolLow == "edit" || toolLow == "patch") &&
		(strings.Contains(low, "not found") ||
			strings.Contains(low, "hunk") ||
			strings.Contains(low, "stale") ||
			strings.Contains(low, "modified since") ||
			strings.Contains(low, "has not been read") ||
			strings.Contains(low, "multiple occurrences") ||
			strings.Contains(low, "old_string")) {
		isStaleOrUnread := strings.Contains(low, "stale") ||
			strings.Contains(low, "modified since") ||
			strings.Contains(low, "has not been read")
		hasInlineLines := strings.Contains(low, "nearest lines") ||
			strings.Contains(low, "nearest region in") ||
			strings.Contains(low, "near match at line") ||
			strings.Contains(low, "closest")
		if !isStaleOrUnread && hasInlineLines {
			return errKindEditMismatch, "Use the exact lines shown above to fix oldText/hunk context and retry directly, or re-read if more context is needed."
		}
		return errKindEditMismatch, "Re-read the target file to inspect its current exact lines before retrying edit or patch."
	}
	return errKindOther, ""
}

// canonicalToolArgs produces a deterministic string for a tool call's
// arguments (Go's json.Marshal sorts map keys lexicographically).
func canonicalToolArgs(call schema.ToolCallData) string {
	if call.InvalidArgs != "" {
		return "invalid:" + strings.TrimSpace(call.InvalidArgs)
	}
	if call.Args == nil {
		return "{}"
	}
	b, err := json.Marshal(call.Args)
	if err != nil {
		return fmt.Sprintf("%v", call.Args)
	}
	return string(b)
}

// annotateToolFailure appends concise recovery guidance and, when the exact
// same failing call repeats consecutively, a loop-breaker directive.
func annotateToolFailure(st *sessionRunState, r execResult) string {
	if !r.isError {
		st.lastFailKey = ""
		st.sameFailStreak = 0
		return r.output
	}

	kind, hint := classifyToolError(r.tool, r.output, r.denied, r.failClass == "invalid_tool_args")
	failKey := strings.ToLower(strings.TrimSpace(r.tool)) + "|" + r.canonicalArgs + "|" + string(kind)
	if failKey == st.lastFailKey {
		st.sameFailStreak++
	} else {
		st.lastFailKey = failKey
		st.sameFailStreak = 1
	}

	out := r.output
	if st.sameFailStreak >= repeatedFailureThreshold {
		out += fmt.Sprintf(
			"\n[loop guard: identical failing call %q repeated %d times (%s) — stop repeating this exact call; inspect current state, try a different approach, or ask the user.]",
			r.tool, st.sameFailStreak, kind,
		)
	} else if hint != "" {
		out += "\n[recovery hint: " + hint + "]"
	}
	return out
}
