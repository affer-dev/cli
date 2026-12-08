package tools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/affer-dev/affer/internal/skills"
)

// registerSkill exposes installed SKILL.md modules to the model so it can load
// the guidance for an area of work (frontend design, review, data, ...) instead
// of improvising it.
func registerSkill(r *Registry) {
	r.add(Def{
		Name: "skill",
		Description: "List installed skills, or load one by name. A skill is an instruction module compiled into affer or installed under " +
			".affer/skills or ~/.config/affer/skills. Load the matching skill before starting work it covers — " +
			"frontend-design-skill when building or reshaping a frontend, for example — and apply its guidance within the user's task. " +
			"User instructions take precedence. Call with no name to list available skills and their descriptions.",
		Params: objSchema(map[string]any{
			"name": strP("Skill name or id to load (e.g. \"frontend-design-skill\"); omit to list available skills"),
		}),
	}, func(ctx *Context, args map[string]any) Result {
		if ctx.Skills == nil {
			return Result{IsErr: true, Output: "skills are not available in this session"}
		}
		list := ctx.Skills()
		available := make([]skills.Skill, 0, len(list))
		seen := make(map[string]bool, len(list))
		for _, sk := range list {
			// Resolve precedence before filtering: an explicit-only project
			// override must also hide the lower-priority built-in.
			effective, ok := skills.Find(list, sk.Name)
			key := strings.ToLower(effective.Name)
			if ok && !effective.DisableModelInvocation && !seen[key] {
				available = append(available, effective)
				seen[key] = true
			}
		}
		name := strings.TrimSpace(argStr(args, "name"))
		if name == "" {
			if len(available) == 0 {
				return Result{Output: "(no skills available for model invocation)"}
			}
			var b strings.Builder
			fmt.Fprintf(&b, "skills (%d):\n", len(available))
			for _, sk := range available {
				desc := sk.Description
				if desc == "" {
					desc = "no description"
				}
				fmt.Fprintf(&b, "- %s [%s]: %s\n", sk.Name, sk.Source, desc)
			}
			return Result{Output: strings.TrimSuffix(b.String(), "\n")}
		}
		sk, ok := skills.Find(list, name)
		if !ok {
			names := make([]string, 0, len(available))
			for _, s := range available {
				names = append(names, s.Name)
			}
			sort.Strings(names)
			return Result{IsErr: true, Output: fmt.Sprintf("unknown skill %q (installed: %s)", name, strings.Join(names, ", "))}
		}
		if sk.DisableModelInvocation {
			return Result{IsErr: true, Output: fmt.Sprintf("skill %q requires explicit user invocation through /skills", sk.Name)}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "[Skill: %s | source: %s", sk.Name, sk.Source)
		if sk.Path != "" {
			fmt.Fprintf(&b, " | %s", sk.Path)
		}
		b.WriteString("]\n\n")
		b.WriteString(sk.Body)
		return Result{Output: b.String()}
	})
}
