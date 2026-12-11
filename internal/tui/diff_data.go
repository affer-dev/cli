package tui

import (
	"bytes"
	"context"
	"fmt"
	"github.com/affer-dev/affer/internal/tools"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DiffLineKind discriminates lines inside a parsed DiffFile.
type DiffLineKind int

const (
	DiffLineContext DiffLineKind = iota
	DiffLineAdd
	DiffLineDel
	DiffLineHunk
)

// DiffLine is one rendered line within a file diff card.
type DiffLine struct {
	Kind   DiffLineKind
	OldNum int
	NewNum int
	Text   string
}

// DiffFile captures one changed or untracked workspace file.
type DiffFile struct {
	Path      string
	OldPath   string
	Status    string // "A" | "M" | "D" | "R"
	Untracked bool
	Binary    bool
	Added     int
	Removed   int
	Lines     []DiffLine
	Reviewed  bool
}

// DiffReport holds structured workspace changes suitable for both rich split-pane
// TUI rendering and concise inline summaries.
type DiffReport struct {
	Root          string
	Branch        string
	BaseLabel     string
	Files         []DiffFile
	TotalAdd      int
	TotalDel      int
	MoreUntracked int
	StatusMsg     string // non-empty when clean or unavailable/skipped
	RawDiff       string // raw unified diff text for summary fallback
	Truncated     bool
}

type diffOutput struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *diffOutput) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.limit - b.Len(); len(p) > room {
		p = p[:max(0, room)]
		b.truncated = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

const gitCmdTimeout = 15 * time.Second

func gitCmdOutput(ctx context.Context, root string, args ...string) ([]byte, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	cmd.WaitDelay = time.Second
	buf := &diffOutput{limit: 2 * 1024 * 1024}
	cmd.Stdout = buf
	err := cmd.Run()
	out := buf.Bytes()
	if buf.truncated {
		out = trimIncompleteTrailingUTF8(out)
	}
	return out, buf.truncated, err
}

// trimIncompleteTrailingUTF8 removes an incomplete trailing UTF-8 sequence
// (at most 3 bytes) left behind when valid UTF-8 is truncated at a byte cap.
func trimIncompleteTrailingUTF8(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return b
	}
	start := n - 1
	for start > 0 && n-start < utf8.UTFMax && !utf8.RuneStart(b[start]) {
		start--
	}
	if r, size := utf8.DecodeRune(b[start:]); r == utf8.RuneError && size == 1 && !utf8.FullRune(b[start:]) {
		return b[:start]
	}
	return b
}

