package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// cmdSessions implements `afference sessions` (list/show/fork/archive/unarchive/pin/delete/rename/revert/turns/items/queue/backfill/migrate).
func (c *CLI) cmdSessions(args []string) int {
	var sub string
	var all, archivedOnly, includeArchived, pinnedOnly, force, asJSON, apply, showTurns, showItems, clearQ, listQ bool
	limit := 20
	offset := 0
	var beforeTurn, name, turnID, msgText, mode, threadFilter string
	var positional []string
flagLoop:
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func(flag string) (string, bool) {
			if _, after, ok := strings.Cut(a, "="); ok {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference sessions: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		key := a
		if k, _, ok := strings.Cut(a, "="); ok {
			key = k
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprintln(c.out(), "usage: afference sessions [list|show|search|rename|archive|unarchive|pin|unpin|fork|delete|queue|backfill|migrate] [flags]")
			fmt.Fprintln(c.out(), "Flags: --all, --archived, --pinned, --limit <n>, --offset <n>, --turns, --items, --turn <id>, --before-turn <id>, --name <title>, --message/-m <text>, --mode <m>, --list, --clear, --thread <id>, --apply, --force, --json")
			return ExitOK
		case a == "--":
			rest := args[i+1:]
			if sub == "" && len(rest) > 0 {
				sub = rest[0]
				rest = rest[1:]
			}
			positional = append(positional, rest...)
			break flagLoop
		case a == "--all":
			all = true
			includeArchived = true
		case a == "--archived":
			archivedOnly = true
			includeArchived = true
		case a == "--pinned":
			pinnedOnly = true
		case a == "--turns":
			showTurns = true
		case a == "--items":
			showItems = true
		case a == "--apply":
			apply = true
		case a == "--list":
			listQ = true
		case a == "--clear":
			clearQ = true
		case key == "--limit":
			v, ok := val("--limit")
			if !ok {
				return ExitUsage
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				fmt.Fprintf(c.err(), "afference sessions: invalid --limit %q\n", v)
				return ExitUsage
			}
			limit = n
		case key == "--offset":
			v, ok := val("--offset")
			if !ok {
				return ExitUsage
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				fmt.Fprintf(c.err(), "afference sessions: invalid --offset %q\n", v)
				return ExitUsage
			}
			offset = n
		case key == "--before-turn":
			v, ok := val("--before-turn")
			if !ok {
				return ExitUsage
			}
			beforeTurn = v
		case key == "--name":
			v, ok := val("--name")
			if !ok {
				return ExitUsage
			}
			name = v
		case key == "--turn":
			v, ok := val("--turn")
			if !ok {
				return ExitUsage
			}
			turnID = v
		case key == "--message" || key == "-m":
			v, ok := val(key)
			if !ok {
				return ExitUsage
			}
			msgText = v
		case key == "--mode":
			v, ok := val("--mode")
			if !ok {
				return ExitUsage
			}
			mode = v
		case key == "--thread":
			v, ok := val("--thread")
			if !ok {
				return ExitUsage
			}
			threadFilter = v
		case a == "--force":
			force = true
		case a == "--json":
			asJSON = true
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference sessions: unknown flag %q\n", a)
				return ExitUsage
			}
			if sub == "" {
				sub = a
			} else {
				positional = append(positional, a)
			}
		}
	}
	if sub == "" {
		sub = "list"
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

	project := projectDir()
	switch sub {
	case "list":
		sessions, err := st.ListSessionsWithFilter(store.ListSessionsFilter{
			ProjectDir:      project,
			AllProjects:     all,
			IncludeArchived: includeArchived,
			ArchivedOnly:    archivedOnly,
			PinnedOnly:      pinnedOnly,
			Limit:           limit,
		})
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			for _, s := range sessions {
				_ = enc.Encode(s)
			}
			return ExitOK
		}
		if len(sessions) == 0 {
			fmt.Fprintln(c.out(), "no sessions")
			return ExitOK
		}
		for _, s := range sessions {
			title := s.Title
			if title == "" {
				title = s.Preview
			}
			if title == "" {
				title = "(untitled)"
			}
			var badges []string
			if s.IsPinned {
				badges = append(badges, "pinned")
			}
			if s.Archived {
				badges = append(badges, "archived")
			}
			if s.ForkedFromID != "" {
				badges = append(badges, "fork")
			}
			badgeStr := ""
			if len(badges) > 0 {
				badgeStr = " [" + strings.Join(badges, ",") + "]"
			}
			cost := fmt.Sprintf("$%.4f", s.Cost)
			if s.PricingUnknown {
				cost = "unknown"
			}
			fmt.Fprintf(c.out(), "%s  %s  %s%s  in=%d out=%d cost=%s\n",
				s.ID, time.UnixMilli(s.TimeUpdated).Format("2006-01-02 15:04"), title, badgeStr,
				s.PromptTokens, s.CompletionTokens, cost)
		}
		return ExitOK
	case "show":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions show: session id required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		history, err := st.History(sess.ID, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		payload := map[string]any{"session": sess, "messages": history}
		if showTurns {
			if tp, terr := st.ListTurns(sess.ID, limit, offset); terr == nil {
				payload["turns"] = tp
			}
		}
		if showItems {
			if ip, ierr := st.ListItems(sess.ID, turnID, limit, offset); ierr == nil {
				payload["items"] = ip
			}
		}
		if children, cerr := st.ListSpawnChildren(sess.ID); cerr == nil && len(children) > 0 {
			payload["spawn_children"] = children
		}
		if q, qerr := st.ListQueue(sess.ID, "pending"); qerr == nil && len(q) > 0 {
			payload["queued_items"] = q
		}
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(payload)
		return ExitOK
	case "fork":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions fork: session id required")
			return ExitUsage
		}
		src, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		forked, err := st.ForkSessionAt(src.ID, store.NewUUIDv7(), beforeTurn, name)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(forked)
			return ExitOK
		}
		fmt.Fprintf(c.out(), "%s\n", forked.ID)
		return ExitOK
	case "archive":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions archive: session id or name required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		arch, err := st.ArchiveSession(sess.ID)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return c.printSessionJSONOrID(arch, asJSON)
	case "unarchive":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions unarchive: session id or name required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		restored, err := st.UnarchiveSession(sess.ID)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return c.printSessionJSONOrID(restored, asJSON)
	case "pin", "unpin":
		if len(positional) == 0 {
			fmt.Fprintf(c.err(), "afference sessions %s: session id or name required\n", sub)
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		updated, err := st.PinSession(sess.ID, sub == "pin")
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return c.printSessionJSONOrID(updated, asJSON)
	case "rename":
		if len(positional) < 2 {
			fmt.Fprintln(c.err(), "afference sessions rename: usage: afference sessions rename <id|name> <title>")
			return ExitUsage
		}
		title := strings.TrimSpace(strings.Join(positional[1:], " "))
		if title == "" {
			fmt.Fprintln(c.err(), "afference sessions rename: title cannot be empty")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if err := st.SetTitle(sess.ID, title, time.Now().UnixMilli()); err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return ExitOK
	case "revert":
		if len(positional) == 0 || beforeTurn == "" {
			fmt.Fprintln(c.err(), "afference sessions revert: usage: afference sessions revert <id|name> --before-turn <turn_id>")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		n, err := st.RevertSession(sess.ID, beforeTurn)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			_ = json.NewEncoder(c.out()).Encode(map[string]any{"sessionID": sess.ID, "revertedTurns": n})
			return ExitOK
		}
		fmt.Fprintf(c.out(), "reverted %d turn(s) from %s\n", n, sess.ID)
		return ExitOK
	case "turns":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions turns: session id or name required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		page, err := st.ListTurns(sess.ID, limit, offset)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(page)
			return ExitOK
		}
		for _, t := range page.Turns {
			fmt.Fprintf(c.out(), "%d\t%s\t%s\t%s\n", t.Ordinal, t.TurnID, t.Status, t.UserInput)
		}
		return ExitOK
	case "items":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions items: session id or name required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		page, err := st.ListItems(sess.ID, turnID, limit, offset)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(page)
			return ExitOK
		}
		for _, it := range page.Items {
			fmt.Fprintf(c.out(), "%d\t%s\t%s/%s\t%s\n", it.RolloutOrdinal, it.ItemID, it.Role, it.ItemType, it.Content)
		}
		return ExitOK
	case "queue":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions queue: session id or name required")
			return ExitUsage
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if clearQ {
			n, err := st.ClearQueue(sess.ID)
			if err != nil {
				fmt.Fprintf(c.err(), "afference: %v\n", err)
				return ExitError
			}
			if asJSON {
				_ = json.NewEncoder(c.out()).Encode(map[string]any{"sessionID": sess.ID, "cleared": n})
				return ExitOK
			}
			fmt.Fprintf(c.out(), "cleared %d queued item(s)\n", n)
			return ExitOK
		}
		if msgText == "" && len(positional) > 1 {
			msgText = strings.Join(positional[1:], " ")
		}
		if msgText != "" && !listQ {
			qi, err := st.EnqueueItem(sess.ID, msgText, mode)
			if err != nil {
				fmt.Fprintf(c.err(), "afference: %v\n", err)
				return ExitError
			}
			if asJSON {
				_ = json.NewEncoder(c.out()).Encode(qi)
				return ExitOK
			}
			fmt.Fprintf(c.out(), "%s\n", qi.ID)
			return ExitOK
		}
		items, err := st.ListQueue(sess.ID, "")
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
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
	case "backfill":
		rep, err := st.BackfillFromRollouts()
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(rep)
			return ExitOK
		}
		fmt.Fprintf(c.out(), "scanned=%d imported=%d turns=%d items=%d\n",
			rep.SessionsScanned, rep.SessionsImported, rep.TurnsProjected, rep.ItemsProjected)
		return ExitOK
	case "migrate":
		var ids []string
		if threadFilter != "" {
			ids = append(ids, threadFilter)
		}
		ids = append(ids, positional...)
		rep, err := st.MigrateRollouts(apply, ids)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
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
	case "delete":
		if len(positional) == 0 {
			fmt.Fprintln(c.err(), "afference sessions delete: session id required")
			return ExitUsage
		}
		if !force {
			fmt.Fprintln(c.err(), "afference sessions delete: refusing to delete without --force")
			return ExitError
		}
		sess, err := st.ResolveSession(positional[0], project, true)
		if err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		if err := st.DeleteSession(sess.ID); err != nil {
			fmt.Fprintf(c.err(), "afference: %v\n", err)
			return ExitError
		}
		return ExitOK
	default:
		fmt.Fprintf(c.err(), "afference sessions: unknown subcommand %q\n", sub)
		return ExitUsage
	}
}

func (c *CLI) printSessionJSONOrID(sess *schema.Session, asJSON bool) int {
	if asJSON {
		enc := json.NewEncoder(c.out())
		enc.SetIndent("", "  ")
		_ = enc.Encode(sess)
		return ExitOK
	}
	fmt.Fprintf(c.out(), "%s\n", sess.ID)
	return ExitOK
}

var _ = schema.Session{}
