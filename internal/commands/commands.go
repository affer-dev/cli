// Package commands implements custom slash commands from .md files.
package commands

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/procenv"
)

const maxCommandFileBytes = 256 << 10

// Command is a loaded custom command.
type Command struct {
	Name        string `json:"name"` // e.g. "project:sub:fix"
	Description string `json:"description,omitempty"`
	ArgHint     string `json:"argumentHint,omitempty"`
	Agent       string `json:"agent,omitempty"`
	Model       string `json:"model,omitempty"`
	Subagent    bool   `json:"subagent,omitempty"`
	Body        string `json:"body"`
	Path        string `json:"path,omitempty"`
	Source      string `json:"source"` // "user" | "project"
}

// Load reads *.md recursively from user and project command dirs.
func Load(userDir, projectDir string) []Command {
	var out []Command
	scan := func(root, prefix, source string) {
		if root == "" {
			return
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != root && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".md") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil
			}
			rel = strings.TrimSuffix(rel, ".md")
			parts := strings.Split(filepath.ToSlash(rel), "/")
			name := prefix + ":" + strings.Join(parts, ":")
			data, err := readBoundedFile(path, maxCommandFileBytes)
			if err != nil {
				return nil
			}
			body, meta := parseFrontmatter(string(data))
			out = append(out, Command{
				Name:        name,
				Description: meta["description"],
				ArgHint:     firstNonEmpty(meta["argument-hint"], meta["arguments"]),
				Agent:       meta["agent"],
				Model:       meta["model"],
				Subagent:    strings.EqualFold(meta["subagent"], "true") || strings.EqualFold(meta["subtask"], "true"),
				Body:        body,
				Path:        path,
				Source:      source,
			})
			return nil
		})
	}
	scan(userDir, "user", "user")
	scan(projectDir, "project", "project")
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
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

// parseFrontmatter pulls an optional leading `---` YAML-style frontmatter map
// and preserves backwards-compatible description extraction.
func parseFrontmatter(text string) (body string, meta map[string]string) {
	meta = map[string]string{}
	norm := normalizeLineEndings(strings.TrimPrefix(text, "\xef\xbb\xbf"))
	lines := strings.Split(norm, "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if trimmed == "---" {
				for _, fl := range lines[1:i] {
					fl = strings.TrimSpace(fl)
					if idx := strings.Index(fl, ":"); idx > 0 {
						k := strings.ToLower(strings.TrimSpace(fl[:idx]))
						v := stripBalancedQuotes(strings.TrimSpace(fl[idx+1:]))
						meta[k] = v
					}
				}
				return strings.Join(lines[i+1:], "\n"), meta
			}
		}
	}
	return norm, meta
}

// Find looks up a command by name (case-insensitive).
func Find(cmds []Command, name string) (Command, bool) {
	for _, c := range cmds {
		if strings.EqualFold(c.Name, name) {
			return c, true
		}
	}
	return Command{}, false
}

// ExpandOptions configure expansion.
type ExpandOptions struct {
	ProjectRoot string
	Args        string
	// ConfirmShell gates !`cmd` execution; nil = refuse.
	ConfirmShell func(cmd string) bool
	ShellTimeout time.Duration
	// Context cancels running !`cmd` lines; nil means context.Background.
	Context context.Context
}

// SplitArgs tokenizes command arguments respecting single/double quotes and
// backslash escapes without altering literal characters inside tokens.
func SplitArgs(raw string) []string {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(raw) && (raw[i+1] == '"' || raw[i+1] == '\\') {
				i++
				cur.WriteByte(raw[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case ' ', '\t', '\r', '\n':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case '"', '\'':
			inToken = true
			quote = ch
		case '\\':
			inToken = true
			if i+1 < len(raw) && strings.ContainsRune(" \t\r\n\\\"'", rune(raw[i+1])) {
				i++
				cur.WriteByte(raw[i])
			} else {
				cur.WriteByte(ch)
			}
		default:
			inToken = true
			cur.WriteByte(ch)
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}

func isIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_' || (b >= '1' && b <= '9')
}

func isIdentChar(b byte) bool {
	return isIdentStart(b) || b == '0'
}

func parsePositiveInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
		if n > 1024 {
			return 0, false
		}
	}
	if n <= 0 {
		return 0, false
	}
	return n, true
}

