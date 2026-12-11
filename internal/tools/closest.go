package tools

import (
	"fmt"
	"strings"
	"unicode"
)

func packBigram(a, b rune) uint64 {
	return uint64(uint32(a))<<32 | uint64(uint32(b))
}

func normalizeClosestNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func countIdentRunes(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			n++
		}
	}
	return n
}

func closestContext(text, needle string) string {
	lines := strings.Split(normalizeClosestNewlines(text), "\n")
	needleLines := strings.Split(normalizeClosestNewlines(needle), "\n")
	anchor := ""
	anchorIdent, anchorLen, anchorOffset := -1, -1, 0
	for i, line := range needleLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		ident := countIdentRunes(trimmed)
		if ident > anchorIdent || (ident == anchorIdent && len(trimmed) > anchorLen) {
			anchor = trimmed
			anchorIdent = ident
			anchorLen = len(trimmed)
			anchorOffset = i
		}
	}
	if anchor == "" || len(lines) == 0 {
		return ""
	}
	anchor = strings.ToLower(prefixRunes(strings.Join(strings.Fields(anchor), " "), 300))
	words := strings.Fields(anchor)
	target := []rune(anchor)
	grams := make(map[uint64]int, max(0, len(target)-1))
	for i := 1; i < len(target); i++ {
		grams[packBigram(target[i-1], target[i])]++
	}
	seen := make(map[uint64]int, len(grams))
	best, bestScore := 0, -1
	for i, line := range lines {
		line = strings.ToLower(prefixRunes(strings.Join(strings.Fields(line), " "), 300))
		score := 0
		for _, word := range words {
			if strings.Contains(line, word) {
				score += len(word)
			}
		}
		if strings.TrimSpace(line) == anchor {
			score += len(anchor) + 1
		}
		// Bounded character-pair similarity also finds a misspelled identifier
		// when no whole token matches. Avoid quadratic edit-distance work on
		// every source line, especially for generated or minified files.
		runes := []rune(line)
		clear(seen)
		common := 0
		for j := 1; j < len(runes); j++ {
			gram := packBigram(runes[j-1], runes[j])
			if want := grams[gram]; want > 0 && seen[gram] < want {
				common++
				seen[gram]++
			}
		}
		if denom := len(target) + len(runes) - 2; denom > 0 {
			if similarity := 2000 * common / denom; similarity >= 250 {
				score += similarity
			}
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	if bestScore <= 0 {
		return ""
	}
	lead := max(4, min(anchorOffset+1, 4))
	start := max(0, best-lead)
	end := min(len(lines), best+5)
	var out strings.Builder
	fmt.Fprintf(&out, "\nClosest context near line %d (copy exact lines below without line-number prefixes):\n", best+1)
	for i := start; i < end; i++ {
		fmt.Fprintf(&out, "%6d\t%s\n", i+1, utf8Prefix(lines[i], 300))
	}
	return out.String()
}
