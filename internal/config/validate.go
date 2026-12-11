package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// ValidationError collects every issue found while loading.
type ValidationError struct {
	Issues []string
}

func (e *ValidationError) Error() string {
	return "invalid configuration:\n  " + strings.Join(e.Issues, "\n  ")
}

func (e *ValidationError) add(file string, n *schema.Node, jsonPath, msg string) {
	line, col := 1, 1
	if n != nil && (n.Line != 0 || n.Col != 0) {
		line, col = n.Line, n.Col
	}
	e.Issues = append(e.Issues, fmt.Sprintf("%s:%d:%d: %s: %s", file, line, col, jsonPath, msg))
}

var envVarRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnvVars replaces ${VAR} references using the supplied lookup.
func expandEnvVars(s string, get func(string) string) string {
	return envVarRe.ReplaceAllStringFunc(s, func(m string) string {
		return get(m[2 : len(m)-1])
	})
}

// validateNode checks a parsed affer.json tree and returns every issue,
// each formatted "file:line:col: jsonpath: message" with the line/col
// of the offending key.
func validateNode(file string, root *schema.Node) []string {
	v := &validator{file: file, root: root, ve: &ValidationError{}}
	if root == nil || root.Kind != schema.KindObject {
		v.ve.add(file, root, "$", "top-level configuration must be an object")
		return v.ve.Issues
	}
	for _, k := range root.Keys {
		if !TopLevelKeys[k] {
			v.ve.add(file, v.keyNode(root, k), "$."+k, fmt.Sprintf("unknown top-level key %q", k))
		}
	}
	v.checkString(root, "model", true)
	v.checkString(root, "smallModel", true)
	v.checkAgents(root)
	v.checkProviders(root)
	v.checkPermissions(root)
	v.checkStrings(root, "contextPaths")
	if mb, ok := root.Props["mapBudget"]; ok {
		if mb.Kind != schema.KindNumber || mb.Num < 0 || math.IsNaN(mb.Num) || math.IsInf(mb.Num, 0) || math.Trunc(mb.Num) != mb.Num || mb.Num > math.MaxInt32 {
			v.ve.add(v.file, v.keyNode(root, "mapBudget"), "$.mapBudget", "must be a non-negative integer")
		}
	}
	v.checkBoolKey(root, "offline")
	v.checkBoolKey(root, "autoCompact")
	v.checkTUI(root)
	v.checkShell(root)
	v.checkBash(root)
	v.checkVerify(root)
	v.checkSandbox(root)
	v.checkMCP(root)
	v.checkLSP(root)
	v.checkHooks(root)
	v.checkData(root)
	v.checkTelemetry(root)
	return v.ve.Issues
}

type validator struct {
	file string
	root *schema.Node
	ve   *ValidationError
}

// keyNode returns a position-only node carrying the key's source
// position, so issues point at the key that introduced the value.
func (v *validator) keyNode(parent *schema.Node, key string) *schema.Node {
	if parent == nil {
		return nil
	}
	if pos, ok := parent.KeyPos[key]; ok {
		return &schema.Node{Line: pos.Line, Col: pos.Col}
	}
	return &schema.Node{Line: parent.Line, Col: parent.Col}
}

// checkModelRef validates a model reference (string "provider/id" or
// object {provider, id}) at parent.key.
func (v *validator) checkModelRef(parent *schema.Node, key, path string) {
	n, ok := parent.Props[key]
	if !ok || n == nil {
		return
	}
	kn := v.keyNode(parent, key)
	switch n.Kind {
	case schema.KindString:
		s := n.Str
		prov, id, hasSlash := strings.Cut(s, "/")
		if !hasSlash || strings.HasSuffix(s, "/") || strings.TrimSpace(prov) == "" || strings.TrimSpace(id) == "" {
			v.ve.add(v.file, kn, path, fmt.Sprintf("model %q must be \"provider/id\"", s))
		}
	case schema.KindObject:
		var provider, id string
		for _, k := range n.Keys {
			switch k {
			case "provider":
				provider = n.Props[k].Str
			case "id":
				id = n.Props[k].Str
			default:
				v.ve.add(v.file, v.keyNode(n, k), path+"."+k,
					"unknown key; model object accepts provider, id")
			}
		}
		if n.Props["provider"] != nil && n.Props["provider"].Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "provider"), path+".provider", "must be a string")
		}
		if n.Props["id"] != nil && n.Props["id"].Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "id"), path+".id", "must be a string")
		}
		if strings.TrimSpace(provider) == "" || strings.TrimSpace(id) == "" {
			v.ve.add(v.file, kn, path, "model object requires both provider and id")
		}
	default:
		v.ve.add(v.file, kn, path, "must be a string \"provider/id\" or object {provider, id}")
	}
}

