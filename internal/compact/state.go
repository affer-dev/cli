package compact

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

const (
	// PreservedStateMarker delimits the deterministic working-state block
	// attached to compacted summaries so active todos, touched files, goals,
	// and unresolved blockers survive across compaction boundaries.
	PreservedStateMarker    = "[Preserved Working State]"
	PreservedStateEndMarker = "[/Preserved Working State]"

	maxPreservedStateBytes        = 2400
	maxPreservedTodos             = 20
	maxPreservedFiles             = 30
	maxPreservedErrors            = 5
	maxPreservedErrorChars        = 160
	maxPreservedConstraints       = 6
	maxPreservedConstraintChars   = 160
	maxPreservedVerificationChars = 180
)

var lineBreakReplacer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

type todoEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// WorkingState holds structured session state preserved deterministically
// across both LLM compaction and truncation fallback.
type WorkingState struct {
	Goal             string
	Constraints      []string
	Todos            []todoEntry
	ModifiedFiles    []string
	LastVerification string
	UnresolvedErrors []string
}

func (ws WorkingState) isEmpty() bool {
	return ws.Goal == "" && len(ws.Constraints) == 0 && len(ws.Todos) == 0 && len(ws.ModifiedFiles) == 0 && ws.LastVerification == "" && len(ws.UnresolvedErrors) == 0
}

// extractWorkingState collects active goal, todos, modified files, and recent
// unresolved tool errors from store state and message history.
func extractWorkingState(opts Options, msgs []schema.Message) WorkingState {
	var ws WorkingState
	ws.Goal = strings.TrimSpace(opts.ActiveGoal)

	fileSet := map[string]bool{}
	if opts.Store != nil && opts.SessionID != "" {
		if sess, err := opts.Store.GetSession(opts.SessionID); err == nil && sess != nil {
			ws.Todos = parseTodosJSON(sess.TodosJSON)
		}
		if snaps, err := opts.Store.AllSessionSnapshots(opts.SessionID); err == nil {
			for _, sn := range snaps {
				if p := strings.TrimSpace(sn.Path); p != "" {
					fileSet[p] = true
				}
			}
		}
	}

	// Track prior preserved state (from an earlier summary) and scan messages
	// for modified files, goal reminders, and unresolved tool errors.
	hadStoreTodos := len(ws.Todos) > 0
	callInfo := map[string]struct {
		tool    string
		path    string
		command string
	}{}
	var constraints []string
	constraintSeen := map[string]bool{}
	addConstraint := func(c string) {
		c = strings.TrimSpace(lineBreakReplacer.Replace(c))
		if c == "" {
			return
		}
		if len(c) > maxPreservedConstraintChars {
			c = utf8Prefix(c, maxPreservedConstraintChars) + "..."
		}
		norm := strings.ToLower(c)
		if constraintSeen[norm] {
			return
		}
		constraintSeen[norm] = true
		constraints = append(constraints, c)
	}
	type errEntry struct {
		key     string
		tool    string
		text    string
		carried bool
	}
	var errs []errEntry
	errByKey := map[string]int{}

	for _, msg := range msgs {
		if isSummary(msg) {
			prior := parsePreservedState(textOf(msg))
			if ws.Goal == "" && prior.Goal != "" {
				ws.Goal = prior.Goal
			}
			if !hadStoreTodos && len(prior.Todos) > 0 {
				carried := append([]todoEntry(nil), prior.Todos...)
				if len(carried) > maxPreservedTodos {
					carried = carried[:maxPreservedTodos]
				}
				ws.Todos = carried
			}
			for _, c := range prior.Constraints {
				addConstraint(c)
			}
			if prior.LastVerification != "" {
				ws.LastVerification = prior.LastVerification
			}
			for _, f := range prior.ModifiedFiles {
				fileSet[f] = true
			}
			for _, pe := range prior.UnresolvedErrors {
				key := "prior|" + pe
				if _, exists := errByKey[key]; exists {
					continue
				}
				priorTool := ""
				if t, _, ok := strings.Cut(pe, ": "); ok {
					priorTool = strings.TrimSpace(t)
				}
				errByKey[key] = len(errs)
				errs = append(errs, errEntry{key: key, tool: priorTool, text: pe, carried: true})
			}
			continue
		}
		for _, p := range msg.Parts {
			switch p.Type {
			case schema.PartText:
				if msg.Role == schema.RoleUser {
					for _, c := range extractUserConstraints(p.Text) {
						addConstraint(c)
					}
				}
			case schema.PartContext:
				if g := extractGoalFromContext(p.Text); g != "" && opts.ActiveGoal == "" {
					ws.Goal = g
				}
			case schema.PartToolCall:
				paths := map[string]bool{}
				collectPaths(p.Args, paths)
				if strings.EqualFold(p.Tool, "patch") {
					collectPatchPaths(p.Args, paths)
				}
				firstPath := ""
				for fp := range paths {
					if firstPath == "" || fp < firstPath {
						firstPath = fp
					}
					if isMutatingTool(p.Tool) {
						fileSet[fp] = true
					}
				}
				if p.CallID != "" {
					callInfo[p.CallID] = struct {
						tool    string
						path    string
						command string
					}{tool: p.Tool, path: firstPath, command: extractShellCommand(p.Tool, p.Args)}
				}
			case schema.PartToolResult:
				ci := callInfo[p.CallID]
				toolName := ci.tool
				if toolName == "" {
					toolName = p.Tool
				}
				key := toolName + "|" + ci.path
				if p.IsError {
					summary := compactErrorLine(toolName, p.Output)
					if summary != "" {
						if idx, exists := errByKey["prior|"+summary]; exists {
							errs[idx].text = ""
						}
						if idx, exists := errByKey[key]; exists {
							errs[idx].text = summary
						} else {
							errByKey[key] = len(errs)
							errs = append(errs, errEntry{key: key, tool: toolName, text: summary})
						}
					}
				} else if key != "|" {
					// A subsequent successful call to the same tool+path resolves it,
					// and also resolves carried-forward errors for the same tool.
					if idx, exists := errByKey[key]; exists {
						errs[idx].text = ""
					}
					if toolName != "" {
						for i := range errs {
							if errs[i].carried && strings.EqualFold(errs[i].tool, toolName) {
								errs[i].text = ""
							}
						}
					}
				}
				if ci.command != "" && isVerificationCommand(ci.command) {
					ws.LastVerification = formatVerificationStatus(ci.command, p.IsError, p.Output)
				}
			}
		}
	}

	if len(fileSet) > 0 {
		files := make([]string, 0, len(fileSet))
		for f := range fileSet {
			files = append(files, f)
		}
		sort.Strings(files)
		if len(files) > maxPreservedFiles {
			files = files[:maxPreservedFiles]
		}
		ws.ModifiedFiles = files
	}

	for _, e := range errs {
		if e.text != "" {
			ws.UnresolvedErrors = append(ws.UnresolvedErrors, e.text)
		}
	}
	if len(ws.UnresolvedErrors) > maxPreservedErrors {
		ws.UnresolvedErrors = ws.UnresolvedErrors[len(ws.UnresolvedErrors)-maxPreservedErrors:]
	}

	if len(constraints) > maxPreservedConstraints {
		constraints = constraints[len(constraints)-maxPreservedConstraints:]
	}
	ws.Constraints = constraints

	if ws.Goal == "" {
		ws.Goal = firstSubstantiveUserPrompt(msgs)
	}

	return ws
}

func isMutatingTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "write", "edit", "patch", "write_file", "edit_file":
		return true
	default:
		return false
	}
}

func parseTodosJSON(raw string) []todoEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var all []todoEntry
	if err := json.Unmarshal([]byte(raw), &all); err != nil || len(all) == 0 {
		return nil
	}
	// Prioritize active items (in_progress, pending) before completed items.
	var active, done []todoEntry
	for _, item := range all {
		content := strings.TrimSpace(lineBreakReplacer.Replace(item.Content))
		if content == "" {
			continue
		}
		if len(content) > 140 {
			content = utf8Prefix(content, 140) + "..."
		}
		st := strings.TrimSpace(item.Status)
		if st == "" {
			st = "pending"
		}
		entry := todoEntry{Content: content, Status: st}
		if st == "completed" {
			done = append(done, entry)
		} else {
			active = append(active, entry)
		}
	}
	out := append(active, done...)
	if len(out) > maxPreservedTodos {
		out = out[:maxPreservedTodos]
	}
	return out
}

func extractGoalFromContext(text string) string {
	const prefix = "[Active session goal: "
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(prefix):]
	if end := strings.Index(rest, " — "); end >= 0 {
		rest = rest[:end]
	} else if end := strings.Index(rest, "]"); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func compactErrorLine(tool, output string) string {
	s := strings.TrimSpace(output)
	if s == "" {
		return ""
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = strings.TrimSpace(s[:nl])
	}
	if len(s) > maxPreservedErrorChars {
		s = utf8Prefix(s, maxPreservedErrorChars) + "..."
	}
	if tool != "" {
		return tool + ": " + s
	}
	return s
}

