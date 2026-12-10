package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/commands"
	"github.com/affer-dev/affer/internal/mcp"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/skills"
)

// SourceKind identifies where a slash command originates.
type SourceKind string

const (
	SourceBuiltin SourceKind = "builtin"
	SourceUser    SourceKind = "user"
	SourceProject SourceKind = "project"
	SourceSkill   SourceKind = "skill"
	SourceMCP     SourceKind = "mcp"
)

// BusyPolicy governs how a command behaves while an agent turn is actively streaming.
type BusyPolicy int

const (
	// BusyAllow executes immediately regardless of active turn state.
	BusyAllow BusyPolicy = iota
	// BusyDisable refuses execution cleanly while a response is running.
	BusyDisable
	// BusyQueue runs immediately when idle or queues as a follow-up when running (via Tab or /queue).
	BusyQueue
)

// ArgCandidate represents one inline argument completion entry.
type ArgCandidate struct {
	Value string // text inserted after "/<cmd> "
	Desc  string
	Badge string
}

// CommandSpec declaratively describes one slash command across all sources.
type CommandSpec struct {
	Name        string
	Aliases     []string
	Category    string
	Source      SourceKind
	Desc        string
	Usage       string
	ArgHint     string
	NeedsArg    bool
	Queueable   bool
	Busy        BusyPolicy
	Interactive bool // requires interactive TUI when invoked without inline args
	Hidden      bool
	CompleteArg func(prefix string, c Controller) []ArgCandidate
	Execute     func(p ParsedInput, c Controller)
}

// Optional controller interfaces layered onto Controller without breaking minimal mocks.
type busyController interface {
	IsRunning() bool
}

type customCmdCatalogProvider interface {
	CustomCommandDefs() []commands.Command
}

type skillCatalogProvider interface {
	LoadedSkills() []skills.Skill
	RunSkill(name, args string) (string, bool)
}

type mcpPromptProvider interface {
	MCPPrompts() []mcp.Prompt
	RunMCPPrompt(fullName, args string) (string, error)
}

type planQueueController interface {
	EnqueuePrompt(prompt string) (*schema.QueuedItem, error)
}

type diffController interface {
	DiffSummary() string
}

type reloadController interface {
	ReloadExtensions() (customCnt, skillCnt, memCnt int)
}

type modelValidator interface {
	ValidateModelRef(ref string) (resolved string, hint string, ok bool)
	ModelChoicesFiltered(filter string) string
	ModelChoicesForComplete(prefix string) []ArgCandidate
}

type sessionCompleter interface {
	SessionCandidates(includeArchived bool) []ArgCandidate
}

