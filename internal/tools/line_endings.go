package tools

import (
	"sort"
	"strings"
)

type textMatch struct{ start, end int }

// textMatches compares normalized newlines but returns offsets into the
// original text. Mixed LF/CRLF files need no whole-file normalization.
func textMatches(text, needle string) []textMatch {
	if strings.Contains(needle, "\r\n") {
		needle = strings.ReplaceAll(needle, "\r\n", "\n")
	}
	if needle == "" {
		return nil
	}
	// Fast path: if text has no CRLF or needle is single-line, search text
	// directly with zero full-document copies.
	if strings.IndexByte(needle, '\n') < 0 || !strings.Contains(text, "\r\n") {
		var matches []textMatch
		for from := 0; from <= len(text)-len(needle); {
			i := strings.Index(text[from:], needle)
			if i < 0 {
				break
			}
			i += from
			end := i + len(needle)
			matches = append(matches, textMatch{i, end})
			from = end
		}
		return matches
	}

	// Single pass: strip \r\n into normalized while recording removed offsets.
	var removed []int
	var normBuf strings.Builder
	normBuf.Grow(len(text))
	for from := 0; from < len(text); {
		i := strings.Index(text[from:], "\r\n")
		if i < 0 {
			normBuf.WriteString(text[from:])
			break
		}
		normBuf.WriteString(text[from : from+i])
		removed = append(removed, normBuf.Len())
		normBuf.WriteByte('\n')
		from += i + 2
	}
	normalized := normBuf.String()
	rawOffset := func(n int) int { return n + sort.SearchInts(removed, n) }
	var matches []textMatch
	for from := 0; from <= len(normalized)-len(needle); {
		i := strings.Index(normalized[from:], needle)
		if i < 0 {
			break
		}
		i += from
		end := i + len(needle)
		matches = append(matches, textMatch{rawOffset(i), rawOffset(end)})
		from = end
	}
	return matches
}

// replacementEndings reuses the replaced span's newline sequence and uses
// the nearest line ending for additional lines. Bytes outside the span stay intact.
func replacementEndings(text string, start, end int, replacement string) string {
	if strings.Contains(replacement, "\r\n") {
		replacement = strings.ReplaceAll(replacement, "\r\n", "\n")
	}
	eol := "\n"
	if i := strings.IndexByte(text[start:], '\n'); i >= 0 {
		if pos := start + i; pos > 0 && text[pos-1] == '\r' {
			eol = "\r\n"
		}
	} else if i := strings.LastIndexByte(text[:start], '\n'); i > 0 && text[i-1] == '\r' {
		eol = "\r\n"
	}
	span := text[start:end]
	if eol == "\n" && !strings.Contains(span, "\r\n") {
		return replacement
	}
	var out strings.Builder
	for {
		i := strings.IndexByte(replacement, '\n')
		if i < 0 {
			out.WriteString(replacement)
			break
		}
		out.WriteString(replacement[:i])
		if j := strings.IndexByte(span, '\n'); j >= 0 {
			if j > 0 && span[j-1] == '\r' {
				out.WriteString("\r\n")
			} else {
				out.WriteByte('\n')
			}
			span = span[j+1:]
		} else {
			out.WriteString(eol)
		}
		replacement = replacement[i+1:]
	}
	return out.String()
}

type lineSpan struct {
	start  int // byte offset of line start in orig
	end    int // byte offset before \r?\n in orig
	rawEnd int // byte offset after \r?\n in orig
}

func splitLineSpans(s string) []lineSpan {
	if s == "" {
		return nil
	}
	var spans []lineSpan
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			end := i
			if end > start && s[end-1] == '\r' {
				end--
			}
			spans = append(spans, lineSpan{start: start, end: end, rawEnd: i + 1})
			start = i + 1
		}
	}
	if start < len(s) {
		end := len(s)
		if end > start && s[end-1] == '\r' {
			end--
		}
		spans = append(spans, lineSpan{start: start, end: end, rawEnd: len(s)})
	}
	return spans
}

// stripReadLineNumberPrefixes strips `read` tool's `%6d\t` line-number prefix
// when EVERY non-empty line in s starts with optional spaces, one or more ASCII
// digits, and a tab character.
func stripReadLineNumberPrefixes(s string) (string, bool) {
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	nonEmpty := 0
	out := make([]string, len(lines))
	for i, ln := range lines {
		if ln == "" {
			out[i] = ""
			continue
		}
		j := 0
		for j < len(ln) && ln[j] == ' ' {
			j++
		}
		dStart := j
		for j < len(ln) && ln[j] >= '0' && ln[j] <= '9' {
			j++
		}
		if j == dStart || j >= len(ln) || ln[j] != '\t' {
			return "", false
		}
		nonEmpty++
		out[i] = ln[j+1:]
	}
	if nonEmpty == 0 {
		return "", false
	}
	return strings.Join(out, "\n"), true
}

