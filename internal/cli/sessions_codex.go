package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/affer-dev/affer/internal/store"
	"github.com/affer-dev/affer/internal/tui"
)

// cmdResume implements `afference resume [<id|name>] [--last] [--all] [--archived] [-p <prompt>] [--json]`.
func (c *CLI) cmdResume(args []string) int {
	var target, prompt, model string
	var last, allProjects, includeArchived, asJSON bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference resume: %s requires a value\n", key)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference resume [<id|name>] [--last] [--all] [--archived] [-p <prompt>] [--model <m>] [--offline] [--no-telemetry] [--json]")
			return ExitOK
		case a == "--no-telemetry":
			c.NoTelemetry = true
		case a == "--offline":
			c.Offline = true
		case a == "--last":
			last = true
		case a == "--all":
			allProjects = true
		case a == "--archived":
			includeArchived = true
		case a == "--json":
			asJSON = true
		case key == "-p" || key == "--prompt":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			prompt = v
		case key == "--model":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			model = v
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference resume: unknown flag %q\n", a)
				return ExitUsage
			}
			if target == "" {
				target = a
			} else if prompt == "" {
				prompt = a
			} else {
				prompt += " " + a
			}
		}
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	if c.NoTelemetry {
		copy := *cfg
		copy.Telemetry.Enabled = false
		copy.Telemetry.Mode = "off"
		cfg = &copy
	}
	if target == "" && !last && prompt == "" && !asJSON && isTTY(stdinOrNil()) {
		trusted, ok := c.ensureFolderTrust(cfg)
		if !ok {
			return ExitError
		}
		if err := tui.RunInteractive(tui.Options{Config: trusted, DataDir: c.DataDir,
			ShowSessionPicker: true, ModelOverride: model}); err != nil {
			fmt.Fprintln(c.err(), "afference:", err)
			return ExitError
		}
		return ExitOK
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}

	root := projectDir()
	var sessID string
	if target != "" {
		sess, err := st.ResolveSession(target, root, true)
		if err != nil {
			st.Close()
			fmt.Fprintf(c.err(), "afference resume: %v\n", err)
			return ExitError
		}
		if sess.Archived {
			_, _ = st.UnarchiveSession(sess.ID)
		}
		sessID = sess.ID
	} else {
		list, err := st.ListSessionsWithFilter(store.ListSessionsFilter{
			ProjectDir:      root,
			AllProjects:     allProjects,
			IncludeArchived: includeArchived,
			Limit:           1,
		})
		if err != nil {
			st.Close()
			fmt.Fprintf(c.err(), "afference resume: list sessions: %v\n", err)
			return ExitError
		}
		if len(list) == 0 {
			st.Close()
			if last || prompt != "" {
				fmt.Fprintln(c.err(), "afference resume: no matching session found")
				return ExitError
			}
			// No prior session and no target: fall back to TUI with sessions modal or fresh session.
			trustCfg, trustOK := c.ensureFolderTrust(cfg)
			if !trustOK {
				return ExitError
			}
			if err := tui.RunInteractive(tui.Options{Config: trustCfg, DataDir: c.DataDir}); err != nil {
				fmt.Fprintf(c.err(), "afference: %v\n", err)
				return ExitError
			}
			return ExitOK
		}
		if list[0].Archived {
			_, _ = st.UnarchiveSession(list[0].ID)
		}
		sessID = list[0].ID
	}
	st.Close()

	if prompt != "" {
		flags := &RunFlags{
			Prompt:       prompt,
			Resume:       sessID,
			Model:        model,
			Offline:      c.Offline,
			OutputFormat: "text",
		}
		if asJSON {
			flags.OutputFormat = "json"
		}
		_, code := c.RunOnce(context.Background(), cfg, flags)
		return code
	}

	trustCfg, trustOK := c.ensureFolderTrust(cfg)
	if !trustOK {
		return ExitError
	}
	if err := tui.RunInteractive(tui.Options{
		Config:        trustCfg,
		DataDir:       c.DataDir,
		SessionID:     sessID,
		ModelOverride: model,
	}); err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	return ExitOK
}

