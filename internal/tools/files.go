package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

const (
	maxReadBytes = MaxOutputBytes - 512 // reserve space for pagination metadata
	// Keep a complete read page below the providers' 12,000-character replay
	// cap, so its next offset cannot skip content removed by wire truncation.
	maxReadPageBytes = 10 * 1024
	maxLineChars     = 2000
	diffCtxLines     = 80 // capped unified diff preview lines
)

// lastReadMtimes guards edit against stale reads (path → mtime ns, per Context).
// It's stored on the Context instance so one session sees its own reads.
func (c *Context) noteRead(path string, mtime int64) {
	if c == nil {
		return
	}
	c.noteReadKey(paths.CanonicalPath(path), mtime)
}

func (c *Context) noteReadKey(key string, mtime int64) {
	if c == nil {
		return
	}
	c.mtimesMu.Lock()
	defer c.mtimesMu.Unlock()
	if c.mtimes == nil {
		c.mtimes = map[string]int64{}
	}
	c.mtimes[key] = mtime
}

func (c *Context) lastReadMtime(path string) (int64, bool) {
	if c == nil {
		return 0, false
	}
	return c.lastReadMtimeKey(paths.CanonicalPath(path))
}

func (c *Context) lastReadMtimeKey(key string) (int64, bool) {
	if c == nil {
		return 0, false
	}
	c.mtimesMu.Lock()
	defer c.mtimesMu.Unlock()
	if c.mtimes == nil {
		return 0, false
	}
	v, ok := c.mtimes[key]
	return v, ok
}

func registerRead(r *Registry) {
	r.add(Def{
		Name:        "read",
		Description: "Read a text file or image before editing. Paginates at 10 KiB; refuses binaries/dirs.",
		Params: objSchema(map[string]any{
			"encoding": strP("Encoding: auto, utf-8, utf-16le, utf-16be, windows-1252, gbk"),
			"path":     strP("Absolute or project-relative file path"),
			"offset":   map[string]any{"type": "integer", "description": "1-based start line (default 1)"},
			"limit":    map[string]any{"type": "integer", "description": "Max lines, 1..2000 (default 2000)"},
		}, "path"),
	}, func(ctx *Context, args map[string]any) Result {
		p := absPath(ctx, argStr(args, "path"))
		if err := ctx.CheckWorkspace(p); err != nil && !IsToolOutputFile(p) {
			return Result{IsErr: true, Output: err.Error()}
		}
		if ctx.CanReadPath != nil && !ctx.CanReadPath(p) {
			return Result{IsErr: true, Output: "read access denied: " + p}
		}
		if ctx.OnFileTouch != nil {
			ctx.OnFileTouch(p)
		}
		info, err := os.Stat(p)
		if err != nil {
			return Result{IsErr: true, Output: err.Error() + similarFiles(ctx, p)}
		}
		if info.IsDir() {
			return Result{IsErr: true, Output: dirReadError(p)}
		}
		if info.Size() > maxToolFileBytes {
			return Result{IsErr: true, Output: fmt.Sprintf("file is %d bytes, exceeding the %d-byte safety limit; use shell commands to inspect a bounded portion", info.Size(), maxToolFileBytes)}
		}
		offset := 1
		if v, ok := argInt(args, "offset"); ok && v > 0 {
			offset = v
		}
		limit := 2000
		if v, ok := argInt(args, "limit"); ok && v >= 1 && v <= 2000 {
			limit = v
		}
		encArg := argStr(args, "encoding")
		canon := paths.CanonicalPath(p)

		// Fast streaming path: probe the initial 8 KiB to handle images and
		// UTF-8 text files without reading the entire file into memory.
		if res, handled := readStreaming(ctx, p, canon, info, offset, limit, encArg); handled {
			return res
		}

		// Fallback for non-UTF-8 encodings (UTF-16, Windows-1252, GBK) or
		// files requiring full decode/error diagnostics.
		data, err := readFileBounded(p, maxToolFileBytes)
		if err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		decoded, format, err := decodeFileText(data, encArg)
		if err != nil {
			return Result{IsErr: true, Output: p + ": " + err.Error()}
		}
		ctx.noteEncodingKey(canon, format.name)
		text := strings.ReplaceAll(decoded, "\r\n", "\n")
		lines := strings.Split(text, "\n")
		if offset > len(lines) {
			return Result{Output: fmt.Sprintf("[offset %d beyond end of file (%d lines)]", offset, len(lines))}
		}
		end := offset - 1 + limit
		if end > len(lines) {
			end = len(lines)
		}
		var b strings.Builder
		next := offset - 1
		for i := offset - 1; i < end; i++ {
			line := lines[i]
			if len(line) > maxLineChars {
				line = utf8Prefix(line, maxLineChars) + "…[line truncated]"
			}
			rendered := fmt.Sprintf("%6d\t%s\n", i+1, line)
			if b.Len()+len(rendered) > maxReadPageBytes {
				break
			}
			b.WriteString(rendered)
			next = i + 1
		}
		if next < len(lines) {
			fmt.Fprintf(&b, "[showing lines %d-%d of %d; use offset=%d limit=%d; Continue with read offset=%d]\n",
				offset, next, len(lines), next+1, limit, next+1)
		} else if offset > 1 {
			fmt.Fprintf(&b, "[showing lines %d-%d of %d; end of file]\n", offset, next, len(lines))
		}
		if format.name != "utf-8" && format.name != "utf8" {
			fmt.Fprintf(&b, "[Decoded as %s; edits preserve this encoding.]\n", format.name)
		}
		ctx.noteReadKey(canon, info.ModTime().UnixNano())
		return Result{Output: b.String()}
	})
}

