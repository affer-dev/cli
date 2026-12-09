package tools

import (
	"fmt"
	"strings"
)

func packBigram(a, b rune) uint64 {
	return uint64(uint32(a))<<32 | uint64(uint32(b))
}

func closestContext(text, needle string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	first := ""
	for _, line := range strings.Split(strings.ReplaceAll(needle, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			first = strings.TrimSpace(line)
			break
		}
	}
	if first == "" || len(lines) == 0 {
		return ""
	}
	first = strings.ToLower(prefixRunes(strings.Join(strings.Fields(first), " "), 300))
	words := strings.Fields(first)
	target := []rune(first)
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
		if strings.TrimSpace(line) == first {
			score += len(first) + 1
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
	var out strings.Builder
	fmt.Fprintf(&out, "\nClosest context near line %d (re-read before retrying):\n", best+1)
	for i := max(0, best-1); i < min(len(lines), best+3); i++ {
		fmt.Fprintf(&out, "%6d\t%s\n", i+1, utf8Prefix(lines[i], 300))
	}
	return out.String()
}
