package tools

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
)

// ReplaySafeBytes is the largest tool result that reaches the model intact.
// Provider adapters cut every replayed tool result to ai.replayCapChars
// (12,000 bytes) by dropping its middle, so this must stay <= that cap.
// Larger results are saved under Context.OutputDir and replaced by an
// excerpt that names the saved file.
const ReplaySafeBytes = 11_500

const (
	spillMaxFiles   = 200
	spillMaxAge     = 7 * 24 * time.Hour
	spillPruneEvery = time.Minute
	spillRegistered = 1000
)

var spillState struct {
	sync.Mutex
	files     map[string]bool
	order     []string
	lastPrune time.Time
}

// DefaultOutputDir is where oversized tool results are saved by default.
func DefaultOutputDir() string { return filepath.Join(paths.DataDir(), "tool-output") }

// IsToolOutputFile reports whether path is a full-output file saved by this
// process for an oversized tool result. The permission engine lets read-only
// tools open these files without a workspace prompt.
func IsToolOutputFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	key := paths.CanonicalPath(path)
	spillState.Lock()
	defer spillState.Unlock()
	return spillState.files[key]
}

func registerSpill(path string) {
	key := paths.CanonicalPath(path)
	spillState.Lock()
	defer spillState.Unlock()
	if spillState.files == nil {
		spillState.files = map[string]bool{}
	}
	if spillState.files[key] {
		return
	}
	spillState.files[key] = true
	spillState.order = append(spillState.order, key)
	for len(spillState.order) > spillRegistered {
		delete(spillState.files, spillState.order[0])
		spillState.order = spillState.order[1:]
	}
}

var spillNameRe = regexp.MustCompile(`[^a-z0-9_]+`)

// saveFullOutput writes content to OutputDir and returns the file path.
func (c *Context) saveFullOutput(tool, content string) (string, error) {
	if c == nil || c.OutputDir == "" {
		return "", fmt.Errorf("no tool-output directory is configured")
	}
	if err := os.MkdirAll(c.OutputDir, 0o700); err != nil {
		return "", err
	}
	name := spillNameRe.ReplaceAllString(strings.ToLower(tool), "_")
	if name == "" || len(name) > 40 {
		name = "tool"
	}
	sum := sha256.Sum256([]byte(content))
	path := filepath.Join(c.OutputDir, fmt.Sprintf("%s-%s-%x.txt", name, time.Now().Format("20060102-150405"), sum[:6]))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	registerSpill(path)
	pruneToolOutput(c.OutputDir, path, false)
	return path, nil
}

// pruneToolOutput drops saved outputs older than spillMaxAge and keeps at most
// spillMaxFiles. Failures are ignored: pruning is housekeeping.
func pruneToolOutput(dir, keep string, force bool) {
	spillState.Lock()
	if !force && time.Since(spillState.lastPrune) < spillPruneEvery {
		spillState.Unlock()
		return
	}
	spillState.lastPrune = time.Now()
	spillState.Unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type saved struct {
		path string
		mod  time.Time
	}
	var files []saved
	var removed []string
	cutoff := time.Now().Add(-spillMaxAge)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if p == keep {
			continue
		}
		if info.ModTime().Before(cutoff) {
			key := paths.CanonicalPath(p)
			if err := os.Remove(p); err == nil || os.IsNotExist(err) {
				removed = append(removed, key)
			}
			continue
		}
		files = append(files, saved{p, info.ModTime()})
	}
	if extra := len(files) - (spillMaxFiles - 1); extra > 0 {
		sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
		for _, f := range files[:extra] {
			key := paths.CanonicalPath(f.path)
			if err := os.Remove(f.path); err == nil || os.IsNotExist(err) {
				removed = append(removed, key)
			}
		}
	}
	if len(removed) > 0 {
		spillState.Lock()
		for _, key := range removed {
			delete(spillState.files, key)
		}
		spillState.Unlock()
	}
}

// spillText prepares saved output for the read tool: control characters that
// read refuses become U+FFFD, and lines longer than read's per-line cap are
// wrapped so every byte stays reachable with offset/limit.
func spillText(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s) + len(s)/maxLineChars + 16)
	wrapped := false
	lineLen := 0
	for _, r := range s {
		if r == '\n' {
			b.WriteByte('\n')
			lineLen = 0
			continue
		}
		if unicode.IsControl(r) && r != '\r' && r != '\t' && r != '\f' && r != 0x1b {
			r = utf8.RuneError
		}
		size := utf8.RuneLen(r)
		if lineLen+size > maxLineChars {
			b.WriteByte('\n')
			lineLen = 0
			wrapped = true
		}
		b.WriteRune(r)
		lineLen += size
	}
	return b.String(), wrapped
}

