// Package index builds a ranked, token-budgeted repository map (symbols,
// imports/references, PageRank centrality weighted by recency and git churn)
// cached under the data directory without CGO dependencies.
package index

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/paths"
)

// DefaultBudgetTokens is the default system-prompt repo map token budget (~1.5k).
const DefaultBudgetTokens = 1500

// Options control repository indexing and map rendering.
type Options struct {
	Root         string
	DataDir      string
	BudgetTokens int                   // <= 0 defaults to DefaultBudgetTokens unless DisableDefaultBudget is true
	RecentFiles  []string              // recently edited/touched files weighted higher
	ScopePath    string                // optional subdirectory filter
	Query        string                // optional keyword focus
	Policy       *paths.PathPolicy     // optional compiled confinement and read-rule policy
	Walker       paths.WorkspaceWalker // optional workspace walker; nil uses paths.DefaultWalker()
}

// Symbol represents an extracted declaration inside a source file.
type Symbol struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // func | method | type | const | class | interface | trait | struct | enum
	Line int    `json:"line,omitempty"`
}

// FileEntry caches extracted structural metadata for one source file.
type FileEntry struct {
	Path            string   `json:"path"`
	Language        string   `json:"language"`
	Package         string   `json:"package,omitempty"`
	Role            string   `json:"role"`
	Imports         []string `json:"imports,omitempty"`
	Symbols         []Symbol `json:"symbols,omitempty"`
	Refs            []string `json:"refs,omitempty"`
	SizeBytes       int64    `json:"sizeBytes"`
	ModTimeUnixNano int64    `json:"modTimeUnixNano"`
}

// RankedFile pairs a FileEntry with its graph centrality score and churn.
type RankedFile struct {
	Entry FileEntry `json:"entry"`
	Score float64   `json:"score"`
	Churn int       `json:"churn"`
	Rank  int       `json:"rank"`
}

// RepoMap is the built, ranked, and rendered repository map.
type RepoMap struct {
	Root          string       `json:"root"`
	GitHead       string       `json:"gitHead,omitempty"`
	GeneratedAt   int64        `json:"generatedAt"`
	BudgetTokens  int          `json:"budgetTokens"`
	UsedTokens    int          `json:"usedTokens"`
	TotalFiles    int          `json:"totalFiles"`
	IncludedFiles int          `json:"includedFiles"`
	CacheHits     int          `json:"cacheHits"`
	CacheMisses   int          `json:"cacheMisses"`
	Files         []RankedFile `json:"files"`
	Rendered      string       `json:"rendered"`
}

var indexExtraSkipDirs = map[string]bool{
	".affer": true,
	".next":  true,
	"dist":   true,
	"target": true,
	"vendor": true,
}

func languageForPath(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts":
		return "ts"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "js"
	case ".py":
		return "py"
	case ".rs":
		return "rs"
	default:
		return ""
	}
}

// Build loads or incrementally refreshes the repository index for opts.Root,
// ranks files via import/reference centrality + git churn + recency, and emits
// a token-budgeted map.
func Build(ctx context.Context, opts Options) (*RepoMap, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	root := opts.Root
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	budget := opts.BudgetTokens
	if budget <= 0 {
		budget = DefaultBudgetTokens
	}

	gitHead := readGitHead(ctx, absRoot)
	cached, _ := loadCache(opts.DataDir, absRoot)

	type diskFile struct {
		rel   string
		lang  string
		size  int64
		mtime int64
	}
	walker := opts.Walker
	if walker == nil {
		walker = paths.DefaultWalker()
	}
	var sourceFiles []diskFile
	err = walker.Walk(ctx, paths.WalkRequest{
		Root:          absRoot,
		Policy:        opts.Policy,
		ExtraSkipDirs: indexExtraSkipDirs,
	}, func(e paths.WalkEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.DirEntry.IsDir() {
			return nil
		}
		lang := languageForPath(e.Rel)
		if lang == "" {
			return nil
		}
		slashRel := filepath.ToSlash(e.Rel)
		if strings.HasSuffix(slashRel, ".min.js") || strings.HasSuffix(slashRel, ".d.ts") {
			return nil
		}
		info, ierr := e.DirEntry.Info()
		if ierr != nil || !info.Mode().IsRegular() || info.Size() > 512*1024 {
			return nil
		}
		sourceFiles = append(sourceFiles, diskFile{
			rel:   slashRel,
			lang:  lang,
			size:  info.Size(),
			mtime: info.ModTime().UnixNano(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(sourceFiles, func(i, j int) bool { return sourceFiles[i].rel < sourceFiles[j].rel })

	entries := make([]FileEntry, 0, len(sourceFiles))
	nextCacheFiles := make(map[string]FileEntry, len(sourceFiles))
	hits, misses := 0, 0
	for _, df := range sourceFiles {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cached != nil {
			if ce, ok := cached.Files[df.rel]; ok && ce.SizeBytes == df.size && ce.ModTimeUnixNano == df.mtime {
				entries = append(entries, ce)
				nextCacheFiles[df.rel] = ce
				hits++
				continue
			}
		}
		absFile := filepath.Join(absRoot, filepath.FromSlash(df.rel))
		data, rerr := os.ReadFile(absFile)
		if rerr != nil {
			continue
		}
		entry := extractEntry(df.rel, df.lang, data)
		entry.SizeBytes = df.size
		entry.ModTimeUnixNano = df.mtime
		entries = append(entries, entry)
		nextCacheFiles[df.rel] = entry
		misses++
	}

	var churn map[string]int
	if cached != nil && cached.GitHead != "" && cached.GitHead == gitHead && cached.GitChurn != nil && misses == 0 {
		churn = cached.GitChurn
	} else {
		churn = readGitChurn(ctx, absRoot)
	}

	cacheUnchanged := cached != nil && misses == 0 && cached.GitHead == gitHead && len(cached.Files) == len(nextCacheFiles)
	if opts.DataDir != "" && !cacheUnchanged {
		_ = saveCache(opts.DataDir, absRoot, cachePayload{
			Version:   cacheFormatVersion,
			GitHead:   gitHead,
			UpdatedAt: time.Now().UnixMilli(),
			GitChurn:  churn,
			Files:     nextCacheFiles,
		})
	}

	ranked := rankFiles(absRoot, entries, churn, opts)

	scope := strings.Trim(filepath.ToSlash(strings.TrimSpace(opts.ScopePath)), "/")
	if scope == "." {
		scope = ""
	}
	filtered := make([]RankedFile, 0, len(ranked))
	for _, rf := range ranked {
		if scope != "" && rf.Entry.Path != scope && !strings.HasPrefix(rf.Entry.Path, scope+"/") {
			continue
		}
		filtered = append(filtered, rf)
	}

	rendered, included, usedTok := formatMap(filtered, budget, opts.Query)
	return &RepoMap{
		Root:          absRoot,
		GitHead:       gitHead,
		GeneratedAt:   time.Now().UnixMilli(),
		BudgetTokens:  budget,
		UsedTokens:    usedTok,
		TotalFiles:    len(filtered),
		IncludedFiles: included,
		CacheHits:     hits,
		CacheMisses:   misses,
		Files:         filtered,
		Rendered:      rendered,
	}, nil
}

func extractEntry(relPath, lang string, src []byte) FileEntry {
	switch lang {
	case "go":
		return extractGo(relPath, src)
	case "ts", "js":
		return extractTSJS(relPath, lang, src)
	case "py":
		return extractPython(relPath, src)
	case "rs":
		return extractRust(relPath, src)
	default:
		return FileEntry{Path: relPath, Language: lang, Role: "source file"}
	}
}