func imageKind(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "PNG"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "JPEG"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "GIF"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "WebP"
	default:
		return ""
	}
}

func isBinary(data []byte) bool {
	probe := data
	if len(probe) > 8000 {
		probe = probe[:8000]
	}
	for _, b := range probe {
		if b == 0 {
			return true
		}
	}
	return false
}

func prefixRunes(s string, count int) string {
	if count <= 0 || s == "" {
		return ""
	}
	n := 0
	for i := range s {
		if n == count {
			return s[:i]
		}
		n++
	}
	return s
}

func similarFiles(ctx *Context, p string) string {
	const maxSimilarFiles = 8
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	prefix := prefixRunes(base, 3)

	if entries, err := os.ReadDir(dir); err == nil {
		if prefix != "" {
			var names []string
			lowPrefix := strings.ToLower(prefix)
			for _, e := range entries {
				n := e.Name()
				if ctx != nil && ctx.CanReadPath != nil && !ctx.CanReadPath(filepath.Join(dir, n)) {
					continue
				}
				if strings.Contains(strings.ToLower(n), lowPrefix) {
					names = append(names, n)
				}
			}
			if len(names) > 0 {
				sort.Strings(names)
				if len(names) > maxSimilarFiles {
					extra := len(names) - maxSimilarFiles
					names = append(names[:maxSimilarFiles:maxSimilarFiles], fmt.Sprintf("... (+%d more)", extra))
				}
				return "\nDid you mean: " + strings.Join(names, ", ") + "?"
			}
		}
		var out strings.Builder
		if matches := findWorkspaceBasenameMatches(ctx, base); len(matches) > 0 {
			out.WriteString("\nDid you mean: " + strings.Join(matches, ", ") + "?")
		}
		if preview := listDirPreview(ctx, dir, entries, maxSimilarFiles); len(preview) > 0 {
			out.WriteString("\nAvailable in " + displayDirLabel(ctx, dir) + ": " + strings.Join(preview, ", "))
		}
		return out.String()
	}

	var out strings.Builder
	if matches := findWorkspaceBasenameMatches(ctx, base); len(matches) > 0 {
		out.WriteString("\nDid you mean: " + strings.Join(matches, ", ") + "?")
	}
	if anc, entries := nearestExistingWorkspaceDir(ctx, dir); anc != "" {
		if preview := listDirPreview(ctx, anc, entries, maxSimilarFiles); len(preview) > 0 {
			out.WriteString("\nAvailable in " + displayDirLabel(ctx, anc) + ": " + strings.Join(preview, ", "))
		}
	}
	return out.String()
}