// FormatWorkingState renders ws into a bounded, structured block suitable for
// deterministic preservation across compactions.
func FormatWorkingState(ws WorkingState) string {
	if ws.isEmpty() {
		return ""
	}
	var b strings.Builder
	b.WriteString(PreservedStateMarker)
	b.WriteByte('\n')

	if ws.Goal != "" {
		g := lineBreakReplacer.Replace(ws.Goal)
		if len(g) > 240 {
			g = utf8Prefix(g, 240) + "..."
		}
		b.WriteString("Goal: ")
		b.WriteString(g)
		b.WriteByte('\n')
	}
	if len(ws.Constraints) > 0 {
		b.WriteString("Constraints:\n")
		for _, c := range ws.Constraints {
			b.WriteString("- ")
			b.WriteString(c)
			b.WriteByte('\n')
		}
	}
	if len(ws.Todos) > 0 {
		b.WriteString("Todos:\n")
		for _, td := range ws.Todos {
			fmt.Fprintf(&b, "- [%s] %s\n", td.Status, td.Content)
		}
	}
	if len(ws.ModifiedFiles) > 0 {
		b.WriteString("Modified files:\n")
		for _, f := range ws.ModifiedFiles {
			b.WriteString("- ")
			b.WriteString(f)
			b.WriteByte('\n')
		}
	}
	if ws.LastVerification != "" {
		v := lineBreakReplacer.Replace(ws.LastVerification)
		if len(v) > maxPreservedVerificationChars {
			v = utf8Prefix(v, maxPreservedVerificationChars) + "..."
		}
		b.WriteString("Last verification: ")
		b.WriteString(v)
		b.WriteByte('\n')
	}
	if len(ws.UnresolvedErrors) > 0 {
		b.WriteString("Unresolved errors:\n")
		for _, e := range ws.UnresolvedErrors {
			b.WriteString("- ")
			b.WriteString(e)
			b.WriteByte('\n')
		}
	}

	body := b.String()
	footer := PreservedStateEndMarker
	maxBody := maxPreservedStateBytes - len(footer) - 1
	if len(body) > maxBody {
		body = utf8Prefix(body, maxBody)
		if nl := strings.LastIndexByte(body, '\n'); nl > len(PreservedStateMarker) {
			body = body[:nl+1]
		}
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + footer
}

// stripPreservedState removes any existing [Preserved Working State] block so
// repeated compactions never duplicate or bloat the state section.
func stripPreservedState(text string) string {
	for {
		start := strings.Index(text, PreservedStateMarker)
		if start < 0 {
			break
		}
		end := strings.Index(text[start:], PreservedStateEndMarker)
		if end < 0 {
			text = strings.TrimRight(text[:start], "\n ")
			break
		}
		after := start + end + len(PreservedStateEndMarker)
		before := strings.TrimRight(text[:start], "\n")
		rest := strings.TrimLeft(text[after:], "\n")
		switch {
		case before == "":
			text = rest
		case rest == "":
			text = before
		default:
			text = before + "\n\n" + rest
		}
	}
	return strings.TrimSpace(text)
}

func parsePreservedState(text string) WorkingState {
	var ws WorkingState
	start := strings.Index(text, PreservedStateMarker)
	if start < 0 {
		return ws
	}
	block := text[start+len(PreservedStateMarker):]
	if end := strings.Index(block, PreservedStateEndMarker); end >= 0 {
		block = block[:end]
	}
	section := ""
	for _, rawLine := range strings.Split(block, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "Goal:"):
			ws.Goal = strings.TrimSpace(strings.TrimPrefix(line, "Goal:"))
			section = ""
		case line == "Constraints:":
			section = "constraints"
		case line == "Todos:":
			section = "todos"
		case line == "Modified files:":
			section = "files"
		case strings.HasPrefix(line, "Last verification:"):
			ws.LastVerification = strings.TrimSpace(strings.TrimPrefix(line, "Last verification:"))
			section = ""
		case line == "Unresolved errors:":
			section = "errors"
		case strings.HasPrefix(line, "- "):
			item := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if item == "" {
				continue
			}
			switch section {
			case "constraints":
				ws.Constraints = append(ws.Constraints, item)
			case "files":
				ws.ModifiedFiles = append(ws.ModifiedFiles, item)
			case "todos":
				if strings.HasPrefix(item, "[") {
					if end := strings.IndexByte(item, ']'); end > 1 {
						status := strings.TrimSpace(item[1:end])
						content := strings.TrimSpace(item[end+1:])
						if content != "" {
							if status == "" {
								status = "pending"
							}
							ws.Todos = append(ws.Todos, todoEntry{Status: status, Content: content})
						}
					}
				}
			case "errors":
				ws.UnresolvedErrors = append(ws.UnresolvedErrors, item)
			}
		}
	}
	return ws
}