func findMaxPositional(body string) int {
	maxN := 0
	for i := 0; i < len(body); i++ {
		if body[i] != '$' || i+1 >= len(body) || !isIdentStart(body[i+1]) {
			continue
		}
		j := i + 2
		for j < len(body) && isIdentChar(body[j]) {
			j++
		}
		if n, ok := parsePositiveInt(body[i+1 : j]); ok && n > maxN {
			maxN = n
		}
		i = j - 1
	}
	return maxN
}

// Expand fills a command template. @file and !`cmd` directives are taken only
// from the template itself and their output is inserted verbatim. $ARGUMENTS,
// $1..$N, $NAME and KEY=VAL placeholders are substituted afterwards, only on
// the remaining template lines, so arguments can never create a directive and
// inserted values never undergo recursive or regex expansion.
func Expand(cmd Command, opts ExpandOptions) (string, error) {
	if opts.Context != nil && opts.Context.Err() != nil {
		return "", opts.Context.Err()
	}
	tokens := SplitArgs(opts.Args)
	kvMap := map[string]string{}
	for _, kv := range tokens {
		if idx := strings.Index(kv, "="); idx > 0 {
			kvMap[strings.ToUpper(kv[:idx])] = kv[idx+1:]
		}
	}
	lines := strings.Split(normalizeLineEndings(cmd.Body), "\n")
	directive := make([]bool, len(lines))
	var plain []string
	for i, line := range lines {
		if opts.Context != nil && opts.Context.Err() != nil {
			return "", opts.Context.Err()
		}
		directive[i] = isFileDirective(line) || len(shellDirectives(line)) > 0
		if !directive[i] {
			plain = append(plain, line)
		}
	}
	maxPos := findMaxPositional(strings.Join(plain, "\n"))

	usedArgs := false
	out := make([]string, len(lines))
	for i, line := range lines {
		if opts.Context != nil && opts.Context.Err() != nil {
			return "", opts.Context.Err()
		}
		if directive[i] {
			out[i] = expandDirective(line, opts)
			if opts.Context != nil && opts.Context.Err() != nil {
				return "", opts.Context.Err()
			}
			continue
		}
		var used bool
		out[i], used = substitute(line, cmd.Name, opts.Args, tokens, kvMap, maxPos)
		usedArgs = usedArgs || used
	}

	body := strings.Join(out, "\n")
	if !usedArgs && strings.TrimSpace(opts.Args) != "" {
		trimmed := strings.TrimSpace(body)
		if trimmed == "" {
			body = strings.TrimSpace(opts.Args)
		} else {
			body = trimmed + "\n\n" + strings.TrimSpace(opts.Args)
		}
	}
	return body, nil
}

// substitute replaces placeholders in one template line.
func substitute(line, name, args string, tokens []string, kvMap map[string]string, maxPos int) (string, bool) {
	var out strings.Builder
	used := false
	for i := 0; i < len(line); {
		if line[i] == '$' && i+1 < len(line) && isIdentStart(line[i+1]) {
			j := i + 2
			for j < len(line) && isIdentChar(line[j]) {
				j++
			}
			ident := line[i+1 : j]
			switch {
			case ident == "ARGUMENTS":
				out.WriteString(args)
				used = true
				i = j
				continue
			case ident == "NAME":
				out.WriteString(name)
				i = j
				continue
			default:
				if pos, ok := parsePositiveInt(ident); ok {
					used = true
					idx := pos - 1
					if idx < len(tokens) {
						if pos == maxPos {
							out.WriteString(strings.Join(tokens[idx:], " "))
						} else {
							out.WriteString(tokens[idx])
						}
					}
					i = j
					continue
				}
				if val, ok := kvMap[ident]; ok {
					out.WriteString(val)
					used = true
					i = j
					continue
				}
			}
		}
		out.WriteByte(line[i])
		i++
	}
	return out.String(), used
}

// isFileDirective reports a whole-line @path import.
func isFileDirective(line string) bool {
	trimmed := strings.TrimSpace(line)
	return len(trimmed) > 1 && trimmed[0] == '@' && !strings.ContainsAny(trimmed, " \t")
}

type shellSpan struct{ start, end int } // byte range of !`cmd`, end exclusive

// shellDirectives finds every non-empty inline !`cmd` span in line.
func shellDirectives(line string) []shellSpan {
	var spans []shellSpan
	for from := 0; from < len(line); {
		i := strings.Index(line[from:], "!`")
		if i < 0 {
			break
		}
		start := from + i
		j := strings.IndexByte(line[start+2:], '`')
		if j < 0 {
			break
		}
		end := start + 2 + j + 1
		if strings.TrimSpace(line[start+2:end-1]) != "" {
			spans = append(spans, shellSpan{start, end})
		}
		from = end
	}
	return spans
}

