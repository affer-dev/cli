package tools

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/context/index"
	"github.com/affer-dev/affer/internal/paths"
)

func registerRepoMap(r *Registry) {
	r.add(Def{
		Name: "repomap",
		Description: "Build or refresh a ranked, token-budgeted repository map showing files, " +
			"top declarations (types, functions, methods, consts), and one-line roles weighted by import graph centrality, git churn, and recent edits. " +
			"Use optional path/query/budget parameters to inspect a subtree or focus on specific symbols.",
		Params: objSchema(map[string]any{
			"path":   strP("Optional subdirectory relative to project root to scope the map"),
			"query":  strP("Optional keyword or symbol name to prioritize matching files"),
			"symbol": strP("Optional symbol name or substring to look up definitions and referencing files from the cached index"),
			"budget": map[string]any{"type": "integer", "description": "Token budget (default 1500, range 50..8000)"},
		}),
	}, func(ctx *Context, args map[string]any) Result {
		if ctx == nil || strings.TrimSpace(ctx.Root) == "" {
			return Result{IsErr: true, Output: "repomap requires a workspace root"}
		}
		budget := ctx.MapBudget
		if budget <= 0 {
			budget = index.DefaultBudgetTokens
		}
		if v, ok := argInt(args, "budget"); ok {
			if v < 50 {
				v = 50
			} else if v > 8000 {
				v = 8000
			}
			budget = v
		}

		var scope string
		if rawPath := strings.TrimSpace(argStr(args, "path")); rawPath != "" {
			target := absPath(ctx, rawPath)
			if err := ctx.CheckWorkspace(target); err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			rel, err := filepath.Rel(ctx.Root, target)
			if err != nil {
				return Result{IsErr: true, Output: err.Error()}
			}
			scope = filepath.ToSlash(rel)
		}

		var recent []string
		if ctx.RecentFilesFn != nil {
			recent = ctx.RecentFilesFn()
		}
		dataDir := ctx.DataDir
		if dataDir == "" {
			dataDir = defaultDataDirFallback()
		}

		idxOpts := index.Options{
			Root:         ctx.Root,
			DataDir:      dataDir,
			BudgetTokens: budget,
			RecentFiles:  recent,
			ScopePath:    scope,
			Query:        argStr(args, "query"),
			Policy:       ctx.compilePathPolicy(),
			Walker:       ctx.walker(),
		}
		if sym := strings.TrimSpace(argStr(args, "symbol")); sym != "" {
			res, err := index.LookupSymbol(ctx.GoContext(), idxOpts, sym)
			if err != nil {
				return Result{IsErr: true, Output: "repomap: " + err.Error()}
			}
			if res.Rendered == "" {
				return Result{Output: fmt.Sprintf("no symbols matching %q found in index (%d files scanned)", sym, res.TotalFiles)}
			}
			return Result{
				Output: fmt.Sprintf("%s\n\n[repomap symbol: %d match(es) across %d files, cache hits=%d misses=%d]",
					res.Rendered, len(res.Matches), res.TotalFiles, res.CacheHits, res.CacheMisses),
			}
		}

		rm, err := index.Build(ctx.GoContext(), idxOpts)
		if err != nil {
			return Result{IsErr: true, Output: "repomap: " + err.Error()}
		}
		if rm.Rendered == "" {
			return Result{Output: "no indexable source files found in scope"}
		}
		return Result{
			Output: fmt.Sprintf("%s\n\n[repomap: %d/%d files shown, ~%d/%d tokens, cache hits=%d misses=%d]",
				rm.Rendered, rm.IncludedFiles, rm.TotalFiles, rm.UsedTokens, rm.BudgetTokens, rm.CacheHits, rm.CacheMisses),
		}
	})
}

func defaultDataDirFallback() string {
	return paths.DataDir()
}