func (v *validator) checkString(parent *schema.Node, key string, model bool) {
	n, ok := parent.Props[key]
	if !ok {
		return
	}
	path := "$." + key
	if model {
		v.checkModelRef(parent, key, path)
		return
	}
	if n.Kind != schema.KindString {
		v.ve.add(v.file, v.keyNode(parent, key), path, "must be a string")
	}
}

func (v *validator) checkBoolKey(parent *schema.Node, key string) {
	n, ok := parent.Props[key]
	if !ok {
		return
	}
	if n.Kind != schema.KindBool {
		v.ve.add(v.file, v.keyNode(parent, key), "$."+key, "must be a boolean")
	}
}

func (v *validator) checkStrings(parent *schema.Node, key string) {
	n, ok := parent.Props[key]
	if !ok {
		return
	}
	v.checkStringsAt(n, "$."+key, v.keyNode(parent, key))
}

func (v *validator) checkStringsAt(n *schema.Node, path string, kn *schema.Node) {
	if n.Kind != schema.KindArray {
		v.ve.add(v.file, kn, path, "must be an array of strings")
		return
	}
	for i, it := range n.Items {
		if it.Kind != schema.KindString {
			v.ve.add(v.file, it, fmt.Sprintf("%s.%d", path, i), "must be a string")
		}
	}
}

func (v *validator) checkObject(parent *schema.Node, key, path string) *schema.Node {
	n, ok := parent.Props[key]
	if !ok {
		return nil
	}
	if n.Kind != schema.KindObject {
		v.ve.add(v.file, v.keyNode(parent, key), path, "must be an object")
		return nil
	}
	return n
}

func (v *validator) checkPositiveNumber(parent *schema.Node, key, path string) {
	n, ok := parent.Props[key]
	if !ok {
		return
	}
	if n.Kind != schema.KindNumber || n.Num <= 0 {
		v.ve.add(v.file, v.keyNode(parent, key), path, "must be a positive number")
	}
}

func (v *validator) rejectUnknown(obj *schema.Node, path string, allowed ...string) {
	set := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		set[k] = true
	}
	for _, k := range obj.Keys {
		if !set[k] {
			v.ve.add(v.file, v.keyNode(obj, k), path+"."+k, fmt.Sprintf("unknown key %q", k))
		}
	}
}

func (v *validator) checkAgents(root *schema.Node) {
	n := v.checkObject(root, "agents", "$.agents")
	if n == nil {
		return
	}
	for _, name := range n.Keys {
		ap := "$.agents." + name
		a := v.checkObject(n, name, ap)
		if a == nil {
			continue
		}
		v.rejectUnknown(a, ap, "model", "maxTokens", "reasoningEffort")
		v.checkModelRef(a, "model", ap+".model")
		v.checkPositiveNumber(a, "maxTokens", ap+".maxTokens")
		if e, ok := a.Props["reasoningEffort"]; ok {
			if e.Kind != schema.KindString {
				v.ve.add(v.file, v.keyNode(a, "reasoningEffort"), ap+".reasoningEffort", "must be a string")
			} else if !isValidReasoningEffort(e.Str) {
				v.ve.add(v.file, v.keyNode(a, "reasoningEffort"), ap+".reasoningEffort",
					fmt.Sprintf("reasoningEffort %q must be one of minimal, low, medium, high, xhigh, max, ultra", e.Str))
			}
		}
	}
}

func isValidReasoningEffort(s string) bool {
	switch s {
	case "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return true
	}
	return false
}