func collectPatchPaths(args any, out map[string]bool) {
	m, ok := args.(map[string]any)
	if !ok || m == nil {
		return
	}
	prefixes := []string{
		"*** Update File: ",
		"*** Add File: ",
		"*** Delete File: ",
		"*** Move to: ",
	}
	for _, key := range []string{"patch_text", "patch"} {
		raw, ok := m[key].(string)
		if !ok || raw == "" {
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			for _, pref := range prefixes {
				if strings.HasPrefix(trimmed, pref) {
					if fp := strings.TrimSpace(strings.TrimPrefix(trimmed, pref)); fp != "" {
						out[fp] = true
					}
					break
				}
			}
		}
	}
}

var trivialFollowUpPrompts = map[string]bool{
	"hi":         true,
	"hey":        true,
	"hello":      true,
	"ok":         true,
	"okay":       true,
	"yes":        true,
	"yep":        true,
	"go":         true,
	"continue":   true,
	"keep going": true,
	"proceed":    true,
	"resume":     true,
	"retry":      true,
	"try again":  true,
	"uh":         true,
	"uhh":        true,
	"uhhh":       true,
}

// firstSubstantiveUserPrompt extracts the session's initial task objective from
// user messages when no explicit /goal was set. Trivial greetings or
// continuation nudges ("hi", "continue", "uhh") are skipped so they are never
// promoted to a synthetic goal.
func firstSubstantiveUserPrompt(msgs []schema.Message) string {
	for _, msg := range msgs {
		if msg.Role != schema.RoleUser {
			continue
		}
		raw := strings.Join(strings.Fields(textOf(msg)), " ")
		if raw == "" {
			continue
		}
		norm := strings.ToLower(strings.Trim(raw, " \t\r\n.!?,-"))
		if trivialFollowUpPrompts[norm] {
			continue
		}
		return raw
	}
	return ""
}

func extractUserConstraints(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(rawLine), "-*• "))
		if line == "" {
			continue
		}
		// Split multi-sentence lines on ". " or "; " to isolate concise constraint clauses.
		clauses := splitConstraintClauses(line)
		for _, clause := range clauses {
			if isConstraintClause(clause) {
				out = append(out, clause)
			}
		}
	}
	return out
}

func splitConstraintClauses(line string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(line); i++ {
		if (line[i] == ';' || line[i] == '.') && i+1 < len(line) && line[i+1] == ' ' {
			seg := strings.TrimSpace(line[start:i])
			if seg != "" {
				parts = append(parts, seg)
			}
			start = i + 2
		}
	}
	if rest := strings.TrimSpace(line[start:]); rest != "" {
		parts = append(parts, rest)
	}
	return parts
}

func isConstraintClause(clause string) bool {
	if len(clause) < 8 {
		return false
	}
	lower := strings.ToLower(clause)
	for _, pat := range []string{
		"do not ",
		"don't ",
		"never ",
		"must not ",
		"without adding ",
		"zero new dep",
		"no new dep",
		"no external dep",
		"keep cgo_enabled=0",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	if (strings.Contains(lower, "keep ") || strings.Contains(lower, "leave ")) && strings.Contains(lower, "untouched") {
		return true
	}
	return false
}

func extractShellCommand(tool string, args any) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "shell", "exec":
	default:
		return ""
	}
	m, ok := args.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	for _, k := range []string{"command", "cmd"} {
		if v, ok := m[k].(string); ok {
			if trimmed := strings.TrimSpace(lineBreakReplacer.Replace(v)); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func isVerificationCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	for _, token := range []string{
		"go test",
		"go vet",
		"go build",
		"pytest",
		"npm test",
		"pnpm test",
		"yarn test",
		"cargo test",
		"mvn test",
		"gradle test",
		"make test",
		"jest",
		"vitest",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func formatVerificationStatus(cmd string, isErr bool, output string) string {
	cmd = strings.TrimSpace(lineBreakReplacer.Replace(cmd))
	if len(cmd) > 90 {
		cmd = utf8Prefix(cmd, 87) + "..."
	}
	failed := isErr || strings.Contains(output, "--- FAIL:") || strings.HasPrefix(strings.TrimSpace(output), "FAIL\t")
	if !failed {
		res := "PASS: " + cmd
		if len(res) > maxPreservedVerificationChars {
			res = utf8Prefix(res, maxPreservedVerificationChars) + "..."
		}
		return res
	}
	snippet := extractFailureSnippet(output)
	res := "FAIL: " + cmd
	if snippet != "" {
		res += " — " + snippet
	}
	if len(res) > maxPreservedVerificationChars {
		res = utf8Prefix(res, maxPreservedVerificationChars) + "..."
	}
	return res
}

func extractFailureSnippet(output string) string {
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(line, "--- FAIL:") || strings.Contains(lower, "error") || strings.Contains(lower, "fail") {
			if len(line) > 80 {
				return utf8Prefix(line, 77) + "..."
			}
			return line
		}
	}
	return compactErrorLine("", output)
}