// lineOf returns the 1-based line number of byte offset p in s.
func lineOf(s string, p int) int { return strings.Count(s[:p], "\n") + 1 }

// cutHead returns a prefix of s of at most n bytes, ending after a newline
// when one falls in the last half of the budget.
func cutHead(s string, n int) string {
	head := utf8Prefix(s, n)
	if len(head) == len(s) {
		return head
	}
	if i := strings.LastIndexByte(head, '\n'); i >= 0 && i+1 >= len(head)/2 {
		return head[:i+1]
	}
	return head
}

// cutTail returns a suffix of s of at most n bytes, starting after a newline
// when one falls in the first half of the budget.
func cutTail(s string, n int) string {
	tail := utf8Suffix(s, n)
	if len(tail) == len(s) {
		return tail
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)/2 {
		return tail[i+1:]
	}
	return tail
}

// excerpt keeps the head and tail of full within limit bytes, together with
// a marker naming the omitted lines. headShare is the head's part of the
// budget; 1 keeps only the head.
func excerpt(full string, limit int, headShare float64, marker func(first, last, bytes int) string) string {
	if limit <= 0 {
		return ""
	}
	if len(full) <= limit {
		return full
	}
	lines := strings.Count(full, "\n") + 1
	// The marker's numbers are not known before cutting; reserve room for
	// the widest ones plus slack for format differences.
	budget := limit - len(marker(lines, lines, len(full))) - 32
	if budget <= 0 {
		return utf8Prefix(marker(1, lines, len(full)), limit)
	}
	head := cutHead(full, int(float64(budget)*headShare))
	tail := ""
	if headShare < 1 {
		tail = cutTail(full[len(head):], budget-len(head))
	}
	for {
		end := len(full) - len(tail)
		if end <= len(head) {
			return full
		}
		out := head + marker(lineOf(full, len(head)), lineOf(full, end-1), end-len(head)) + tail
		if len(out) <= limit || tail == "" {
			return utf8Prefix(out, limit)
		}
		nextTail := len(tail) - (len(out) - limit)
		if nextTail <= 0 {
			tail = ""
		} else {
			tail = utf8Suffix(tail, nextTail)
		}
	}
}

// replaySafe returns output unchanged when it fits in ReplaySafeBytes.
// Otherwise it saves the full text and returns a head+tail excerpt naming
// the saved file and the omitted line range.
func (c *Context) replaySafe(tool, output string) string {
	return c.replaySafeWithSuffix(tool, output, "")
}

// CapToolOutput caps output to at most limit bytes (defaulting to
// ReplaySafeBytes if limit <= 0) using the same UTF-8-safe excerpt and
// spill-to-disk recovery path as Registry.Run.
func CapToolOutput(outputDir, tool, output string, limit int) string {
	if limit <= 0 {
		limit = ReplaySafeBytes
	}
	c := &Context{OutputDir: outputDir}
	return c.replaySafeWithLimit(tool, strings.ToValidUTF8(output, "\uFFFD"), "", limit)
}

// replaySafeWithSuffix is replaySafe for output whose suffix, such as an exit
// status line, must stay visible after the excerpt.
func (c *Context) replaySafeWithSuffix(tool, body, suffix string) string {
	return c.replaySafeWithLimit(tool, body, suffix, ReplaySafeBytes)
}

func (c *Context) replaySafeWithLimit(tool, body, suffix string, limit int) string {
	if limit <= 0 {
		limit = ReplaySafeBytes
	}
	if len(body)+len(suffix) <= limit {
		return body + suffix
	}
	var full, shownBody string
	var wrapped bool
	switch {
	case suffix == "":
		shownBody, wrapped = spillText(body)
		full = shownBody
	case strings.HasPrefix(suffix, "\n"):
		var bodyWrapped, suffixWrapped bool
		shownBody, bodyWrapped = spillText(body)
		spilledSuffix, suffixWrapped := spillText(suffix)
		full = shownBody + spilledSuffix
		wrapped = bodyWrapped || suffixWrapped
	default:
		full, wrapped = spillText(body + suffix)
		shownBody, _ = spillText(body) // a prefix of full: line numbers agree
	}
	path, err := c.saveFullOutput(tool, full)
	avail := limit - len(suffix)
	if avail <= 0 {
		return utf8Prefix(suffix, limit)
	}
	total := strings.Count(full, "\n") + 1
	return excerpt(shownBody, avail, 0.6, func(first, last, bytes int) string {
		return omittedNote(first, last, bytes, total, len(full), path, wrapped, err)
	}) + suffix
}