func displayDirLabel(ctx *Context, dir string) string {
	if ctx != nil && ctx.Root != "" {
		if rel, err := filepath.Rel(ctx.Root, dir); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(dir)
}

func listDirPreview(ctx *Context, dir string, entries []os.DirEntry, maxEntries int) []string {
	var names []string
	for _, e := range entries {
		n := e.Name()
		if n == ".git" || (e.IsDir() && skipDirs[n]) {
			continue
		}
		if ctx != nil && ctx.CanReadPath != nil && !ctx.CanReadPath(filepath.Join(dir, n)) {
			continue
		}
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	if len(names) > maxEntries {
		extra := len(names) - maxEntries
		names = append(names[:maxEntries:maxEntries], fmt.Sprintf("... (+%d more)", extra))
	}
	return names
}

func nearestExistingWorkspaceDir(ctx *Context, dir string) (string, []os.DirEntry) {
	cur := filepath.Clean(dir)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil
		}
		cur = parent
		if ctx != nil && ctx.CheckWorkspace(cur) != nil {
			return "", nil
		}
		if entries, err := os.ReadDir(cur); err == nil {
			return cur, entries
		}
	}
}

func findWorkspaceBasenameMatches(ctx *Context, base string) []string {
	if ctx == nil || strings.TrimSpace(ctx.Root) == "" || base == "" || base == "." || base == string(filepath.Separator) {
		return nil
	}
	const (
		maxSuggestMatches = 5
		maxSuggestEntries = 2000
		suggestTimeout    = 150 * time.Millisecond
	)
	walkCtx, cancel := context.WithTimeout(ctx.GoContext(), suggestTimeout)
	defer cancel()

	var matches []string
	_ = ctx.walker().Walk(walkCtx, paths.WalkRequest{
		Root:       ctx.Root,
		Policy:     ctx.compilePathPolicy(),
		MaxEntries: maxSuggestEntries,
		MaxMatches: maxSuggestMatches,
	}, func(e paths.WalkEntry) error {
		if e.DirEntry == nil {
			return nil
		}
		name := e.DirEntry.Name()
		if !strings.EqualFold(name, base) {
			return nil
		}
		if ctx.CanReadPath != nil && !ctx.CanReadPath(e.Abs) {
			return nil
		}
		rel := filepath.ToSlash(e.Rel)
		if e.DirEntry.IsDir() {
			rel += "/"
		}
		matches = append(matches, rel)
		if len(matches) >= maxSuggestMatches {
			return paths.ErrWalkMatchCap
		}
		return nil
	})
	sort.Strings(matches)
	return matches
}

// staleReadError returns a non-empty error when an existing file has not
// been read in this session or changed since the last read.
func staleReadError(c *Context, path string) string {
	return staleReadErrorKey(c, path, paths.CanonicalPath(path))
}

func staleReadErrorKey(c *Context, path, canonKey string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	seen, ok := c.lastReadMtimeKey(canonKey)
	if !ok {
		return "file has not been read in this session; read it before editing"
	}
	if info.ModTime().UnixNano() != seen {
		return "stale read: file changed on disk since last read; read it again before editing"
	}
	return ""
}

const maxToolFileBytes = 64 * 1024 * 1024

var maxEditFileBytes int64 = maxToolFileBytes

func readFileBounded(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file is %d bytes, exceeding the %d-byte safety limit; use shell commands to inspect a bounded portion", info.Size(), maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds the %d-byte safety limit; use shell commands to inspect a bounded portion", maxBytes)
	}
	return data, nil
}

// writeFileAtomic replaces regular files through a same-directory temporary
// file so interruption cannot leave a truncated destination. Symlinks are
// still written directly because replacing the link itself would change the
// user's intended target semantics.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return os.WriteFile(path, data, mode)
		}
		if info.Mode().Perm() != 0 {
			mode = info.Mode().Perm()
		}
	}
	return fsutil.WriteFileAtomic(path, data, mode)
}

