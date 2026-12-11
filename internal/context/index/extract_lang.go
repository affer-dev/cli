package index

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Lightweight deterministic extractors for TypeScript/JavaScript, Python, and
// Rust under CGO_ENABLED=0 (see docs/DECISIONS-HARDENING.md).

var (
	reTSImportFrom = regexp.MustCompile(`(?:import|export)\s+(?:type\s+)?(?:[^{};\n]*\{[^;{}]*\}|[^;\n]*?)\s+from\s+['"]([^'"]+)['"]`)
	reTSBareImport = regexp.MustCompile(`(?m)(?:^|;)\s*import\s+['"]([^'"]+)['"]`)
	reTSRequire    = regexp.MustCompile(`require\(\s*['"]([^'"]+)['"]\s*\)`)
	reTSDecl       = regexp.MustCompile(`^(?:export\s+(?:default\s+)?)?(?:declare\s+)?(?:abstract\s+)?(class|interface|type|const\s+enum|enum|async\s+function\*?|function\*?|const)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	reTSMethod     = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override|abstract|declare|async)\s+)*(?:(?:get|set)\s+)?(?:\*\s*)?([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:<[^>{}()]*>)?\s*\(`)

	rePyImport     = regexp.MustCompile(`^\s*import\s+(.+)`)
	rePyModIdent   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)
	rePyFromImport = regexp.MustCompile(`^\s*from\s+([A-Za-z0-9_.]+)\s+import\b`)
	rePyDecl       = regexp.MustCompile(`^(class|async\s+def|def)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	rePyMethod     = regexp.MustCompile(`^([ \t]+)(?:async\s+def|def)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	rePyConst      = regexp.MustCompile(`^([A-Z][A-Z0-9_]{2,})\s*=`)

	reRustUse     = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?use\s+([^;{]+)(?:;|::\{)`)
	reRustMod     = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?mod\s+([A-Za-z_][A-Za-z0-9_]*)\s*;`)
	reRustDecl    = regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:(?:async|unsafe|const)\s+)*(?:extern\s+(?:"[^"]*"\s+)?)?(fn|struct|enum|trait|type|const|static)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reRustMacro   = regexp.MustCompile(`^macro_rules!\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reIdentTokens = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]{2,}\b`)
)

func extractTSJS(relPath, lang string, src []byte) FileEntry {
	entry := FileEntry{Path: relPath, Language: lang}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	noComments := stripCCommentsOnly(text)
	cleaned := stripCCommentsAndStrings(text)

	impSet := map[string]bool{}
	for _, m := range reTSImportFrom.FindAllStringSubmatch(noComments, -1) {
		impSet[m[1]] = true
	}
	for _, m := range reTSBareImport.FindAllStringSubmatch(noComments, -1) {
		impSet[m[1]] = true
	}
	for _, m := range reTSRequire.FindAllStringSubmatch(noComments, -1) {
		impSet[m[1]] = true
	}
	entry.Imports = sortedSetKeys(impSet)

	defined := map[string]bool{}
	lines := strings.Split(cleaned, "\n")
	braceDepth := 0
	curClass := ""
	classBodyDepth := 0
	pendingClass := ""
	for idx, line := range lines {
		depthBefore := braceDepth
		open, closeB := countBraces(line)
		if pendingClass != "" && open > 0 {
			curClass = pendingClass
			classBodyDepth = depthBefore + 1
			pendingClass = ""
		}
		trim := strings.TrimSpace(line)
		if curClass != "" && depthBefore == classBodyDepth {
			if mm := reTSMethod.FindStringSubmatch(trim); len(mm) == 2 {
				methodName := mm[1]
				if !tsControlFlow[methodName] {
					defined[methodName] = true
					entry.Symbols = append(entry.Symbols, Symbol{
						Name: curClass + "." + methodName,
						Kind: "method",
						Line: idx + 1,
					})
				}
			}
		} else if curClass == "" {
			if m := reTSDecl.FindStringSubmatch(trim); len(m) == 3 {
				rawKind, name := m[1], m[2]
				kind := mapTSKind(rawKind)
				if kind != "const" || strings.HasPrefix(trim, "export ") {
					defined[name] = true
					entry.Symbols = append(entry.Symbols, Symbol{Name: name, Kind: kind, Line: idx + 1})
					if kind == "class" {
						if open > 0 {
							curClass = name
							classBodyDepth = depthBefore + 1
							pendingClass = ""
						} else {
							pendingClass = name
						}
					}
				}
			}
		}
		braceDepth += open - closeB
		if braceDepth < 0 {
			braceDepth = 0
		}
		if curClass != "" && braceDepth < classBodyDepth {
			curClass = ""
			classBodyDepth = 0
		}
	}

	entry.Refs = extractRefs(cleaned, defined, tsKeywords)
	entry.Role = extractLeadingComment(text, "//", "/*")
	if entry.Role == "" {
		entry.Role = fmt.Sprintf("%s module (%d symbols)", strings.ToUpper(lang), len(entry.Symbols))
	}
	return entry
}

func extractPython(relPath string, src []byte) FileEntry {
	entry := FileEntry{Path: relPath, Language: "py"}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	cleaned := stripPythonCommentsAndStrings(text)

	impSet := map[string]bool{}
	defined := map[string]bool{}
	lines := strings.Split(cleaned, "\n")
	curClass := ""
	methodIndent := -1
	for idx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && line[0] != ' ' && line[0] != '\t' && !strings.HasPrefix(trimmed, "@") {
			curClass = ""
			methodIndent = -1
		}
		if m := rePyFromImport.FindStringSubmatch(line); len(m) == 2 {
			impSet[m[1]] = true
			continue
		}
		if m := rePyImport.FindStringSubmatch(line); len(m) == 2 {
			for _, part := range strings.Split(m[1], ",") {
				part = strings.TrimSpace(part)
				if mod, _, ok := strings.Cut(part, " as "); ok {
					part = strings.TrimSpace(mod)
				}
				if rePyModIdent.MatchString(part) {
					impSet[part] = true
				}
			}
			continue
		}
		if m := rePyDecl.FindStringSubmatch(line); len(m) == 3 {
			kind := "func"
			if m[1] == "class" {
				kind = "class"
				curClass = m[2]
				methodIndent = -1
			}
			defined[m[2]] = true
			entry.Symbols = append(entry.Symbols, Symbol{Name: m[2], Kind: kind, Line: idx + 1})
			continue
		}
		if curClass != "" {
			if m := rePyMethod.FindStringSubmatch(line); len(m) == 3 {
				indent := pyIndentWidth(m[1])
				if methodIndent < 0 {
					methodIndent = indent
				}
				if indent == methodIndent {
					methodName := m[2]
					defined[methodName] = true
					entry.Symbols = append(entry.Symbols, Symbol{
						Name: curClass + "." + methodName,
						Kind: "method",
						Line: idx + 1,
					})
				}
				continue
			}
		}
		if m := rePyConst.FindStringSubmatch(line); len(m) == 2 {
			defined[m[1]] = true
			entry.Symbols = append(entry.Symbols, Symbol{Name: m[1], Kind: "const", Line: idx + 1})
		}
	}
	entry.Imports = sortedSetKeys(impSet)
	entry.Refs = extractRefs(cleaned, defined, pyKeywords)
	entry.Role = extractPythonDocOrComment(text)
	if entry.Role == "" {
		entry.Role = fmt.Sprintf("Python module (%d symbols)", len(entry.Symbols))
	}
	return entry
}