func (v *validator) checkProviders(root *schema.Node) {
	n := v.checkObject(root, "providers", "$.providers")
	if n == nil {
		return
	}
	for _, name := range n.Keys {
		pp := "$.providers." + name
		p := v.checkObject(n, name, pp)
		if p == nil {
			continue
		}
		v.rejectUnknown(p, pp, "type", "baseURL", "apiKey", "disabled", "supportsImages", "models", "headers")
		if t, ok := p.Props["type"]; ok {
			if t.Kind != schema.KindString {
				v.ve.add(v.file, v.keyNode(p, "type"), pp+".type", "must be a string")
			} else if !isProviderType(t.Str) {
				v.ve.add(v.file, v.keyNode(p, "type"), pp+".type",
					fmt.Sprintf("provider type %q must be one of anthropic, openai-compatible, openai-responses, gemini", t.Str))
			}
		}
		for _, k := range []string{"baseURL", "apiKey"} {
			if s, ok := p.Props[k]; ok && s.Kind != schema.KindString {
				v.ve.add(v.file, v.keyNode(p, k), pp+"."+k, "must be a string")
			}
		}
		if d, ok := p.Props["disabled"]; ok && d.Kind != schema.KindBool {
			v.ve.add(v.file, v.keyNode(p, "disabled"), pp+".disabled", "must be a boolean")
		}
		if si, ok := p.Props["supportsImages"]; ok && si.Kind != schema.KindBool {
			v.ve.add(v.file, v.keyNode(p, "supportsImages"), pp+".supportsImages", "must be a boolean")
		}
		if m, ok := p.Props["models"]; ok {
			v.checkStringsAt(m, pp+".models", v.keyNode(p, "models"))
		}
		if h := v.checkObject(p, "headers", pp+".headers"); h != nil {
			for _, hk := range h.Keys {
				if s := h.Props[hk]; s.Kind != schema.KindString {
					v.ve.add(v.file, v.keyNode(h, hk), pp+".headers."+hk, "must be a string")
				}
			}
		}
	}
}

func isProviderType(s string) bool {
	for _, t := range ValidProviderTypes {
		if string(t) == s {
			return true
		}
	}
	return false
}

func (v *validator) checkPermissions(root *schema.Node) {
	n := v.checkObject(root, "permissions", "$.permissions")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.permissions", "modes", "bashAllow", "additionalDirectories", "defaultMode", "rules")
	if m := v.checkObject(n, "modes", "$.permissions.modes"); m != nil {
		for _, mk := range m.Keys {
			if s := m.Props[mk]; s.Kind != schema.KindString {
				v.ve.add(v.file, v.keyNode(m, mk), "$.permissions.modes."+mk, "must be a string")
			} else if s.Str != "allow" && s.Str != "ask" && s.Str != "deny" {
				v.ve.add(v.file, v.keyNode(m, mk), "$.permissions.modes."+mk,
					fmt.Sprintf("permission mode %q must be one of allow, ask, deny", s.Str))
			}
		}
	}
	if b, ok := n.Props["bashAllow"]; ok {
		v.checkStringsAt(b, "$.permissions.bashAllow", v.keyNode(n, "bashAllow"))
	}
	if ad, ok := n.Props["additionalDirectories"]; ok {
		v.checkStringsAt(ad, "$.permissions.additionalDirectories", v.keyNode(n, "additionalDirectories"))
	}
	if dm, ok := n.Props["defaultMode"]; ok {
		if dm.Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "defaultMode"), "$.permissions.defaultMode", "must be a string")
		} else if !isValidDefaultMode(dm.Str) {
			v.ve.add(v.file, v.keyNode(n, "defaultMode"), "$.permissions.defaultMode",
				fmt.Sprintf("defaultMode %q must be one of default, plan, acceptEdits, accept-edits, bypassPermissions, bypass-permissions", dm.Str))
		}
	}
	r := v.checkObject(n, "rules", "$.permissions.rules")
	if r == nil {
		return
	}
	for _, rk := range r.Keys {
		switch rk {
		case "allow", "ask", "deny":
			v.checkStringsAt(r.Props[rk], "$.permissions.rules."+rk, v.keyNode(r, rk))
		default:
			v.ve.add(v.file, v.keyNode(r, rk), "$.permissions.rules."+rk, fmt.Sprintf("unknown key %q", rk))
		}
	}
}

func isValidDefaultMode(s string) bool {
	switch s {
	case "default", "plan", "acceptEdits", "accept-edits", "bypassPermissions", "bypass-permissions":
		return true
	}
	return false
}

