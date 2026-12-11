package tui

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

// CommandDef is one registered slash command (kept for compatibility with
// external/gate tests).
type CommandDef struct {
	Name       string
	Desc       string
	NotPlumbed bool
}

// builtinCommandSpecs is the single declarative source of truth for all
// built-in slash commands, initialized in init() to avoid package init cycles
// when handlers reference Catalog().
var builtinCommandSpecs []CommandSpec

func init() {
	builtinCommandSpecs = []CommandSpec{
		{
			Name: "help", Category: "System", Source: SourceBuiltin, Desc: "show available commands",
			Usage: "/help", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("help")
					return
				}
				var b strings.Builder
				b.WriteString("Commands:\n")
				specs := Catalog(c)
				maxW := 12
				for _, sp := range specs {
					if len(sp.Name)+2 > maxW && len(sp.Name)+2 <= 28 {
						maxW = len(sp.Name) + 2
					}
				}
				for _, sp := range specs {
					tag := ""
					if sp.Source != SourceBuiltin {
						tag = " [" + string(sp.Source) + "]"
					}
					fmt.Fprintf(&b, "  /%-*s %s%s\n", maxW, sp.Name, sp.Desc, tag)
				}
				b.WriteString("Ctrl+C interrupts generation (twice to quit), Ctrl+D quits, Tab queues when running.")
				c.Print(strings.TrimSuffix(b.String(), "\n"))
			},
		},
		{
			Name: "exit", Aliases: []string{"quit"}, Category: "System", Source: SourceBuiltin,
			Desc: "quit affer", Usage: "/exit", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) { c.Exit() },
		},
		{
			Name: "clear", Category: "Session", Source: SourceBuiltin, Desc: "clear the conversation view",
			Usage: "/clear", Busy: BusyDisable,
			Execute: func(_ ParsedInput, c Controller) { c.ClearMessages() },
		},
		{
			Name: "new", Category: "Session", Source: SourceBuiltin, Desc: "start a new session",
			Usage: "/new", Busy: BusyDisable,
			Execute: func(_ ParsedInput, c Controller) { c.NewSession() },
		},
		{
			Name: "resume", Category: "Session", Source: SourceBuiltin, Desc: "pick or resume a session",
			Usage: "/resume [session-id|name]", ArgHint: "[session-id]", Busy: BusyDisable, Interactive: true,
			CompleteArg: func(prefix string, c Controller) []ArgCandidate {
				if sc, ok := c.(sessionCompleter); ok {
					return FilterArgCandidates(sc.SessionCandidates(false), prefix)
				}
				var out []ArgCandidate
				for _, s := range c.ListSessions() {
					out = append(out, ArgCandidate{Value: s.ID, Desc: nonEmptyOr(s.Title, "(untitled)")})
				}
				return FilterArgCandidates(out, prefix)
			},
			Execute: func(p ParsedInput, c Controller) { dispatchSession(p, c) },
		},
		{
			Name: "session", Aliases: []string{"sessions"}, Category: "Session", Source: SourceBuiltin,
			Desc: "open sessions picker", Usage: "/session", Busy: BusyDisable, Interactive: true,
			Execute: func(p ParsedInput, c Controller) { dispatchSession(p, c) },
		},
		{
			Name: "fork", Category: "Session", Source: SourceBuiltin, Desc: "fork the current session",
			Usage: "/fork", Busy: BusyDisable,
			Execute: func(_ ParsedInput, c Controller) {
				if err := c.ForkSession(); err != nil {
					c.Print("fork failed: " + err.Error())
				}
			},
		},
		{
			Name: "title", Aliases: []string{"rename"}, Category: "Session", Source: SourceBuiltin, Desc: "show or set the session title",
			Usage: "/title [new title]", ArgHint: "[new title]", NeedsArg: true, Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if p.Args == "" {
					c.Print("title: " + c.SessionTitle())
					return
				}
				c.SetSessionTitle(p.Args)
				c.Print("title set")
			},
		},
		{
			Name: "model", Aliases: []string{"models"}, Category: "Model", Source: SourceBuiltin, Desc: "select or switch model",
			Usage: "/model [provider/id]", ArgHint: "[provider/id]", Busy: BusyAllow, Interactive: true,
			CompleteArg: func(prefix string, c Controller) []ArgCandidate {
				if mv, ok := c.(modelValidator); ok {
					return FilterArgCandidates(mv.ModelChoicesForComplete(prefix), prefix)
				}
				return nil
			},
			Execute: func(p ParsedInput, c Controller) {
				if p.Name == "models" {
					if mc, ok := asModal(c); ok && p.Args == "" {
						mc.OpenModal("model")
						return
					}
					if mv, ok := c.(modelValidator); ok && p.Args != "" {
						c.Print(mv.ModelChoicesFiltered(p.Args))
						return
					}
					if rc, ok := c.(RichController); ok {
						c.Print(rc.ModelListSummary())
					} else {
						c.Print("model: " + c.ModelRef() + "\n(/models listing: not implemented yet)")
					}
					return
				}
				if p.Args == "" {
					if mc, ok := asModal(c); ok {
						mc.OpenModal("model")
						return
					}
					c.Print("model: " + c.ModelRef())
					return
				}
				target := strings.TrimSpace(p.Args)
				if mv, ok := c.(modelValidator); ok {
					resolved, hint, valid := mv.ValidateModelRef(target)
					if !valid {
						c.Print(hint)
						return
					}
					target = resolved
					if hint != "" {
						c.SetModel(target)
						c.Print("model set to " + target + " (" + hint + ")")
						return
					}
				} else if !strings.Contains(target, "/") {
					c.Print(fmt.Sprintf("invalid model %q (usage: /model <provider/id>)", target))
					return
				}
				c.SetModel(target)
				c.Print("model set to " + target)
			},
		},
		{
			Name: "permissions", Category: "Mode", Source: SourceBuiltin, Desc: "manage permission mode & rules",
			Usage: "/permissions [default|acceptEdits|plan|bypassPermissions]", ArgHint: "[mode]", Busy: BusyAllow,
			CompleteArg: func(prefix string, _ Controller) []ArgCandidate {
				return FilterArgCandidates([]ArgCandidate{
					{Value: "default", Desc: "ask on edits and shell commands"},
					{Value: "acceptEdits", Desc: "auto-approve file edits"},
					{Value: "plan", Desc: "read-only planning mode"},
					{Value: "bypassPermissions", Desc: "approve all tools automatically"},
				}, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				if p.Args == "" {
					if mc, ok := asModal(c); ok {
						mc.OpenModal("permissions")
						return
					}
				}
				if rc, ok := c.(RichController); ok {
					if p.Args != "" {
						if rc.SetPermMode(p.Args) {
							c.Print("permission mode set to " + p.Args)
						} else {
							c.Print("unknown permission mode (want default|acceptEdits|plan|bypassPermissions)")
						}
					} else {
						c.Print(rc.PermissionsSummary())
					}
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "plan", Category: "Mode", Source: SourceBuiltin, Desc: "switch to plan mode and optionally submit a planning prompt",
			Usage: "/plan [prompt]", ArgHint: "[prompt]", Queueable: true, Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if rc, ok := c.(RichController); ok {
					rc.SetPermMode("plan")
				} else {
					c.NotImplemented(p.Name)
					return
				}
				if strings.TrimSpace(p.Args) == "" {
					c.Print("plan mode enabled (read-only analysis; use /plan <task> or shift+tab to switch back)")
					return
				}
				c.Print("plan mode enabled")
				submitOrQueue(c, p.Args)
			},
		},
		{
			Name: "review", Category: "Project", Source: SourceBuiltin,
			Desc:  "review git changes for bugs, races, security, and missing tests",
			Usage: "/review [staged|unstaged|<base-ref>]", ArgHint: "[staged|unstaged|<base-ref>]",
			Busy: BusyQueue,
			CompleteArg: func(prefix string, _ Controller) []ArgCandidate {
				return FilterArgCandidates([]ArgCandidate{
					{Value: "staged", Desc: "review staged changes (git diff --cached)"},
					{Value: "unstaged", Desc: "review unstaged working-tree changes"},
					{Value: "HEAD~1", Desc: "review commits since HEAD~1"},
					{Value: "main", Desc: "review branch diff against main"},
				}, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				rc, ok := c.(interface {
					BuildReviewPrompt(target string) (string, error)
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				prompt, err := rc.BuildReviewPrompt(strings.TrimSpace(p.Args))
				if err != nil {
					c.Print("review failed: " + err.Error())
					return
				}
				if prompt == "" {
					c.Print("nothing to review (no matching git changes)")
					return
				}
				submitOrQueue(c, prompt)
			},
		},
		{
			Name: "diff", Category: "Project", Source: SourceBuiltin, Desc: "show git diff or workspace changes",
			Usage: "/diff", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) {
				if dc, ok := c.(diffController); ok {
					c.Print(dc.DiffSummary())
					return
				}
				c.NotImplemented("diff")
			},
		},
		{
			Name: "skills", Category: "Capabilities", Source: SourceBuiltin, Desc: "list or run installed SKILL.md modules",
			Usage: "/skills [name [task]]", ArgHint: "[name]", Busy: BusyAllow,
			CompleteArg: func(prefix string, c Controller) []ArgCandidate {
				sp, ok := c.(skillCatalogProvider)
				if !ok {
					return nil
				}
				var out []ArgCandidate
				for _, sk := range sp.LoadedSkills() {
					out = append(out, ArgCandidate{Value: sk.Name, Desc: sk.Description, Badge: sk.Source})
				}
				return FilterArgCandidates(out, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				if p.Args == "" {
					if mc, ok := asModal(c); ok {
						mc.OpenModal("info:skills")
						return
					}
					if sp, ok := c.(skillCatalogProvider); ok {
						list := sp.LoadedSkills()
						if len(list) == 0 {
							c.Print("no skills found (add SKILL.md under .affer/skills/ or ~/.config/affer/skills/)")
							return
						}
						var b strings.Builder
						fmt.Fprintf(&b, "skills (%d):\n", len(list))
						for _, sk := range list {
							fmt.Fprintf(&b, "  %-20s [%s] %s\n", sk.Name, sk.Source, sk.Description)
						}
						c.Print(strings.TrimSuffix(b.String(), "\n"))
						return
					}
					c.NotImplemented("skills")
					return
				}
				sp, ok := c.(skillCatalogProvider)
				if !ok {
					c.NotImplemented("skills")
					return
				}
				name, rest := p.Args, ""
				if idx := strings.IndexAny(p.Args, " \t"); idx >= 0 {
					name = p.Args[:idx]
					rest = strings.TrimSpace(p.Args[idx+1:])
				}
				if prompt, found := sp.RunSkill(name, rest); found {
					submitOrQueue(c, prompt)
					return
				}
				c.Print("unknown skill: " + name + " (run /skills to list)")
			},
		},
		{
			Name: "reload", Category: "System", Source: SourceBuiltin, Desc: "reload custom commands, skills, and memory files",
			Usage: "/reload", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) {
				if rc, ok := c.(reloadController); ok {
					cmds, sks, mems := rc.ReloadExtensions()
					c.Print(fmt.Sprintf("reloaded %d custom command(s), %d skill(s), %d memory file(s)", cmds, sks, mems))
					return
				}
				c.NotImplemented("reload")
			},
		},
		{
			Name: "mcp", Category: "Capabilities", Source: SourceBuiltin, Desc: "list configured MCP servers",
			Usage: "/mcp", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:mcp")
					return
				}
				names := c.MCPServerNames()
				if len(names) == 0 {
					c.Print("no MCP servers configured")
				} else {
					c.Print("mcp servers: " + strings.Join(names, ", "))
				}
			},
		},
		{
			Name: "tools", Category: "Capabilities", Source: SourceBuiltin, Desc: "list available tools",
			Usage: "/tools", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:tools")
					return
				}
				c.Print("tools: " + strings.Join(c.ToolNames(), ", "))
			},
		},
		{
			Name: "agent", Aliases: []string{"agents"}, Category: "Capabilities", Source: SourceBuiltin,
			Desc: "list configured agents and subagents", Usage: "/agent", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:agents")
					return
				}
				if rc, ok := c.(RichController); ok {
					c.Print(rc.AgentSummary())
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "subagents", Category: "Capabilities", Source: SourceBuiltin, Desc: "inspect live and completed subagent chats (ctrl+g)",
			Usage: "/subagents", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:agents")
					return
				}
				names := c.SubagentNames()
				if len(names) == 0 {
					c.Print("no subagents")
				} else {
					c.Print("subagents: " + strings.Join(names, ", "))
				}
			},
		},
		{
			Name: "compact", Category: "Context", Source: SourceBuiltin, Desc: "compact the session context",
			Usage: "/compact", Busy: BusyDisable,
			Execute: func(_ ParsedInput, c Controller) {
				if err := c.CompactSession(); err != nil {
					c.Print("compact failed: " + err.Error())
				} else {
					c.Print("context compacted: older turns replaced with a summary")
				}
			},
		},
		{
			Name: "cost", Aliases: []string{"usage"}, Category: "Context", Source: SourceBuiltin,
			Desc: "show accumulated token usage and cost", Usage: "/cost", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) {
				cost, in, out, cache := c.CostAndTokens()
				hit := cacheHitSuffix(c, cache)
				if pc, ok := c.(interface{ PricingUnknown() bool }); ok && pc.PricingUnknown() {
					c.Print(fmt.Sprintf("known cost $%.4f (partial; some rates unknown)  in %s  out %s  cache %s%s", cost, humanTokens(in), humanTokens(out), humanTokens(cache), hit))
					return
				}
				c.Print(fmt.Sprintf("cost $%.4f  in %s  out %s  cache %s%s",
					cost, humanTokens(in), humanTokens(out), humanTokens(cache), hit))
			},
		},
		{
			Name: "tokens", Category: "Context", Source: SourceBuiltin, Desc: "show token usage",
			Usage: "/tokens", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) {
				_, in, out, cache := c.CostAndTokens()
				c.Print(fmt.Sprintf("tokens  in %s  out %s  cache %s%s", humanTokens(in), humanTokens(out), humanTokens(cache), cacheHitSuffix(c, cache)))
			},
		},
		{
			Name: "context", Category: "Context", Source: SourceBuiltin, Desc: "show context/memory info",
			Usage: "/context", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:context")
					return
				}
				if rc, ok := c.(RichController); ok {
					c.Print(rc.ContextSummary())
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "memory", Aliases: []string{"remember"}, Category: "Context", Source: SourceBuiltin, Desc: "show loaded memory files",
			Usage: "/memory [list|add <note>|forget <index|text>|clear]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				args := strings.TrimSpace(p.Args)
				if p.Name == "remember" {
					pmc, ok := c.(ProjectMemoryController)
					if !ok {
						c.NotImplemented(p.Name)
						return
					}
					if args == "" {
						c.Print("usage: /remember <note>")
						return
					}
					idx, err := pmc.ProjectMemoryAdd(args)
					if err != nil {
						c.Print("memory error: " + err.Error())
						return
					}
					c.Print(fmt.Sprintf("saved project memory #%d: %s", idx, args))
					return
				}
				if args == "" {
					if mc, ok := asModal(c); ok {
						mc.OpenModal("info:memory")
						return
					}
					c.Print(c.MemorySummary())
					return
				}
				fields := strings.Fields(args)
				sub := strings.ToLower(fields[0])
				rest := strings.TrimSpace(strings.TrimPrefix(args, fields[0]))
				if sub == "list" {
					c.Print(c.MemorySummary())
					return
				}
				pmc, ok := c.(ProjectMemoryController)
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				switch sub {
				case "add":
					if rest == "" {
						c.Print("usage: /memory add <note>")
						return
					}
					idx, err := pmc.ProjectMemoryAdd(rest)
					if err != nil {
						c.Print("memory error: " + err.Error())
						return
					}
					c.Print(fmt.Sprintf("saved project memory #%d: %s", idx, rest))
				case "forget", "rm", "remove", "delete":
					if rest == "" {
						c.Print("usage: /memory forget <index|substring>")
						return
					}
					removed, err := pmc.ProjectMemoryForget(rest)
					if err != nil {
						c.Print("memory error: " + err.Error())
						return
					}
					c.Print("forgot project memory: " + removed)
				case "clear":
					n, err := pmc.ProjectMemoryClear()
					if err != nil {
						c.Print("memory error: " + err.Error())
						return
					}
					c.Print(fmt.Sprintf("cleared %d project memory entry(s)", n))
				default:
					c.Print("usage: /memory [list|add <note>|forget <index|substring>|clear]")
				}
			},
		},
		{
			Name: "verify", Category: "Session", Source: SourceBuiltin, Desc: "run project test/build verification",
			Usage: "/verify [cmd|fix]", ArgHint: "[cmd|fix]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				vc, ok := c.(VerifyController)
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				arg := strings.TrimSpace(p.Args)
				if strings.EqualFold(arg, "fix") {
					cmd, out, has := vc.LastVerifyFailure()
					if !has {
						c.Print("no recent verification failure to fix — run /verify first")
						return
					}
					prompt := fmt.Sprintf("Verification command `%s` failed with the following output. Diagnose the root cause, fix it, and verify:\n\n```\n%s\n```", cmd, out)
					submitOrQueue(c, prompt)
					return
				}
				summary, passed, err := vc.RunVerifyCommand(arg)
				if err != nil {
					c.Print("verify error: " + err.Error())
					return
				}
				if !passed {
					summary += "\n\nhint: run /verify fix to ask the agent to diagnose and fix this failure"
				}
				c.Print(summary)
			},
		},
		{
			Name: "config", Category: "System", Source: SourceBuiltin, Desc: "show effective config",
			Usage: "/config", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:config")
					return
				}
				c.Print(c.ConfigSummary())
			},
		},
		{
			Name: "telemetry", Aliases: []string{"telementry"}, Category: "System", Source: SourceBuiltin,
			Desc:  "show or switch usage telemetry (on|off|local|remote)",
			Usage: "/telemetry [on|off|status]", ArgHint: "[on|off|status]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				tc, ok := c.(TelemetryController)
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				switch sub := strings.ToLower(strings.TrimSpace(p.Args)); sub {
				case "", "status":
					c.Print(tc.TelemetryStatus())
				case "off", "disable", "no":
					if err := tc.SetTelemetryMode("off"); err != nil {
						c.Print("telemetry: " + err.Error())
						return
					}
					c.Print("telemetry disabled — " + tc.TelemetryStatus())
				case "on", "enable", "yes":
					if err := tc.SetTelemetryMode("on"); err != nil {
						c.Print("telemetry: " + err.Error())
						return
					}
					c.Print("telemetry enabled — " + tc.TelemetryStatus())
				case "local", "remote":
					if err := tc.SetTelemetryMode(sub); err != nil {
						c.Print("telemetry: " + err.Error())
						return
					}
					c.Print("telemetry mode " + sub + " — " + tc.TelemetryStatus())
				default:
					c.Print("usage: /telemetry [on|off|status|local|remote]")
				}
			},
		},
		{
			Name: "doctor", Category: "System", Source: SourceBuiltin, Desc: "run environment & config diagnostics",
			Usage: "/doctor", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("doctor")
					return
				}
				if dc, ok := c.(interface{ DoctorSummary() string }); ok {
					c.Print(dc.DoctorSummary())
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "hooks", Category: "Capabilities", Source: SourceBuiltin, Desc: "list configured hooks",
			Usage: "/hooks", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:hooks")
					return
				}
				hs := c.HookDescriptions()
				if len(hs) == 0 {
					c.Print("no hooks configured")
				} else {
					c.Print("hooks:\n  " + strings.Join(hs, "\n  "))
				}
			},
		},
		{
			Name: "lsp", Category: "Capabilities", Source: SourceBuiltin, Desc: "list configured LSP servers",
			Usage: "/lsp", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:lsp")
					return
				}
				names := c.LSPServerNames()
				if len(names) == 0 {
					c.Print("no LSP servers configured")
				} else {
					c.Print("lsp servers: " + strings.Join(names, ", "))
				}
			},
		},
		{
			Name: "theme", Category: "Appearance", Source: SourceBuiltin, Desc: "select or switch the theme",
			Usage: "/theme [name]", ArgHint: "[name]", Busy: BusyAllow,
			CompleteArg: func(prefix string, _ Controller) []ArgCandidate {
				var out []ArgCandidate
				for _, name := range ThemeNames() {
					out = append(out, ArgCandidate{Value: name, Desc: "built-in theme"})
				}
				return FilterArgCandidates(out, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				if p.Args == "" {
					if mc, ok := asModal(c); ok {
						mc.OpenModal("theme")
						return
					}
					c.Print("theme: " + c.ThemeName())
				} else if c.SetTheme(strings.ToLower(p.Args)) {
					c.Print("theme set to " + strings.ToLower(p.Args))
				} else {
					c.Print("unknown theme (built-ins: " + strings.Join(ThemeNames(), ", ") + ")")
				}
			},
		},
		{
			Name: "export", Category: "Session", Source: SourceBuiltin, Desc: "export the transcript",
			Usage: "/export [path]", ArgHint: "[path]", NeedsArg: true, Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				path := p.Args
				if path == "" {
					path = fmt.Sprintf("affer-transcript-%s.md", strings.TrimPrefix(c.SessionID(), "sess_"))
				}
				if err := c.ExportTranscript(path); err != nil {
					c.Print("export failed: " + err.Error())
				} else {
					c.Print("exported to " + path)
				}
			},
		},
		{
			Name: "raw", Category: "Appearance", Source: SourceBuiltin, Desc: "toggle raw (unstyled) output",
			Usage: "/raw", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if rc, ok := c.(RichController); ok {
					on := rc.ToggleRawMode()
					c.Print(fmt.Sprintf("raw mode: %v", on))
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "connect", Category: "Integration", Source: SourceBuiltin, Desc: "connect a provider API key",
			Usage: "/connect", Busy: BusyAllow, Interactive: true,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("connect")
					return
				}
				c.Print("run `affer auth login <provider> <key>` or use /connect to add an API key")
			},
		},
		{
			Name: "init", Category: "Project", Source: SourceBuiltin, Desc: "generate project AFFER.md guidance",
			Usage: "/init [--force]", ArgHint: "[--force]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if ic, ok := c.(interface{ InitProjectFile(bool) (string, error) }); ok {
					force := false
					for _, arg := range p.Tokens {
						if arg != "--force" && arg != "force" {
							c.Print("usage: /init [--force]")
							return
						}
						force = true
					}
					msg, err := ic.InitProjectFile(force)
					if err != nil {
						c.Print("init failed: " + err.Error())
					} else {
						c.Print(msg)
					}
					return
				}
				c.Print("create AFFER.md in your project root to customize instructions")
			},
		},
		{
			Name: "editor", Category: "Composer", Source: SourceBuiltin, Desc: "edit prompt in external $EDITOR",
			Usage: "/editor [seed]", Busy: BusyAllow, Interactive: true,
			Execute: func(_ ParsedInput, c Controller) {
				if ec, ok := c.(interface{ OpenEditor() }); ok {
					ec.OpenEditor()
					return
				}
				c.Print("composer: Shift+Enter/Alt+Enter for newline, Tab for /command autocomplete")
			},
		},
		{
			Name: "thinking", Category: "Appearance", Source: SourceBuiltin, Desc: "toggle thinking block visibility",
			Usage: "/thinking", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if rc, ok := c.(RichController); ok {
					hidden := rc.ToggleThinkingHidden()
					c.Print(fmt.Sprintf("thinking blocks hidden: %v (ctrl+o expands)", hidden))
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "vim", Category: "Composer", Source: SourceBuiltin, Desc: "toggle vim modal composer bindings",
			Usage: "/vim", Busy: BusyAllow,
			Execute: func(_ ParsedInput, c Controller) {
				if vc, ok := c.(interface{ ToggleVimMode() bool }); ok {
					on := vc.ToggleVimMode()
					if on {
						c.Print("vim mode enabled (Esc for NORMAL, i/a for INSERT, h/l/w/b/0/$/x/dd)")
					} else {
						c.Print("vim mode disabled (standard line bindings active)")
					}
					return
				}
				c.Print("emacs/standard line bindings active (Ctrl+A, Ctrl+E, Left/Right, Home/End)")
			},
		},
		{
			Name: "add-dir", Category: "Context", Source: SourceBuiltin, Desc: "add an additional directory to session context",
			Usage: "/add-dir <dir>", ArgHint: "<dir>", NeedsArg: true, Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if strings.TrimSpace(p.Args) == "" {
					c.Print("usage: /add-dir <dir>")
					return
				}
				if rc, ok := c.(RichController); ok {
					if err := rc.AddDir(p.Args); err != nil {
						c.Print("add-dir failed: " + err.Error())
					} else {
						c.Print("added directory: " + p.Args)
					}
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "status", Category: "Diagnostics", Source: SourceBuiltin, Desc: "show session, model, permission, and usage status",
			Usage: "/status", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:status")
					return
				}
				if rc, ok := c.(RichController); ok {
					c.Print(rc.StatusSummary())
				} else {
					c.Print("session " + c.SessionID() + " model " + c.ModelRef())
				}
			},
		},
		{
			Name: "todos", Category: "Diagnostics", Source: SourceBuiltin, Desc: "show current session todos",
			Usage: "/todos", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("info:todos")
					return
				}
				if rc, ok := c.(RichController); ok {
					c.Print(rc.TodosSummary())
				} else {
					c.NotImplemented(p.Name)
				}
			},
		},
		{
			Name: "rewind", Category: "Session", Source: SourceBuiltin, Desc: "rewind conversation or file checkpoints",
			Usage: "/rewind", Busy: BusyDisable, Interactive: true,
			Execute: func(p ParsedInput, c Controller) {
				if mc, ok := asModal(c); ok && p.Args == "" {
					mc.OpenModal("rewind")
					return
				}
				c.Print("run /rewind to pick a conversation turn or file checkpoint")
			},
		},
		{
			Name: "archive", Category: "Session", Source: SourceBuiltin, Desc: "archive the current session",
			Usage: "/archive [session-id]", ArgHint: "[session-id]", Busy: BusyDisable,
			Execute: func(p ParsedInput, c Controller) {
				if ac, ok := c.(interface{ ArchiveSession(string) error }); ok {
					if err := ac.ArchiveSession(strings.TrimSpace(p.Args)); err != nil {
						c.Print("archive failed: " + err.Error())
					} else {
						c.Print("session archived")
					}
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "unarchive", Category: "Session", Source: SourceBuiltin, Desc: "restore an archived session",
			Usage: "/unarchive <session-id|name>", ArgHint: "<id|name>", NeedsArg: true, Busy: BusyAllow,
			CompleteArg: func(prefix string, c Controller) []ArgCandidate {
				if sc, ok := c.(sessionCompleter); ok {
					return FilterArgCandidates(sc.SessionCandidates(true), prefix)
				}
				return nil
			},
			Execute: func(p ParsedInput, c Controller) {
				if p.Args == "" {
					c.Print("usage: /unarchive <session-id|name>")
					return
				}
				if ac, ok := c.(interface{ UnarchiveSession(string) error }); ok {
					if err := ac.UnarchiveSession(strings.TrimSpace(p.Args)); err != nil {
						c.Print("unarchive failed: " + err.Error())
					} else {
						c.Print("session unarchived: " + strings.TrimSpace(p.Args))
					}
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "pin", Category: "Session", Source: SourceBuiltin, Desc: "toggle pin status on the current session",
			Usage: "/pin [session-id]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if pc, ok := c.(interface{ TogglePinSession(string) (bool, error) }); ok {
					pinned, err := pc.TogglePinSession(strings.TrimSpace(p.Args))
					if err != nil {
						c.Print("pin failed: " + err.Error())
					} else if pinned {
						c.Print("session pinned")
					} else {
						c.Print("session unpinned")
					}
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "queue", Category: "Session", Source: SourceBuiltin, Desc: "enqueue a follow-up prompt or list/clear the queue",
			Usage: "/queue [list|clear|<prompt>]", ArgHint: "[list|clear|<prompt>]", Busy: BusyAllow,
			CompleteArg: func(prefix string, _ Controller) []ArgCandidate {
				return FilterArgCandidates([]ArgCandidate{
					{Value: "list", Desc: "show queued prompts"},
					{Value: "clear", Desc: "clear pending queued prompts"},
				}, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				arg := strings.TrimSpace(p.Args)
				if qc, ok := c.(interface {
					EnqueuePrompt(string) (*schema.QueuedItem, error)
					ListQueuedPrompts() ([]*schema.QueuedItem, error)
					ClearQueuedPrompts() (int64, error)
				}); ok {
					switch {
					case arg == "" || arg == "list":
						items, err := qc.ListQueuedPrompts()
						if err != nil {
							c.Print("queue list failed: " + err.Error())
							return
						}
						if len(items) == 0 {
							c.Print("queue empty")
							return
						}
						var b strings.Builder
						b.WriteString("queued items:\n")
						for _, qi := range items {
							fmt.Fprintf(&b, "  [%s] %s (%s)\n", qi.Status, qi.Prompt, qi.ID)
						}
						c.Print(strings.TrimSuffix(b.String(), "\n"))
					case arg == "clear":
						n, err := qc.ClearQueuedPrompts()
						if err != nil {
							c.Print("queue clear failed: " + err.Error())
						} else {
							c.Print(fmt.Sprintf("cleared %d queued item(s)", n))
						}
					default:
						qi, err := qc.EnqueuePrompt(arg)
						if err != nil {
							c.Print("queue failed: " + err.Error())
						} else {
							printQueuedNotice(c, qi.ID, fmt.Sprintf("queued prompt %s (rev=%d)", qi.ID, qi.Revision))
						}
					}
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "turns", Category: "Diagnostics", Source: SourceBuiltin, Desc: "show projected rollout turns for this session",
			Usage: "/turns", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if tc, ok := c.(interface{ TurnsSummary() string }); ok {
					c.Print(tc.TurnsSummary())
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "backfill", Category: "Session", Source: SourceBuiltin, Desc: "reconcile disk rollouts into SQLite",
			Usage: "/backfill", Busy: BusyDisable,
			Execute: func(p ParsedInput, c Controller) {
				if bc, ok := c.(interface{ BackfillRollouts() (string, error) }); ok {
					msg, err := bc.BackfillRollouts()
					if err != nil {
						c.Print("backfill failed: " + err.Error())
					} else {
						c.Print(msg)
					}
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "effort", Category: "Model", Source: SourceBuiltin,
			Desc:  "set reasoning effort for this session (minimal|low|medium|high|xhigh|max|default)",
			Usage: "/effort [level]", ArgHint: "[level]", Busy: BusyAllow,
			CompleteArg: func(prefix string, c Controller) []ArgCandidate {
				descs := map[string]string{
					"minimal": "least reasoning",
					"low":     "low reasoning",
					"medium":  "medium reasoning",
					"high":    "high reasoning",
					"xhigh":   "extra-high reasoning",
					"max":     "maximum reasoning",
				}
				levels := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
				if sc, ok := c.(interface{ SupportedEfforts() []string }); ok {
					levels = sc.SupportedEfforts()
					if len(levels) == 0 {
						return nil
					}
				}
				cands := make([]ArgCandidate, 0, len(levels)+1)
				for _, lv := range levels {
					cands = append(cands, ArgCandidate{Value: lv, Desc: descs[lv]})
				}
				cands = append(cands, ArgCandidate{Value: "default", Desc: "restore configured default"})
				return FilterArgCandidates(cands, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				ec, ok := c.(interface {
					CurrentEffort() string
					EffortDefault() string
					SetEffort(string)
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				var supported []string
				hasSupportCheck := false
				if sc, ok := c.(interface{ SupportedEfforts() []string }); ok {
					hasSupportCheck = true
					supported = sc.SupportedEfforts()
				}
				arg := strings.ToLower(strings.TrimSpace(p.Args))
				if hasSupportCheck && len(supported) == 0 {
					c.Print("effort: current model (" + c.ModelRef() + ") does not support reasoning effort")
					return
				}
				if arg == "" {
					cur := ec.CurrentEffort()
					supHint := ""
					if len(supported) > 0 {
						supHint = "  (supported: " + strings.Join(supported, "|") + ")"
					}
					if cur == "" {
						c.Print("effort: provider default" + effortHint(ec.EffortDefault()) + supHint)
					} else {
						c.Print("effort: " + cur + effortHint(ec.EffortDefault()) + supHint)
					}
					return
				}
				if arg == "default" || arg == "auto" || arg == "reset" {
					ec.SetEffort("")
					cur := ec.CurrentEffort()
					if cur != "" {
						c.Print("effort reset to " + cur + effortHint(ec.EffortDefault()))
					} else {
						c.Print("effort reset to configured default" + effortHint(ec.EffortDefault()))
					}
					return
				}
				if !validEfforts[arg] {
					want := "minimal|low|medium|high|xhigh|max|default"
					if len(supported) > 0 {
						want = strings.Join(supported, "|") + "|default"
					}
					c.Print("unknown effort " + strconv.Quote(arg) + " (supported: " + want + ")")
					return
				}
				ec.SetEffort(arg)
				eff := ec.CurrentEffort()
				if eff == "" {
					c.Print("effort: current model (" + c.ModelRef() + ") does not support reasoning effort")
					return
				}
				if eff != arg {
					c.Print("effort set to " + eff + " (clamped from " + arg + " for " + c.ModelRef() + ")")
					return
				}
				c.Print("effort set to " + eff + " for this session")
			},
		},
		{
			Name: "copy", Category: "Session", Source: SourceBuiltin,
			Desc:  "copy the latest (or Nth) assistant response to the clipboard",
			Usage: "/copy [N]", ArgHint: "[N]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				n := 1
				if s := strings.TrimSpace(p.Args); s != "" {
					v, err := strconv.Atoi(s)
					if err != nil || v < 1 {
						c.Print("usage: /copy [N]  (N = which-latest response, default 1)")
						return
					}
					n = v
				}
				cc, ok := c.(interface {
					CopyAssistantText(int) (int, error)
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				runes, err := cc.CopyAssistantText(n)
				if err != nil {
					c.Print("copy failed: " + err.Error())
					return
				}
				c.Print(fmt.Sprintf("copied %s chars to clipboard", humanTokens(int64(runes))))
			},
		},
		{
			Name: "goal", Category: "Session", Source: SourceBuiltin,
			Desc:  "set, pause, resume, or clear a persistent session goal",
			Usage: "/goal [objective|status|pause|resume|clear]", ArgHint: "[objective|status|pause|resume|clear]",
			Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				gc, ok := c.(interface {
					SetGoal(string)
					GoalStatus() string
					PauseGoal() bool
					ResumeGoal() bool
					ClearGoal() bool
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				arg := strings.TrimSpace(p.Args)
				switch strings.ToLower(arg) {
				case "", "status":
					c.Print(gc.GoalStatus())
				case "pause":
					if gc.PauseGoal() {
						c.Print("goal paused — reminders stop until /goal resume")
					} else {
						c.Print("no active goal to pause")
					}
				case "resume":
					if gc.ResumeGoal() {
						c.Print("goal resumed")
					} else {
						c.Print("no goal to resume (set one with /goal <objective>)")
					}
				case "clear", "stop", "off", "cancel":
					if gc.ClearGoal() {
						c.Print("goal cleared")
					} else {
						c.Print("no active goal")
					}
				default:
					gc.SetGoal(arg)
					c.Print("goal set: " + previewLine(arg, 80) + " — the agent is reminded each turn until /goal clear")
				}
			},
		},
		{
			Name: "loop", Category: "Session", Source: SourceBuiltin,
			Desc:  "run a prompt on a recurring interval (e.g. /loop 30m check deploys)",
			Usage: "/loop [status|stop|<interval> <prompt>]", ArgHint: "[status|stop|<interval> <prompt>]",
			Busy: BusyAllow,
			CompleteArg: func(prefix string, _ Controller) []ArgCandidate {
				return FilterArgCandidates([]ArgCandidate{
					{Value: "status", Desc: "show the active loop"},
					{Value: "stop", Desc: "stop the active loop"},
					{Value: "30m ", Desc: "interval example"},
					{Value: "1h ", Desc: "interval example"},
					{Value: "2d ", Desc: "interval example"},
				}, prefix)
			},
			Execute: func(p ParsedInput, c Controller) {
				lc, ok := c.(interface {
					SetLoop(time.Duration, string)
					StopLoop() bool
					LoopStatus() string
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				every, prompt, action, err := ParseLoopSpec(p.Args)
				if err != nil {
					c.Print(err.Error())
					return
				}
				switch action {
				case "status":
					c.Print(lc.LoopStatus())
				case "stop":
					if lc.StopLoop() {
						c.Print("loop stopped")
					} else {
						c.Print("no active loop")
					}
				case "set":
					lc.SetLoop(every, prompt)
					c.Print(fmt.Sprintf("loop armed: %q every %s (skips fires while busy; /loop stop to cancel)",
						previewLine(prompt, 60), every))
				}
			},
		},
		{
			Name: "btw", Aliases: []string{"side"}, Category: "Session", Source: SourceBuiltin,
			Desc:  "ask a side question without adding it to the main transcript",
			Usage: "/btw <question>", ArgHint: "<question>", NeedsArg: true, Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				q := strings.TrimSpace(p.Args)
				if q == "" {
					c.Print("usage: /btw <question>")
					return
				}
				if hc, ok := c.(interface{ IsHeadless() bool }); ok && hc.IsHeadless() {
					// Headless/piped mode has no UI loop to deliver btwMsg;
					// answer synchronously instead.
					if sc, ok := c.(interface {
						SideQuestion(context.Context, string) (string, error)
					}); ok {
						ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
						defer cancel()
						ans, err := sc.SideQuestion(ctx, q)
						if err != nil {
							c.Print("btw failed: " + err.Error())
						} else {
							c.Print("btw — " + q + "\n\n" + ans)
						}
						return
					}
				}
				if pc, ok := c.(interface{ SetPendingBtw(string) }); ok {
					pc.SetPendingBtw(q)
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "recap", Category: "Diagnostics", Source: SourceBuiltin,
			Desc:  "one-line recap of this session (turns, tokens, cost, goal, loop)",
			Usage: "/recap", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				if rc, ok := c.(interface{ RecapSummary() string }); ok {
					c.Print(rc.RecapSummary())
					return
				}
				c.NotImplemented(p.Name)
			},
		},
		{
			Name: "feedback", Category: "System", Source: SourceBuiltin,
			Desc:  "send feedback (appended to local feedback.jsonl)",
			Usage: "/feedback [message]", ArgHint: "[message]", Busy: BusyAllow,
			Execute: func(p ParsedInput, c Controller) {
				fc, ok := c.(interface {
					FeedbackPath() string
					AppendFeedback(string) (string, error)
				})
				if !ok {
					c.NotImplemented(p.Name)
					return
				}
				msg := strings.TrimSpace(p.Args)
				if msg == "" {
					c.Print("feedback log: " + fc.FeedbackPath() + "\nusage: /feedback <what's working or broken>")
					return
				}
				path, err := fc.AppendFeedback(msg)
				if err != nil {
					c.Print("feedback failed: " + err.Error())
					return
				}
				c.Print("feedback saved to " + path)
			},
		},
	}
}

func dispatchSession(p ParsedInput, c Controller) {
	if p.Name == "resume" && p.Args != "" {
		if rc, ok := c.(interface{ ResumeSession(string) error }); ok {
			if err := rc.ResumeSession(p.Args); err != nil {
				c.Print("resume failed: " + err.Error())
			}
			return
		}
	}
	if mc, ok := asModal(c); ok {
		mc.OpenModal("session")
		return
	}
	sessions := c.ListSessions()
	if len(sessions) == 0 {
		c.Print("no sessions found")
		return
	}
	var b strings.Builder
	b.WriteString("Sessions:\n")
	for _, s := range sessions {
		title := s.Title
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(&b, "  %s  %s\n", s.ID, title)
	}
	c.Print(strings.TrimSuffix(b.String(), "\n"))
	if p.Name == "resume" {
		c.Print("(resume picker: not implemented yet — copy the session ID and restart)")
	}
}

func asModal(c Controller) (ModalController, bool) {
	if hc, ok := c.(interface{ IsHeadless() bool }); ok && hc.IsHeadless() {
		return nil, false
	}
	mc, ok := c.(ModalController)
	return mc, ok
}

// Commands returns the built-in command table sorted by name.
func Commands() []CommandDef {
	out := make([]CommandDef, 0, len(builtinCommandSpecs))
	for _, sp := range builtinCommandSpecs {
		out = append(out, CommandDef{Name: sp.Name, Desc: sp.Desc})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// IsBuiltin reports whether name is a built-in command or alias.
func IsBuiltin(name string) bool {
	q := strings.ToLower(strings.TrimSpace(name))
	for _, sp := range builtinCommandSpecs {
		if sp.Name == q {
			return true
		}
		for _, al := range sp.Aliases {
			if strings.ToLower(al) == q {
				return true
			}
		}
	}
	return false
}

// Controller is the seam between pure command parsing and the live UI.
// The Bubble Tea model implements it; tests can use a fake.
type Controller interface {
	Print(msg string)
	Submit(text string)
	ClearMessages()
	Exit()
	NotImplemented(name string)

	SessionID() string
	SetSessionTitle(title string)
	SessionTitle() string
	ThemeName() string
	SetTheme(name string) bool
	ModelRef() string
	SetModel(ref string)
	CostAndTokens() (cost float64, in, out, cache int64)
	ListSessions() []SessionInfo
	ForkSession() error
	NewSession()
	ExportTranscript(path string) error
	CompactSession() error
	ToolNames() []string
	SubagentNames() []string
	MCPServerNames() []string
	HookDescriptions() []string
	LSPServerNames() []string
	ConfigSummary() string
	MemorySummary() string
	CustomCommands() []string
	RunCustomCommand(name, args string) (string, bool)
}

// RichController provides optional live TUI extensions without breaking
// minimal Controller mocks in unit tests.
type RichController interface {
	SetPermMode(mode string) bool
	ToggleRawMode() bool
	ToggleThinkingHidden() bool
	PermissionsSummary() string
	ContextSummary() string
	AgentSummary() string
	StatusSummary() string
	TodosSummary() string
	ModelListSummary() string
	AddDir(dir string) error
}

// ModalController lets live Bubble Tea controllers open interactive pickers.
type ModalController interface {
	OpenModal(kind string)
}

// CacheController exposes prompt-cache accounting so /cost and /tokens can
// report the hit rate and the dollars cached reads saved.
type CacheController interface {
	CacheStats() (hitRate, savedUSD float64)
}

// cacheHitSuffix renders " (NN% hit, saved $X)" for usage lines. It stays
// empty for controllers and sessions that have no cache reads, keeping the
// historical output intact.
func cacheHitSuffix(c Controller, cache int64) string {
	cc, ok := c.(CacheController)
	if !ok || cache <= 0 {
		return ""
	}
	hit, saved := cc.CacheStats()
	s := fmt.Sprintf("  (%d%% hit", int(hit*100+0.5))
	if saved > 0 {
		s += fmt.Sprintf(", saved $%.4f", saved)
	}
	return s + ")"
}

// ProjectMemoryController lets /memory and /remember manage durable project notes.
type ProjectMemoryController interface {
	ProjectMemoryList() ([]string, string, error)
	ProjectMemoryAdd(note string) (int, error)
	ProjectMemoryForget(selector string) (string, error)
	ProjectMemoryClear() (int, error)
}

// VerifyController runs project verification checks and tracks the last failure for /verify fix.
type VerifyController interface {
	RunVerifyCommand(cmdOverride string) (summary string, passed bool, err error)
	LastVerifyFailure() (cmd string, output string, ok bool)
}

// TelemetryController lets /telemetry inspect and change the live policy.
type TelemetryController interface {
	TelemetryStatus() string
	SetTelemetryMode(mode string) error
}

// SessionInfo is one row for /sessions and the resume picker.
type SessionInfo struct {
	ID               string
	Title            string
	FirstUserMessage string
	Preview          string
	ProjectDir       string
	TimeCreated      int64
	TimeUpdated      int64
	RecencyAt        int64
	IsPinned         bool
	Model            string
}

// Dispatch routes a parsed slash command through the unified command registry.
func Dispatch(p ParsedInput, c Controller) {
	if p.Kind != InputSlash {
		return
	}
	if p.Name == "" {
		if mc, ok := asModal(c); ok {
			mc.OpenModal("help")
			return
		}
		p.Name = "help"
	}
	spec, ok := FindCommandSpec(c, p.Name)
	if !ok {
		if out, found := c.RunCustomCommand(p.Name, p.Args); found {
			submitOrQueue(c, out)
			return
		}
		hint := ClosestCommand(c, p.Name)
		if hint != "" {
			c.Print(fmt.Sprintf("unknown command: /%s (did you mean /%s? — type \"/\" or /help for commands)", p.Name, hint))
		} else {
			c.Print(fmt.Sprintf("unknown command: /%s (type \"/\" or /help for supported commands)", p.Name))
		}
		return
	}
	if bc, hasBusy := c.(busyController); hasBusy && bc.IsRunning() && spec.Busy == BusyDisable {
		c.Print(fmt.Sprintf("cannot run /%s while response is running — press Esc or Ctrl+C to interrupt", spec.Name))
		return
	}
	if tr, ok := c.(interface{ RecordSlashCommand(string) }); ok {
		tag := spec.Name
		if spec.Source != SourceBuiltin {
			tag = string(spec.Source)
		}
		tr.RecordSlashCommand(tag)
	}
	spec.Execute(p, c)
}

var _ = schema.RoleUser