func pyIndentWidth(ws string) int {
	w := 0
	for i := 0; i < len(ws); i++ {
		if ws[i] == '\t' {
			w += 4
		} else {
			w++
		}
	}
	return w
}

func extractRust(relPath string, src []byte) FileEntry {
	entry := FileEntry{Path: relPath, Language: "rs"}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	cleaned := stripRustCommentsAndStrings(text)

	impSet := map[string]bool{}
	defined := map[string]bool{}
	braceDepth := 0
	implType := ""
	implBodyDepth := 0
	pendingImplType := ""
	for idx, line := range strings.Split(cleaned, "\n") {
		depthBefore := braceDepth
		open, closeB := countBraces(line)
		if pendingImplType != "" && open > 0 {
			implType = pendingImplType
			implBodyDepth = depthBefore + 1
			pendingImplType = ""
		}
		if m := reRustUse.FindStringSubmatch(line); len(m) == 2 {
			impSet[strings.TrimSpace(m[1])] = true
		}
		if m := reRustMod.FindStringSubmatch(line); len(m) == 2 {
			impSet["mod::"+m[1]] = true
		}
		trim := strings.TrimSpace(line)
		if implType == "" && depthBefore == 0 {
			if target, ok := parseRustImplTarget(trim); ok {
				if open > 0 {
					implType = target
					implBodyDepth = depthBefore + 1
					pendingImplType = ""
				} else {
					pendingImplType = target
				}
				braceDepth += open - closeB
				if braceDepth < 0 {
					braceDepth = 0
				}
				if implType != "" && braceDepth < implBodyDepth {
					implType = ""
					implBodyDepth = 0
				}
				continue
			}
		}
		if m := reRustDecl.FindStringSubmatch(trim); len(m) == 3 {
			kind, name := m[1], m[2]
			if kind == "fn" {
				if implType != "" {
					if depthBefore == implBodyDepth {
						defined[name] = true
						entry.Symbols = append(entry.Symbols, Symbol{
							Name: implType + "." + name,
							Kind: "method",
							Line: idx + 1,
						})
					}
				} else if depthBefore == 0 {
					defined[name] = true
					entry.Symbols = append(entry.Symbols, Symbol{Name: name, Kind: "func", Line: idx + 1})
				}
			} else if implType == "" && depthBefore == 0 {
				defined[name] = true
				entry.Symbols = append(entry.Symbols, Symbol{Name: name, Kind: kind, Line: idx + 1})
			}
		} else if implType == "" && depthBefore == 0 {
			if m := reRustMacro.FindStringSubmatch(trim); len(m) == 2 {
				defined[m[1]] = true
				entry.Symbols = append(entry.Symbols, Symbol{Name: m[1], Kind: "macro", Line: idx + 1})
			}
		}
		braceDepth += open - closeB
		if braceDepth < 0 {
			braceDepth = 0
		}
		if implType != "" && braceDepth < implBodyDepth {
			implType = ""
			implBodyDepth = 0
		}
	}
	entry.Imports = sortedSetKeys(impSet)
	entry.Refs = extractRefs(cleaned, defined, rustKeywords)
	entry.Role = extractLeadingComment(text, "//!", "///")
	if entry.Role == "" {
		entry.Role = extractLeadingComment(text, "//", "/*")
	}
	if entry.Role == "" {
		entry.Role = fmt.Sprintf("Rust module (%d symbols)", len(entry.Symbols))
	}
	return entry
}