func registerWrite(r *Registry) {
	r.add(Def{
		Name:        "write",
		Description: "Create or overwrite a file (creates parent dirs). Prefer edit/patch for existing files; overwriting requires a prior read.",
		Params: objSchema(map[string]any{
			"path":    strP("Absolute or project-relative file path"),
			"content": strP("Full file content"),
		}, "path", "content"),
	}, func(ctx *Context, args map[string]any) Result {
		p := absPath(ctx, argStr(args, "path"))
		if err := ctx.CheckWorkspace(p); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		content := argStr(args, "content")
		encoded := []byte(content)
		old, readErr := readFileBounded(p, maxEditFileBytes)
		if readErr != nil && !os.IsNotExist(readErr) {
			return Result{IsErr: true, Output: readErr.Error()}
		}
		if readErr == nil {
			_, format, err := decodeFileText(old, ctx.fileEncoding(p))
			if err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			encoded, err = format.encode(content)
			if err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			if bytes.Equal(old, encoded) {
				return Result{IsErr: true, Output: "refusing to write: content identical to disk"}
			}
			if msg := staleReadError(ctx, p); msg != "" {
				return Result{IsErr: true, Output: msg}
			}
		}
		ctx.snapshotBefore(p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if err := writeFileAtomic(p, encoded, 0o644); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if info, err := os.Stat(p); err == nil {
			ctx.noteRead(p, info.ModTime().UnixNano())
		}
		if ctx.OnFileWrite != nil {
			ctx.OnFileWrite(ctx.SessionID, p)
		}
		return Result{Output: fmt.Sprintf("wrote %d bytes to %s", len(encoded), p)}
	})
}
func registerEdit(r *Registry) {
	r.add(Def{
		Name:        "edit",
		Description: "Replace exact text in a previously read file (omit line-number prefixes; preserves line endings). Empty oldText creates a new file.",
		Params: objSchema(map[string]any{
			"path":       strP("Absolute or project-relative file path"),
			"oldText":    strP("Exact text to replace (empty creates new file)"),
			"newText":    strP("Replacement text"),
			"replaceAll": map[string]any{"type": "boolean", "description": "Replace all matches (default false)"},
		}, "path"),
	}, func(ctx *Context, args map[string]any) Result {
		p := absPath(ctx, argStr(args, "path"))
		if err := ctx.CheckWorkspace(p); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		oldText := argStr(args, "oldText", "old_string")
		newText := argStr(args, "newText", "new_string")
		replaceAll := argBool(args, "replaceAll", "replace_all")

		disk, statErr := readFileBounded(p, maxEditFileBytes)
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				return Result{IsErr: true, Output: statErr.Error()}
			}
			if oldText != "" {
				return Result{IsErr: true, Output: statErr.Error() + " (empty oldText creates a file)"}
			}
			disk = nil
		}
		orig, format, decodeErr := decodeFileText(disk, ctx.fileEncoding(p))
		if decodeErr != nil && disk != nil {
			return Result{IsErr: true, Output: decodeErr.Error()}
		}

		// Stale-read guard: existing files must have been read/written this session
		// with an mtime matching what we last observed.
		if disk != nil {
			if msg := staleReadError(ctx, p); msg != "" {
				return Result{IsErr: true, Output: msg}
			}
		}

		var updated string
		var fallbackNote string
		if oldText == "" {
			if disk != nil {
				return Result{IsErr: true, Output: "refusing to overwrite existing file with empty oldText"}
			}
			updated = newText
		} else {
			effOld := oldText
			effNew := newText
			matches := textMatches(orig, effOld)
			reindentMatch := false

			// Fallback 1: strip `read` line-number prefixes (`%6d	`) if present on every non-empty line.
			if len(matches) == 0 {
				if strippedOld, ok := stripReadLineNumberPrefixes(effOld); ok {
					effOld = strippedOld
					if strippedNew, nok := stripReadLineNumberPrefixes(effNew); nok {
						effNew = strippedNew
					}
					if m := textMatches(orig, effOld); len(m) > 0 {
						matches = m
						fallbackNote = " [matched after stripping line-number prefixes]"
					}
				}
			}

			// Fallback 2: trailing-whitespace-trimmed line match (preserves leading indentation).
			if len(matches) == 0 {
				if m := matchLinesTrimRight(orig, effOld); len(m) > 0 {
					matches = m
					fallbackNote = " [matched with whitespace normalization]"
				}
			}

			// Fallback 3: leading-indentation-normalized match (!replaceAll, strictly unique).
			if len(matches) == 0 && !replaceAll {
				if m := matchLinesTrimSpace(orig, effOld); len(m) > 0 {
					if len(m) > 1 {
						return Result{IsErr: true, Output: fmt.Sprintf("oldText matches %d times after whitespace normalization (at lines %s); include more context", len(m), formatMatchLines(orig, m, 8))}
					}
					matches = m
					reindentMatch = true
					fallbackNote = " [matched with whitespace normalization]"
				}
			}

			count := len(matches)
			if count == 0 {
				return Result{IsErr: true, Output: editNotFoundError(p, orig, effOld)}
			}
			if count > 1 && !replaceAll {
				return Result{IsErr: true, Output: fmt.Sprintf("oldText matches %d times (at lines %s); include more context or pass replaceAll to replace every occurrence", count, formatMatchLines(orig, matches, 8))}
			}
			if !replaceAll {
				matches = matches[:1]
			}
			var b strings.Builder
			cursor := 0
			for _, m := range matches {
				b.WriteString(orig[cursor:m.start])
				repl := effNew
				if reindentMatch {
					repl = reindentReplacement(orig[m.start:m.end], effOld, effNew)
				}
				b.WriteString(replacementEndings(orig, m.start, m.end, repl))
				cursor = m.end
			}
			b.WriteString(orig[cursor:])
			updated = b.String()
		}

		encoded, encodeErr := format.encode(updated)
		if encodeErr != nil {
			return Result{IsErr: true, Output: encodeErr.Error()}
		}
		ctx.snapshotBefore(p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if err := writeFileAtomic(p, encoded, 0o644); err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		if info, err := os.Stat(p); err == nil {
			ctx.noteRead(p, info.ModTime().UnixNano())
		}
		if ctx.OnFileWrite != nil {
			ctx.OnFileWrite(ctx.SessionID, p)
		}
		diff := unifiedDiff(orig, updated, p)
		return Result{Output: "edited " + p + fallbackNote + "\n" + diff}
	})
}

