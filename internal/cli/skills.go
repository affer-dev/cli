package cli

import (
	"path/filepath"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/skills"
)

// loadSkills resolves the installed SKILL.md modules for a project root:
// compiled-in defaults, then user skills (~/.config/affer/skills), then project
// skills (<root>/.affer/skills), with the strongest source winning per name.
func loadSkills(root string) []skills.Skill {
	return skills.Load(filepath.Join(paths.GlobalConfigDir(), "skills"), filepath.Join(root, ".affer", "skills"))
}