// CollectDiff inspects git status, unified diffs, and untracked file contents for root.
func CollectDiff(root, homeDir string) DiffReport {
	ctx := context.Background()
	rep := DiffReport{Root: root}
	topOut, _, err := gitCmdOutput(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		rep.StatusMsg = "diff unavailable (not a git repository or git not installed)"
		return rep
	}
	topLevel := strings.TrimSpace(string(topOut))
	headOut, _, headErr := gitCmdOutput(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	hasHEAD := headErr == nil

	isHomeRoot := sameDirPath(topLevel, homeDir)
	if isHomeRoot && !hasHEAD {
		rep.StatusMsg = fmt.Sprintf("diff skipped: git root is home directory %s (open affer inside a project repository)", filepath.Clean(topLevel))
		return rep
	}

	if hasHEAD {
		rep.BaseLabel = "HEAD"
		if br := strings.TrimSpace(string(headOut)); br != "" && br != "HEAD" {
			rep.Branch = br
		}
	} else {
		rep.BaseLabel = "unborn"
	}

	statusArgs := []string{"-c", "core.quotePath=false", "status", "--short"}
	if isHomeRoot {
		statusArgs = append(statusArgs, "--untracked-files=no")
	} else {
		statusArgs = append(statusArgs, "--untracked-files=all")
	}

	var (
		stOut   []byte
		stTrunc bool
		stErr   error
		dOut1   []byte
		dTrunc1 bool
		dErr1   error
		dOut2   []byte
		dTrunc2 bool
		dErr2   error
		wg      sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		stOut, stTrunc, stErr = gitCmdOutput(ctx, topLevel, statusArgs...)
	}()
	if hasHEAD {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dOut1, dTrunc1, dErr1 = gitCmdOutput(ctx, topLevel, "-c", "core.quotePath=false", "diff", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD")
		}()
	} else {
		wg.Add(2)
		go func() {
			defer wg.Done()
			dOut1, dTrunc1, dErr1 = gitCmdOutput(ctx, topLevel, "-c", "core.quotePath=false", "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--cached")
		}()
		go func() {
			defer wg.Done()
			dOut2, dTrunc2, dErr2 = gitCmdOutput(ctx, topLevel, "-c", "core.quotePath=false", "diff", "--no-ext-diff", "--no-textconv", "--no-color")
		}()
	}
	wg.Wait()

	if stErr != nil {
		rep.StatusMsg = "diff unavailable (not a git repository or git not installed)"
		return rep
	}
	rep.Truncated = rep.Truncated || stTrunc

	var trackedEntries, untrackedPaths []statusEntry
	rawStatus := strings.TrimRight(string(stOut), "\r\n")
	if rawStatus != "" {
		for _, ln := range strings.Split(rawStatus, "\n") {
			ln = strings.TrimRight(ln, "\r")
			if strings.TrimSpace(ln) == "" {
				continue
			}
			ent, ok := parseStatusLine(ln)
			if !ok {
				continue
			}
			if ent.Untracked {
				untrackedPaths = append(untrackedPaths, ent)
			} else {
				trackedEntries = append(trackedEntries, ent)
			}
		}
	}

	var diffParts []string
	if dErr1 == nil {
		rep.Truncated = rep.Truncated || dTrunc1
		if s := strings.TrimRight(string(dOut1), "\r\n"); s != "" {
			diffParts = append(diffParts, s)
		}
	}
	if !hasHEAD && dErr2 == nil {
		rep.Truncated = rep.Truncated || dTrunc2
		if s := strings.TrimRight(string(dOut2), "\r\n"); s != "" {
			diffParts = append(diffParts, s)
		}
	}
	rep.RawDiff = strings.Join(diffParts, "\n")
	if rep.Truncated {
		rep.RawDiff = strings.ToValidUTF8(rep.RawDiff, "�")
	}

	if len(trackedEntries) == 0 && len(untrackedPaths) == 0 && rep.RawDiff == "" {
		rep.StatusMsg = "working tree clean (no modified or untracked files)"
		return rep
	}

	parsedFiles := parseUnifiedDiff(rep.RawDiff)
	if rep.Truncated && len(parsedFiles) > 0 {
		f := &parsedFiles[len(parsedFiles)-1]
		f.Lines = append(f.Lines, DiffLine{Kind: DiffLineHunk, Text: "... [diff preview truncated at 2 MiB per command] ..."})
	}
	statusByPath := make(map[string]statusEntry, len(trackedEntries))
	for _, ent := range trackedEntries {
		statusByPath[ent.Path] = ent
	}

	seen := map[string]bool{}
	for i := range parsedFiles {
		f := parsedFiles[i]
		if ent, ok := statusByPath[f.Path]; ok {
			f.Status = ent.Status
			if ent.OldPath != "" && f.OldPath == "" {
				f.OldPath = ent.OldPath
			}
		}
		seen[f.Path] = true
		rep.Files = append(rep.Files, f)
	}
	// Ensure tracked status entries without text hunks (e.g. empty staged files) still appear.
	for _, ent := range trackedEntries {
		if seen[ent.Path] {
			continue
		}
		seen[ent.Path] = true
		rep.Files = append(rep.Files, DiffFile{
			Path:    ent.Path,
			OldPath: ent.OldPath,
			Status:  ent.Status,
		})
	}

	const maxUntracked = 15
	shown := untrackedPaths
	if len(shown) > maxUntracked {
		rep.MoreUntracked = len(untrackedPaths) - maxUntracked
		shown = shown[:maxUntracked]
	}
	for _, ent := range shown {
		if seen[ent.Path] {
			continue
		}
		seen[ent.Path] = true
		rep.Files = append(rep.Files, buildUntrackedDiffFile(topLevel, ent.Path))
	}

	for _, f := range rep.Files {
		rep.TotalAdd += f.Added
		rep.TotalDel += f.Removed
	}
	return rep
}

// FormatSummary renders the compact text summary for non-interactive callers.
func (r DiffReport) FormatSummary() string {
	if r.StatusMsg != "" {
		return r.StatusMsg
	}
	var trackedLines, untrackedLines []string
	for _, f := range r.Files {
		if f.Untracked {
			untrackedLines = append(untrackedLines, "?? "+f.Path)
		} else {
			code := f.Status
			if code == "" {
				code = "M"
			}
			line := fmt.Sprintf("%s  %s", code, f.Path)
			if f.OldPath != "" {
				line = fmt.Sprintf("%s  %s -> %s", code, f.OldPath, f.Path)
			}
			trackedLines = append(trackedLines, line)
		}
	}

	var b strings.Builder
	if len(trackedLines) > 0 || len(untrackedLines) > 0 || r.MoreUntracked > 0 {
		b.WriteString("Workspace changes:\n")
		for _, ln := range trackedLines {
			b.WriteString("  " + ln + "\n")
		}
		for _, ln := range untrackedLines {
			b.WriteString("  " + ln + "\n")
		}
		if r.MoreUntracked > 0 {
			b.WriteString(fmt.Sprintf("  ... and %d more untracked entries\n", r.MoreUntracked))
		}
	}
	if r.RawDiff != "" {
		const maxBytes = 8000
		diffStr := r.RawDiff
		if len(diffStr) > maxBytes {
			cut := maxBytes
			for cut > 0 && !utf8.RuneStart(diffStr[cut]) {
				cut--
			}
			diffStr = strings.ToValidUTF8(diffStr[:cut], "�") + "\n... [diff truncated] ..."
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(diffStr)
	}
	if r.Truncated {
		b.WriteString("\n... [diff collection truncated; totals cover the preview] ...")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

type statusEntry struct {
	Status    string
	Path      string
	OldPath   string
	Untracked bool
}

func parseStatusLine(ln string) (statusEntry, bool) {
	if len(ln) < 4 || ln[2] != ' ' {
		return statusEntry{}, false
	}
	code := ln[:2]
	rest := ln[3:]
	if rest == "" {
		return statusEntry{}, false
	}
	if code == "??" {
		return statusEntry{Status: "A", Path: unquoteGitPath(rest), Untracked: true}, true
	}
	oldPath := ""
	curPath := rest
	if strings.ContainsAny(code, "RC") {
		if idx := strings.Index(rest, " -> "); idx >= 0 {
			oldPath = unquoteGitPath(rest[:idx])
			curPath = unquoteGitPath(rest[idx+4:])
		} else {
			curPath = unquoteGitPath(rest)
		}
	} else {
		curPath = unquoteGitPath(rest)
	}
	st := "M"
	switch {
	case strings.Contains(code, "A"):
		st = "A"
	case strings.Contains(code, "D"):
		st = "D"
	case strings.Contains(code, "R"):
		st = "R"
	}
	return statusEntry{Status: st, Path: curPath, OldPath: oldPath}, true
}

func unquoteGitPath(p string) string {
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if u, err := strconv.Unquote(p); err == nil {
			p = u
		}
	}
	return filepath.ToSlash(p)
}

func buildUntrackedDiffFile(root, relPath string) DiffFile {
	f := DiffFile{
		Path:      relPath,
		Status:    "A",
		Untracked: true,
	}
	abs := filepath.Join(root, filepath.FromSlash(relPath))
	info, err := os.Lstat(abs)
	if err != nil {
		return f
	}
	if info.IsDir() {
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: "untracked directory"}}
		return f
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(abs)
		if err == nil {
			f.Lines = []DiffLine{{Kind: DiffLineAdd, NewNum: 1, Text: target}}
			f.Added = 1
		}
		return f
	}
	if !info.Mode().IsRegular() {
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: "non-regular file"}}
		return f
	}
	const maxReadBytes = 64 * 1024
	if info.Size() > maxReadBytes {
		f.Binary = true
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: fmt.Sprintf("large untracked file (%d bytes)", info.Size())}}
		return f
	}
	file, err := os.Open(abs)
	if err != nil {
		return f
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxReadBytes+1))
	if err != nil {
		return f
	}
	if len(data) > maxReadBytes {
		f.Binary = true
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: fmt.Sprintf("large untracked file (>%d bytes)", maxReadBytes)}}
		return f
	}
	text, err := tools.DecodeText(data)
	if err != nil {
		f.Binary = true
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: fmt.Sprintf("binary file (%d bytes)", len(data))}}
		return f
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	if norm == "" && len(data) == 0 {
		f.Lines = []DiffLine{{Kind: DiffLineHunk, Text: "empty file"}}
		return f
	}
	lines := strings.Split(norm, "\n")
	const maxLines = 400
	truncated := false
	if len(lines) > maxLines {
		truncated = true
		lines = lines[:maxLines]
	}
	for i, text := range lines {
		f.Added++
		f.Lines = append(f.Lines, DiffLine{
			Kind:   DiffLineAdd,
			NewNum: i + 1,
			Text:   text,
		})
	}
	if truncated {
		f.Lines = append(f.Lines, DiffLine{Kind: DiffLineHunk, Text: "... [file preview truncated] ..."})
	}
	return f
}

