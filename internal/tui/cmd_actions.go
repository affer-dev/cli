package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/checkpoint"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

// DoctorCheck represents one diagnostic row for /doctor.
type DoctorCheck struct {
	Name   string
	Status string // "PASS" | "WARN" | "FAIL"
	Detail string
}

// RunDoctor executes real runtime, config, database, provider, MCP, LSP, and
// workspace diagnostics (mirroring `affer doctor`).
func (a *App) RunDoctor() []DoctorCheck {
	a.InvalidateAuthCache()
	var checks []DoctorCheck
	emit := func(name, status, detail string) {
		checks = append(checks, DoctorCheck{Name: name, Status: status, Detail: detail})
	}

	if a.Cfg != nil {
		emit("config", "PASS", "loaded and validated")
	} else {
		emit("config", "FAIL", "no configuration loaded")
	}

	// Database health.
	if a.Store != nil {
		if a.isSessionDeferred() {
			if err := a.Store.DB().Ping(); err != nil {
				emit("database", "WARN", err.Error())
			} else {
				emit("database", "PASS", paths.DefaultDBPath(a.dataDir))
			}
		} else if _, err := a.Store.GetSession(a.sessionID); err != nil {
			emit("database", "WARN", err.Error())
		} else {
			emit("database", "PASS", paths.DefaultDBPath(a.dataDir))
		}
	} else {
		emit("database", "FAIL", "store not initialized")
	}

	// Active model & provider auth.
	activeRef := strings.TrimSpace(a.ModelRef())
	prov, modelID := ai.ParseModelRef(activeRef)
	if activeRef == "" {
		emit("active-model", "FAIL", "no model connected — run /connect")
	} else if prov == "" || modelID == "" {
		emit("active-model", "FAIL", "invalid model ref: "+activeRef)
	} else if a.HasProviderAuth(prov) {
		emit("active-model", "PASS", activeRef+" (key ready)")
	} else {
		emit("active-model", "FAIL", activeRef+" (missing API key — run /connect)")
	}

	// Connected providers count.
	provs := a.ProviderList()
	connected := 0
	for _, p := range provs {
		if p.Connected {
			connected++
		}
	}
	if connected > 0 {
		emit("providers", "PASS", fmt.Sprintf("%d connected", connected))
	} else {
		emit("providers", "WARN", "no providers connected — run /connect")
	}

	// MCP servers.
	if len(a.mcpNames) == 0 {
		emit("mcp", "PASS", "none configured")
	} else if a.mcpClient != nil {
		emit("mcp", "PASS", fmt.Sprintf("%d configured (%d tools)", len(a.mcpNames), len(a.mcpClient.Tools())))
	} else {
		emit("mcp", "WARN", fmt.Sprintf("%d configured (not connected)", len(a.mcpNames)))
	}

	// LSP servers on PATH.
	if a.Cfg != nil && len(a.Cfg.LSP) > 0 {
		names := a.LSPServerNames()
		for _, name := range names {
			cmdStr := ""
			if sc := a.Cfg.LSP[name]; sc != nil {
				cmdStr = sc.Command
			}
			if cmdStr == "" {
				emit("lsp."+name, "WARN", "no command configured")
				continue
			}
			if _, err := exec.LookPath(cmdStr); err != nil {
				emit("lsp."+name, "FAIL", fmt.Sprintf("%q not found on PATH", cmdStr))
			} else {
				emit("lsp."+name, "PASS", cmdStr)
			}
		}
	}

	// Project root marker.
	hasMarker := false
	for _, mk := range []string{".git", ".affer", "package.json", "go.mod", "Cargo.toml", "pyproject.toml"} {
		if _, err := os.Stat(filepath.Join(a.Root, mk)); err == nil {
			hasMarker = true
			break
		}
	}
	if hasMarker {
		emit("project-root", "PASS", a.Root)
	} else {
		emit("project-root", "WARN", "no project marker; using "+a.Root)
	}

	// Git binary.
	if gitPath, err := exec.LookPath("git"); err == nil {
		emit("git", "PASS", gitPath)
	} else {
		emit("git", "WARN", "git not found on PATH")
	}

	// Data directory writable.
	_ = os.MkdirAll(a.dataDir, 0o755)
	probe := filepath.Join(a.dataDir, ".doctor-write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		emit("data-dir", "FAIL", err.Error())
	} else {
		_ = os.Remove(probe)
		emit("data-dir", "PASS", a.dataDir)
	}

	emit("runtime", "PASS", runtime.Version()+" "+runtime.GOOS+"/"+runtime.GOARCH)
	return checks
}

