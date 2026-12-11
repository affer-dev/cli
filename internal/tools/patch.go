package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"github.com/affer-dev/affer/internal/paths"
)

// PatchOp is one operation parsed from a Begin Patch block.
type PatchOp struct {
	Kind    string // update | add | delete | move
	Path    string
	MoveTo  string
	Chunks  []PatchChunk
	Content string // for add
}

// PatchChunk is a hunk of - / + lines with optional context.
type PatchChunk struct {
	Old    string
	New    string
	HasOld bool
	HasNew bool
	Anchor string
	AtEnd  bool
}

// ParsePatchText parses the `*** Begin Patch` ... `*** End Patch` format.
func ParsePatchText(text string) ([]PatchOp, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var ops []PatchOp
	in := false
	var cur *PatchOp
	var oldLines, newLines []string
	var trailingBlanks int
	var hasDiff bool
	var anchor string
	var atEnd bool
	flushBlanks := func() {
		for trailingBlanks > 0 {
			oldLines = append(oldLines, "")
			newLines = append(newLines, "")
			trailingBlanks--
		}
	}
	flushChunk := func() {
		trailingBlanks = 0
		if cur != nil && hasDiff && (len(oldLines) > 0 || len(newLines) > 0) {
			cur.Chunks = append(cur.Chunks, PatchChunk{
				Old:    strings.Join(oldLines, "\n"),
				New:    strings.Join(newLines, "\n"),
				HasOld: len(oldLines) > 0,
				HasNew: len(newLines) > 0,
				Anchor: anchor,
				AtEnd:  atEnd,
			})
		}
		oldLines, newLines = nil, nil
		hasDiff = false
		atEnd = false
	}
	for _, ln := range lines {
		switch {
		case strings.TrimSpace(ln) == "*** Begin Patch":
			in = true
		case strings.TrimSpace(ln) == "*** End Patch":
			flushChunk()
			if !in || len(ops) == 0 {
				return nil, fmt.Errorf("no file operations found in patch")
			}
			return ops, nil
		case !in:
			continue
		case strings.HasPrefix(ln, "*** Update File:"):
			flushChunk()
			anchor = ""
			p := strings.TrimSpace(strings.TrimPrefix(ln, "*** Update File:"))
			if p == "" {
				return nil, fmt.Errorf("empty path in *** Update File: header")
			}
			ops = append(ops, PatchOp{Kind: "update", Path: p})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(ln, "*** Add File:"):
			flushChunk()
			anchor = ""
			p := strings.TrimSpace(strings.TrimPrefix(ln, "*** Add File:"))
			if p == "" {
				return nil, fmt.Errorf("empty path in *** Add File: header")
			}
			ops = append(ops, PatchOp{Kind: "add", Path: p})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(ln, "*** Delete File:"):
			flushChunk()
			anchor = ""
			p := strings.TrimSpace(strings.TrimPrefix(ln, "*** Delete File:"))
			if p == "" {
				return nil, fmt.Errorf("empty path in *** Delete File: header")
			}
			ops = append(ops, PatchOp{Kind: "delete", Path: p})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(ln, "*** Move to:"):
			if cur == nil {
				return nil, fmt.Errorf("move-to without a preceding file header")
			}
			if cur.Kind != "update" {
				return nil, fmt.Errorf("move-to is only valid after *** Update File: header, got %s", cur.Kind)
			}
			if cur.MoveTo != "" {
				return nil, fmt.Errorf("duplicate *** Move to: header for %s", cur.Path)
			}
			p := strings.TrimSpace(strings.TrimPrefix(ln, "*** Move to:"))
			if p == "" {
				return nil, fmt.Errorf("empty path in *** Move to: header")
			}
			cur.MoveTo = p
		case ln == "*** End of File":
			atEnd = true
		case strings.HasPrefix(ln, "@@"):
			flushChunk()
			anchor = parseHunkAnchor(ln)
		case strings.HasPrefix(ln, "-"):
			flushBlanks()
			hasDiff = true
			oldLines = append(oldLines, strings.TrimPrefix(ln, "-"))
		case strings.HasPrefix(ln, "+"):
			flushBlanks()
			hasDiff = true
			newLines = append(newLines, strings.TrimPrefix(ln, "+"))
		case ln == "" && (cur == nil || (len(oldLines) == 0 && len(newLines) == 0)):
			continue
		case ln == "":
			// Defer unprefixed blank lines so separator/trailing blanks are dropped cleanly.
			trailingBlanks++
		default:
			// context line
			flushBlanks()
			oldLines = append(oldLines, strings.TrimPrefix(ln, " "))
			newLines = append(newLines, strings.TrimPrefix(ln, " "))
		}
	}
	if !in {
		return nil, fmt.Errorf("missing *** Begin Patch header")
	}
	return nil, fmt.Errorf("missing *** End Patch footer; refusing an incomplete patch")
}