// FuzzyMatchScore computes an OpenCode/Codex-style relevance score for query against candidate fields.
// Higher scores rank earlier; ok is false when query does not match any field.
func FuzzyMatchScore(query string, fields ...string) (score int, ok bool) {
	q := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(query, "/")))
	if q == "" {
		return 1, true
	}
	best := -1
	for idx, raw := range fields {
		if raw == "" {
			continue
		}
		target := strings.ToLower(strings.TrimPrefix(raw, "/"))
		s := scoreField(q, target)
		if s < 0 {
			continue
		}
		// Primary name (idx == 0) outranks aliases/descriptions.
		if idx == 0 {
			s += 400
		} else if idx == 1 {
			s += 180
		}
		if s > best {
			best = s
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

func scoreField(q, target string) int {
	if target == q {
		return 1000
	}
	if strings.HasPrefix(target, q) {
		return 700 - (len(target) - len(q))
	}
	if pos := strings.Index(target, q); pos >= 0 {
		bonus := 0
		if pos > 0 && (target[pos-1] == ':' || target[pos-1] == '-' || target[pos-1] == '/' || target[pos-1] == ' ') {
			bonus = 120
		}
		return 420 + bonus - pos*2
	}
	// Ordered subsequence match across runes.
	qr := []rune(q)
	tr := []rune(target)
	qi := 0
	gaps := 0
	prev := -1
	boundaries := 0
	for ti, r := range tr {
		if qi < len(qr) && r == qr[qi] {
			if prev >= 0 {
				gaps += ti - prev - 1
			}
			if ti == 0 || tr[ti-1] == ':' || tr[ti-1] == '-' || tr[ti-1] == '_' || unicode.IsSpace(tr[ti-1]) {
				boundaries++
			}
			prev = ti
			qi++
		}
	}
	if qi != len(qr) {
		return -1
	}
	score := 220 + boundaries*35 - gaps*6
	if score < 1 {
		score = 1
	}
	return score
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	na, nb := len(ra), len(rb)
	if na == 0 {
		return nb
	}
	if nb == 0 {
		return na
	}
	prev := make([]int, nb+1)
	cur := make([]int, nb+1)
	for j := 0; j <= nb; j++ {
		prev[j] = j
	}
	for i := 1; i <= na; i++ {
		cur[0] = i
		for j := 1; j <= nb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := cur[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[nb]
}

// ClosestCommand returns the nearest command name for an unrecognized slash input, or "".
func ClosestCommand(c Controller, name string) string {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/"))
	if q == "" {
		return ""
	}
	qRunes := utf8.RuneCountInString(q)
	entries := Catalog(c)
	bestName := ""
	bestDist := 999
	for _, spec := range entries {
		cand := strings.ToLower(spec.Name)
		d := editDistance(q, cand)
		if d < bestDist {
			bestDist = d
			bestName = spec.Name
		}
		for _, al := range spec.Aliases {
			if da := editDistance(q, strings.ToLower(al)); da < bestDist {
				bestDist = da
				bestName = al
			}
		}
	}
	limit := 2
	if qRunes >= 6 {
		limit = 3
	}
	if bestDist <= limit {
		return bestName
	}
	if bestScoreName := ""; qRunes >= 2 {
		bestScore := 0
		for _, spec := range entries {
			if sc, ok := FuzzyMatchScore(q, spec.Name); ok && sc > bestScore {
				bestScore = sc
				bestScoreName = spec.Name
			}
		}
		return bestScoreName
	}
	return ""
}

// Catalog builds the unified sorted command list across builtins, custom .md commands,
// skills, and connected MCP prompts.
func Catalog(c Controller) []CommandSpec {
	out := append([]CommandSpec(nil), builtinCommandSpecs...)
	seen := make(map[string]bool, len(out))
	for _, sp := range out {
		seen[strings.ToLower(sp.Name)] = true
		for _, al := range sp.Aliases {
			seen[strings.ToLower(al)] = true
		}
	}

	if c != nil {
		// 1. Custom .md commands
		if prov, ok := c.(customCmdCatalogProvider); ok {
			for _, cmd := range prov.CustomCommandDefs() {
				src := SourceUser
				if cmd.Source == "project" {
					src = SourceProject
				}
				desc := cmd.Description
				if desc == "" {
					desc = "custom command"
				}
				name := cmd.Name
				if seen[strings.ToLower(name)] {
					continue
				}
				out = append(out, CommandSpec{
					Name:      name,
					Category:  "Custom",
					Source:    src,
					Desc:      desc,
					Usage:     formatUsage("/"+name, cmd.ArgHint),
					ArgHint:   cmd.ArgHint,
					NeedsArg:  cmd.ArgHint != "" || strings.Contains(cmd.Body, "$ARGUMENTS") || strings.Contains(cmd.Body, "$1"),
					Queueable: true,
					Busy:      BusyQueue,
					Execute: func(p ParsedInput, ctrl Controller) {
						if txt, ok := ctrl.RunCustomCommand(p.Name, p.Args); ok {
							submitOrQueue(ctrl, txt)
						} else {
							ctrl.Print("unknown command: /" + p.Name)
						}
					},
				})
				seen[strings.ToLower(name)] = true
			}
		} else {
			for _, cname := range c.CustomCommands() {
				if seen[strings.ToLower(cname)] {
					continue
				}
				src := SourceUser
				if strings.HasPrefix(cname, "project:") {
					src = SourceProject
				}
				name := cname
				out = append(out, CommandSpec{
					Name:      name,
					Category:  "Custom",
					Source:    src,
					Desc:      "custom command",
					Usage:     "/" + name + " [args]",
					Queueable: true,
					Busy:      BusyQueue,
					Execute: func(p ParsedInput, ctrl Controller) {
						if txt, ok := ctrl.RunCustomCommand(p.Name, p.Args); ok {
							submitOrQueue(ctrl, txt)
						} else {
							ctrl.Print("unknown command: /" + p.Name)
						}
					},
				})
				seen[strings.ToLower(name)] = true
			}
		}

		// 2. Skills (<root>/.affer/skills and ~/.config/affer/skills)
		if spProv, ok := c.(skillCatalogProvider); ok {
			for _, sk := range spProv.LoadedSkills() {
				cmdName := "skill:" + strings.ToLower(sk.ID)
				if seen[cmdName] {
					continue
				}
				desc := sk.Description
				if desc == "" {
					desc = "invoke skill " + sk.Name
				}
				skName := sk.Name
				out = append(out, CommandSpec{
					Name:      cmdName,
					Category:  "Skill",
					Source:    SourceSkill,
					Desc:      desc,
					Usage:     "/" + cmdName + " [task]",
					ArgHint:   "[task]",
					Queueable: true,
					Busy:      BusyQueue,
					Execute: func(p ParsedInput, ctrl Controller) {
						if spc, ok := ctrl.(skillCatalogProvider); ok {
							if prompt, found := spc.RunSkill(skName, p.Args); found {
								submitOrQueue(ctrl, prompt)
								return
							}
						}
						ctrl.Print("skill not found: " + skName)
					},
				})
				seen[cmdName] = true
			}
		}

		// 3. Connected MCP prompts (<server>:<prompt>)
		if mp, ok := c.(mcpPromptProvider); ok {
			for _, pr := range mp.MCPPrompts() {
				cmdName := sanitizeMCPToken(pr.Server) + ":" + sanitizeMCPToken(pr.Name)
				if seen[cmdName] {
					continue
				}
				var hintParts []string
				for _, a := range pr.Arguments {
					if a.Required {
						hintParts = append(hintParts, "<"+a.Name+">")
					} else {
						hintParts = append(hintParts, "["+a.Name+"]")
					}
				}
				hint := strings.Join(hintParts, " ")
				desc := pr.Description
				if desc == "" {
					desc = fmt.Sprintf("MCP prompt (%s)", pr.Server)
				}
				promptFull := cmdName
				out = append(out, CommandSpec{
					Name:      cmdName,
					Category:  "MCP",
					Source:    SourceMCP,
					Desc:      desc,
					Usage:     formatUsage("/"+cmdName, hint),
					ArgHint:   hint,
					NeedsArg:  len(pr.Arguments) > 0,
					Queueable: true,
					Busy:      BusyQueue,
					Execute: func(p ParsedInput, ctrl Controller) {
						mpc, ok := ctrl.(mcpPromptProvider)
						if !ok {
							ctrl.Print("MCP prompts unavailable")
							return
						}
						txt, err := mpc.RunMCPPrompt(promptFull, p.Args)
						if err != nil {
							ctrl.Print("MCP prompt failed: " + err.Error())
							return
						}
						submitOrQueue(ctrl, txt)
					},
				})
				seen[cmdName] = true
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// FindCommandSpec resolves a command spec by primary name or alias (case-insensitive).
func FindCommandSpec(c Controller, name string) (CommandSpec, bool) {
	q := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "/")))
	if q == "" {
		return CommandSpec{}, false
	}
	for _, sp := range Catalog(c) {
		if strings.ToLower(sp.Name) == q {
			return sp, true
		}
		for _, al := range sp.Aliases {
			if strings.ToLower(al) == q {
				return sp, true
			}
		}
	}
	return CommandSpec{}, false
}

func sanitizeMCPToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "prompt"
	}
	return b.String()
}

func formatUsage(cmd, hint string) string {
	if strings.TrimSpace(hint) == "" {
		return cmd
	}
	return cmd + " " + strings.TrimSpace(hint)
}

type queuedPrintController interface {
	PrintQueued(queuedID, msg string)
}

func printQueuedNotice(c Controller, queuedID, msg string) {
	if qp, ok := c.(queuedPrintController); ok {
		qp.PrintQueued(queuedID, msg)
		return
	}
	c.Print(msg)
}

func submitOrQueue(c Controller, text string) {
	if bc, ok := c.(busyController); ok && bc.IsRunning() {
		if pq, ok := c.(planQueueController); ok {
			if qi, err := pq.EnqueuePrompt(text); err == nil && qi != nil {
				printQueuedNotice(c, qi.ID, fmt.Sprintf("queued prompt %s (rev=%d)", qi.ID, qi.Revision))
				return
			}
		}
		c.Print("response still running — press Esc or Ctrl+C to interrupt (or Tab to queue)")
		return
	}
	c.Submit(text)
}

// FilterArgCandidates returns argument candidates filtered smoothly by prefix.
func FilterArgCandidates(cands []ArgCandidate, prefix string) []ArgCandidate {
	q := strings.ToLower(strings.TrimSpace(prefix))
	if q == "" {
		return cands
	}
	type scored struct {
		cand  ArgCandidate
		score int
	}
	var res []scored
	for _, c := range cands {
		if s, ok := FuzzyMatchScore(q, c.Value, c.Desc, c.Badge); ok {
			res = append(res, scored{cand: c, score: s})
		}
	}
	sort.SliceStable(res, func(i, j int) bool {
		if res[i].score != res[j].score {
			return res[i].score > res[j].score
		}
		return res[i].cand.Value < res[j].cand.Value
	})
	out := make([]ArgCandidate, len(res))
	for i := range res {
		out[i] = res[i].cand
	}
	return out
}