// DoctorSummary returns a plain-text summary of RunDoctor for non-modal controllers.
func (a *App) DoctorSummary() string {
	checks := a.RunDoctor()
	var b strings.Builder
	b.WriteString("Doctor diagnostics:\n")
	for _, c := range checks {
		fmt.Fprintf(&b, "  %-4s %-14s %s\n", c.Status, c.Name, c.Detail)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// InitProjectFile scaffolds a tailored AFFER.md in the project root by
// inspecting project manifests and top-level layout.
// Forced regeneration backs up existing guidance first.
func (a *App) InitProjectFile(force bool) (string, error) {
	target := filepath.Join(a.Root, "AFFER.md")
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("refusing to replace a symlink at %s", target)
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if !force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Sprintf("AFFER.md already exists at %s (run `/init --force` to regenerate)", target), nil
		}
	}

	// Detect project stack & common commands.
	var stack []string
	var cmds []string
	if _, err := os.Stat(filepath.Join(a.Root, "go.mod")); err == nil {
		stack = append(stack, "Go")
		cmds = append(cmds, "- Build: `go build ./...`", "- Test: `go test ./...`")
	}
	if _, err := os.Stat(filepath.Join(a.Root, "package.json")); err == nil {
		stack = append(stack, "Node.js / TypeScript")
		cmds = append(cmds, "- Install: `npm install`", "- Test: `npm test`")
	}
	if _, err := os.Stat(filepath.Join(a.Root, "pyproject.toml")); err == nil {
		stack = append(stack, "Python")
		cmds = append(cmds, "- Test: `pytest`")
	} else if _, err := os.Stat(filepath.Join(a.Root, "requirements.txt")); err == nil {
		stack = append(stack, "Python")
		cmds = append(cmds, "- Test: `pytest`")
	}
	if _, err := os.Stat(filepath.Join(a.Root, "Cargo.toml")); err == nil {
		stack = append(stack, "Rust")
		cmds = append(cmds, "- Build: `cargo build`", "- Test: `cargo test`")
	}
	if len(stack) == 0 {
		stack = append(stack, "General")
	}

	// List top-level directories for quick orientation.
	var dirs []string
	if entries, err := os.ReadDir(a.Root); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "dist" || name == "target" {
				continue
			}
			dirs = append(dirs, name+"/")
		}
		sort.Strings(dirs)
	}

	projName := filepath.Base(a.Root)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — Affer Project Instructions\n\n", projName)
	fmt.Fprintf(&b, "## Overview\n- Detected stack: %s\n", strings.Join(stack, ", "))
	if len(dirs) > 0 {
		fmt.Fprintf(&b, "- Key directories: `%s`\n", strings.Join(dirs, "`, `"))
	}
	b.WriteString("\n## Common Commands\n")
	if len(cmds) > 0 {
		for _, c := range cmds {
			b.WriteString(c + "\n")
		}
	} else {
		b.WriteString("- Add your build, lint, and test commands here.\n")
	}
	b.WriteString("\n## Guidelines\n")
	b.WriteString("- Keep changes minimal, well-tested, and consistent with existing code style.\n")
	b.WriteString("- Run tests after modifying logic and verify edge cases.\n")

	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	var backup string
	if force {
		var err error
		backup, err = backupProjectInstructions(target)
		if err != nil {
			return "", fmt.Errorf("back up %s before regenerating: %w", target, err)
		}
		if backup != "" {
			flags = os.O_WRONLY | os.O_TRUNC
		}
	}
	f, err := os.OpenFile(target, flags, 0o644)
	if err != nil {
		return "", err
	}
	_, writeErr := f.WriteString(b.String())
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	msg := fmt.Sprintf("created %s (stack: %s)", target, strings.Join(stack, ", "))
	if backup != "" {
		msg += fmt.Sprintf("; backed up existing instructions to %s", backup)
	}
	return msg, nil
}

// backupProjectInstructions saves existing guidance without replacing any backup.
func backupProjectInstructions(target string) (string, error) {
	data, err := readBoundedTUIFile(target, maxTUIFileReadBytes)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for n := 0; ; n++ {
		backup := target + ".bak"
		if n > 0 {
			backup = fmt.Sprintf("%s.bak.%d", target, n)
		}
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			// Windows can report an existing directory as a different error.
			if _, statErr := os.Lstat(backup); statErr == nil {
				continue
			}
			return "", err
		}
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(backup)
			return "", err
		}
		return backup, nil
	}
}

// RewindPoint represents a restorable turn or file checkpoint for /rewind.
type RewindPoint struct {
	Kind         string // "turn" | "snapshot"
	ID           string // messageID or checkpointID
	Label        string
	Badge        string
	TimeCreated  int64
	HasSnapshots bool
}