// cmdFork implements `afference fork [<id|name>] [--last] [--before-turn <turn_id>] [--name <title>] [-p <prompt>] [--open] [--json]`.
func (c *CLI) cmdFork(args []string) int {
	var target, beforeTurn, title, prompt string
	var last, openTUI, asJSON bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference fork: %s requires a value\n", key)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference fork [<id|name>] [--last] [--before-turn <turn_id>] [--name <title>] [-p <prompt>] [--open] [--json]")
			return ExitOK
		case a == "--last":
			last = true
		case a == "--open":
			openTUI = true
		case a == "--json":
			asJSON = true
		case key == "--before-turn":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			beforeTurn = v
		case key == "--name":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			title = v
		case key == "-p" || key == "--prompt":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			prompt = v
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference fork: unknown flag %q\n", a)
				return ExitUsage
			}
			if target == "" {
				target = a
			}
		}
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}

	root := projectDir()
	srcID := ""
	if target != "" {
		src, err := st.ResolveSession(target, root, true)
		if err != nil {
			st.Close()
			fmt.Fprintf(c.err(), "afference fork: %v\n", err)
			return ExitError
		}
		srcID = src.ID
	} else {
		_ = last
		srcID = latestSessionID(st, root)
		if srcID == "" {
			st.Close()
			fmt.Fprintln(c.err(), "afference fork: no prior session found")
			return ExitError
		}
	}

	forked, err := st.ForkSessionAt(srcID, store.NewUUIDv7(), beforeTurn, title)
	st.Close()
	if err != nil {
		fmt.Fprintf(c.err(), "afference fork: %v\n", err)
		return ExitError
	}

	if prompt != "" {
		flags := &RunFlags{
			Prompt:       prompt,
			Resume:       forked.ID,
			OutputFormat: "text",
		}
		if asJSON {
			flags.OutputFormat = "json"
		}
		_, code := c.RunOnce(context.Background(), cfg, flags)
		return code
	}
	if openTUI {
		trustCfg, trustOK := c.ensureFolderTrust(cfg)
		if !trustOK {
			return ExitError
		}
		if err := tui.RunInteractive(tui.Options{Config: trustCfg, DataDir: c.DataDir, SessionID: forked.ID}); err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return ExitOK
	}
	if asJSON {
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(forked)
		return ExitOK
	}
	fmt.Fprintf(c.out(), "%s\n", forked.ID)
	return ExitOK
}

// cmdArchive implements `afference archive <id|name> [--json]`.
func (c *CLI) cmdArchive(args []string) int {
	return c.cmdArchiveToggle(args, true)
}

// cmdUnarchive implements `afference unarchive <id|name> [--json]`.
func (c *CLI) cmdUnarchive(args []string) int {
	return c.cmdArchiveToggle(args, false)
}

func (c *CLI) cmdArchiveToggle(args []string, archive bool) int {
	verb := "unarchive"
	if archive {
		verb = "archive"
	}
	var target string
	asJSON := false
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintf(c.out(), "usage: afference %s <id|name> [--json]\n", verb)
			return ExitOK
		case a == "--json":
			asJSON = true
		case strings.HasPrefix(a, "-") && len(a) > 1:
			fmt.Fprintf(c.err(), "afference %s: unknown flag %q\n", verb, a)
			return ExitUsage
		case target == "":
			target = a
		}
	}
	if target == "" {
		fmt.Fprintf(c.err(), "afference %s: session id or name required\n", verb)
		return ExitUsage
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}
	defer st.Close()

	sess, err := st.ResolveSession(target, projectDir(), true)
	if err != nil {
		fmt.Fprintf(c.err(), "afference %s: %v\n", verb, err)
		return ExitError
	}
	var res any
	if archive {
		res, err = st.ArchiveSession(sess.ID)
	} else {
		res, err = st.UnarchiveSession(sess.ID)
	}
	if err != nil {
		fmt.Fprintf(c.err(), "afference %s: %v\n", verb, err)
		return ExitError
	}
	if asJSON {
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return ExitOK
	}
	fmt.Fprintf(c.out(), "%s\n", sess.ID)
	return ExitOK
}

