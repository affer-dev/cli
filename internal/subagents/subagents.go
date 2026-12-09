// Package subagents loads and manages .affer/agents/*.md definitions.
package subagents

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxRounds leaves enough room for substantial research while keeping
// an explicit bound. Named profiles may choose their own positive limit.
const DefaultMaxRounds = 50

const maxAgentFileBytes = 256 << 10

// Definition is one agent profile parsed from frontmatter + body.
type Definition struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tools       []string `json:"tools,omitempty"`
	Model       string   `json:"model,omitempty"`
	MaxRounds   int      `json:"maxRounds,omitempty"`
	System      string   `json:"-"`
	Source      string   `json:"source"` // "builtin" | "user" | "project"
	Path        string   `json:"path,omitempty"`
}

// Builtin returns the built-in task agent (nested task calls disallowed).
func Builtin() Definition {
	return Definition{
		Name:        "task",
		Description: "General-purpose subagent for research and multi-step read-only tasks.",
		Tools:       []string{"read", "glob", "grep", "ls", "todo"},
		MaxRounds:   DefaultMaxRounds,
		Source:      "builtin",
	}
}

func normalizeLineEndings(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func stripBalancedQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return data, nil
}

// parseFrontmatter splits a minimal `key: value` YAML-ish header from the body.
// Keys are normalized to lower case and at most one balanced pair of outer
// quotes is stripped from values.
func parseFrontmatter(text string) (map[string]string, string) {
	norm := normalizeLineEndings(strings.TrimPrefix(text, "\xef\xbb\xbf"))
	lines := strings.Split(norm, "\n")
	meta := map[string]string{}
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			l := strings.TrimSpace(lines[i])
			if l == "---" {
				for _, fl := range lines[1:i] {
					fl = strings.TrimSpace(fl)
					if j := strings.Index(fl, ":"); j > 0 {
						k := strings.ToLower(strings.TrimSpace(fl[:j]))
						v := stripBalancedQuotes(strings.TrimSpace(fl[j+1:]))
						meta[k] = v
					}
				}
				return meta, strings.Join(lines[i+1:], "\n")
			}
		}
		// Unclosed opening ---: treat entire file as body rather than swallowing it.
		return meta, norm
	}
	return meta, norm
}

// parseList parses `[a, b]` or comma-separated values.
func parseList(v string) []string {
	v = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(v), "]"), "[")
	var out []string
	for _, part := range strings.Split(v, ",") {
		p := stripBalancedQuotes(strings.TrimSpace(part))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// sanitizeTools enforces the no-nested-task invariant by stripping "task"
// (case-insensitively) and empty entries from a subagent's tool allowlist.
func sanitizeTools(tools []string) []string {
	if len(tools) == 0 {
		return nil
	}
	builtinName := Builtin().Name
	out := make([]string, 0, len(tools))
	seen := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		t = strings.TrimSpace(t)
		if t == "" || strings.EqualFold(t, builtinName) {
			continue
		}
		key := strings.ToLower(t)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseFile(path, source string) (*Definition, error) {
	data, err := readBoundedFile(path, maxAgentFileBytes)
	if err != nil {
		return nil, err
	}
	d := parseContent(string(data), source)
	if d.Name == "" {
		base := filepath.Base(path)
		d.Name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	d.Path = path
	return d, nil
}

// parseContent parses frontmatter+body text into a Definition.
func parseContent(text, source string) *Definition {
	meta, body := parseFrontmatter(text)
	name := meta["name"]
	d := &Definition{
		Name:        name,
		Description: meta["description"],
		Tools:       sanitizeTools(parseList(meta["tools"])),
		Model:       meta["model"],
		System:      strings.TrimSpace(body),
		Source:      source,
		MaxRounds:   DefaultMaxRounds,
	}
	rawRounds := meta["maxrounds"]
	if rawRounds == "" {
		rawRounds = meta["max_rounds"]
	}
	if rawRounds != "" {
		if parsed, err := strconv.Atoi(rawRounds); err == nil && parsed > 0 {
			d.MaxRounds = parsed
		}
	}
	return d
}

func validateAgentName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid agent name %q", name)
	}
	if strings.TrimSpace(name) != name || strings.ContainsAny(name, "/\\<>:\"|?*\r\n\x00") || strings.Contains(name, "..") {
		return fmt.Errorf("agent name %q contains invalid characters", name)
	}
	return nil
}

// LoadAll returns builtin + user + project agents (later sources win on name,
// except the builtin "task" agent which cannot be overwritten).
func LoadAll(userDir, projectDir string) []Definition {
	builtin := Builtin()
	all := map[string]Definition{builtin.Name: builtin}
	readDir := func(dir, source string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
				continue
			}
			d, err := parseFile(filepath.Join(dir, e.Name()), source)
			if err != nil || validateAgentName(d.Name) != nil {
				continue
			}
			if strings.EqualFold(d.Name, builtin.Name) {
				continue
			}
			all[d.Name] = *d
		}
	}
	readDir(userDir, "user")
	readDir(projectDir, "project")
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Definition, 0, len(names))
	for _, n := range names {
		out = append(out, all[n])
	}
	return out
}

// Get returns one agent by name.
func Get(userDir, projectDir, name string) (*Definition, bool) {
	for _, d := range LoadAll(userDir, projectDir) {
		if d.Name == name {
			return &d, true
		}
	}
	return nil, false
}

// Save writes a definition with name validation, builtin protection, and
// no-nested-task enforcement.
func Save(dir string, d Definition) error {
	if err := validateAgentName(d.Name); err != nil {
		return err
	}
	if strings.EqualFold(d.Name, Builtin().Name) {
		return fmt.Errorf("cannot overwrite builtin agent %q", Builtin().Name)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	cleanOneLine := func(s string) string {
		return strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(s))
	}
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", d.Name)
	if d.Description != "" {
		fmt.Fprintf(&b, "description: %s\n", cleanOneLine(d.Description))
	}
	if len(d.Tools) > 0 {
		var cleanTools []string
		for _, t := range sanitizeTools(d.Tools) {
			if ct := cleanOneLine(t); ct != "" {
				cleanTools = append(cleanTools, ct)
			}
		}
		if len(cleanTools) > 0 {
			fmt.Fprintf(&b, "tools: [%s]\n", strings.Join(cleanTools, ", "))
		}
	}
	if d.Model != "" {
		fmt.Fprintf(&b, "model: %s\n", cleanOneLine(d.Model))
	}
	if d.MaxRounds > 0 {
		fmt.Fprintf(&b, "maxRounds: %d\n", d.MaxRounds)
	}
	b.WriteString("---\n")
	b.WriteString(d.System)
	path := filepath.Join(dir, d.Name+".md")
	tmpFile, err := os.CreateTemp(dir, "."+d.Name+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tmpFile.WriteString(b.String()); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Chmod(path, 0o600)
			bak := fmt.Sprintf("%s.affer-save-%d.bak", path, time.Now().UnixNano())
			if bakErr := os.Rename(path, bak); bakErr == nil {
				if err2 := os.Rename(tmp, path); err2 != nil {
					_ = os.Rename(bak, path)
					return err2
				}
				_ = os.Remove(bak)
				cleanup = false
				return nil
			}
		}
		return err
	}
	cleanup = false
	return nil
}

// Delete removes an agent definition file (builtin cannot be deleted).
func Delete(dir, name string) error {
	if err := validateAgentName(name); err != nil {
		return err
	}
	if strings.EqualFold(name, Builtin().Name) {
		return fmt.Errorf("cannot delete builtin agent %q", Builtin().Name)
	}
	return os.Remove(filepath.Join(dir, name+".md"))
}