func dirReadError(p string) string {
	entries, err := os.ReadDir(p)
	if err != nil {
		return p + " is a directory (use ls)"
	}
	if len(entries) == 0 {
		return p + " is an empty directory; use ls to inspect it"
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return entries[i].Name() < entries[j].Name()
	})
	const maxPreview = 8
	limit := min(len(entries), maxPreview)
	preview := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		name := entries[i].Name()
		if entries[i].IsDir() {
			name += "/"
		}
		preview = append(preview, name)
	}
	if len(entries) > maxPreview {
		preview = append(preview, fmt.Sprintf("... (+%d more)", len(entries)-maxPreview))
	}
	return fmt.Sprintf("%s is a directory; use ls to inspect it. Top entries: %s", p, strings.Join(preview, ", "))
}

func formatMatchLines(orig string, matches []textMatch, maxHints int) string {
	limit := min(len(matches), maxHints)
	parts := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		line := 1 + strings.Count(orig[:matches[i].start], "\n")
		parts = append(parts, strconv.Itoa(line))
	}
	if len(matches) > maxHints {
		parts = append(parts, "...")
	}
	return strings.Join(parts, ", ")
}

func editNotFoundError(path, orig, oldText string) string {
	closest := closestContext(orig, oldText)
	var msg strings.Builder
	if closest != "" {
		fmt.Fprintf(&msg, "oldText not found in %s; copy the exact text from the context below without line-number prefixes (LF/CRLF differences are already tolerated)", path)
	} else {
		fmt.Fprintf(&msg, "oldText not found in %s; re-read the target lines and copy the exact text without line-number prefixes (LF/CRLF differences are already tolerated)", path)
	}

	origHasCRLF := strings.Contains(orig, "\r\n")
	oldHasCRLF := strings.Contains(oldText, "\r\n")
	if origHasCRLF && !oldHasCRLF && strings.Contains(oldText, "\n") {
		msg.WriteString(" [note: file uses CRLF line endings while oldText uses LF]")
	} else if !origHasCRLF && oldHasCRLF {
		msg.WriteString(" [note: file uses LF line endings while oldText uses CRLF]")
	}

	origLines := strings.Split(strings.ReplaceAll(orig, "\r\n", "\n"), "\n")
	var firstOld string
	for _, ln := range strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			firstOld = ln
			break
		}
	}
	if firstOld != "" {
		trimmedOld := strings.TrimSpace(firstOld)
		collapsedOld := strings.Join(strings.Fields(firstOld), " ")
		matchIdx := -1
		driftKind := ""
		for i, ln := range origLines {
			if strings.TrimSpace(ln) == trimmedOld {
				matchIdx = i
				driftKind = "indentation/whitespace drift"
				break
			}
		}
		if matchIdx < 0 {
			for i, ln := range origLines {
				if strings.Join(strings.Fields(ln), " ") == collapsedOld {
					matchIdx = i
					driftKind = "whitespace drift"
					break
				}
			}
		}
		if matchIdx >= 0 {
			snippet := utf8Prefix(strings.TrimSpace(origLines[matchIdx]), 160)
			fmt.Fprintf(&msg, "\nNear match at line %d (%s): %s", matchIdx+1, driftKind, snippet)
		}
	}

	msg.WriteString(closest)
	return msg.String()
}