// PatchPaths lists every path a patch touches (incl. MoveTo destinations).
func PatchPaths(ops []PatchOp) []string {
	var out []string
	for _, op := range ops {
		out = append(out, op.Path)
		if op.MoveTo != "" {
			out = append(out, op.MoveTo)
		}
	}
	return out
}

// ApplyPatch validates ALL operations in memory before writing, preserves line
// endings, and applies to disk. Filesystem errors during the write phase can
// still leave a partial patch. Snapshot callbacks fire per file.
func ApplyPatch(ctx *Context, patchText string) (string, error) {
	ops, err := ParsePatchText(patchText)
	if err != nil {
		return "", err
	}
	if ctx.OnFileTouch != nil {
		for _, p := range PatchPaths(ops) {
			if err := ctx.CheckWorkspace(absPath(ctx, p)); err != nil {
				return "", err
			}
		}
		for _, p := range PatchPaths(ops) {
			ctx.OnFileTouch(absPath(ctx, p))
		}
	}

	// Phase 1: read originals + compute new states entirely in memory.
	type pending struct {
		path        string
		displayPath string
		content     string
		diffOld     string
		diffNew     string
		hasDiff     bool
		write       bool
		delete      bool
		moveSrc     string
	}
	var plan []pending
	origs := map[string]string{}    // path → original decoded content (CRLF preserved)
	rawOrigs := map[string]string{} // path → exact original bytes for rollback
	type originalMeta struct {
		mode       os.FileMode
		linkTarget string
		isLink     bool
	}
	metas := map[string]originalMeta{}
	captureMeta := func(path string) {
		if _, ok := metas[path]; ok {
			return
		}
		info, err := os.Lstat(path)
		if err != nil {
			return
		}
		meta := originalMeta{mode: info.Mode().Perm(), isLink: info.Mode()&os.ModeSymlink != 0}
		if meta.isLink {
			meta.linkTarget, _ = os.Readlink(path)
		}
		metas[path] = meta
	}
	seenPaths := map[string]bool{}
	canonByAbs := map[string]string{}
	canonFor := func(abs string) string {
		if c, ok := canonByAbs[abs]; ok {
			return c
		}
		c := paths.CanonicalPath(abs)
		canonByAbs[abs] = c
		return c
	}
	for _, path := range PatchPaths(ops) {
		abs := absPath(ctx, path)
		key := canonFor(abs)
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seenPaths[key] {
			return "", fmt.Errorf("patch touches %s more than once; combine its changes in one file operation", path)
		}
		seenPaths[key] = true
	}

	for _, op := range ops {
		abs := absPath(ctx, op.Path)
		if err := ctx.CheckWorkspace(abs); err != nil {
			return "", err
		}
		switch op.Kind {
		case "add":
			if _, err := os.Lstat(abs); err == nil {
				return "", fmt.Errorf("add file: %s already exists", op.Path)
			}
			content := op.Content
			if len(op.Chunks) > 0 {
				var parts []string
				for _, ch := range op.Chunks {
					parts = append(parts, ch.New)
				}
				content = strings.Join(parts, "\n") + "\n"
			}
			if content != "" && !strings.HasSuffix(content, "\n") {
				content += "\n"
			}
			plan = append(plan, pending{
				path:        abs,
				displayPath: op.Path,
				content:     content,
				diffOld:     "",
				diffNew:     content,
				hasDiff:     true,
				write:       true,
			})
		case "delete":
			if msg := staleReadErrorKey(ctx, abs, canonFor(abs)); msg != "" {
				return "", fmt.Errorf("delete file: %s: %s", op.Path, msg)
			}
			data, err := readFileBounded(abs, maxEditFileBytes)
			if err != nil {
				return "", fmt.Errorf("delete file: %s: %w", op.Path, err)
			}
			origs[abs] = string(data)
			rawOrigs[abs] = string(data)
			captureMeta(abs)
			plan = append(plan, pending{
				path:        abs,
				displayPath: op.Path,
				diffOld:     origs[abs],
				diffNew:     "",
				hasDiff:     true,
				delete:      true,
			})
		case "move":
			if msg := staleReadErrorKey(ctx, abs, canonFor(abs)); msg != "" {
				return "", fmt.Errorf("move: %s: %s", op.Path, msg)
			}
			data, err := readFileBounded(abs, maxEditFileBytes)
			if err != nil {
				return "", fmt.Errorf("move: %s: %w", op.Path, err)
			}
			origs[abs] = string(data)
			rawOrigs[abs] = string(data)
			captureMeta(abs)
			dst := absPath(ctx, op.MoveTo)
			if err := ctx.CheckWorkspace(dst); err != nil {
				return "", err
			}
			if _, err := os.Lstat(dst); err == nil {
				return "", fmt.Errorf("move-to destination %s already exists", op.MoveTo)
			}
			plan = append(plan, pending{path: dst, content: string(data), write: true, moveSrc: abs})
		case "update":
			if msg := staleReadErrorKey(ctx, abs, canonFor(abs)); msg != "" {
				return "", fmt.Errorf("update file: %s: %s", op.Path, msg)
			}
			data, err := readFileBounded(abs, maxEditFileBytes)
			if err != nil {
				return "", fmt.Errorf("update file: %s: %w", op.Path, err)
			}
			rawOrigs[abs] = string(data)
			captureMeta(abs)
			orig, format, err := decodeFileText(data, ctx.fileEncodingKey(canonFor(abs)))
			if err != nil {
				return "", fmt.Errorf("update file: %s: %w", op.Path, err)
			}
			origs[abs] = orig
			// `*** Move to:` may follow an Update header
			var moveSrc string
			if op.MoveTo != "" {
				dst := absPath(ctx, op.MoveTo)
				if err := ctx.CheckWorkspace(dst); err != nil {
					return "", err
				}
				if _, err := os.Lstat(dst); err == nil {
					return "", fmt.Errorf("move-to destination %s already exists", op.MoveTo)
				}
				moveSrc = abs
			}
			updated := orig
			for hunkIdx, ch := range op.Chunks {
				hasOld := ch.HasOld || ch.Old != ""
				hasNew := ch.HasNew || ch.New != ""
				oldNeedle := ch.Old
				searchStart := 0
				if ch.Anchor != "" {
					_, end, count := findPatchMatch(updated, ch.Anchor)
					if count == 0 {
						fuzzed := findFuzzedPatchMatches(updated, ch.Anchor)
						count = len(fuzzed)
						if count == 1 {
							end = fuzzed[0].end
						}
					}
					if count == 0 {
						diag := diagnosePatchMismatch(updated, 0, ch.Anchor, hunkIdx+1, op.Path)
						if idx := strings.Index(diag, "\nnearest region in "); idx >= 0 {
							return "", fmt.Errorf("patch anchor %q not found in %s%s", ch.Anchor, op.Path, diag[idx:])
						}
						return "", fmt.Errorf("patch anchor %q not found in %s", ch.Anchor, op.Path)
					}
					if count > 1 {
						return "", fmt.Errorf("patch anchor %q matches %d times in %s (ambiguous)", ch.Anchor, count, op.Path)
					}
					searchStart = end
					if strings.HasPrefix(updated[searchStart:], "\r\n") {
						searchStart += 2
					} else if strings.HasPrefix(updated[searchStart:], "\n") {
						searchStart++
					}
				}
				var matches []textMatch
				fuzzLevel := 0
				if !hasOld {
					if ch.AtEnd {
						searchStart = len(updated)
					}
					matches = []textMatch{{start: 0, end: 0}}
				} else if oldNeedle == "" {
					matches = findBlankLineMatches(updated[searchStart:], ch.AtEnd)
					if len(matches) == 0 {
						return "", fmt.Errorf("%s", diagnosePatchMismatch(updated, searchStart, ch.Old, hunkIdx+1, op.Path))
					}
				} else {
					matches = findPatchMatches(updated[searchStart:], oldNeedle, ch.AtEnd)
					if len(matches) == 0 {
						// Fuzz levels 1..2: trailing whitespace, then leading+trailing whitespace per line.
						matches, fuzzLevel = findFuzzedPatchMatchesWithLevel(updated[searchStart:], ch.Old, ch.AtEnd)
						if len(matches) == 0 {
							return "", fmt.Errorf("%s", diagnosePatchMismatch(updated, searchStart, ch.Old, hunkIdx+1, op.Path))
						}
					}
				}
				if len(matches) > 1 {
					lineNums := make([]int, len(matches))
					for i, m := range matches {
						lineNums[i] = 1 + strings.Count(updated[:searchStart+m.start], "\n")
					}
					return "", fmt.Errorf(
						"patch hunk %d context matches %d times in %s (lines %s — add @@ <anchor> or more surrounding context)",
						hunkIdx+1, len(matches), op.Path, formatLineList(lineNums, 5),
					)
				}
				start, end := matches[0].start+searchStart, matches[0].end+searchStart
				newText := ch.New
				if fuzzLevel == 2 && hasNew {
					newText = reindentReplacement(updated[start:end], ch.Old, ch.New)
				}
				repl := replacementEndings(updated, start, end, newText)
				if hasOld && !hasNew {
					// A deletion removes whole lines, including the final EOL
					// of the removed block, instead of leaving a blank line.
					if strings.HasPrefix(updated[end:], "\r\n") {
						end += 2
					} else if strings.HasPrefix(updated[end:], "\n") {
						end++
					}
				} else if !hasOld && hasNew {
					eol := replacementEndings(updated, start, start, "\n")
					if start > 0 && updated[start-1] != '\n' {
						repl = eol + repl
					}
					if start < len(updated) || start == 0 || strings.HasSuffix(updated, "\n") {
						repl += eol
					}
				}
				updated = updated[:start] + repl + updated[end:]
			}
			encoded, err := format.encode(updated)
			if err != nil {
				return "", fmt.Errorf("update file: %s: %w", op.Path, err)
			}
			if moveSrc != "" {
				plan = append(plan, pending{
					path:        absPath(ctx, op.MoveTo),
					displayPath: op.MoveTo,
					content:     string(encoded),
					diffOld:     orig,
					diffNew:     updated,
					hasDiff:     true,
					write:       true,
					moveSrc:     abs,
				})
			} else {
				plan = append(plan, pending{
					path:        abs,
					displayPath: op.Path,
					content:     string(encoded),
					diffOld:     orig,
					diffNew:     updated,
					hasDiff:     true,
					write:       true,
				})
			}
		}
	}

	// Phase 2: commit (write destinations before deleting move sources). If a
	// filesystem operation fails midway, roll back every operation already
	// committed in this patch so a multi-file patch is not left half-applied.
	var summary strings.Builder
	var committed []pending
	restoreOriginal := func(path string) {
		raw, ok := rawOrigs[path]
		if !ok {
			return
		}
		meta := metas[path]
		if meta.isLink && meta.linkTarget != "" {
			// If the symlink still exists, the patch wrote through it and its target
			// must be restored before recreating the link entry. Delete/move
			// operations remove the link without touching the target, so this write
			// is conditional on the link still being present.
			if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
				_ = writeFileAtomic(path, []byte(raw), 0o644)
			}
			_ = os.Remove(path)
			if err := os.Symlink(meta.linkTarget, path); err == nil {
				return
			}
		}
		mode := meta.mode
		if mode == 0 {
			mode = 0o644
		}
		_ = writeFileAtomic(path, []byte(raw), mode)
	}
	rollback := func() {
		for i := len(committed) - 1; i >= 0; i-- {
			p := committed[i]
			if p.write {
				if _, ok := rawOrigs[p.path]; ok {
					restoreOriginal(p.path)
				} else {
					_ = os.Remove(p.path)
				}
			}
			if p.delete {
				restoreOriginal(p.path)
			}
			if p.moveSrc != "" {
				restoreOriginal(p.moveSrc)
			}
		}
	}
	for _, p := range plan {
		if p.delete {
			ctx.snapshotBefore(p.path)
			if err := os.Remove(p.path); err != nil {
				rollback()
				return "", err
			}
			committed = append(committed, p)
			summary.WriteString("deleted " + p.path + "\n")
			continue
		}
		if p.write {
			ctx.snapshotBefore(p.path)
			if p.moveSrc != "" {
				ctx.snapshotBefore(p.moveSrc)
			}
			if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
				rollback()
				return "", err
			}
			mode := os.FileMode(0o644)
			if p.moveSrc != "" {
				if meta := metas[p.moveSrc]; !meta.isLink && meta.mode != 0 {
					mode = meta.mode
				}
			} else if meta := metas[p.path]; !meta.isLink && meta.mode != 0 {
				mode = meta.mode
			}
			if err := writeFileAtomic(p.path, []byte(p.content), mode); err != nil {
				rollback()
				return "", err
			}
			if info, err := os.Stat(p.path); err == nil {
				ctx.noteReadKey(canonFor(p.path), info.ModTime().UnixNano())
			}
			if p.moveSrc != "" {
				if err := os.Remove(p.moveSrc); err != nil {
					// The destination is already written: include it so the
					// rollback removes/restores it instead of leaving a copy.
					committed = append(committed, p)
					rollback()
					return "", fmt.Errorf("move source remove %s: %w", p.moveSrc, err)
				}
				summary.WriteString("moved " + p.moveSrc + " → " + p.path + "\n")
			} else {
				summary.WriteString("updated " + p.path + "\n")
			}
			committed = append(committed, p)
			if ctx.OnFileWrite != nil {
				ctx.OnFileWrite(ctx.SessionID, p.path)
			}
		}
	}
	for _, p := range committed {
		if !p.hasDiff {
			continue
		}
		dpath := p.displayPath
		if dpath == "" {
			dpath = p.path
		}
		if d := unifiedDiff(p.diffOld, p.diffNew, dpath); d != "" && d != "(no changes)" {
			summary.WriteString(d)
			if !strings.HasSuffix(d, "\n") {
				summary.WriteByte('\n')
			}
		}
	}
	return summary.String(), nil
}