// cmdDeleteSession implements top-level `afference delete <id|name> [--force] [--json]`.
func (c *CLI) cmdDeleteSession(args []string) int {
	var target string
	force := false
	asJSON := false
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference delete <id|name> --force [--json]")
			return ExitOK
		case a == "--force":
			force = true
		case a == "--json":
			asJSON = true
		case strings.HasPrefix(a, "-") && len(a) > 1:
			fmt.Fprintf(c.err(), "afference delete: unknown flag %q\n", a)
			return ExitUsage
		case target == "":
			target = a
		}
	}
	if target == "" {
		fmt.Fprintln(c.err(), "afference delete: session id or name required")
		return ExitUsage
	}
	if !force {
		fmt.Fprintln(c.err(), "afference delete: refusing to delete without --force")
		return ExitError
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}
	defer st.Close()

	sess, err := st.ResolveSession(target, projectDir(), true)
	if err != nil {
		fmt.Fprintf(c.err(), "afference delete: %v\n", err)
		return ExitError
	}
	if err := st.DeleteSession(sess.ID); err != nil {
		fmt.Fprintf(c.err(), "afference delete: %v\n", err)
		return ExitError
	}
	if asJSON {
		_ = json.NewEncoder(c.out()).Encode(map[string]any{"deleted": sess.ID})
		return ExitOK
	}
	fmt.Fprintf(c.out(), "deleted %s\n", sess.ID)
	return ExitOK
}