var tsControlFlow = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"return": true, "typeof": true, "super": true, "delete": true, "void": true,
	"new": true, "throw": true, "await": true, "yield": true,
}

func countBraces(line string) (open, closeB int) {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '{':
			open++
		case '}':
			closeB++
		}
	}
	return open, closeB
}

// parseRustImplTarget extracts the target type name from a Rust impl header:
//
//	impl Foo {
//	impl<T> Foo<T> {
//	impl Trait for Foo {
//	impl<T> Trait<T> for module::Foo<T> where T: Clone {
//	unsafe impl Send for Foo {
func parseRustImplTarget(trim string) (string, bool) {
	s := trim
	if strings.HasPrefix(s, "unsafe") && len(s) > 6 && (s[6] == ' ' || s[6] == '\t') {
		s = strings.TrimSpace(s[6:])
	}
	if !strings.HasPrefix(s, "impl") {
		return "", false
	}
	rest := s[4:]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '<') {
		return "", false
	}
	rest = strings.TrimSpace(rest)

	// Skip optional leading generic parameter list <...>.
	if strings.HasPrefix(rest, "<") {
		depth := 0
		end := -1
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case '<':
				depth++
			case '>':
				depth--
				if depth == 0 {
					end = i
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return "", false
		}
		rest = strings.TrimSpace(rest[end+1:])
	}

	// Trim trailing body brace and where clause.
	if i := strings.IndexByte(rest, '{'); i >= 0 {
		rest = strings.TrimSpace(rest[:i])
	}
	rest = stripTopLevelWhere(rest)

	// For trait impls (`impl Trait for Type`), take the part after top-level `for`.
	if afterFor, ok := splitTopLevelFor(rest); ok {
		rest = strings.TrimSpace(afterFor)
	}

	// Strip leading reference/pointer/dyn/lifetime qualifiers.
	for {
		rest = strings.TrimSpace(rest)
		switch {
		case strings.HasPrefix(rest, "&"):
			rest = strings.TrimSpace(rest[1:])
		case strings.HasPrefix(rest, "'"):
			i := 1
			for i < len(rest) && isRustIdentChar(rest[i]) {
				i++
			}
			rest = strings.TrimSpace(rest[i:])
		case strings.HasPrefix(rest, "mut ") || strings.HasPrefix(rest, "mut\t"):
			rest = strings.TrimSpace(rest[3:])
		case strings.HasPrefix(rest, "*const ") || strings.HasPrefix(rest, "*const\t"):
			rest = strings.TrimSpace(rest[6:])
		case strings.HasPrefix(rest, "*mut ") || strings.HasPrefix(rest, "*mut\t"):
			rest = strings.TrimSpace(rest[4:])
		case strings.HasPrefix(rest, "dyn ") || strings.HasPrefix(rest, "dyn\t"):
			rest = strings.TrimSpace(rest[3:])
		default:
			goto donePrefix
		}
	}