func findPatchMatch(doc, needle string, atEnd ...bool) (int, int, int) {
	matches := findPatchMatches(doc, needle, atEnd...)
	if len(matches) == 0 {
		return 0, 0, 0
	}
	return matches[0].start, matches[0].end, len(matches)
}

func findPatchMatches(doc, needle string, atEnd ...bool) []textMatch {
	if needle == "" {
		return []textMatch{{start: 0, end: 0}}
	}
	var matches []textMatch
	for _, m := range textMatches(doc, needle) {
		lineStart := m.start == 0 || doc[m.start-1] == '\n'
		tail := doc[m.end:]
		lineEnd := tail == "" || strings.HasPrefix(tail, "\n") || strings.HasPrefix(tail, "\r\n")
		if lineStart && lineEnd && patchAtEnd(tail, atEnd) {
			matches = append(matches, m)
		}
	}
	return matches
}

func findBlankLineMatches(doc string, atEnd bool) []textMatch {
	if len(doc) == 0 {
		return nil
	}
	var matches []textMatch
	pos := 0
	for pos < len(doc) {
		idx := strings.IndexByte(doc[pos:], '\n')
		var rawEnd, nextPos int
		if idx < 0 {
			rawEnd = len(doc)
			nextPos = len(doc)
		} else {
			rawEnd = pos + idx
			nextPos = rawEnd + 1
		}
		contentEnd := rawEnd
		if contentEnd > pos && doc[contentEnd-1] == '\r' {
			contentEnd--
		}
		if contentEnd == pos && patchAtEnd(doc[contentEnd:], []bool{atEnd}) {
			matches = append(matches, textMatch{start: pos, end: pos})
		}
		pos = nextPos
	}
	return matches
}

