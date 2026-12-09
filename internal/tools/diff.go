package tools

import (
	"fmt"
	"sort"
	"strings"
)

// UnifiedDiff renders an LCS-based unified diff with 3 context lines.
func UnifiedDiff(oldS, newS, path string) string {
	return unifiedDiff(oldS, newS, path)
}

// unifiedDiff renders an LCS-based unified diff with 3 context lines.
func unifiedDiff(oldS, newS, path string) string {
	o := splitKeepEnds(oldS)
	n := splitKeepEnds(newS)

	type op struct {
		kind byte // ' ', '-', '+'
		line string
		nn   int
		on   int // 1-based line number in the source file for '-'/'
	}
	ol, nl := 1, 1
	var script []op
	i, j := 0, 0
	lcs := lcsTable(o, n)
	k := 0
	for k < len(lcs) || i < len(o) || j < len(n) {
		switch {
		case k < len(lcs) && i < len(o) && o[i] == lcs[k] && j < len(n) && n[j] == lcs[k]:
			script = append(script, op{kind: ' ', line: o[i], on: ol, nn: nl})
			i++
			j++
			k++
			ol++
			nl++
		case i < len(o) && (k >= len(lcs) || o[i] != lcs[k]):
			script = append(script, op{kind: '-', line: o[i], on: ol, nn: nl})
			i++
			ol++
		default:
			script = append(script, op{kind: '+', line: n[j], on: ol, nn: nl})
			j++
			nl++
		}
	}

	const ctxN = 3
	// find change indices
	var changes []int
	for idx, s := range script {
		if s.kind != ' ' {
			changes = append(changes, idx)
		}
	}
	if len(changes) == 0 {
		return "(no changes)"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)

	// group changes into hunks separated by >2*ctxN context lines
	hunkStart := max(0, changes[0]-ctxN)
	hunkEnd := min(len(script), changes[0]+ctxN+1)
	type hunk struct{ start, end int }
	var hunks []hunk
	for _, c := range changes[1:] {
		if c > hunkEnd+ctxN {
			hunks = append(hunks, hunk{hunkStart, hunkEnd})
			hunkStart = max(0, c-ctxN)
		}
		hunkEnd = min(len(script), c+ctxN+1)
	}
	hunks = append(hunks, hunk{hunkStart, hunkEnd})

	emitted := 2
	const shortened = "\n[... diff truncated; read the affected file for full content]\n"
	for _, h := range hunks {
		oStart, nStart := script[h.start].on, script[h.start].nn
		oCount, nCount := 0, 0
		for x := h.start; x < h.end; x++ {
			if script[x].kind != '+' {
				oCount++
			}
			if script[x].kind != '-' {
				nCount++
			}
		}
		if oCount == 0 {
			oStart--
		}
		if nCount == 0 {
			nStart--
		}
		if emitted >= diffCtxLines || b.Len() >= maxReadPageBytes-128 {
			return b.String() + shortened
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oStart, oCount, nStart, nCount)
		emitted++
		for x := h.start; x < h.end; x++ {
			if emitted >= diffCtxLines || b.Len()+len(script[x].line)+2 > maxReadPageBytes-128 {
				if emitted < diffCtxLines {
					if rem := maxReadPageBytes - b.Len() - 128; rem > 0 {
						if prefix := utf8Prefix(script[x].line, rem); prefix != "" {
							fmt.Fprintf(&b, "%c%s\n", script[x].kind, prefix)
						}
					}
				}
				return b.String() + shortened
			}
			emitLine(&b, script[x].kind, script[x].line)
			emitted += 1 + strings.Count(script[x].line, "\n")
		}
	}
	return b.String()
}

func emitLine(b *strings.Builder, kind byte, line string) {
	fmt.Fprintf(b, "%c%s\n", kind, line)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func splitKeepEnds(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	} else {
		lines[len(lines)-1] += "\n\\ No newline at end of file"
	}
	return lines
}

func lcsTable(a, b []string) []string {
	na, nb := len(a), len(b)
	if na == 0 || nb == 0 {
		return nil
	}
	prefix, suffix := 0, 0
	for prefix < na && prefix < nb && a[prefix] == b[prefix] {
		prefix++
	}
	for suffix < na-prefix && suffix < nb-prefix && a[na-suffix-1] == b[nb-suffix-1] {
		suffix++
	}
	if prefix > 0 || suffix > 0 {
		out := append([]string(nil), a[:prefix]...)
		out = append(out, lcsTable(a[prefix:na-suffix], b[prefix:nb-suffix])...)
		return append(out, a[na-suffix:]...)
	}
	const maxDPCells = 250_000
	if na > maxDPCells/nb {
		return patienceCommon(a, b)
	}
	stride := nb + 1
	dp := make([]int32, (na+1)*stride)
	for i := na - 1; i >= 0; i-- {
		row := i * stride
		nextRow := (i + 1) * stride
		for j := nb - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[row+j] = dp[nextRow+j+1] + 1
			} else if dp[nextRow+j] >= dp[row+j+1] {
				dp[row+j] = dp[nextRow+j]
			} else {
				dp[row+j] = dp[row+j+1]
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < na && j < nb {
		switch {
		case a[i] == b[j]:
			out = append(out, a[i])
			i++
			j++
		case dp[(i+1)*stride+j] >= dp[i*stride+j+1]:
			i++
		default:
			j++
		}
	}
	return out
}

func patienceCommon(a, b []string) []string {
	countA, countB, position := map[string]int{}, map[string]int{}, map[string]int{}
	for _, line := range a {
		countA[line]++
	}
	for i, line := range b {
		countB[line]++
		position[line] = i
	}
	var ai, bi, tails, previous []int
	for i, line := range a {
		if countA[line] != 1 || countB[line] != 1 {
			continue
		}
		pos := position[line]
		k := sort.Search(len(tails), func(k int) bool { return bi[tails[k]] >= pos })
		parent := -1
		if k > 0 {
			parent = tails[k-1]
		}
		ai, bi, previous = append(ai, i), append(bi, pos), append(previous, parent)
		index := len(ai) - 1
		if k == len(tails) {
			tails = append(tails, index)
		} else {
			tails[k] = index
		}
	}
	if len(tails) == 0 {
		return nil
	}
	var anchors []int
	for i := tails[len(tails)-1]; i >= 0; i = previous[i] {
		anchors = append(anchors, i)
	}
	var out []string
	fromA, fromB := 0, 0
	for k := len(anchors) - 1; k >= 0; k-- {
		i := anchors[k]
		out = append(out, lcsTable(a[fromA:ai[i]], b[fromB:bi[i]])...)
		out = append(out, a[ai[i]])
		fromA, fromB = ai[i]+1, bi[i]+1
	}
	return append(out, lcsTable(a[fromA:], b[fromB:])...)
}