// ListRewindPoints returns restorable user turns and file checkpoints for the
// active session, newest first.
func (a *App) ListRewindPoints() []RewindPoint {
	if a.Store == nil {
		return nil
	}
	snaps, _ := a.Store.AllSessionSnapshots(a.sessionID)
	hasSnaps := len(snaps) > 0
	var out []RewindPoint

	if msgs, err := a.Store.History(a.sessionID, false); err == nil {
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			if m.Role != schema.RoleUser {
				continue
			}
			var preview string
			for _, pt := range m.Parts {
				if pt.Type == schema.PartText && strings.TrimSpace(pt.Text) != "" {
					preview = previewLine(pt.Text, 48)
					break
				}
			}
			if preview == "" {
				preview = "(empty turn)"
			}
			ts := ""
			if m.TimeCreated > 0 {
				ts = time.UnixMilli(m.TimeCreated).Local().Format("15:04")
			}
			out = append(out, RewindPoint{
				Kind:         "turn",
				ID:           m.ID,
				Label:        preview,
				Badge:        ts,
				TimeCreated:  m.TimeCreated,
				HasSnapshots: hasSnaps,
			})
		}
	}

	for i := len(snaps) - 1; i >= 0; i-- {
		sn := snaps[i]
		ts := ""
		if sn.TimeCreated > 0 {
			ts = time.UnixMilli(sn.TimeCreated).Local().Format("15:04")
		}
		badge := sn.Version
		if ts != "" {
			badge += " · " + ts
		}
		out = append(out, RewindPoint{
			Kind:         "snapshot",
			ID:           sn.ID,
			Label:        sn.Path,
			Badge:        badge,
			TimeCreated:  sn.TimeCreated,
			HasSnapshots: true,
		})
	}
	return out
}

// RewindTo rolls back conversation and/or workspace files to the selected
// turn or file checkpoint and refreshes the live conversation view.
func (a *App) RewindTo(kind, id string, mode checkpoint.RewindMode) error {
	if a.IsRunning() {
		return fmt.Errorf("cannot rewind while a response is running")
	}
	if a.Store == nil {
		return fmt.Errorf("store not initialized")
	}
	var err error
	if kind == "snapshot" {
		if mode == checkpoint.RewindBoth {
			// File snapshots have no associated message ID, so RewindBoth rewinds code only.
			err = checkpoint.Rewind(a.Store, a.Root, checkpoint.RewindCode, id, a.sessionID, "")
		} else {
			err = checkpoint.Rewind(a.Store, a.Root, mode, id, a.sessionID, "")
		}
	} else {
		err = checkpoint.Rewind(a.Store, a.Root, mode, "", a.sessionID, id)
	}
	if err != nil {
		return err
	}
	return a.ResumeSession(a.sessionID)
}

// VimMode reports whether Vim composer bindings are enabled.
func (a *App) VimMode() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.vimMode
}

// ToggleVimMode toggles Vim modal editing in the composer.
func (a *App) ToggleVimMode() bool {
	a.mu.Lock()
	a.vimMode = !a.vimMode
	v := a.vimMode
	a.mu.Unlock()
	return v
}