func findFuzzedPatchMatch(doc, rawOld string, atEnd ...bool) (int, int, int) {
	matches := findFuzzedPatchMatches(doc, rawOld, atEnd...)
	if len(matches) == 0 {
		return 0, 0, 0
	}
	return matches[0].start, matches[0].end, len(matches)
}

// findFuzzedPatchMatches performs line-level whitespace fuzzing (levels 1 and 2)
// and returns exact byte offsets in doc so indentation/endings outside the span stay intact.
func findFuzzedPatchMatches(doc, rawOld string, atEnd ...bool) []textMatch {
	m, _ := findFuzzedPatchMatchesWithLevel(doc, rawOld, atEnd...)
	return m
}

func findFuzzedPatchMatchesWithLevel(doc, rawOld string, atEnd ...bool) ([]textMatch, int) {
	oldNorm := strings.ReplaceAll(rawOld, "\r\n", "\n")
	oldLines := strings.Split(oldNorm, "\n")
	if len(oldLines) == 0 {
		return nil, 0
	}
	type lineSpan struct {
		start int
		end   int // excludes \r and \n
		raw   string
	}
	var docLines []lineSpan
	pos := 0
	for pos <= len(doc) {
		idx := strings.IndexByte(doc[pos:], '\n')
		var rawEnd, nextPos int
		if idx < 0 {
			rawEnd = len(doc)
			nextPos = len(doc) + 1
		} else {
			rawEnd = pos + idx
			nextPos = rawEnd + 1
		}
		contentEnd := rawEnd
		if contentEnd > pos && doc[contentEnd-1] == '\r' {
			contentEnd--
		}
		docLines = append(docLines, lineSpan{start: pos, end: contentEnd, raw: doc[pos:contentEnd]})
		pos = nextPos
	}
	if len(oldLines) > len(docLines) {
		return nil, 0
	}
	matchWith := func(norm func(string) string) []textMatch {
		normDoc := make([]string, len(docLines))
		for i := range docLines {
			normDoc[i] = norm(docLines[i].raw)
		}
		normOld := make([]string, len(oldLines))
		for k := range oldLines {
			normOld[k] = norm(oldLines[k])
		}
		var matches []textMatch
		for i := 0; i <= len(docLines)-len(oldLines); i++ {
			if !patchAtEnd(doc[docLines[i+len(oldLines)-1].end:], atEnd) {
				continue
			}
			ok := true
			for k := 0; k < len(oldLines); k++ {
				if normDoc[i+k] != normOld[k] {
					ok = false
					break
				}
			}
			if ok {
				matches = append(matches, textMatch{
					start: docLines[i].start,
					end:   docLines[i+len(oldLines)-1].end,
				})
			}
		}
		return matches
	}
	// Fuzz level 1: trailing whitespace.
	if m := matchWith(func(l string) string { return strings.TrimRight(l, " \t") }); len(m) > 0 {
		return m, 1
	}
	// Fuzz level 2: leading and trailing whitespace.
	if m := matchWith(strings.TrimSpace); len(m) > 0 {
		return m, 2
	}
	return nil, 0
}