func (v *validator) checkTUI(root *schema.Node) {
	n := v.checkObject(root, "tui", "$.tui")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.tui", "theme", "animations")
	if an, ok := n.Props["animations"]; ok && an.Kind != schema.KindBool {
		v.ve.add(v.file, v.keyNode(n, "animations"), "$.tui.animations", "must be a boolean")
	}
	if th, ok := n.Props["theme"]; ok {
		if th.Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "theme"), "$.tui.theme", "must be a string")
		} else if !isValidTheme(th.Str) {
			v.ve.add(v.file, v.keyNode(n, "theme"), "$.tui.theme",
				fmt.Sprintf("theme %q must be one of affer, catppuccin, gruvbox, tokyonight", th.Str))
		}
	}
}

func isValidTheme(s string) bool {
	for _, t := range ValidThemes {
		if t == s {
			return true
		}
	}
	return false
}

func (v *validator) checkShell(root *schema.Node) {
	n := v.checkObject(root, "shell", "$.shell")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.shell", "path", "args")
	if p, ok := n.Props["path"]; ok && p.Kind != schema.KindString {
		v.ve.add(v.file, v.keyNode(n, "path"), "$.shell.path", "must be a string")
	}
	if a, ok := n.Props["args"]; ok {
		v.checkStringsAt(a, "$.shell.args", v.keyNode(n, "args"))
	}
}

func (v *validator) checkBash(root *schema.Node) {
	n := v.checkObject(root, "bash", "$.bash")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.bash", "banned", "safeRead", "defaultTimeoutMs", "maxTimeoutMs")
	for _, k := range []string{"banned", "safeRead"} {
		if a, ok := n.Props[k]; ok {
			v.checkStringsAt(a, "$.bash."+k, v.keyNode(n, k))
		}
	}
	v.checkPositiveNumber(n, "defaultTimeoutMs", "$.bash.defaultTimeoutMs")
	v.checkPositiveNumber(n, "maxTimeoutMs", "$.bash.maxTimeoutMs")
}

func (v *validator) checkVerify(root *schema.Node) {
	n := v.checkObject(root, "verify", "$.verify")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.verify", "command", "timeoutMs")
	if c, ok := n.Props["command"]; ok && c.Kind != schema.KindString {
		v.ve.add(v.file, v.keyNode(n, "command"), "$.verify.command", "must be a string")
	}
	if t, ok := n.Props["timeoutMs"]; ok {
		if t.Kind != schema.KindNumber || t.Num <= 0 || t.Num != float64(int(t.Num)) {
			v.ve.add(v.file, v.keyNode(n, "timeoutMs"), "$.verify.timeoutMs", "must be a positive integer")
		} else if int(t.Num) > MaxVerifyTimeoutMs {
			v.ve.add(v.file, v.keyNode(n, "timeoutMs"), "$.verify.timeoutMs", fmt.Sprintf("must be <= %d", MaxVerifyTimeoutMs))
		}
	}
}

func (v *validator) checkSandbox(root *schema.Node) {
	n := v.checkObject(root, "sandbox", "$.sandbox")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.sandbox", "mode", "allowNetwork", "extraWritable")
	if m, ok := n.Props["mode"]; ok {
		if m.Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "mode"), "$.sandbox.mode", "must be a string")
		} else {
			mode := strings.ToLower(strings.TrimSpace(m.Str))
			valid := false
			for _, allowed := range ValidSandboxModes {
				if mode == allowed {
					valid = true
					break
				}
			}
			if !valid {
				v.ve.add(v.file, v.keyNode(n, "mode"), "$.sandbox.mode",
					fmt.Sprintf("mode %q must be one of read-only, workspace-write, danger-full-access", m.Str))
			}
		}
	}
	if a, ok := n.Props["allowNetwork"]; ok && a.Kind != schema.KindBool {
		v.ve.add(v.file, v.keyNode(n, "allowNetwork"), "$.sandbox.allowNetwork", "must be a boolean")
	}
	if ew, ok := n.Props["extraWritable"]; ok {
		v.checkStringsAt(ew, "$.sandbox.extraWritable", v.keyNode(n, "extraWritable"))
	}
}

