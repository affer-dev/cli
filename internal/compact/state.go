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

	maxPreservedStateBytes = 2400
	maxPreservedTodos      = 20
	maxPreservedFiles      = 30
	maxPreservedErrors     = 5
	maxPreservedErrorChars = 160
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
	Todos            []todoEntry
	ModifiedFiles    []string
	UnresolvedErrors []string
}

func (ws WorkingState) isEmpty() bool {
	return ws.Goal == "" && len(ws.Todos) == 0 && len(ws.ModifiedFiles) == 0 && len(ws.UnresolvedErrors) == 0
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
		tool string
		path string
	}{}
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
						tool string
						path string
					}{tool: p.Tool, path: firstPath}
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
		case line == "Todos:":
			section = "todos"
		case line == "Modified files:":
			section = "files"
		case line == "Unresolved errors:":
			section = "errors"
		case strings.HasPrefix(line, "- "):
			item := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if item == "" {
				continue
			}
			switch section {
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