func parseUnifiedDiff(raw string) []DiffFile {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var files []DiffFile
	var cur *DiffFile
	oldNum, newNum := 0, 0
	inHunk := false

	flush := func() {
		if cur != nil {
			files = append(files, *cur)
			cur = nil
		}
		inHunk = false
	}

	for _, ln := range lines {
		if strings.HasPrefix(ln, "diff --git ") {
			flush()
			aPath, bPath := parseDiffGitHeader(ln)
			cur = &DiffFile{Path: bPath, Status: "M"}
			if aPath != "" && bPath != "" && aPath != bPath {
				cur.OldPath = aPath
				cur.Status = "R"
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case !inHunk && strings.HasPrefix(ln, "new file mode"):
			cur.Status = "A"
		case !inHunk && strings.HasPrefix(ln, "deleted file mode"):
			cur.Status = "D"
		case !inHunk && strings.HasPrefix(ln, "rename from "):
			cur.OldPath = unquoteGitPath(strings.TrimPrefix(ln, "rename from "))
			cur.Status = "R"
		case !inHunk && strings.HasPrefix(ln, "rename to "):
			cur.Path = unquoteGitPath(strings.TrimPrefix(ln, "rename to "))
			cur.Status = "R"
		case !inHunk && (strings.HasPrefix(ln, "--- ") || strings.HasPrefix(ln, "index ") || strings.HasPrefix(ln, "similarity ") || strings.HasPrefix(ln, "old mode") || strings.HasPrefix(ln, "new mode")):
			continue
		case !inHunk && strings.HasPrefix(ln, "+++ "):
			p := unquoteGitPath(strings.TrimSpace(strings.TrimPrefix(ln, "+++ ")))
			p = strings.TrimPrefix(p, "b/")
			if p != "" && p != "/dev/null" {
				cur.Path = p
			}
		case !inHunk && strings.HasPrefix(ln, "Binary files "):
			cur.Binary = true
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineHunk, Text: ln})
		case strings.HasPrefix(ln, "@@ "):
			inHunk = true
			o, n := parseHunkHeader(ln)
			oldNum, newNum = o, n
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineHunk, Text: ln})
		case inHunk && strings.HasPrefix(ln, "+"):
			cur.Added++
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineAdd, NewNum: newNum, Text: ln[1:]})
			newNum++
		case inHunk && strings.HasPrefix(ln, "-"):
			cur.Removed++
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineDel, OldNum: oldNum, Text: ln[1:]})
			oldNum++
		case inHunk && strings.HasPrefix(ln, "\\"):
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineHunk, Text: ln})
		case inHunk:
			text := ln
			text = strings.TrimPrefix(text, " ")
			cur.Lines = append(cur.Lines, DiffLine{Kind: DiffLineContext, OldNum: oldNum, NewNum: newNum, Text: text})
			oldNum++
			newNum++
		}
	}
	flush()
	return files
}

