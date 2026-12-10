package index

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len(s) + 3) / 4
}

// formatMap packs ranked files into "path — top symbols — one-line role" lines
// within budgetTokens (using a ~4 chars/token estimate matching context memory).
func formatMap(files []RankedFile, budgetTokens int, query string) (string, int, int) {
	if len(files) == 0 || budgetTokens <= 0 {
		return "", 0, 0
	}
	maxChars := budgetTokens * 4
	header := "# Repository Map\n"
	if strings.TrimSpace(query) != "" {
		header = fmt.Sprintf("# Repository Map (focus: %s)\n", strings.TrimSpace(query))
	}
	if len(header) >= maxChars {
		return "", 0, 0
	}

	var b strings.Builder
	b.WriteString(header)
	included := 0
	const reserveFooter = 64

	for _, rf := range files {
		line := formatLine(rf.Entry)
		need := len(line) + 1
		limit := maxChars
		if included < len(files)-1 {
			limit -= reserveFooter
		}
		if b.Len()+need > limit {
			// If nothing fit yet and the first line alone fits raw budget, include it truncated.
			if included == 0 && maxChars-b.Len() > 24 {
				avail := maxChars - b.Len() - 4
				if avail > 0 && avail < len(line) {
					for avail > 0 && !utf8.RuneStart(line[avail]) {
						avail--
					}
					if avail > 0 {
						b.WriteString(line[:avail] + "...\n")
						included++
					}
				}
			}
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
		included++
	}

	if omitted := len(files) - included; omitted > 0 {
		footer := fmt.Sprintf("[... %d more files omitted; call repomap for filtered detail]", omitted)
		if b.Len()+len(footer)+1 <= maxChars {
			b.WriteString(footer)
		}
	}
	out := strings.TrimSpace(b.String())
	return out, included, estimateTokens(out)
}

func formatLine(e FileEntry) string {
	syms := topSymbolsText(e.Symbols, 6)
	role := strings.TrimSpace(e.Role)
	if role == "" {
		role = e.Language + " source"
	}
	if syms == "" {
		return fmt.Sprintf("%s — (no top-level symbols) — %s", e.Path, role)
	}
	return fmt.Sprintf("%s — %s — %s", e.Path, syms, role)
}

func topSymbolsText(syms []Symbol, maxCount int) string {
	if len(syms) == 0 {
		return ""
	}
	var names []string
	seen := map[string]bool{}
	// Prefer types/interfaces/traits/classes first, then functions/methods, then consts.
	for _, pass := range [][]string{{"type", "struct", "interface", "trait", "class", "enum"}, {"func", "method"}, {"const"}} {
		for _, s := range syms {
			if len(names) >= maxCount {
				break
			}
			if !containsStr(pass, s.Kind) || seen[s.Name] {
				continue
			}
			seen[s.Name] = true
			names = append(names, s.Name)
		}
	}
	for _, s := range syms {
		if len(names) >= maxCount {
			break
		}
		if !seen[s.Name] {
			seen[s.Name] = true
			names = append(names, s.Name)
		}
	}
	out := strings.Join(names, ", ")
	if len(syms) > len(names) {
		out += fmt.Sprintf(" (+%d)", len(syms)-len(names))
	}
	return out
}

func containsStr(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}