func (v *validator) checkMCP(root *schema.Node) {
	n := v.checkObject(root, "mcpServers", "$.mcpServers")
	if n == nil {
		return
	}
	for _, name := range n.Keys {
		s := v.checkObject(n, name, "$.mcpServers."+name)
		if s == nil {
			continue
		}
		for _, k := range []string{"command", "url"} {
			if c, ok := s.Props[k]; ok && c.Kind != schema.KindString {
				v.ve.add(v.file, v.keyNode(s, k), "$.mcpServers."+name+"."+k, "must be a string")
			}
		}
		if a, ok := s.Props["args"]; ok {
			v.checkStringsAt(a, "$.mcpServers."+name+".args", v.keyNode(s, "args"))
		}
		if e := v.checkObject(s, "env", "$.mcpServers."+name+".env"); e != nil {
			for _, ek := range e.Keys {
				if v2 := e.Props[ek]; v2.Kind != schema.KindString {
					v.ve.add(v.file, v.keyNode(e, ek), "$.mcpServers."+name+".env."+ek, "must be a string")
				}
			}
		}
	}
}

func (v *validator) checkLSP(root *schema.Node) {
	n := v.checkObject(root, "lsp", "$.lsp")
	if n == nil {
		return
	}
	for _, name := range n.Keys {
		if s := n.Props[name]; s.Kind != schema.KindObject {
			v.ve.add(v.file, v.keyNode(n, name), "$.lsp."+name, "must be an object")
		}
	}
}

func (v *validator) checkHooks(root *schema.Node) {
	v.checkObject(root, "hooks", "$.hooks")
}

func (v *validator) checkData(root *schema.Node) {
	n := v.checkObject(root, "data", "$.data")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.data", "directory")
	if d, ok := n.Props["directory"]; ok && d.Kind != schema.KindString {
		v.ve.add(v.file, v.keyNode(n, "directory"), "$.data.directory", "must be a string")
	}
}

func (v *validator) checkTelemetry(root *schema.Node) {
	n := v.checkObject(root, "telemetry", "$.telemetry")
	if n == nil {
		return
	}
	v.rejectUnknown(n, "$.telemetry", "enabled", "mode", "endpoint")
	if e, ok := n.Props["enabled"]; ok && e.Kind != schema.KindBool {
		v.ve.add(v.file, v.keyNode(n, "enabled"), "$.telemetry.enabled", "must be a boolean")
	}
	if m, ok := n.Props["mode"]; ok {
		if m.Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "mode"), "$.telemetry.mode", "must be a string")
		} else {
			mode := strings.ToLower(strings.TrimSpace(m.Str))
			valid := false
			for _, allowed := range ValidTelemetryModes {
				if mode == allowed {
					valid = true
					break
				}
			}
			if !valid {
				v.ve.add(v.file, v.keyNode(n, "mode"), "$.telemetry.mode",
					fmt.Sprintf("mode %q must be one of off, local, remote", m.Str))
			}
		}
	}
	if ep, ok := n.Props["endpoint"]; ok {
		if ep.Kind != schema.KindString {
			v.ve.add(v.file, v.keyNode(n, "endpoint"), "$.telemetry.endpoint", "must be a string")
		} else if trimmed := strings.TrimSpace(ep.Str); trimmed != "" {
			u, err := url.Parse(trimmed)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				v.ve.add(v.file, v.keyNode(n, "endpoint"), "$.telemetry.endpoint", "must be a valid http:// or https:// URL")
			}
		}
	}
}