func formatLineList(lines []int, maxShown int) string {
	if len(lines) == 0 {
		return ""
	}
	limit := len(lines)
	truncated := false
	if maxShown > 0 && limit > maxShown {
		limit = maxShown
		truncated = true
	}
	parts := make([]string, 0, limit+1)
	for _, n := range lines[:limit] {
		parts = append(parts, strconv.Itoa(n))
	}
	if truncated {
		parts = append(parts, "...")
	}
	return strings.Join(parts, ", ")
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

func patchTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
}

func diagnosePatchMismatch(doc string, searchStart int, rawOld string, hunkNum int, path string) string {
	oldNorm := strings.ReplaceAll(rawOld, "\r\n", "\n")
	searchedLine := ""
	for _, ln := range strings.Split(oldNorm, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			searchedLine = t
			break
		}
	}
	var b strings.Builder
	if searchedLine != "" {
		fmt.Fprintf(&b, "patch hunk %d context not found in %s (first searched line: %q)", hunkNum, path, truncateRunes(searchedLine, 100))
	} else {
		fmt.Fprintf(&b, "patch hunk %d context not found in %s", hunkNum, path)
	}

	if searchedLine != "" && doc != "" {
		docNorm := strings.ReplaceAll(doc, "\r\n", "\n")
		docLines := strings.Split(docNorm, "\n")
		startLine := strings.Count(doc[:searchStart], "\n")
		if startLine < 0 {
			startLine = 0
		}
		if startLine > len(docLines) {
			startLine = len(docLines)
		}

		needleToks := patchTokens(searchedLine)
		needleSet := make(map[string]struct{}, len(needleToks))
		for _, t := range needleToks {
			needleSet[t] = struct{}{}
		}
		scoreLine := func(line string) float64 {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				return 0
			}
			if strings.EqualFold(trimmed, searchedLine) {
				return 1.0
			}
			if len(needleSet) == 0 {
				return 0
			}
			lineToks := patchTokens(trimmed)
			if len(lineToks) == 0 {
				return 0
			}
			seen := make(map[string]struct{}, len(lineToks))
			shared := 0
			for _, t := range lineToks {
				if _, ok := needleSet[t]; ok {
					if _, dup := seen[t]; !dup {
						seen[t] = struct{}{}
						shared++
					}
				}
			}
			if shared == 0 {
				return 0
			}
			if shared < 2 && !(len(needleSet) == 1 && len(needleToks[0]) >= 4) {
				return 0
			}
			score := float64(shared) / float64(len(needleSet))
			if score < 0.5 {
				return 0
			}
			return score * 0.9 // keep below exact case-insensitive match
		}

		bestIdx := -1
		bestScore := 0.0
		scanRange := func(lo, hi int) {
			for i := lo; i < hi; i++ {
				if sc := scoreLine(docLines[i]); sc > bestScore {
					bestScore = sc
					bestIdx = i
				}
			}
		}
		scanRange(startLine, len(docLines))
		if bestIdx < 0 && startLine > 0 {
			scanRange(0, startLine)
		}
		if bestIdx >= 0 {
			lo := bestIdx - 4
			if lo < 0 {
				lo = 0
			}
			hi := bestIdx + 4
			if hi >= len(docLines) {
				hi = len(docLines) - 1
			}
			fmt.Fprintf(&b, "\nnearest region in %s:", path)
			for i := lo; i <= hi; i++ {
				fmt.Fprintf(&b, "\n  %d: %s", i+1, truncateRunes(docLines[i], 120))
			}
		}
	}

	b.WriteString("; re-read the target lines and include unique context (LF/CRLF differences are already tolerated)")
	return b.String()
}

