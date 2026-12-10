package paths

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// PathPolicyConfig configures a compiled PathPolicy.
type PathPolicyConfig struct {
	// Root is the workspace root directory. Empty disables workspace confinement.
	Root string
	// AdditionalDirs are extra directories outside Root where access is permitted.
	AdditionalDirs []string
	// ReadDenyPatterns holds normalized doublestar specs from Read(...) deny/ask
	// rules. An empty string element "" indicates a blanket read deny ("Read").
	ReadDenyPatterns []string
	// FallbackCheck is an optional legacy callback (e.g. tools.Context.CanReadPath)
	// invoked when custom per-path filtering is supplied outside ReadDenyPatterns.
	FallbackCheck func(absPath string) bool
}

// PathPolicy is an immutable, pre-compiled workspace confinement and read-rule
// evaluator designed to be compiled once per walk and shared concurrently
// across worker goroutines with zero locks and a zero-cost fast path when no
// read deny/ask rules exist.
type PathPolicy struct {
	rawRoot          string
	root             string
	addDirs          []string
	blanketDeny      bool
	hasReadRules     bool
	readPatterns     []string
	dirPrunePatterns []string
	fallbackCheck    func(string) bool
}

// CompilePathPolicy canonicalizes Root and AdditionalDirs once and precompiles
// read deny/ask patterns and directory-pruning prefixes.
func CompilePathPolicy(cfg PathPolicyConfig) *PathPolicy {
	p := &PathPolicy{
		rawRoot:       cfg.Root,
		fallbackCheck: cfg.FallbackCheck,
	}
	if strings.TrimSpace(cfg.Root) != "" {
		p.root = CanonicalPath(cfg.Root)
	}
	for _, d := range cfg.AdditionalDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		p.addDirs = append(p.addDirs, CanonicalPath(d))
	}
	for _, raw := range cfg.ReadDenyPatterns {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			p.blanketDeny = true
			continue
		}
		norm := normalizeRulePattern(spec)
		if norm == "" {
			continue
		}
		p.readPatterns = append(p.readPatterns, norm)
		if prunePat, ok := subtreePrunePattern(norm); ok {
			p.dirPrunePatterns = append(p.dirPrunePatterns, prunePat)
		}
	}
	p.hasReadRules = p.blanketDeny || len(p.readPatterns) > 0 || p.fallbackCheck != nil
	return p
}

// Root returns the raw workspace root configured on the policy.
func (p *PathPolicy) Root() string {
	if p == nil {
		return ""
	}
	return p.rawRoot
}

// CanonicalRoot returns the pre-canonicalized workspace root.
func (p *PathPolicy) CanonicalRoot() string {
	if p == nil {
		return ""
	}
	return p.root
}

// HasReadRules reports whether any read deny/ask rules or fallback checks exist.
func (p *PathPolicy) HasReadRules() bool {
	return p != nil && p.hasReadRules
}

// WithAdditionalDirs returns a shallow copy of p with extra workspace
// directories canonicalized, preserving all compiled read rules and fast paths.
func (p *PathPolicy) WithAdditionalDirs(extra []string) *PathPolicy {
	if p == nil || len(extra) == 0 {
		return p
	}
	cp := *p
	cp.addDirs = append([]string(nil), p.addDirs...)
	for _, d := range extra {
		if strings.TrimSpace(d) == "" {
			continue
		}
		canon := CanonicalPath(d)
		dup := false
		for _, existing := range cp.addDirs {
			if existing == canon {
				dup = true
				break
			}
		}
		if !dup {
			cp.addDirs = append(cp.addDirs, canon)
		}
	}
	return &cp
}

// AllowRoot reports whether a walk starting root lies within the confined
// workspace (Root or AdditionalDirs). Always canonicalizes absRoot once.
func (p *PathPolicy) AllowRoot(absRoot string) bool {
	if p == nil || p.root == "" || absRoot == "" {
		return true
	}
	canon := absRoot
	if !filepath.IsAbs(canon) {
		canon = filepath.Join(p.root, canon)
	}
	canon = CanonicalPath(canon)
	return p.withinWorkspace(canon)
}

// AllowDir evaluates workspace confinement and read-rule directory pruning at
// directory entry. For non-symlink directories already reached from a verified
// root, no EvalSymlinks syscall is performed.
func (p *PathPolicy) AllowDir(absDir, relSlash string, isSymlink bool) bool {
	if p == nil {
		return true
	}
	var canon string
	if p.root != "" && isSymlink {
		canon = CanonicalPath(absDir)
		if !p.withinWorkspace(canon) {
			return false
		}
	}
	if p.blanketDeny {
		return false
	}
	if !p.hasReadRules {
		return true
	}
	if len(p.dirPrunePatterns) > 0 {
		forms := p.dirForms(absDir, relSlash, canon)
		for _, pat := range p.dirPrunePatterns {
			for _, f := range forms {
				if ok, _ := doublestar.Match(pat, f); ok {
					return false
				}
			}
		}
	}
	if p.fallbackCheck != nil && !p.fallbackCheck(absDir) {
		return false
	}
	return true
}