// decodeConfig converts a validated tree into a Config.
func decodeConfig(root *schema.Node) *Config {
	cfg := &Config{}
	if root == nil {
		return cfg
	}
	for _, k := range root.Keys {
		n := root.Props[k]
		if n == nil {
			continue
		}
		switch k {
		case "$schema":
			cfg.Schema = n.Str
		case "model":
			cfg.Model = decodeModelRef(n)
		case "smallModel":
			cfg.SmallModel = decodeModelRef(n)
		case "agents":
			cfg.Agents = map[string]AgentConfig{}
			for _, name := range n.Keys {
				a := n.Props[name]
				ac := AgentConfig{}
				for _, ak := range a.Keys {
					switch ak {
					case "model":
						ac.Model = decodeModelRef(a.Props[ak])
					case "maxTokens":
						if a.Props[ak].Kind == schema.KindNumber {
							ac.MaxTokens = int(a.Props[ak].Num)
						}
					case "reasoningEffort":
						ac.ReasoningEffort = a.Props[ak].Str
					}
				}
				cfg.Agents[name] = ac
			}
		case "providers":
			cfg.Providers = map[string]*ProviderConfig{}
			for _, name := range n.Keys {
				cfg.Providers[name] = decodeProvider(n.Props[name])
			}
		case "permissions":
			cfg.Permissions = decodePermissions(n)
		case "contextPaths":
			cfg.ContextPaths = nodeStrings(n)
		case "mapBudget":
			if n.Kind == schema.KindNumber {
				cfg.MapBudget = int(n.Num)
			}
		case "offline":
			cfg.Offline = n.Bool
		case "autoCompact":
			cfg.AutoCompact = n.Bool
		case "tui":
			cfg.TUI.Theme = nodeString(n, "theme")
			if an, ok := n.Props["animations"]; ok && an.Kind == schema.KindBool {
				b := an.Bool
				cfg.TUI.Animations = &b
			}
		case "shell":
			cfg.Shell.Path = nodeString(n, "path")
			cfg.Shell.Args = nodeStrings(n.Props["args"])
		case "bash":
			cfg.Bash.Banned = nodeStrings(n.Props["banned"])
			cfg.Bash.SafeRead = nodeStrings(n.Props["safeRead"])
			if t := n.Props["defaultTimeoutMs"]; t != nil && t.Kind == schema.KindNumber {
				cfg.Bash.DefaultTimeoutMs = int(t.Num)
			}
			if t := n.Props["maxTimeoutMs"]; t != nil && t.Kind == schema.KindNumber {
				cfg.Bash.MaxTimeoutMs = int(t.Num)
			}
		case "verify":
			cfg.Verify.Command = strings.TrimSpace(nodeString(n, "command"))
			if t := n.Props["timeoutMs"]; t != nil && t.Kind == schema.KindNumber {
				cfg.Verify.TimeoutMs = int(t.Num)
			}
		case "sandbox":
			cfg.Sandbox.Mode = strings.ToLower(strings.TrimSpace(nodeString(n, "mode")))
			if a := n.Props["allowNetwork"]; a != nil && a.Kind == schema.KindBool {
				cfg.Sandbox.AllowNetwork = a.Bool
			}
			cfg.Sandbox.ExtraWritable = nodeStrings(n.Props["extraWritable"])
		case "mcpServers":
			cfg.MCPServers = map[string]*MCPServerConfig{}
			for _, name := range n.Keys {
				cfg.MCPServers[name] = decodeMCPServer(n.Props[name])
			}
		case "lsp":
			cfg.LSP = map[string]*LSPServerConfig{}
			for _, name := range n.Keys {
				if entry := n.Props[name]; entry != nil && entry.Kind == schema.KindObject {
					cfg.LSP[name] = decodeLSPServer(entry)
				}
			}
		case "hooks":
			if m, ok := n.ToValue().(map[string]any); ok {
				cfg.Hooks = m
			}
		case "data":
			cfg.Data.Directory = nodeString(n, "directory")
		case "telemetry":
			if e := n.Props["enabled"]; e != nil && e.Kind == schema.KindBool {
				cfg.Telemetry.Enabled = e.Bool
			}
			cfg.Telemetry.Mode = strings.ToLower(strings.TrimSpace(nodeString(n, "mode")))
			cfg.Telemetry.Endpoint = strings.TrimSpace(nodeString(n, "endpoint"))
		}
	}
	return cfg
}

func decodeModelRef(n *schema.Node) ModelRef {
	if n == nil {
		return ModelRef{}
	}
	if n.Kind == schema.KindString {
		return ParseModelRef(n.Str)
	}
	if n.Kind == schema.KindObject {
		return ModelRef{Provider: nodeString(n, "provider"), ID: nodeString(n, "id")}
	}
	return ModelRef{}
}

func decodeProvider(n *schema.Node) *ProviderConfig {
	p := &ProviderConfig{}
	if n == nil {
		return p
	}
	for _, k := range n.Keys {
		c := n.Props[k]
		switch k {
		case "type":
			p.Type = ProviderType(c.Str)
		case "baseURL":
			p.BaseURL = c.Str
		case "apiKey":
			p.APIKey = c.Str
		case "disabled":
			p.Disabled = c.Bool
		case "supportsImages":
			b := c.Bool
			p.SupportsImages = &b
		case "models":
			p.Models = nodeStrings(c)
		case "headers":
			p.Headers = map[string]string{}
			for _, hk := range c.Keys {
				p.Headers[hk] = c.Props[hk].Str
			}
		}
	}
	return p
}