func parseDiffGitHeader(ln string) (aPath, bPath string) {
	rest := strings.TrimPrefix(ln, "diff --git ")
	idx := strings.Index(rest, " b/")
	if idx > 0 && strings.HasPrefix(rest, "a/") {
		return unquoteGitPath(rest[2:idx]), unquoteGitPath(rest[idx+3:])
	}
	fields := strings.Fields(rest)
	if len(fields) >= 2 {
		return unquoteGitPath(strings.TrimPrefix(fields[0], "a/")), unquoteGitPath(strings.TrimPrefix(fields[1], "b/"))
	}
	return "", unquoteGitPath(rest)
}

func parseHunkHeader(ln string) (oldStart, newStart int) {
	// Format: @@ -oldStart,oldLen +newStart,newLen @@ optional context
	rest := strings.TrimPrefix(ln, "@@")
	if idx := strings.Index(rest, "@@"); idx >= 0 {
		rest = rest[:idx]
	}
	fields := strings.Fields(rest)
	for _, f := range fields {
		if strings.HasPrefix(f, "-") && len(f) > 1 {
			n, _, _ := strings.Cut(f[1:], ",")
			oldStart, _ = strconv.Atoi(n)
		} else if strings.HasPrefix(f, "+") && len(f) > 1 {
			n, _, _ := strings.Cut(f[1:], ",")
			newStart, _ = strconv.Atoi(n)
		}
	}
	if oldStart < 1 {
		oldStart = 1
	}
	if newStart < 1 {
		newStart = 1
	}
	return oldStart, newStart
}