// AllowFile evaluates workspace confinement (for symlinks) and read rules for a
// matched file. When no read rules exist and the entry is not a symlink, this
// is a zero-syscall, zero-allocation fast path.
func (p *PathPolicy) AllowFile(absFile, relSlash string, isSymlink bool) bool {
	if p == nil {
		return true
	}
	var canon string
	if p.root != "" && isSymlink {
		canon = CanonicalPath(absFile)
		if !p.withinWorkspace(canon) {
			return false
		}
	}
	if p.blanketDeny {
		return false
	}
	if !p.hasReadRules {
		return true
	}
	if len(p.readPatterns) > 0 {
		forms := p.fileForms(absFile, relSlash, canon)
		for _, pat := range p.readPatterns {
			for _, f := range forms {
				if ok, _ := doublestar.Match(pat, f); ok {
					return false
				}
			}
		}
	}
	if p.fallbackCheck != nil && !p.fallbackCheck(absFile) {
		return false
	}
	return true
}

// AllowPath checks an arbitrary path (resolving symlinks) against read rules
// (blanket deny, ReadDenyPatterns, and FallbackCheck). It does NOT enforce
// workspace confinement; callers requiring confinement must also check
// AllowRoot or use AllowDir/AllowFile. Used for permissions.Engine.ReadPathAllowed.
func (p *PathPolicy) AllowPath(rawPath string) bool {
	if p == nil {
		return true
	}
	if p.blanketDeny {
		return false
	}
	if !p.hasReadRules {
		return true
	}
	if len(p.readPatterns) > 0 {
		forms := p.rawPathForms(rawPath)
		for _, pat := range p.readPatterns {
			for _, f := range forms {
				if ok, _ := doublestar.Match(pat, f); ok {
					return false
				}
			}
		}
	}
	if p.fallbackCheck != nil && !p.fallbackCheck(rawPath) {
		return false
	}
	return true
}

func (p *PathPolicy) withinWorkspace(canon string) bool {
	if pathInsideBase(p.root, canon) {
		return true
	}
	for _, d := range p.addDirs {
		if pathInsideBase(d, canon) {
			return true
		}
	}
	return false
}

func (p *PathPolicy) dirForms(absDir, relSlash, canon string) []string {
	var forms [4]string
	n := 0
	add := func(s string) {
		if s == "" {
			return
		}
		s = normalizeRuleTarget(s)
		if s == "" {
			return
		}
		forms[n] = s
		n++
	}
	add(relSlash)
	add(absDir)
	if canon != "" {
		add(canon)
		if p.root != "" {
			if rel, err := filepath.Rel(p.root, canon); err == nil && !isOutsideRelPath(rel) {
				add(rel)
			}
		}
	} else if p.root != "" {
		if rel, err := filepath.Rel(p.root, absDir); err == nil && !isOutsideRelPath(rel) && filepath.ToSlash(rel) != relSlash {
			add(rel)
		}
	}
	return forms[:n]
}

func (p *PathPolicy) fileForms(absFile, relSlash, canon string) []string {
	return p.dirForms(absFile, relSlash, canon)
}

func (p *PathPolicy) rawPathForms(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	out = append(out, normalizeRuleTarget(filepath.Clean(raw)))
	resolved := raw
	if !filepath.IsAbs(resolved) && p.root != "" {
		resolved = filepath.Join(p.root, resolved)
	}
	canon := CanonicalPath(resolved)
	out = append(out, normalizeRuleTarget(canon))
	if p.root != "" {
		if rel, err := filepath.Rel(p.root, canon); err == nil && !isOutsideRelPath(rel) {
			out = append(out, normalizeRuleTarget(rel))
		}
	}
	return out
}

func normalizeRulePattern(pattern string) string {
	s := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(pattern)), "./")
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

func normalizeRuleTarget(target string) string {
	s := strings.TrimPrefix(filepath.ToSlash(target), "./")
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

// subtreePrunePattern extracts a sound directory-pruning pattern from a read
// deny pattern. It returns ok=true only when denying the directory guarantees
// every descendant inside it would also be denied (never pruning sibling files
// for file-specific patterns like "**/*.env").
func subtreePrunePattern(normPattern string) (string, bool) {
	if strings.HasSuffix(normPattern, "/**") {
		base := strings.TrimSuffix(normPattern, "/**")
		if base != "" && base != "*" && base != "**" {
			return base, true
		}
		return "", false
	}
	if !strings.ContainsAny(normPattern, "*?[{\\") {
		return strings.TrimSuffix(normPattern, "/"), true
	}
	return "", false
}

func isOutsideRelPath(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

func pathInsideBase(base, p string) bool {
	if strings.TrimSpace(base) == "" {
		return false
	}
	rel, err := filepath.Rel(base, p)
	return err == nil && !isOutsideRelPath(rel)
}