func omittedNote(first, last, bytes, totalLines, totalBytes int, path string, wrapped bool, saveErr error) string {
	span := fmt.Sprintf("lines %d-%d (%d bytes)", first, last, bytes)
	if first == last {
		span = fmt.Sprintf("part of line %d (%d bytes)", first, bytes)
	}
	if saveErr != nil {
		return fmt.Sprintf("\n[... %s omitted. The full output (%d lines, %d bytes) could not be saved (%v); narrow the command or request to see the rest ...]\n",
			span, totalLines, totalBytes, saveErr)
	}
	wrap := ""
	if wrapped {
		wrap = " Lines longer than 2000 bytes were wrapped in that file."
	}
	return fmt.Sprintf("\n[... %s omitted. Full output (%d lines, %d bytes) saved to %s; view the omitted part with read offset=%d limit=%d.%s ...]\n",
		span, totalLines, totalBytes, path, first, min(2000, last-first+1), wrap)
}

const (
	backpressureMaxLines = 20
	backpressureMaxBytes = 2048
)

var (
	noisyCmdRe = regexp.MustCompile(`(?i)(?:^|[;&|\s])(?:go\s+(?:test|build|vet)|(?:py\.)?pytest|python3?\s+-m\s+(?:pytest|unittest)|(?:npm|pnpm|yarn|bun)\s+(?:test|run\s+(?:test|build))|vitest|jest|mocha|ava|cargo\s+(?:test|build|check|clippy)|(?:mvn|gradle|\./gradlew|dotnet|ctest|bazel)\s+(?:test|build|check)|make\s+(?:test|check))(?:\s|$|[;&|])`)
	reCompiler = regexp.MustCompile(`(?:\.go:\d+(?::\d+)?:|:\d+:\d+:\s*(?:fatal\s+)?error:|error\[E\d+\]:|error\s+TS\d+:)`)
	reStack    = regexp.MustCompile(`^(?:\t.*\.go:\d+|\s+at\s+\S+|\s+File\s+".*",\s+line\s+\d+|Traceback \(most recent call last\):)`)
)

func countOutputLines(s string) int {
	if s == "" {
		return 0
	}
	trimmed := strings.TrimSuffix(s, "\n")
	if trimmed == "" {
		return 1
	}
	return strings.Count(trimmed, "\n") + 1
}