// expandDirective resolves the directives of one template line. The leading
// text and indentation of an inline !`cmd` line are kept.
func expandDirective(line string, opts ExpandOptions) string {
	if isFileDirective(line) {
		target := strings.TrimPrefix(strings.TrimSpace(line), "@")
		if runtime.GOOS == "windows" && strings.HasPrefix(target, "/") {
			return "[file import refused: outside project root]"
		}
		full := target
		if !filepath.IsAbs(target) {
			full = filepath.Join(opts.ProjectRoot, target)
		}
		if !within(opts.ProjectRoot, full) {
			return "[file import refused: outside project root]"
		}
		file, err := os.Open(full)
		if err != nil {
			return line
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return "[file import refused: not a regular file]"
		}
		const maxImportBytes = 256 * 1024
		data, err := io.ReadAll(io.LimitReader(file, maxImportBytes+1))
		if err != nil {
			return "[file import failed: " + err.Error() + "]"
		}
		if len(data) > maxImportBytes {
			return "[file import refused: exceeds 256 KiB]"
		}
		return strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	}
	var b strings.Builder
	last := 0
	for _, sp := range shellDirectives(line) {
		if opts.Context != nil && opts.Context.Err() != nil {
			break
		}
		b.WriteString(line[last:sp.start])
		shellCmd := strings.TrimSpace(line[sp.start+2 : sp.end-1])
		if opts.ConfirmShell == nil || !opts.ConfirmShell(shellCmd) {
			b.WriteString("[shell expansion declined: " + shellCmd + "]")
		} else {
			b.WriteString(runShell(opts.Context, shellCmd, opts.ProjectRoot, opts.ShellTimeout))
		}
		last = sp.end
	}
	b.WriteString(line[last:])
	return b.String()
}

func resolveExistingSymlinks(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func normalizeWindowsDrive(p string) string {
	if len(p) >= 2 && p[1] == ':' && p[0] >= 'a' && p[0] <= 'z' && (len(p) == 2 || p[2] == '\\' || p[2] == '/') {
		return strings.ToUpper(p[:1]) + p[1:]
	}
	return p
}

func within(root, target string) bool {
	if root == "" {
		return false
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(target, "/") {
		return false
	}
	rootAbs := resolveExistingSymlinks(root)
	tAbs := resolveExistingSymlinks(target)
	if runtime.GOOS == "windows" {
		rootAbs = normalizeWindowsDrive(rootAbs)
		tAbs = normalizeWindowsDrive(tAbs)
	}
	rel, err := filepath.Rel(rootAbs, tAbs)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

type syncOut struct {
	mu        sync.Mutex
	b         bytes.Buffer
	truncated bool
}

func (s *syncOut) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	const maxShellBytes = 256 * 1024
	if room := maxShellBytes - s.b.Len(); len(p) > room {
		p = p[:max(0, room)]
		s.truncated = true
	}
	_, _ = s.b.Write(p)
	return n, nil
}

func runShell(parent context.Context, command, dir string, timeout time.Duration) string {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	prep, prepErr := prepareShell(ctx, command, dir)
	if prep != nil && prep.Cleanup != nil {
		defer prep.Cleanup()
	}
	if prepErr != nil {
		return fmt.Sprintf("[command error: %v]", prepErr)
	}
	c := prep.Cmd
	c.WaitDelay = time.Second
	var out syncOut
	c.Stdout = &out
	c.Stderr = &out
	var err error
	if startErr := c.Start(); startErr != nil {
		err = startErr
	} else {
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		select {
		case err = <-done:
		case <-ctx.Done():
			procenv.KillTree(c)
			<-done
			err = ctx.Err()
		}
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	raw := out.b.Bytes()
	if out.truncated {
		trimmed := 0
		for len(raw) > 0 && trimmed < 3 {
			r, size := utf8.DecodeLastRune(raw)
			if r != utf8.RuneError || size != 1 {
				break
			}
			if utf8.RuneStart(raw[len(raw)-1]) {
				raw = raw[:len(raw)-1]
				break
			}
			raw = raw[:len(raw)-1]
			trimmed++
		}
	}
	text := strings.ToValidUTF8(strings.TrimRight(string(raw), "\r\n"), "�")
	if out.truncated {
		text += "\n[command output truncated at 256 KiB]"
	}
	if err != nil {
		text += fmt.Sprintf("\n[command error: %v]", err)
	}
	return text
}
