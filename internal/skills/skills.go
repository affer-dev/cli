// Package skills loads and manages SKILL.md definitions from user and project
// skill directories.
package skills

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxScanDepth      = 6
	maxSkillFileBytes = 256 << 10
)

// Skill is one discovered SKILL.md instruction module.
type Skill struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	Description            string `json:"description,omitempty"`
	Body                   string `json:"-"`
	Path                   string `json:"path,omitempty"`
	Source                 string `json:"source"` // "builtin" | "user" | "project"
	DisableModelInvocation bool   `json:"disableModelInvocation,omitempty"`
}

// Load discovers built-in skills, then skills from userDir
// (e.g. ~/.config/affer/skills) and projectDir (e.g. <root>/.affer/skills).
// A user or project skill overrides a built-in skill of the same name; a
// project skill overrides a user skill. The result is deterministically sorted.
func Load(userDir, projectDir string) []Skill {
	out := Builtin()
	scan := func(root, source string) {
		if strings.TrimSpace(root) == "" {
			return
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return
		}
		var files []string
		rootClean := filepath.Clean(root)
		_ = filepath.WalkDir(rootClean, func(path string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			rel, rerr := filepath.Rel(rootClean, path)
			if rerr != nil {
				return nil
			}
			if rel != "." && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			depth := 0
			if rel != "." {
				depth = strings.Count(filepath.ToSlash(rel), "/") + 1
			}
			if d.IsDir() {
				if depth > maxScanDepth {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Name() == "SKILL.md" || (depth == 1 && strings.HasSuffix(d.Name(), ".md")) {
				files = append(files, path)
			}
			return nil
		})
		sort.Strings(files)
		for _, path := range files {
			if sk, ok := parseSkillFile(rootClean, path, source); ok {
				out = append(out, sk)
			}
		}
	}
	scan(userDir, "user")
	scan(projectDir, "project")
	out = dedupeSkills(out)
	sort.Slice(out, func(i, j int) bool {
		if !strings.EqualFold(out[i].Name, out[j].Name) {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return sourceRank(out[i].Source) > sourceRank(out[j].Source)
	})
	return out
}

// sourceRank orders skill sources by precedence: project over user over
// compiled-in defaults.
func sourceRank(source string) int {
	switch source {
	case "project":
		return 3
	case "user":
		return 2
	case builtinSource:
		return 1
	}
	return 0
}

// dedupeSkills keeps the highest-precedence skill for each name, preserving
// first-seen order.
func dedupeSkills(in []Skill) []Skill {
	out := make([]Skill, 0, len(in))
	index := make(map[string]int, len(in))
	for _, sk := range in {
		key := strings.ToLower(sk.Name)
		if at, ok := index[key]; ok {
			if sourceRank(sk.Source) > sourceRank(out[at].Source) {
				out[at] = sk
			}
			continue
		}
		index[key] = len(out)
		out = append(out, sk)
	}
	return out
}

// Find locates a loaded skill by name or ID (case-insensitive). Higher-ranked
// sources win when several skills share a name.
func Find(list []Skill, name string) (Skill, bool) {
	q := strings.TrimSpace(strings.ToLower(name))
	if q == "" {
		return Skill{}, false
	}
	var match *Skill
	for i := range list {
		sk := &list[i]
		if strings.ToLower(sk.Name) != q && strings.ToLower(sk.ID) != q {
			continue
		}
		if match == nil || sourceRank(sk.Source) > sourceRank(match.Source) {
			match = sk
		}
	}
	if match == nil {
		return Skill{}, false
	}
	return *match, true
}

func parseSkillFile(root, path, source string) (Skill, bool) {
	f, err := os.Open(path)
	if err != nil {
		return Skill{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() > maxSkillFileBytes {
		return Skill{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSkillFileBytes+1))
	if err != nil || len(data) > maxSkillFileBytes {
		return Skill{}, false
	}
	dir := filepath.Dir(path)
	id := filepath.Base(dir)
	if dir == root && filepath.Base(path) != "SKILL.md" {
		id = strings.TrimSuffix(filepath.Base(path), ".md")
	} else if dir == root {
		id = filepath.Base(root)
	}
	return parseSkillContent(id, string(data), path, source), true
}

// parseSkillContent builds a Skill from raw SKILL.md text. Built-in skills use
// it directly from the embedded filesystem.
func parseSkillContent(id, raw, path, source string) Skill {
	meta, body := splitFrontmatter(raw)
	name := strings.TrimSpace(meta["name"])
	if name == "" {
		name = id
	}
	disableVal := meta["disable-model-invocation"]
	if disableVal == "" {
		disableVal = meta["disable_model_invocation"]
	}
	if disableVal == "" {
		disableVal = meta["disablemodelinvocation"]
	}
	return Skill{
		ID:                     id,
		Name:                   name,
		Description:            strings.TrimSpace(meta["description"]),
		Body:                   strings.TrimSpace(body),
		Path:                   path,
		Source:                 source,
		DisableModelInvocation: strings.EqualFold(strings.TrimSpace(disableVal), "true"),
	}
}

func stripBalancedQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func splitFrontmatter(raw string) (map[string]string, string) {
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	meta := map[string]string{}
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			t := strings.TrimSpace(lines[i])
			if t == "---" {
				for _, fl := range lines[1:i] {
					fl = strings.TrimSpace(fl)
					if j := strings.Index(fl, ":"); j > 0 {
						k := strings.ToLower(strings.TrimSpace(fl[:j]))
						v := stripBalancedQuotes(fl[j+1:])
						meta[k] = v
					}
				}
				return meta, strings.Join(lines[i+1:], "\n")
			}
		}
	}
	return meta, norm
}