func patchAtEnd(tail string, atEnd []bool) bool {
	return len(atEnd) == 0 || !atEnd[0] || tail == "" || tail == "\n" || tail == "\r\n"
}

func registerPatch(r *Registry) {
	r.add(Def{
		Name:        "patch",
		Description: "Apply atomic multi-file/multi-hunk edits after reading files. Format: *** Begin Patch / *** Update File: <p> (or Add/Delete File, optional *** Move to: <dst>) / @@ / space,-,+ lines / *** End Patch.",
		Params: objSchema(map[string]any{
			"patch_text": strP("Patch block from *** Begin Patch to *** End Patch"),
		}, "patch_text"),
	}, func(ctx *Context, args map[string]any) Result {
		text := argStr(args, "patch_text", "patch")
		if strings.TrimSpace(text) == "" {
			return Result{IsErr: true, Output: "empty patch"}
		}
		out, err := ApplyPatch(ctx, text)
		if err != nil {
			return Result{IsErr: true, Output: err.Error()}
		}
		return Result{Output: out}
	})
}

// parseHunkAnchor extracts an optional anchor string from an @@ hunk header.
// For unified-diff headers like "@@ -10,5 +10,6 @@ func Foo()", the trailing
// symbol anchor after the closing "@@" is preserved; bare range headers
// ("@@ -10,5 +10,6 @@") yield "".
func parseHunkAnchor(ln string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(ln, "@@"))
	if strings.HasPrefix(rest, "-") {
		if idx := strings.Index(rest, "@@"); idx >= 0 {
			return strings.TrimSpace(rest[idx+2:])
		}
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(rest, "@@"))
}