// cmdQueue implements `afference queue --thread <id|name> [--message <text>] [--mode followup|steer] [--resume] [--list] [--clear] [--json]`.
func (c *CLI) cmdQueue(args []string) int {
	var threadRef, msgText, mode string
	var resumeAfter, listOnly, clearAll, asJSON bool
	var positional []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference queue: %s requires a value\n", key)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference queue --thread <id|name> [--message <text>] [--mode followup|steer] [--resume] [--list] [--clear] [--json]")
			return ExitOK
		case a == "--resume":
			resumeAfter = true
		case a == "--list":
			listOnly = true
		case a == "--clear":
			clearAll = true
		case a == "--json":
			asJSON = true
		case key == "--thread" || key == "--session" || key == "-s":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			threadRef = v
		case key == "--message" || key == "-m":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			msgText = v
		case key == "--mode":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			mode = v
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference queue: unknown flag %q\n", a)
				return ExitUsage
			}
			positional = append(positional, a)
		}
	}
	if threadRef == "" && len(positional) > 0 {
		threadRef = positional[0]
		positional = positional[1:]
	}
	if msgText == "" && len(positional) > 0 {
		msgText = strings.Join(positional, " ")
	}
	if threadRef == "" {
		fmt.Fprintln(c.err(), "afference queue: --thread <id|name> required")
		return ExitUsage
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}

	sess, err := st.ResolveSession(threadRef, projectDir(), true)
	if err != nil {
		st.Close()
		fmt.Fprintf(c.err(), "afference queue: %v\n", err)
		return ExitError
	}
	if clearAll {
		n, err := st.ClearQueue(sess.ID)
		st.Close()
		if err != nil {
			fmt.Fprintf(c.err(), "afference queue: %v\n", err)
			return ExitError
		}
		if asJSON {
			_ = json.NewEncoder(c.out()).Encode(map[string]any{"cleared": n})
			return ExitOK
		}
		fmt.Fprintf(c.out(), "cleared %d queued item(s)\n", n)
		return ExitOK
	}

	if msgText != "" && !listOnly {
		qi, err := st.EnqueueItem(sess.ID, msgText, mode)
		if err != nil {
			st.Close()
			fmt.Fprintf(c.err(), "afference queue: %v\n", err)
			return ExitError
		}
		if !resumeAfter {
			st.Close()
			if asJSON {
				_ = json.NewEncoder(c.out()).Encode(qi)
				return ExitOK
			}
			fmt.Fprintf(c.out(), "%s\n", qi.ID)
			return ExitOK
		}
	}

	if resumeAfter {
		if sess.Archived {
			_, _ = st.UnarchiveSession(sess.ID)
		}
		for {
			qi, err := st.PopQueuedItem(sess.ID)
			if err != nil {
				st.Close()
				fmt.Fprintf(c.err(), "afference queue: %v\n", err)
				return ExitError
			}
			if qi == nil {
				break
			}
			st.Close()
			flags := &RunFlags{
				Prompt:       qi.Prompt,
				Resume:       sess.ID,
				OutputFormat: "text",
			}
			if asJSON {
				flags.OutputFormat = "json"
			}
			_, code := c.RunOnce(context.Background(), cfg, flags)
			st, err = store.Open(dbPath(cfg))
			if err != nil {
				// Without a store the item cannot be marked done and the
				// next PopQueuedItem would dereference a nil store.
				fmt.Fprintf(c.err(), "afference queue: reopen store: %v\n", err)
				return ExitError
			}
			if err := st.MarkQueuedDone(qi.ID); err != nil {
				fmt.Fprintf(c.err(), "afference queue: mark %s done: %v\n", qi.ID, err)
			}
			if code != ExitOK {
				st.Close()
				return code
			}
		}
		st.Close()
		return ExitOK
	}

	items, err := st.ListQueue(sess.ID, "")
	st.Close()
	if err != nil {
		fmt.Fprintf(c.err(), "afference queue: %v\n", err)
		return ExitError
	}
	if asJSON {
		if items == nil {
			_ = json.NewEncoder(c.out()).Encode([]struct{}{})
			return ExitOK
		}
		_ = json.NewEncoder(c.out()).Encode(items)
		return ExitOK
	}
	for _, qi := range items {
		fmt.Fprintf(c.out(), "%s\t%s\t%s\trev=%d\t%s\n", qi.ID, qi.Status, qi.Mode, qi.Revision, qi.Prompt)
	}
	return ExitOK
}

// cmdMigrateRollouts implements `afference migrate-rollouts [--apply] [--thread <id>] [--json]`.
func (c *CLI) cmdMigrateRollouts(args []string) int {
	apply := false
	asJSON := false
	var threadIDs []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference migrate-rollouts: %s requires a value\n", key)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference migrate-rollouts [--apply] [--thread <id>] [--json]")
			return ExitOK
		case a == "--apply":
			apply = true
		case a == "--json":
			asJSON = true
		case key == "--thread" || key == "--session" || key == "-s":
			v, ok := nextVal()
			if !ok {
				return ExitUsage
			}
			threadIDs = append(threadIDs, v)
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference migrate-rollouts: unknown flag %q\n", a)
				return ExitUsage
			}
			threadIDs = append(threadIDs, a)
		}
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	st, err := store.Open(dbPath(cfg))
	if err != nil {
		fmt.Fprintf(c.err(), "afference: cannot open database: %v\n", err)
		return ExitError
	}
	defer st.Close()

	rep, err := st.MigrateRollouts(apply, threadIDs)
	if err != nil {
		fmt.Fprintf(c.err(), "afference migrate-rollouts: %v\n", err)
		return ExitError
	}
	if asJSON {
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return ExitOK
	}
	fmt.Fprintf(c.out(), "applied=%v candidates=%d migrated=%d skipped=%d\n",
		rep.Applied, rep.Candidates, rep.Migrated, rep.Skipped)
	return ExitOK
}
