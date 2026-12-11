// Package index builds a ranked, token-budgeted repository map (symbols,
// imports/references, PageRank centrality weighted by recency and git churn)
// cached under the data directory without CGO dependencies.
package index

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

	scope := strings.Trim(filepath.ToSlash(strings.TrimSpace(opts.ScopePath)), "/")
	if scope == "." {
		scope = ""
	}

	gitHead := readGitHead(ctx, absRoot)
	cached, _ := loadCache(opts.DataDir, absRoot)

	// Overlap git churn subprocess with directory walk and file parsing when
	// the cached churn is missing or stale for the current HEAD.
	var (
		churn   map[string]int
		churnWG sync.WaitGroup
	)
	if cached != nil && cached.GitHead != "" && cached.GitHead == gitHead && cached.GitChurn != nil {
		churn = cached.GitChurn
	} else if gitHead != "" {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			churn = readGitChurn(ctx, absRoot)
		}()
		defer churnWG.Wait()
	} else {
		churn = map[string]int{}
	}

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

	// Scope early during directory traversal so scoped repomap calls do not
	// walk or parse files outside the requested subtree.
	var sourceFiles []diskFile
	walkRoot := absRoot
	relPrefix := ""
	singleFileScope := false
	if scope != "" {
		scopedAbs := filepath.Join(absRoot, filepath.FromSlash(scope))
		if info, serr := os.Stat(scopedAbs); serr != nil {
			// Non-existent scope yields an empty map without erroring.
			singleFileScope = true
		} else if !info.IsDir() {
			singleFileScope = true
			if lang := languageForPath(scope); lang != "" &&
				!strings.HasSuffix(scope, ".min.js") && !strings.HasSuffix(scope, ".d.ts") &&
				info.Mode().IsRegular() && info.Size() <= 512*1024 &&
				(opts.Policy == nil || (opts.Policy.AllowRoot(scopedAbs) && opts.Policy.AllowPath(scopedAbs))) {
				sourceFiles = append(sourceFiles, diskFile{
					rel:   scope,
					lang:  lang,
					size:  info.Size(),
					mtime: info.ModTime().UnixNano(),
				})
			}
		} else {
			walkRoot = scopedAbs
			relPrefix = scope + "/"
		}
	}

	if !singleFileScope {
		err = walker.Walk(ctx, paths.WalkRequest{
			Root:          walkRoot,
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
			slashRel := relPrefix + filepath.ToSlash(e.Rel)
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
	}
	sort.Slice(sourceFiles, func(i, j int) bool { return sourceFiles[i].rel < sourceFiles[j].rel })

	slots := make([]FileEntry, len(sourceFiles))
	valid := make([]bool, len(sourceFiles))
	var missIndices []int
	hits := 0
	for i, df := range sourceFiles {
		if cached != nil {
			if ce, ok := cached.Files[df.rel]; ok && ce.SizeBytes == df.size && ce.ModTimeUnixNano == df.mtime {
				slots[i] = ce
				valid[i] = true
				hits++
				continue
			}
		}
		missIndices = append(missIndices, i)
	}

	// Parse cache misses concurrently with a bounded worker pool while
	// preserving deterministic file ordering via disjoint slot writes.
	misses := 0
	if len(missIndices) > 0 {
		parseOne := func(slotIdx int) {
			if ctx.Err() != nil {
				return
			}
			df := sourceFiles[slotIdx]
			absFile := filepath.Join(absRoot, filepath.FromSlash(df.rel))
			data, rerr := readBoundedRegularFile(absFile, maxIndexSourceFile)
			if rerr != nil {
				return
			}
			entry := extractEntry(df.rel, df.lang, data)
			entry.SizeBytes = df.size
			entry.ModTimeUnixNano = df.mtime
			slots[slotIdx] = entry
			valid[slotIdx] = true
		}
		workers := runtime.GOMAXPROCS(0)
		if workers < 2 {
			workers = 2
		}
		if workers > 8 {
			workers = 8
		}
		if len(missIndices) <= 2 {
			for _, idx := range missIndices {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				parseOne(idx)
			}
		} else {
			if workers > len(missIndices) {
				workers = len(missIndices)
			}
			var nextIdx atomic.Int64
			var wg sync.WaitGroup
			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for {
						k := int(nextIdx.Add(1) - 1)
						if k >= len(missIndices) || ctx.Err() != nil {
							return
						}
						parseOne(missIndices[k])
					}
				}()
			}
			wg.Wait()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		for _, idx := range missIndices {
			if valid[idx] {
				misses++
			}
		}
	}

	entries := make([]FileEntry, 0, hits+misses)
	nextCacheFiles := make(map[string]FileEntry, hits+misses)
	for i, ok := range valid {
		if !ok {
			continue
		}
		entries = append(entries, slots[i])
		nextCacheFiles[slots[i].Path] = slots[i]
	}

	churnWG.Wait()
	if churn == nil {
		churn = map[string]int{}
	}

	// Preserve existing full-repo cache entries on scoped builds and skip disk
	// writes completely when nothing changed.
	var cacheToSave map[string]FileEntry
	cacheUnchanged := cached != nil && misses == 0 && cached.GitHead == gitHead
	if scope != "" {
		if !cacheUnchanged && opts.DataDir != "" {
			cacheToSave = make(map[string]FileEntry, len(nextCacheFiles))
			if cached != nil {
				for k, v := range cached.Files {
					cacheToSave[k] = v
				}
			}
			for k, v := range nextCacheFiles {
				cacheToSave[k] = v
			}
		}
	} else {
		cacheUnchanged = cacheUnchanged && len(cached.Files) == len(nextCacheFiles)
		cacheToSave = nextCacheFiles
	}
	if opts.DataDir != "" && !cacheUnchanged {
		_ = saveCache(opts.DataDir, absRoot, cachePayload{
			Version:   cacheFormatVersion,
			GitHead:   gitHead,
			UpdatedAt: time.Now().UnixMilli(),
			GitChurn:  churn,
			Files:     cacheToSave,
		})
	}

	filtered := rankFiles(absRoot, entries, churn, opts)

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
