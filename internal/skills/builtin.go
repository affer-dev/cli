package skills

import (
	"embed"
	"io/fs"
	"sort"
	"strings"
)

// builtinFS holds the SKILL.md modules compiled into the affer binary. They are
// always installed, use Source "builtin", and are overridden by a user skill
// (~/.config/affer/skills) or a project skill (<root>/.affer/skills) with the
// same name.
//
//go:embed builtin
var builtinFS embed.FS

// builtinSource marks a skill compiled into the binary.
const builtinSource = "builtin"

// IsBuiltin reports whether sk is compiled into the binary rather than
// discovered on disk. Built-ins are always installed, so callers that report a
// "reloaded N skill(s)" count should exclude them.
func IsBuiltin(sk Skill) bool { return sk.Source == builtinSource }

// Builtin returns the compiled-in skills, sorted by name. The result is a fresh
// slice on every call; callers may mutate it.
func Builtin() []Skill {
	entries, err := fs.ReadDir(builtinFS, "builtin")
	if err != nil {
		return nil
	}
	var out []Skill
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		raw, rerr := builtinFS.ReadFile("builtin/" + id + "/SKILL.md")
		if rerr != nil {
			continue
		}
		out = append(out, parseSkillContent(id, string(raw), "builtin/"+id+"/SKILL.md", builtinSource))
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}
