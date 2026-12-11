package tools

import (
	"maps"
	"sort"
	"strings"
)

// SetTaskProfiles advertises named subagent profiles on the built-in task tool
// schema. It holds r.mu and clones the parameter maps so concurrent readers of
// Defs() never race on shared map state.
func (r *Registry) SetTaskProfiles(profiles map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	def, ok := r.defs["task"]
	if !ok {
		return
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	var text strings.Builder
	for _, name := range names {
		text.WriteString("\n- " + name + ": " + profiles[name])
	}
	if text.Len() > 0 {
		def.Description += "\nAvailable agent profiles:" + text.String()
	}
	if def.Params != nil {
		if origProps, ok := def.Params["properties"].(map[string]any); ok {
			paramsCopy := make(map[string]any, len(def.Params))
			maps.Copy(paramsCopy, def.Params)
			propsCopy := make(map[string]any, len(origProps)+1)
			maps.Copy(propsCopy, origProps)
			propsCopy["agent"] = map[string]any{
				"type":        "string",
				"enum":        names,
				"description": "Optional custom profile name from .affer/agents/*.md; omit for a dynamic general-purpose subagent",
			}
			paramsCopy["properties"] = propsCopy
			def.Params = paramsCopy
		}
	}
	r.defs["task"] = def
}