const exactLineCountMaxBytes = 256 * 1024

// readStreaming handles image attachments and UTF-8 text files incrementally
// without loading multi-megabyte files into memory. Returns (res, false) to
// fall back to full decodeFileText for non-UTF-8 encodings or decode errors.
func readStreaming(ctx *Context, p, canon string, info os.FileInfo, offset, limit int, encArg string) (Result, bool) {
	f, err := os.Open(p)
	if err != nil {
		return Result{IsErr: true, Output: err.Error()}, true
	}
	defer f.Close()

	probeBuf := make([]byte, 8192)
	nProbe, readErr := io.ReadFull(f, probeBuf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return Result{IsErr: true, Output: readErr.Error()}, true
	}
	probe := probeBuf[:nProbe]
	eofInProbe := readErr == io.EOF || readErr == io.ErrUnexpectedEOF

	if kind := imageKind(probe); kind != "" {
		size := info.Size()
		const maxImageBytes = 10 * 1024 * 1024
		if !ctx.SupportsImages {
			return Result{IsErr: true, Output: fmt.Sprintf("cannot attach %s (%s image, %d bytes): image input is disabled for the current model/provider (do not retry by converting image formats)", p, kind, size)}, true
		}
		if size > maxImageBytes {
			return Result{IsErr: true, Output: fmt.Sprintf("cannot attach %s (%s image, %d bytes): exceeds the 10 MiB image attachment limit; resize or downscale the image before reading", p, kind, size)}, true
		}
		mime := "image/" + strings.ToLower(kind)
		if kind == "JPEG" {
			mime = "image/jpeg"
		}
		return Result{
			Output:      fmt.Sprintf("Image %s (%s, %d bytes) attached for visual inspection.", p, kind, size),
			Attachments: []schema.AttachmentData{{Path: p, Mime: mime}},
		}, true
	}

	hint := strings.ToLower(strings.ReplaceAll(encArg, "_", "-"))
	if hint != "" && hint != "auto" && hint != "utf-8" && hint != "utf8" {
		return Result{}, false
	}
	// UTF-16 BOM or NUL bytes require full decode / binary rejection.
	if bytes.HasPrefix(probe, []byte{0xff, 0xfe}) || bytes.HasPrefix(probe, []byte{0xfe, 0xff}) || isBinary(probe) {
		return Result{}, false
	}
	// Strip optional UTF-8 BOM.
	if bytes.HasPrefix(probe, []byte{0xef, 0xbb, 0xbf}) {
		probe = probe[3:]
	}
	// Validate probe UTF-8 (trimming up to 3 trailing split-rune bytes if more file follows).
	checkProbe := probe
	if !eofInProbe && len(checkProbe) > 0 {
		trim := 0
		for trim < 3 && trim < len(checkProbe) && !utf8.RuneStart(checkProbe[len(checkProbe)-1-trim]) {
			trim++
		}
		if trim < len(checkProbe) {
			r, sz := utf8.DecodeLastRune(checkProbe[:len(checkProbe)-trim])
			if r == utf8.RuneError && sz == 1 {
				checkProbe = checkProbe[:len(checkProbe)-trim-1]
			} else if trim > 0 {
				checkProbe = checkProbe[:len(checkProbe)-trim]
			}
		}
	}
	if !utf8.Valid(checkProbe) {
		return Result{}, false
	}
	if hasForbiddenControl(checkProbe) {
		return Result{IsErr: true, Output: p + ": file contains binary control characters; refusing to render"}, true
	}

	var reader io.Reader = bytes.NewReader(probe)
	if !eofInProbe {
		reader = io.MultiReader(reader, f)
	}
	br := bufio.NewReaderSize(reader, 32*1024)

	var b strings.Builder
	endLine := offset - 1 + limit
	lineNum := 0
	next := offset - 1
	stoppedEarly := false
	lastEndedWithLF := false
	hitEOF := false

	for {
		lineBytes, endedWithLF, truncated, lerr := readBoundedLine(br, maxLineChars+4)
		if lerr != nil {
			if lerr == io.EOF {
				if lineNum == 0 {
					// Empty file behaves identically to strings.Split("", "\n") -> 1 empty line.
					lineNum = 1
					if offset == 1 {
						b.WriteString(fmt.Sprintf("%6d\t\n", 1))
						next = 1
					}
				} else if lastEndedWithLF {
					// Trailing newline produces a final empty line matching strings.Split.
					lineNum++
					if lineNum >= offset && lineNum <= endLine {
						rendered := fmt.Sprintf("%6d\t\n", lineNum)
						if b.Len()+len(rendered) <= maxReadPageBytes {
							b.WriteString(rendered)
							next = lineNum
						}
					}
				}
				hitEOF = true
				break
			}
			return Result{IsErr: true, Output: lerr.Error()}, true
		}

		if truncated {
			lineBytes = trimIncompleteUTF8Tail(lineBytes)
		}
		if !utf8.Valid(lineBytes) {
			return Result{}, false
		}
		if hasForbiddenControl(lineBytes) {
			return Result{IsErr: true, Output: p + ": file contains binary control characters; refusing to render"}, true
		}

		lineNum++
		lastEndedWithLF = endedWithLF

		if lineNum < offset {
			if !endedWithLF {
				hitEOF = true
				break
			}
			continue
		}

		if lineNum > endLine {
			stoppedEarly = true
			break
		}

		line := string(lineBytes)
		if truncated || len(line) > maxLineChars {
			line = utf8Prefix(line, maxLineChars) + "…[line truncated]"
		}
		rendered := fmt.Sprintf("%6d\t%s\n", lineNum, line)
		if b.Len()+len(rendered) > maxReadPageBytes {
			stoppedEarly = true
			break
		}
		b.WriteString(rendered)
		next = lineNum

		if !endedWithLF {
			hitEOF = true
			break
		}
		if lineNum == endLine {
			// Check whether another line exists without scanning the whole file.
			stoppedEarly = true
			break
		}
	}

	if offset > lineNum && hitEOF {
		return Result{Output: fmt.Sprintf("[offset %d beyond end of file (%d lines)]", offset, lineNum)}, true
	}

	encName := "utf-8"
	if hint == "utf8" {
		encName = "utf8"
	}
	ctx.noteEncodingKey(canon, encName)

	if stoppedEarly {
		if info.Size() <= exactLineCountMaxBytes {
			remLF := countRemainingNewlines(br)
			totalLines := lineNum
			if lastEndedWithLF {
				totalLines += 1 + remLF
			}
			if next < totalLines {
				fmt.Fprintf(&b, "[showing lines %d-%d of %d; use offset=%d limit=%d; Continue with read offset=%d]\n",
					offset, next, totalLines, next+1, limit, next+1)
			} else if offset > 1 {
				fmt.Fprintf(&b, "[showing lines %d-%d of %d; end of file]\n", offset, next, totalLines)
			}
		} else {
			fmt.Fprintf(&b, "[showing lines %d-%d (file is %.1f MB); use offset=%d limit=%d; Continue with read offset=%d]\n",
				offset, next, float64(info.Size())/(1024*1024), next+1, limit, next+1)
		}
	} else if offset > 1 {
		fmt.Fprintf(&b, "[showing lines %d-%d of %d; end of file]\n", offset, next, lineNum)
	}

	ctx.noteReadKey(canon, info.ModTime().UnixNano())
	return Result{Output: b.String()}, true
}