donePrefix:
	// Take the type path before any generics, parens, or whitespace.
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '<' || c == '(' || c == '{' || c == ' ' || c == '\t' || c == ',' {
			rest = rest[:i]
			break
		}
	}
	if idx := strings.LastIndex(rest, "::"); idx >= 0 {
		rest = rest[idx+2:]
	}
	if !isRustIdent(rest) {
		return "", false
	}
	return rest, true
}

func stripTopLevelWhere(s string) string {
	angle, paren, bracket := 0, 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		}
		if angle == 0 && paren == 0 && bracket == 0 && strings.HasPrefix(s[i:], "where") {
			beforeOK := i == 0 || s[i-1] == ' ' || s[i-1] == '\t'
			afterIdx := i + 5
			afterOK := afterIdx == len(s) || s[afterIdx] == ' ' || s[afterIdx] == '\t'
			if beforeOK && afterOK {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
}

func splitTopLevelFor(s string) (string, bool) {
	angle, paren, bracket := 0, 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		}
		if angle == 0 && paren == 0 && bracket == 0 && strings.HasPrefix(s[i:], "for") {
			beforeOK := i > 0 && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == '>')
			afterIdx := i + 3
			afterOK := afterIdx < len(s) && (s[afterIdx] == ' ' || s[afterIdx] == '\t')
			if beforeOK && afterOK {
				return s[afterIdx:], true
			}
		}
	}
	return "", false
}

func isRustIdentChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func isRustIdent(s string) bool {
	if s == "" {
		return false
	}
	if !((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z') || s[0] == '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isRustIdentChar(s[i]) {
			return false
		}
	}
	return true
}

func mapTSKind(raw string) string {
	switch {
	case strings.Contains(raw, "function"):
		return "func"
	case raw == "class":
		return "class"
	case raw == "interface":
		return "interface"
	case raw == "type":
		return "type"
	case raw == "enum" || strings.HasSuffix(raw, "enum"):
		return "enum"
	default:
		return "const"
	}
}

// stripRustCommentsAndStrings strips Rust line comments, nested block comments,
// raw strings (r"...", r#"..."#, br#"..."#, cr#"..."#), quoted strings, and
// character literals while leaving lifetime annotations ('a, 'static, '_) and
// loop labels intact so symbol extraction is not truncated.
func stripRustCommentsAndStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inLine := false
	blockDepth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if blockDepth > 0 {
			if c == '/' && i+1 < len(s) && s[i+1] == '*' {
				blockDepth++
				i++
				continue
			}
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				blockDepth--
				i++
				continue
			}
			if c == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if s[i+1] == '*' {
				blockDepth = 1
				i++
				continue
			}
		}
		// Raw string literals: r"...", r#"..."#, br#"..."#, cr#"..."#
		if end, ok := matchRustRawString(s, i); ok {
			for j := i; j < end; j++ {
				if s[j] == '\n' {
					b.WriteByte('\n')
				}
			}
			b.WriteByte(' ')
			i = end - 1
			continue
		}
		// Double-quoted strings (including b"..." and c"...")
		if c == '"' {
			b.WriteByte(' ')
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					if s[i+1] == '\n' {
						b.WriteByte('\n')
					}
					i += 2
					continue
				}
				if s[i] == '"' {
					break
				}
				if s[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			continue
		}
		// Character literals vs lifetimes ('a, 'static, '_)
		if c == '\'' {
			if end, ok := matchRustCharLiteral(s, i); ok {
				b.WriteByte(' ')
				i = end - 1
				continue
			}
			b.WriteByte(c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isRustIdentContinue(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// matchRustRawString matches r"...", r#"..."#, br#"..."#, cr#"..."# starting at i.
func matchRustRawString(s string, i int) (int, bool) {
	if i > 0 && isRustIdentContinue(s[i-1]) {
		return 0, false
	}
	j := i
	if s[j] == 'b' || s[j] == 'c' {
		if j+1 >= len(s) || s[j+1] != 'r' {
			return 0, false
		}
		j++
	} else if s[j] != 'r' {
		return 0, false
	}
	j++ // past 'r'
	hashes := 0
	for j < len(s) && s[j] == '#' {
		hashes++
		j++
	}
	if j >= len(s) || s[j] != '"' {
		return 0, false
	}
	j++ // past opening '"'
	for j < len(s) {
		if s[j] == '"' {
			k := j + 1
			matched := 0
			for matched < hashes && k < len(s) && s[k] == '#' {
				matched++
				k++
			}
			if matched == hashes {
				return k, true
			}
		}
		j++
	}
	return len(s), true
}

// matchRustCharLiteral matches a Rust character literal ('x', '\”, '\n',
// '\x7f', '\u{1F600}') starting at i, returning false for lifetimes ('a, 'static, '_).
func matchRustCharLiteral(s string, i int) (int, bool) {
	if i+2 >= len(s) || s[i] != '\'' {
		return 0, false
	}
	next := s[i+1]
	if next == '\n' || next == '\r' || next == '\'' {
		return 0, false
	}
	if next == '\\' {
		// Escaped char literal: scan up to closing ''' on the same line (bounded).
		limit := i + 16
		if limit > len(s) {
			limit = len(s)
		}
		for j := i + 3; j < limit; j++ {
			if s[j] == '\n' || s[j] == '\r' {
				return 0, false
			}
			if s[j] == '\'' {
				return j + 1, true
			}
		}
		return 0, false
	}
	_, size := utf8.DecodeRuneInString(s[i+1:])
	if i+1+size < len(s) && s[i+1+size] == '\'' {
		return i + 1 + size + 1, true
	}
	return 0, false
}

// stripPythonCommentsAndStrings removes Python # comments, triple-quoted
// docstrings/strings, and single/double-quoted strings (including r/f/b/u
// prefixes) while preserving newlines so 1-based line numbers remain exact.
func stripPythonCommentsAndStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '#' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			if i < len(s) && s[i] == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		// Check for optional string prefix (r, f, b, u, rf, fr, br, rb, etc.).
		qStart := -1
		if c == '"' || c == '\'' {
			qStart = i
		} else if (i == 0 || !isRustIdentContinue(s[i-1])) && isPyStringPrefixByte(c) {
			if i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\'') {
				qStart = i + 1
			} else if i+2 < len(s) && isPyStringPrefixByte(s[i+1]) && (s[i+2] == '"' || s[i+2] == '\'') {
				qStart = i + 2
			}
		}
		if qStart >= 0 {
			q := s[qStart]
			b.WriteByte(' ')
			if qStart+2 < len(s) && s[qStart+1] == q && s[qStart+2] == q {
				// Triple-quoted string or docstring.
				j := qStart + 3
				for j < len(s) {
					if s[j] == '\\' && j+1 < len(s) {
						if s[j+1] == '\n' {
							b.WriteByte('\n')
						}
						j += 2
						continue
					}
					if s[j] == q && j+2 < len(s) && s[j+1] == q && s[j+2] == q {
						j += 3
						break
					}
					if s[j] == '\n' {
						b.WriteByte('\n')
					}
					j++
				}
				i = j - 1
				continue
			}
			// Single-line quoted string.
			j := qStart + 1
			for j < len(s) {
				if s[j] == '\\' && j+1 < len(s) {
					if s[j+1] == '\n' {
						b.WriteByte('\n')
					}
					j += 2
					continue
				}
				if s[j] == q {
					j++
					break
				}
				if s[j] == '\n' {
					b.WriteByte('\n')
					j++
					break
				}
				j++
			}
			i = j - 1
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isPyStringPrefixByte(b byte) bool {
	switch b {
	case 'r', 'R', 'f', 'F', 'b', 'B', 'u', 'U':
		return true
	}
	return false
}

// stripCCommentsOnly strips C/TS/JS // and /* */ comments while keeping string
// literals and newlines intact so import/require extraction ignores comments.
func stripCCommentsOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inBlock := false
	inLine := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlock = false
				i++
			} else if c == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == quote || (c == '\n' && quote != '`') {
				quote = 0
			}
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if s[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
		}
		b.WriteByte(c)
	}
	return b.String()
}

func stripCCommentsAndStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inBlock := false
	inLine := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlock = false
				i++
			} else if c == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				if s[i+1] == '\n' {
					b.WriteByte('\n')
				}
				i++
				continue
			}
			if c == quote {
				quote = 0
			} else if c == '\n' {
				b.WriteByte('\n')
				if quote != '`' {
					quote = 0
				}
			}
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if s[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func extractLeadingComment(text, linePrefix, blockPrefix string) string {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, linePrefix) {
			doc := strings.TrimSpace(strings.TrimPrefix(line, linePrefix))
			doc = strings.TrimLeft(doc, "/! ")
			if doc != "" && !strings.HasPrefix(doc, "@") {
				return clampRole(doc)
			}
			continue
		}
		if blockPrefix != "" && strings.HasPrefix(line, blockPrefix) {
			doc := strings.TrimPrefix(line, blockPrefix)
			doc = strings.TrimLeft(doc, "*! ")
			doc = strings.TrimSuffix(doc, "*/")
			doc = strings.TrimSpace(doc)
			if doc != "" && !strings.HasPrefix(doc, "@") {
				return clampRole(doc)
			}
			continue
		}
		if strings.HasPrefix(line, "*") {
			doc := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "*"), "*/"))
			if doc != "" && !strings.HasPrefix(doc, "@") {
				return clampRole(doc)
			}
			continue
		}
		break
	}
	return ""
}

func extractPythonDocOrComment(text string) string {
	lines := strings.Split(text, "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#!") || strings.HasPrefix(line, "# -*-") {
			continue
		}
		if strings.HasPrefix(line, `"""`) || strings.HasPrefix(line, `'''`) {
			q := line[:3]
			rest := strings.TrimSpace(strings.TrimPrefix(line, q))
			rest = strings.TrimSpace(strings.TrimSuffix(rest, q))
			if rest != "" {
				return clampRole(rest)
			}
			if i+1 < len(lines) {
				next := strings.TrimSpace(strings.TrimSuffix(lines[i+1], q))
				if next != "" {
					return clampRole(next)
				}
			}
			return ""
		}
		if strings.HasPrefix(line, "#") {
			doc := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if doc != "" {
				return clampRole(doc)
			}
			continue
		}
		break
	}
	return ""
}

func clampRole(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 84 {
		cut := 81
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return strings.TrimSpace(s[:cut]) + "..."
	}
	return s
}

func extractRefs(text string, defined map[string]bool, stop map[string]bool) []string {
	set := map[string]bool{}
	for _, tok := range reIdentTokens.FindAllString(text, -1) {
		if defined[tok] || stop[tok] {
			continue
		}
		set[tok] = true
	}
	return sortedSetKeys(set)
}

var (
	tsKeywords = map[string]bool{
		"import": true, "from": true, "export": true, "default": true, "function": true,
		"async": true, "await": true, "const": true, "let": true, "var": true,
		"class": true, "interface": true, "type": true, "enum": true, "extends": true,
		"implements": true, "return": true, "throw": true, "try": true, "catch": true,
		"finally": true, "for": true, "while": true, "switch": true, "case": true,
		"break": true, "continue": true, "new": true, "this": true, "super": true,
		"true": true, "false": true, "null": true, "undefined": true, "void": true,
		"string": true, "number": true, "boolean": true, "any": true, "unknown": true,
	}
	pyKeywords = map[string]bool{
		"import": true, "from": true, "def": true, "class": true, "return": true,
		"async": true, "await": true, "for": true, "while": true, "with": true,
		"try": true, "except": true, "finally": true, "raise": true, "pass": true,
		"None": true, "True": true, "False": true, "self": true, "cls": true,
		"and": true, "not": true, "lambda": true, "yield": true, "elif": true, "else": true,
	}
	rustKeywords = map[string]bool{
		"use": true, "mod": true, "pub": true, "fn": true, "struct": true, "enum": true,
		"trait": true, "impl": true, "type": true, "const": true, "let": true, "mut": true,
		"crate": true, "super": true, "self": true, "Self": true, "match": true,
		"for": true, "while": true, "loop": true, "return": true, "async": true,
		"await": true, "where": true, "Result": true, "Option": true, "String": true,
		"Vec": true, "true": true, "false": true, "Some": true, "None": true,
	}
)
