package index

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

const (
	maxSymbolMatches    = 25
	maxRefsPerSymbolHit = 8
)

// SymbolMatch describes a symbol definition found in the cached repository
// index along with the top files that reference it.
type SymbolMatch struct {
	Symbol     Symbol   `json:"symbol"`
	Path       string   `json:"path"`
	Language   string   `json:"language"`
	Role       string   `json:"role,omitempty"`
	References []string `json:"references,omitempty"`
}

// SymbolLookupResult holds the ranked symbol matches returned by LookupSymbol.
type SymbolLookupResult struct {
	Query       string        `json:"query"`
	Matches     []SymbolMatch `json:"matches"`
	TotalFiles  int           `json:"totalFiles"`
	CacheHits   int           `json:"cacheHits"`
	CacheMisses int           `json:"cacheMisses"`
	Rendered    string        `json:"rendered"`
}

// LookupSymbol queries the cached repository index for symbol definitions
// matching symbolQuery (exact, method-suffix, or case-insensitive substring)
// and attaches top referencing files without spawning external tools.
func LookupSymbol(ctx context.Context, opts Options, symbolQuery string) (*SymbolLookupResult, error) {
	q := strings.TrimSpace(symbolQuery)
	if q == "" {
		return nil, fmt.Errorf("symbol query is required")
	}
	rm, err := Build(ctx, opts)
	if err != nil {
		return nil, err
	}

	qLow := strings.ToLower(q)

	// Build an inverted reference map: lower(ref) -> ranked referencing file paths.
	// rm.Files is already sorted by centrality score descending.
	refsByIdent := make(map[string][]string, len(rm.Files)*4)
	for _, rf := range rm.Files {
		seen := make(map[string]bool, len(rf.Entry.Refs))
		for _, ref := range rf.Entry.Refs {
			key := strings.ToLower(ref)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			refsByIdent[key] = append(refsByIdent[key], rf.Entry.Path)
		}
	}

	type scoredMatch struct {
		match     SymbolMatch
		matchRank int
		fileScore float64
	}
	var hits []scoredMatch

	for _, rf := range rm.Files {
		for _, sym := range rf.Entry.Symbols {
			rank := symbolMatchRank(sym.Name, qLow)
			if rank == 0 {
				continue
			}
			baseIdent := symbolBaseIdent(sym.Name)
			var refs []string
			for _, refPath := range refsByIdent[strings.ToLower(baseIdent)] {
				if refPath == rf.Entry.Path {
					continue
				}
				refs = append(refs, refPath)
				if len(refs) >= maxRefsPerSymbolHit {
					break
				}
			}
			hits = append(hits, scoredMatch{
				match: SymbolMatch{
					Symbol:     sym,
					Path:       rf.Entry.Path,
					Language:   rf.Entry.Language,
					Role:       rf.Entry.Role,
					References: refs,
				},
				matchRank: rank,
				fileScore: rf.Score,
			})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].matchRank != hits[j].matchRank {
			return hits[i].matchRank > hits[j].matchRank
		}
		if hits[i].fileScore != hits[j].fileScore {
			return hits[i].fileScore > hits[j].fileScore
		}
		if hits[i].match.Path != hits[j].match.Path {
			return hits[i].match.Path < hits[j].match.Path
		}
		return hits[i].match.Symbol.Line < hits[j].match.Symbol.Line
	})

	if len(hits) > maxSymbolMatches {
		hits = hits[:maxSymbolMatches]
	}

	matches := make([]SymbolMatch, len(hits))
	for i, h := range hits {
		matches[i] = h.match
	}

	return &SymbolLookupResult{
		Query:       q,
		Matches:     matches,
		TotalFiles:  rm.TotalFiles,
		CacheHits:   rm.CacheHits,
		CacheMisses: rm.CacheMisses,
		Rendered:    renderSymbolMatches(q, matches),
	}, nil
}

// symbolMatchRank scores how closely symName matches the lower-cased query:
// 3 = exact match, 2 = exact method/qualified suffix match, 1 = substring match.
func symbolMatchRank(symName, qLow string) int {
	nameLow := strings.ToLower(symName)
	if nameLow == qLow {
		return 3
	}
	baseLow := strings.ToLower(symbolBaseIdent(symName))
	if baseLow == qLow {
		return 2
	}
	if strings.Contains(nameLow, qLow) {
		return 1
	}
	return 0
}

// symbolBaseIdent returns the unqualified identifier name (e.g. "Engine.Execute" -> "Execute").
func symbolBaseIdent(symName string) string {
	if idx := strings.LastIndexAny(symName, ".:"); idx >= 0 && idx+1 < len(symName) {
		return symName[idx+1:]
	}
	return symName
}

func renderSymbolMatches(query string, matches []SymbolMatch) string {
	if len(matches) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Symbols matching %q (%d):\n", query, len(matches))
	for _, m := range matches {
		loc := m.Path
		if m.Symbol.Line > 0 {
			loc = fmt.Sprintf("%s:%d", m.Path, m.Symbol.Line)
		}
		kind := m.Symbol.Kind
		if kind == "" {
			kind = "symbol"
		}
		fmt.Fprintf(&b, "- %s %s — %s", kind, m.Symbol.Name, loc)
		if m.Role != "" {
			fmt.Fprintf(&b, " (%s)", m.Role)
		}
		b.WriteByte('\n')
		if len(m.References) > 0 {
			fmt.Fprintf(&b, "  referenced by: %s\n", strings.Join(m.References, ", "))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