func splitNormalizedNeedleLines(needle string) (lines []string, hasTrailingNL bool) {
	norm := strings.ReplaceAll(needle, "\r\n", "\n")
	if strings.HasSuffix(norm, "\n") {
		hasTrailingNL = true
		norm = strings.TrimSuffix(norm, "\n")
	}
	if norm == "" {
		return nil, hasTrailingNL
	}
	return strings.Split(norm, "\n"), hasTrailingNL
}

func matchLinesBy(orig, needle string, eq func(origLine, needleLine string) bool, requireNonEmpty bool) []textMatch {
	needleLines, hasTrailingNL := splitNormalizedNeedleLines(needle)
	if len(needleLines) == 0 {
		return nil
	}
	if requireNonEmpty {
		hasNonEmpty := false
		for _, nl := range needleLines {
			if strings.TrimSpace(nl) != "" {
				hasNonEmpty = true
				break
			}
		}
		if !hasNonEmpty {
			return nil
		}
	}
	spans := splitLineSpans(orig)
	n := len(needleLines)
	if len(spans) < n {
		return nil
	}
	var matches []textMatch
	for i := 0; i <= len(spans)-n; {
		ok := true
		for k := 0; k < n; k++ {
			sp := spans[i+k]
			if !eq(orig[sp.start:sp.end], needleLines[k]) {
				ok = false
				break
			}
		}
		if ok {
			end := spans[i+n-1].end
			if hasTrailingNL {
				end = spans[i+n-1].rawEnd
			}
			matches = append(matches, textMatch{start: spans[i].start, end: end})
			i += n
			continue
		}
		i++
	}
	return matches
}

func matchLinesTrimRight(orig, needle string) []textMatch {
	return matchLinesBy(orig, needle, func(a, b string) bool {
		return strings.TrimRight(a, " \t") == strings.TrimRight(b, " \t")
	}, false)
}

func matchLinesTrimSpace(orig, needle string) []textMatch {
	return matchLinesBy(orig, needle, func(a, b string) bool {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}, true)
}

func leadingWhitespace(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return s[:i]
}

func isAllByte(s string, b byte) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != b {
			return false
		}
	}
	return true
}

// reindentReplacement maps oldText's base leading whitespace (from its first
// non-empty line whose indentation differs from the matched file block) onto
// the matched block's actual leading whitespace, preserving relative nested
// indentation (including space-to-tab conversion) and leaving CRLF handling to
// replacementEndings.
func reindentReplacement(origBlock, oldText, newText string) string {
	origLines := strings.Split(strings.ReplaceAll(origBlock, "\r\n", "\n"), "\n")
	oldLines := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	var oldBase, origBase string
	foundDiff := false
	for i := 0; i < len(oldLines) && i < len(origLines); i++ {
		if strings.TrimSpace(oldLines[i]) == "" {
			continue
		}
		ob := leadingWhitespace(oldLines[i])
		rb := leadingWhitespace(origLines[i])
		if ob != rb {
			oldBase = ob
			origBase = rb
			foundDiff = true
			break
		}
	}
	if !foundDiff {
		return newText
	}
	// Detect clean space-per-tab ratio (e.g. 4 spaces -> 1 tab) for nested lines.
	var spaceStep string
	if isAllByte(oldBase, ' ') && isAllByte(origBase, '\t') && len(oldBase)%len(origBase) == 0 {
		if step := len(oldBase) / len(origBase); step >= 2 {
			spaceStep = strings.Repeat(" ", step)
		}
	}
	// When oldBase is empty, only prepend origBase if every non-empty line in
	// origBlock shares origBase as a common prefix (avoid shifting unindented
	// context lines or double-indenting replacement lines that already have origBase).
	prependCommon := false
	if oldBase == "" && origBase != "" {
		prependCommon = true
		for _, ol := range origLines {
			if strings.TrimSpace(ol) == "" {
				continue
			}
			if !strings.HasPrefix(ol, origBase) {
				prependCommon = false
				break
			}
		}
	}
	normNew := strings.ReplaceAll(newText, "\r\n", "\n")
	newLines := strings.Split(normNew, "\n")
	for i, ln := range newLines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if oldBase != "" {
			if strings.HasPrefix(ln, oldBase) {
				rest := ln[len(oldBase):]
				extraTabs := ""
				if spaceStep != "" {
					for strings.HasPrefix(rest, spaceStep) {
						extraTabs += "\t"
						rest = rest[len(spaceStep):]
					}
				}
				newLines[i] = origBase + extraTabs + rest
			}
		} else if prependCommon && !strings.HasPrefix(ln, origBase) {
			newLines[i] = origBase + ln
		}
	}
	return strings.Join(newLines, "\n")
}