func decodePermissions(n *schema.Node) PermissionsConfig {
	var pc PermissionsConfig
	for _, k := range n.Keys {
		c := n.Props[k]
		switch k {
		case "modes":
			pc.Modes = map[string]string{}
			for _, mk := range c.Keys {
				pc.Modes[mk] = c.Props[mk].Str
			}
		case "bashAllow":
			pc.BashAllow = nodeStrings(c)
		case "additionalDirectories":
			pc.AdditionalDirectories = nodeStrings(c)
		case "defaultMode":
			pc.DefaultMode = c.Str
		case "rules":
			for _, rk := range c.Keys {
				switch rk {
				case "allow":
					pc.Rules.Allow = nodeStrings(c.Props[rk])
				case "ask":
					pc.Rules.Ask = nodeStrings(c.Props[rk])
				case "deny":
					pc.Rules.Deny = nodeStrings(c.Props[rk])
				}
			}
		}
	}
	return pc
}

func decodeLSPServer(n *schema.Node) *LSPServerConfig {
	s := &LSPServerConfig{}
	for _, k := range n.Keys {
		c := n.Props[k]
		switch k {
		case "command":
			s.Command = c.Str
		case "args":
			s.Args = nodeStrings(c)
		case "env":
			s.Env = map[string]string{}
			for _, ek := range c.Keys {
				s.Env[ek] = c.Props[ek].Str
			}
		}
	}
	return s
}

func decodeMCPServer(n *schema.Node) *MCPServerConfig {
	s := &MCPServerConfig{}
	for _, k := range n.Keys {
		c := n.Props[k]
		switch k {
		case "command":
			s.Command = c.Str
		case "args":
			s.Args = nodeStrings(c)
		case "url":
			s.URL = c.Str
		case "env":
			s.Env = map[string]string{}
			for _, ek := range c.Keys {
				s.Env[ek] = c.Props[ek].Str
			}
		case "transport":
			s.Transport = c.Str
		case "headers":
			s.Headers = map[string]string{}
			for _, hk := range c.Keys {
				s.Headers[hk] = c.Props[hk].Str
			}
		case "disabled":
			s.Disabled = c.Bool
		default:
			if s.Extra == nil {
				s.Extra = map[string]any{}
			}
			s.Extra[k] = c.ToValue()
		}
	}
	return s
}

func nodeString(n *schema.Node, key string) string {
	if n == nil {
		return ""
	}
	if c, ok := n.Props[key]; ok && c.Kind == schema.KindString {
		return c.Str
	}
	return ""
}

func nodeStrings(n *schema.Node) []string {
	if n == nil || n.Kind != schema.KindArray {
		return nil
	}
	out := make([]string, 0, len(n.Items))
	for _, it := range n.Items {
		if it.Kind == schema.KindString {
			out = append(out, it.Str)
		}
	}
	return out
}

// expandHeaders expands ${VAR} references in all provider headers.
func expandHeaders(cfg *Config) {
	for _, p := range cfg.Providers {
		if p == nil || len(p.Headers) == 0 {
			continue
		}
		expandedMap := make(map[string]string, len(p.Headers))
		for k, v := range p.Headers {
			expandedMap[k] = expandEnvVars(v, os.Getenv)
		}
		p.Headers = expandedMap
	}
}

// mergeValue deep-merges b over a (maps merge recursively, everything
// else: later wins).
func mergeValue(a, b any) any {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		out := make(map[string]any, len(am)+len(bm))
		for k, v := range am {
			out[k] = v
		}
		for k, v := range bm {
			if prev, exists := out[k]; exists {
				out[k] = mergeValue(prev, v)
			} else {
				out[k] = v
			}
		}
		return out
	}
	return b
}

// nodeToMap converts a tree to plain values (or nil).
func nodeToMap(n *schema.Node) map[string]any {
	if n == nil || n.Kind != schema.KindObject {
		return nil
	}
	v, _ := n.ToValue().(map[string]any)
	return v
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