// InspectorItems builds structured, searchable picker items for inspection
// slash commands (/status, /tools, /mcp, /hooks, /lsp, /agent, /config,
// /memory, /context, /todos) so they render in the unified affer modal card.
func (a *App) InspectorItems(kind string) (title string, items []pickerItem) {
	switch kind {
	case "status":
		cost, in, out, cache := a.CostAndTokens()
		title = "Session Status"
		items = []pickerItem{
			{IsHeader: true, Header: "Session"},
			{Label: "Session ID", Badge: a.SessionID(), Prefix: "  "},
			{Label: "Title", Badge: nonEmptyOr(a.SessionTitle(), "(untitled)"), Prefix: "  "},
			{Label: "Project", Badge: a.Root, Prefix: "  "},
			{IsHeader: true, Header: "Configuration"},
			{Label: "Model", Badge: a.ModelRef(), Prefix: "● ", PrefixOK: true},
			{Label: "Permission Mode", Badge: ModeLabel(a.PermMode()), Prefix: "  "},
			{Label: "Theme", Badge: a.ThemeName(), Prefix: "  "},
			{Label: "Vim Mode", Badge: onOff(a.VimMode()), Prefix: "  "},
			{IsHeader: true, Header: "Usage"},
			{Label: "Cost", Badge: fmt.Sprintf("$%.4f", cost), Prefix: "  "},
			{Label: "Input Tokens", Badge: humanTokens(in), Prefix: "  "},
			{Label: "Output Tokens", Badge: humanTokens(out), Prefix: "  "},
			{Label: "Cache Tokens", Badge: humanTokens(cache), Prefix: "  "},
		}
		if cache > 0 {
			_, saved := a.CacheStats()
			items = append(items, pickerItem{Label: "Cache Hit Rate", Badge: fmt.Sprintf("%d%%", schema.CacheHitPercent(cache, in+cache)), Prefix: "  "})
			if saved > 0 {
				items = append(items, pickerItem{Label: "Cache Savings", Badge: fmt.Sprintf("$%.4f", saved), Prefix: "  "})
			}
		}
	case "tools":
		title = "Available Tools"
		names := a.ToolNames()
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Built-in Tools (%d)", len(names))})
		for _, n := range names {
			items = append(items, pickerItem{Label: n, Badge: "built-in", Prefix: "✓ ", PrefixOK: true})
		}
		if a.mcpClient != nil {
			mtools := a.mcpClient.Tools()
			if len(mtools) > 0 {
				items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("MCP Tools (%d)", len(mtools))})
				for _, mt := range mtools {
					items = append(items, pickerItem{Label: mt.Name, Badge: "mcp", Prefix: "✓ ", PrefixOK: true})
				}
			}
		}
	case "mcp":
		title = "MCP Servers"
		names := a.MCPServerNames()
		if len(names) == 0 {
			items = []pickerItem{
				{IsHeader: true, Header: "Configured Servers"},
				{Label: "No MCP servers configured", Badge: "affer.json", Prefix: "  "},
			}
		} else {
			items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Configured Servers (%d)", len(names))})
			for _, n := range names {
				badge := "configured"
				if sc := a.Cfg.MCPServers[n]; sc != nil {
					if sc.Command != "" {
						badge = "stdio · " + sc.Command
					} else if sc.URL != "" {
						badge = "http · " + sc.URL
					}
				}
				items = append(items, pickerItem{Label: n, Badge: badge, Prefix: "● ", PrefixOK: a.mcpClient != nil})
			}
		}
	case "hooks":
		title = "Configured Hooks"
		hs := a.HookDescriptions()
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Lifecycle Hooks (%d)", len(hs))})
		if len(hs) == 0 {
			items = append(items, pickerItem{Label: "No hooks configured", Badge: "affer.json", Prefix: "  "})
		} else {
			for _, h := range hs {
				parts := strings.SplitN(h, ":", 2)
				lbl := strings.TrimSpace(parts[0])
				badge := ""
				if len(parts) > 1 {
					badge = strings.TrimSpace(parts[1])
				}
				items = append(items, pickerItem{Label: lbl, Badge: badge, Prefix: "  "})
			}
		}
	case "lsp":
		title = "LSP Servers"
		names := a.LSPServerNames()
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Language Servers (%d)", len(names))})
		if len(names) == 0 {
			items = append(items, pickerItem{Label: "No LSP servers configured", Badge: "affer.json", Prefix: "  "})
		} else {
			for _, n := range names {
				cmdStr := ""
				if sc := a.Cfg.LSP[n]; sc != nil {
					cmdStr = sc.Command
				}
				ok := cmdStr != ""
				if ok {
					_, err := exec.LookPath(cmdStr)
					ok = err == nil
				}
				prefix := "  "
				if ok {
					prefix = "✓ "
				}
				items = append(items, pickerItem{Label: n, Badge: nonEmptyOr(cmdStr, "no command"), Prefix: prefix, PrefixOK: ok})
			}
		}
	case "agents":
		title = "Agents & Subagents"
		items = append(items, pickerItem{IsHeader: true, Header: "Active Agent"})
		items = append(items, pickerItem{Label: "main", Badge: a.ModelRef() + " · " + a.PermMode(), Prefix: "● ", PrefixOK: true})
		subs := a.SubagentNames()
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Subagents (%d)", len(subs))})
		if len(subs) == 0 {
			items = append(items, pickerItem{Label: "No custom subagents", Badge: ".affer/agents", Prefix: "  "})
		} else {
			for _, s := range subs {
				items = append(items, pickerItem{Label: s, Badge: "subagent", Prefix: "  "})
			}
		}
	case "config":
		title = "Effective Configuration"
		items = []pickerItem{
			{IsHeader: true, Header: "Core"},
			{Label: "Model", Badge: a.ModelRef(), Prefix: "  "},
			{Label: "Theme", Badge: a.ThemeName(), Prefix: "  "},
			{Label: "Auto Compact", Badge: onOff(a.Cfg.AutoCompact), Prefix: "  "},
			{Label: "Permission Mode", Badge: a.PermMode(), Prefix: "  "},
			{IsHeader: true, Header: "Paths"},
			{Label: "Project Root", Badge: a.Root, Prefix: "  "},
			{Label: "Database", Badge: paths.DefaultDBPath(a.dataDir), Prefix: "  "},
			{Label: "Auth File", Badge: paths.AuthPath(), Prefix: "  "},
			{Label: "Global Config", Badge: paths.GlobalConfigDir(), Prefix: "  "},
		}
	case "memory", "context":
		title = "Context & Memory"
		a.catalogMu.RLock()
		cw := a.catalog[a.modelRef].ContextWindow
		a.catalogMu.RUnlock()
		cwStr := "unknown"
		if cw >= 1000000 {
			cwStr = fmt.Sprintf("%dM tokens", cw/1000000)
		} else if cw > 0 {
			cwStr = fmt.Sprintf("%dk tokens", cw/1000)
		}
		items = append(items, pickerItem{IsHeader: true, Header: "Context Window"})
		items = append(items, pickerItem{Label: a.ModelRef(), Badge: cwStr, Prefix: "● ", PrefixOK: true})
		if a.permEngine != nil && len(a.permEngine.Cfg.AdditionalDirs) > 0 {
			items = append(items, pickerItem{IsHeader: true, Header: "Additional Directories"})
			for _, d := range a.permEngine.Cfg.AdditionalDirs {
				items = append(items, pickerItem{Label: filepath.Base(d), Badge: d, Prefix: "  "})
			}
		}
		files, err := a.memoryLoader()(a.Root)
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Memory Files (%d)", len(files))})
		if err != nil || len(files) == 0 {
			items = append(items, pickerItem{Label: "No memory files loaded", Badge: "run /init to create AFFER.md", Prefix: "  "})
		} else {
			for _, f := range files {
				items = append(items, pickerItem{Label: filepath.Base(f.Path), Badge: "[" + f.Source + "] " + f.Path, Prefix: "✓ ", PrefixOK: true})
			}
		}
	case "todos":
		title = "Session Todos"
		sess, err := a.Store.GetSession(a.sessionID)
		items = append(items, pickerItem{IsHeader: true, Header: "Tasks"})
		if err != nil || strings.TrimSpace(sess.TodosJSON) == "" {
			items = append(items, pickerItem{Label: "No todos recorded in this session", Badge: "", Prefix: "  "})
		} else {
			var parsed []map[string]any
			if jerr := json.Unmarshal([]byte(sess.TodosJSON), &parsed); jerr == nil && len(parsed) > 0 {
				for _, td := range parsed {
					content, _ := td["content"].(string)
					if content == "" {
						content, _ = td["title"].(string)
					}
					status, _ := td["status"].(string)
					prefix := "  "
					ok := false
					if status == "completed" || status == "done" {
						prefix = "✓ "
						ok = true
					} else if status == "in_progress" {
						prefix = "● "
					}
					items = append(items, pickerItem{Label: nonEmptyOr(content, "(todo)"), Badge: status, Prefix: prefix, PrefixOK: ok})
				}
			} else {
				items = append(items, pickerItem{Label: sess.TodosJSON, Prefix: "  "})
			}
		}
	case "skills":
		title = "Installed Skills"
		list := a.LoadedSkills()
		items = append(items, pickerItem{IsHeader: true, Header: fmt.Sprintf("Skills (%d)", len(list))})
		if len(list) == 0 {
			items = append(items, pickerItem{Label: "No skills installed", Badge: ".affer/skills", Prefix: "  "})
		} else {
			for _, sk := range list {
				items = append(items, pickerItem{
					ID:       "skill:" + strings.ToLower(sk.ID),
					Label:    sk.Name,
					Sublabel: sk.Description,
					Badge:    "[" + sk.Source + "]",
					Prefix:   "✓ ",
					PrefixOK: true,
				})
			}
		}
	}
	return title, items
}

// CollectDiff inspects git status, diffs, and untracked files in a.Root.
func (a *App) CollectDiff() DiffReport {
	homeDir, _ := os.UserHomeDir()
	return CollectDiff(a.Root, homeDir)
}

// DiffSummary inspects git workspace changes (or reports status if unavailable).
func (a *App) DiffSummary() string {
	return a.CollectDiff().FormatSummary()
}

func sameDirPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := paths.CanonicalPath(a)
	cb := paths.CanonicalPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func diffSummary(root, homeDir string) string {
	return CollectDiff(root, homeDir).FormatSummary()
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

var _ = config.DefaultTheme