// readBoundedLine reads one line from br, returning up to keepBytes bytes
// (excluding trailing \r\n or \n) while discarding any excess bytes on very
// long lines so memory stays bounded.
func readBoundedLine(br *bufio.Reader, keepBytes int) (line []byte, endedWithLF bool, truncated bool, err error) {
	var buf []byte
	gotAny := false
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			gotAny = true
		}
		if rerr == nil {
			endedWithLF = true
			// Strip trailing \n.
			frag = frag[:len(frag)-1]
			if len(buf) < keepBytes {
				remain := keepBytes - len(buf)
				if len(frag) > remain {
					buf = append(buf, frag[:remain]...)
					truncated = true
				} else {
					buf = append(buf, frag...)
				}
			} else if len(frag) > 0 {
				truncated = true
			}
			// Strip trailing \r if not truncated (part of \r\n).
			if !truncated && len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			return buf, true, truncated, nil
		}
		if rerr == bufio.ErrBufferFull {
			if len(buf) < keepBytes {
				remain := keepBytes - len(buf)
				if len(frag) > remain {
					buf = append(buf, frag[:remain]...)
					truncated = true
				} else {
					buf = append(buf, frag...)
				}
			} else if len(frag) > 0 {
				truncated = true
			}
			continue
		}
		if rerr == io.EOF {
			if !gotAny {
				return nil, false, false, io.EOF
			}
			if len(buf) < keepBytes {
				remain := keepBytes - len(buf)
				if len(frag) > remain {
					buf = append(buf, frag[:remain]...)
					truncated = true
				} else {
					buf = append(buf, frag...)
				}
			} else if len(frag) > 0 {
				truncated = true
			}
			return buf, false, truncated, nil
		}
		return nil, false, false, rerr
	}
}

func hasForbiddenControl(data []byte) bool {
	for i := 0; i < len(data); {
		b := data[i]
		if b < 0x80 {
			if b == 0 || (b < 0x20 && b != '\n' && b != '\r' && b != '\t' && b != '\f' && b != 0x1b) || b == 0x7f {
				return true
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRune(data[i:])
		if unicode.IsControl(r) {
			return true
		}
		i += sz
	}
	return false
}

func countRemainingNewlines(r io.Reader) int {
	var buf [32 * 1024]byte
	total := 0
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			total += bytes.Count(buf[:n], []byte{'\n'})
		}
		if err != nil {
			break
		}
	}
	return total
}

// trimIncompleteUTF8Tail strips up to 3 trailing bytes that form an incomplete
// multi-byte UTF-8 sequence split at a byte-truncation boundary, while leaving
// genuine invalid UTF-8 bytes untouched so non-UTF-8 files still fall back.
func trimIncompleteUTF8Tail(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	n := len(b)
	start := n - 1
	for start > 0 && n-start < 4 && !utf8.RuneStart(b[start]) {
		start--
	}
	if !utf8.FullRune(b[start:]) {
		return b[:start]
	}
	return b
}