func isNoisyTestOrBuild(command, body string) bool {
	if noisyCmdRe.MatchString(command) {
		return true
	}
	for _, marker := range []string{
		"=== RUN ",
		"--- PASS:",
		"--- FAIL:",
		"=== test session starts ===",
		"Test Suites:",
		"test result: ok.",
		"test result: FAILED.",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return strings.HasPrefix(body, "ok  \t") || strings.Contains(body, "\nok  \t")
}

// formatShellOutput applies asymmetric backpressure to foreground shell output:
//   - Short outputs (<= 20 lines and <= 2048 bytes) are passed through unchanged.
//   - Verbose passing test/build outputs are saved in full and compacted to a
//     concise summary ending with "\n[exit 0]".
//   - Failing outputs that exceed ReplaySafeBytes are saved in full and
//     excerpted with priority given to failure diagnostics.
func (c *Context) formatShellOutput(command, body string, exitErr bool, status string) string {
	if !exitErr {
		isVerbose := len(body) > backpressureMaxBytes || countOutputLines(body) > backpressureMaxLines
		if isVerbose && isNoisyTestOrBuild(command, body) {
			return c.compactPassingTestOutput(body)
		}
		return c.replaySafeWithSuffix("bash", body, status)
	}
	if len(body)+len(status) <= ReplaySafeBytes {
		return body + status
	}
	full, wrapped := spillText(body + status)
	path, saveErr := c.saveFullOutput("bash", full)
	totalLines := strings.Count(full, "\n") + 1
	budget := ReplaySafeBytes - len(status)
	if budget <= 0 {
		return utf8Prefix(status, ReplaySafeBytes)
	}
	return c.failureExcerpt(body, budget, path, wrapped, saveErr, totalLines, len(full)) + status
}

func isNoisyPassingLine(trimmed string) bool {
	switch {
	case strings.HasPrefix(trimmed, "=== RUN "),
		strings.HasPrefix(trimmed, "=== PAUSE "),
		strings.HasPrefix(trimmed, "=== CONT "),
		strings.HasPrefix(trimmed, "--- PASS:"),
		strings.HasPrefix(trimmed, "--- SKIP:"),
		strings.HasPrefix(trimmed, "collecting "),
		strings.HasPrefix(trimmed, "✓ "),
		strings.HasPrefix(trimmed, "√ "),
		strings.HasPrefix(trimmed, "RUNS "):
		return true
	case strings.HasPrefix(trimmed, "test ") && strings.HasSuffix(trimmed, " ... ok"):
		return true
	case strings.Contains(trimmed, " PASSED") && !strings.Contains(trimmed, "passed in"):
		return true
	}
	return false
}

func isPreservedPassSummaryLine(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	switch {
	case trimmed == "PASS",
		strings.HasPrefix(trimmed, "ok  \t"),
		strings.HasPrefix(trimmed, "?   \t"),
		strings.HasPrefix(trimmed, "PASS "),
		strings.HasPrefix(trimmed, "Test Suites:"),
		strings.HasPrefix(trimmed, "Tests:"),
		strings.HasPrefix(trimmed, "Test Files "),
		strings.HasPrefix(trimmed, "Snapshots:"),
		strings.HasPrefix(trimmed, "Time:"),
		strings.HasPrefix(trimmed, "Duration "),
		strings.HasPrefix(trimmed, "test result: ok."),
		strings.HasPrefix(trimmed, "Finished "):
		return true
	case strings.HasPrefix(trimmed, "===") && strings.Contains(trimmed, "passed"):
		return true
	}
	return false
}

func (c *Context) compactPassingTestOutput(body string) string {
	const exitSuffix = "\n[exit 0]"
	full, wrapped := spillText(body)
	path, saveErr := c.saveFullOutput("bash", full)

	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	totalLines := len(lines)
	totalBytes := len(body)

	var passedCount, skippedCount, pkgOKCount int
	var kept []string
	inPassingTestLogs := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "=== RUN ") || strings.HasPrefix(trimmed, "=== CONT "):
			inPassingTestLogs = true
			continue
		case strings.HasPrefix(trimmed, "--- PASS:"):
			passedCount++
			inPassingTestLogs = false
			continue
		case strings.HasPrefix(trimmed, "--- SKIP:"):
			skippedCount++
			inPassingTestLogs = false
			continue
		case strings.HasPrefix(trimmed, "test ") && strings.HasSuffix(trimmed, " ... ok"):
			passedCount++
			continue
		case strings.HasPrefix(trimmed, "✓ ") || strings.HasPrefix(trimmed, "√ "):
			passedCount++
			continue
		case strings.Contains(trimmed, " PASSED") && !strings.Contains(trimmed, "passed in"):
			passedCount++
			continue
		case isNoisyPassingLine(trimmed):
			continue
		case isPreservedPassSummaryLine(trimmed):
			inPassingTestLogs = false
			if strings.HasPrefix(trimmed, "ok  \t") {
				pkgOKCount++
			}
			kept = append(kept, line)
			continue
		}
		// Drop indented sub-test log lines emitted during passing tests.
		if inPassingTestLogs && (strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t")) {
			continue
		}
		inPassingTestLogs = false
		if trimmed != "" {
			kept = append(kept, line)
		}
	}

	var counts []string
	if pkgOKCount > 0 {
		counts = append(counts, fmt.Sprintf("packages ok: %d", pkgOKCount))
	}
	if passedCount > 0 {
		counts = append(counts, fmt.Sprintf("passed: %d", passedCount))
	}
	if skippedCount > 0 {
		counts = append(counts, fmt.Sprintf("skipped: %d", skippedCount))
	}
	countStr := ""
	if len(counts) > 0 {
		countStr = " (" + strings.Join(counts, ", ") + ")"
	}

	var logNote string
	if saveErr != nil {
		logNote = fmt.Sprintf("[backpressure] Compacted %d lines (%d bytes)%s. Full output could not be saved (%v).",
			totalLines, totalBytes, countStr, saveErr)
	} else {
		wrap := ""
		if wrapped {
			wrap = " (long lines wrapped)"
		}
		logNote = fmt.Sprintf("[backpressure] Compacted %d lines (%d bytes)%s. Full output saved to %s%s.",
			totalLines, totalBytes, countStr, path, wrap)
	}

	summaryBudget := ReplaySafeBytes - len(exitSuffix) - len(logNote) - 2
	keptText := strings.Join(kept, "\n")
	if len(keptText) > summaryBudget && summaryBudget > 0 {
		keptText = excerpt(keptText, summaryBudget, 0.4, func(first, last, bytes int) string {
			return fmt.Sprintf("\n[... %d summary lines omitted ...]\n", last-first+1)
		})
	} else if summaryBudget <= 0 {
		keptText = ""
	}

	var out strings.Builder
	if keptText != "" {
		out.WriteString(keptText)
		out.WriteByte('\n')
	}
	out.WriteString(logNote)
	out.WriteString(exitSuffix)
	return out.String()
}

func isFailureDiagnosticLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	switch {
	case strings.HasPrefix(trimmed, "--- FAIL:"),
		trimmed == "FAIL",
		strings.HasPrefix(trimmed, "FAIL\t"),
		strings.HasPrefix(trimmed, "FAIL "),
		strings.HasPrefix(trimmed, "FAILED"),
		strings.Contains(trimmed, "panic:"),
		strings.Contains(trimmed, "fatal error:"),
		strings.HasPrefix(trimmed, "goroutine "),
		strings.Contains(trimmed, "Error:"),
		strings.Contains(trimmed, "error:"),
		strings.Contains(trimmed, "ERROR:"),
		strings.Contains(trimmed, "ERR!"),
		strings.Contains(trimmed, "AssertionError"),
		strings.Contains(trimmed, "TypeError"),
		strings.Contains(trimmed, "SyntaxError"),
		strings.Contains(trimmed, "test result: FAILED"),
		strings.Contains(trimmed, "FAILURES"):
		return true
	}
	return reCompiler.MatchString(line) || reStack.MatchString(line)
}

type lineWindow struct {
	start int
	end   int // inclusive
}

func (c *Context) failureExcerpt(body string, budget int, path string, wrapped bool, saveErr error, totalLines, totalBytes int) string {
	var footer string
	if saveErr != nil {
		footer = fmt.Sprintf("\n[... Failure diagnostics prioritized. Full output (%d lines, %d bytes) could not be saved (%v). ...]",
			totalLines, totalBytes, saveErr)
	} else {
		wrap := ""
		if wrapped {
			wrap = " (long lines wrapped)"
		}
		footer = fmt.Sprintf("\n[... Failure diagnostics prioritized. Full output (%d lines, %d bytes) saved to %s%s. ...]",
			totalLines, totalBytes, path, wrap)
	}

	lines := strings.Split(body, "\n")
	var windows []lineWindow
	for i, line := range lines {
		if isFailureDiagnosticLine(line) {
			windows = append(windows, lineWindow{
				start: max(0, i-2),
				end:   min(len(lines)-1, i+6),
			})
		}
	}

	if len(windows) == 0 {
		shownBody, _ := spillText(body)
		return excerpt(shownBody, budget, 0.6, func(first, last, bytes int) string {
			return omittedNote(first, last, bytes, totalLines, totalBytes, path, wrapped, saveErr)
		})
	}

	// Also retain the tail so final package/runner summaries are visible.
	tailStart := max(0, len(lines)-15)
	windows = append(windows, lineWindow{start: tailStart, end: len(lines) - 1})

	sort.Slice(windows, func(i, j int) bool {
		if windows[i].start != windows[j].start {
			return windows[i].start < windows[j].start
		}
		return windows[i].end < windows[j].end
	})

	merged := make([]lineWindow, 0, len(windows))
	for _, w := range windows {
		if len(merged) == 0 || w.start > merged[len(merged)-1].end+2 {
			merged = append(merged, w)
		} else if w.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = w.end
		}
	}

	contentBudget := budget - len(footer)
	if contentBudget <= 0 {
		return utf8Prefix(footer, budget)
	}

	var b strings.Builder
	prevEnd := -1
	for _, w := range merged {
		var gap string
		if prevEnd >= 0 && w.start > prevEnd+1 {
			gap = fmt.Sprintf("\n[... lines %d-%d omitted ...]\n", prevEnd+2, w.start)
		} else if prevEnd < 0 && w.start > 0 {
			gap = fmt.Sprintf("[... lines 1-%d omitted ...]\n", w.start)
		} else if b.Len() > 0 {
			gap = "\n"
		}
		block := strings.Join(lines[w.start:w.end+1], "\n")
		if b.Len()+len(gap)+len(block) <= contentBudget {
			b.WriteString(gap)
			b.WriteString(block)
			prevEnd = w.end
			continue
		}
		rem := contentBudget - b.Len() - len(gap)
		if rem > 64 {
			b.WriteString(gap)
			b.WriteString(cutHead(block, rem))
		}
		break
	}

	out := b.String() + footer
	if len(out) > budget {
		return utf8Prefix(out, budget)
	}
	return out
}
