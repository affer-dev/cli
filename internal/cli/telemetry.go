package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/telemetry"
)

// newTelemetry builds a Recorder honoring config, env overrides, and --no-telemetry.
func (c *CLI) newTelemetry(cfg *config.Config) *telemetry.Recorder {
	if c != nil && (c.NoTelemetry || c.Offline) {
		return nil
	}
	if cfg != nil && cfg.Offline {
		return nil
	}
	var tcfg *config.TelemetryConfig
	if cfg != nil {
		cp := cfg.Telemetry
		tcfg = &cp
	}
	return telemetry.NewRecorder(tcfg, c.effectiveDataDir(cfg), Version)
}

// maybeTelemetryNotice prints the one-time default-on disclosure to stderr.
// TUI sessions surface the same notice in-transcript from tui.NewApp.
func (c *CLI) maybeTelemetryNotice() {
	if c == nil || c.NoTelemetry || c.Offline {
		return
	}
	cfg, err := c.loadConfig()
	if err != nil || (cfg != nil && cfg.Offline) {
		return
	}
	rec := telemetry.NewRecorder(&cfg.Telemetry, c.effectiveDataDir(cfg), Version)
	if !rec.NoticePending() {
		return
	}
	rec.MarkNoticeShown()
	fmt.Fprintf(c.err(), "afference: %s\n", telemetry.DefaultNotice)
}

func (c *CLI) finishCommandTelemetry(cmd string, exitCode int, start time.Time, headless bool, skipRecord bool) {
	if c == nil || c.NoTelemetry || c.Offline || skipRecord {
		if c != nil && c.telemetry != nil {
			c.telemetry.Close()
		}
		return
	}
	rec := c.telemetry
	if rec == nil {
		cfg, err := c.loadConfig()
		if err != nil || (cfg != nil && cfg.Offline) {
			return
		}
		rec = c.newTelemetry(cfg)
	}
	if rec == nil || !rec.Enabled() {
		return
	}
	rec.RecordCLICommand(cmd, exitCode, time.Since(start), headless)
	rec.Close()
}

const telemetryUsage = "usage: afference telemetry <status|enable|disable|stats|inspect|clear|flush> [--mode local|remote] [--endpoint <url>] [--days <n>] [--model <m>] [--provider <p>] [--limit <n>] [--global] [--json]\n"

// cmdTelemetry implements `afference telemetry <status|enable|disable|stats|inspect|clear|flush>`.
func (c *CLI) cmdTelemetry(args []string) (int, bool) {
	var sub, mode, endpoint, modelFilter, provFilter string
	var globalOnly, asJSON, force bool
	days := 0
	limit := 0
	var positional []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		key, after, hasEq := strings.Cut(a, "=")
		nextVal := func(flag string) (string, bool) {
			if hasEq {
				return after, true
			}
			if i+1 >= len(args) {
				fmt.Fprintf(c.err(), "afference telemetry: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		parseInt := func(flag string) (int, bool) {
			v, ok := nextVal(flag)
			if !ok {
				return 0, false
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				fmt.Fprintf(c.err(), "afference telemetry: invalid %s %q\n", flag, v)
				return 0, false
			}
			return n, true
		}
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprint(c.out(), telemetryUsage)
			return ExitOK, false
		case a == "--global":
			globalOnly = true
		case a == "--json":
			asJSON = true
		case a == "--force":
			force = true
		case key == "--mode":
			v, ok := nextVal("--mode")
			if !ok {
				return ExitUsage, false
			}
			mode = strings.ToLower(strings.TrimSpace(v))
		case key == "--endpoint":
			v, ok := nextVal("--endpoint")
			if !ok {
				return ExitUsage, false
			}
			endpoint = strings.TrimSpace(v)
		case key == "--model":
			v, ok := nextVal("--model")
			if !ok {
				return ExitUsage, false
			}
			modelFilter = strings.TrimSpace(v)
		case key == "--provider":
			v, ok := nextVal("--provider")
			if !ok {
				return ExitUsage, false
			}
			provFilter = strings.TrimSpace(v)
		case key == "--days":
			n, ok := parseInt("--days")
			if !ok {
				return ExitUsage, false
			}
			days = n
		case key == "--limit":
			n, ok := parseInt("--limit")
			if !ok {
				return ExitUsage, false
			}
			limit = n
		default:
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				fmt.Fprintf(c.err(), "afference telemetry: unknown flag %q\n", a)
				return ExitUsage, false
			}
			if sub == "" {
				sub = a
			} else {
				positional = append(positional, a)
			}
		}
	}
	if sub == "help" {
		fmt.Fprint(c.out(), telemetryUsage)
		return ExitOK, false
	}
	if sub == "" {
		sub = "status"
	}
	if len(positional) > 0 {
		fmt.Fprintf(c.err(), "afference telemetry %s: unexpected argument %q\n", sub, positional[0])
		return ExitUsage, false
	}

	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError, false
	}
	dataDir := c.effectiveDataDir(cfg)
	eventsPath := paths.TelemetryEventsPath(dataDir)
	var tcfg *config.TelemetryConfig
	if cfg != nil {
		tcfg = &cfg.Telemetry
	}
	pol := telemetry.ResolvePolicy(tcfg)
	if c.NoTelemetry {
		pol.Enabled = false
		pol.Mode = telemetry.ModeOff
		pol.DisabledBy = "--no-telemetry"
	} else if c.Offline || cfg.Offline {
		pol.Enabled = false
		pol.Mode = telemetry.ModeOff
		pol.Endpoint = ""
		pol.DisabledBy = "offline"
	}

	switch sub {
	case "status":
		storedCount := 0
		var sizeBytes int64
		if info, statErr := os.Stat(eventsPath); statErr == nil {
			sizeBytes = info.Size()
		}
		if evs, rerr := telemetry.ReadEvents(eventsPath); rerr == nil {
			storedCount = len(evs)
		}
		installID := ""
		if b, rerr := os.ReadFile(paths.TelemetryInstallIDPath(dataDir)); rerr == nil {
			installID = strings.TrimSpace(string(b))
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"policy":      pol,
				"eventsPath":  eventsPath,
				"storedCount": storedCount,
				"sizeBytes":   sizeBytes,
				"installId":   installID,
			})
			return ExitOK, false
		}
		fmt.Fprintf(c.out(), "Enabled:     %v\nMode:        %s\nEndpoint:    %s\nEvents Path: %s (%d events, %d bytes)\nInstall ID:  %s\n",
			pol.Enabled, pol.Mode, nonEmptyCLI(pol.Endpoint, "-"), eventsPath, storedCount, sizeBytes, nonEmptyCLI(installID, "(not generated)"))
		if pol.DisabledBy != "" && pol.DisabledBy != "config" {
			fmt.Fprintf(c.out(), "Override:    disabled by %s\n", pol.DisabledBy)
		}
		fmt.Fprintln(c.out(), "Toggle:      /telemetry off in the TUI, or afference telemetry disable --global")
		return ExitOK, false

	case "enable":
		if mode == "" {
			if endpoint != "" || strings.TrimSpace(cfg.Telemetry.Endpoint) != "" {
				mode = telemetry.ModeRemote
			} else {
				mode = telemetry.ModeLocal
			}
		}
		if mode != telemetry.ModeLocal && mode != telemetry.ModeRemote {
			fmt.Fprintf(c.err(), "afference telemetry enable: invalid --mode %q (want local|remote)\n", mode)
			return ExitUsage, false
		}
		if endpoint != "" {
			u, uerr := url.Parse(endpoint)
			if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				fmt.Fprintf(c.err(), "afference telemetry enable: invalid --endpoint %q (want http:// or https:// URL with host)\n", endpoint)
				return ExitUsage, false
			}
		}
		if (cfg.Offline || c.Offline || pol.DisabledBy == "AFFER_OFFLINE") && mode == telemetry.ModeRemote {
			fmt.Fprintln(c.err(), "afference telemetry enable: remote telemetry is blocked in offline mode")
			return ExitError, false
		}
		target := c.resolveWritableConfigPath(globalOnly)
		updates := []configKeyUpdate{
			{Key: "telemetry.enabled", Value: true},
			{Key: "telemetry.mode", Value: mode},
		}
		if endpoint != "" {
			updates = append(updates, configKeyUpdate{Key: "telemetry.endpoint", Value: endpoint})
		}
		if err := c.writeConfigKeys(target, updates...); err != nil {
			fmt.Fprintf(c.err(), "afference telemetry enable: %v\n", err)
			return ExitError, false
		}
		effEndpoint := nonEmptyCLI(endpoint, cfg.Telemetry.Endpoint)
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"enabled":  true,
				"mode":     mode,
				"endpoint": effEndpoint,
				"config":   target,
			})
			return ExitOK, false
		}
		fmt.Fprintf(c.out(), "Telemetry enabled (mode=%s) in %s\n", mode, target)
		if effEndpoint != "" {
			fmt.Fprintf(c.out(), "Endpoint: %s\n", effEndpoint)
		} else if mode == telemetry.ModeRemote {
			fmt.Fprintln(c.out(), "Note: mode=remote selected without an endpoint; recording locally until --endpoint or telemetry.endpoint is set")
		}
		return ExitOK, false

	case "disable":
		target := c.resolveWritableConfigPath(globalOnly)
		if err := c.writeConfigKeys(target,
			configKeyUpdate{Key: "telemetry.enabled", Value: false},
			configKeyUpdate{Key: "telemetry.mode", Value: telemetry.ModeOff},
		); err != nil {
			fmt.Fprintf(c.err(), "afference telemetry disable: %v\n", err)
			return ExitError, true
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"enabled": false, "mode": telemetry.ModeOff, "config": target})
			return ExitOK, true
		}
		fmt.Fprintf(c.out(), "Telemetry disabled in %s\n", target)
		return ExitOK, true

	case "stats", "usage":
		rep, err := telemetry.Summarize(eventsPath, telemetry.StatsOptions{
			SinceDays: days,
			Model:     modelFilter,
			Provider:  provFilter,
		})
		if err != nil {
			fmt.Fprintf(c.err(), "afference telemetry stats: %v\n", err)
			return ExitError, false
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(rep)
			return ExitOK, false
		}
		c.printTelemetryStats(rep)
		return ExitOK, false

	case "inspect":
		events, err := telemetry.Inspect(eventsPath, limit)
		if err != nil {
			fmt.Fprintf(c.err(), "afference telemetry inspect: %v\n", err)
			return ExitError, false
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"eventsPath": eventsPath, "events": events})
			return ExitOK, false
		}
		if len(events) == 0 {
			fmt.Fprintf(c.out(), "no telemetry events stored at %s\n", eventsPath)
			return ExitOK, false
		}
		fmt.Fprintf(c.out(), "Recent telemetry events (%d shown from %s):\n", len(events), eventsPath)
		for _, ev := range events {
			detail := telemetryEventDetail(ev)
			fmt.Fprintf(c.out(), "  %s  %-14s  %s/%s  %s\n",
				formatUnixMs(ev.Timestamp), ev.Type, ev.OS, ev.Arch, detail)
		}
		return ExitOK, false

	case "clear":
		_ = force
		removed, err := telemetry.Clear(eventsPath)
		if err != nil {
			fmt.Fprintf(c.err(), "afference telemetry clear: %v\n", err)
			return ExitError, true
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"eventsPath": eventsPath, "cleared": removed})
			return ExitOK, true
		}
		if removed {
			fmt.Fprintf(c.out(), "Cleared local telemetry log: %s\n", eventsPath)
		} else {
			fmt.Fprintf(c.out(), "No telemetry log at %s\n", eventsPath)
		}
		return ExitOK, true

	case "flush":
		if cfg.Offline || c.Offline || pol.DisabledBy == "offline" || pol.DisabledBy == "AFFER_OFFLINE" {
			fmt.Fprintln(c.err(), "afference telemetry flush: blocked in offline mode")
			return ExitError, false
		}
		if pol.DisabledBy == "DO_NOT_TRACK" || pol.DisabledBy == "AFFER_TELEMETRY" || pol.DisabledBy == "--no-telemetry" {
			fmt.Fprintf(c.err(), "afference telemetry flush: blocked because telemetry is disabled by %s\n", pol.DisabledBy)
			return ExitError, false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sent, err := telemetry.ExportLocalFile(ctx, &cfg.Telemetry, eventsPath, Version)
		if err != nil {
			fmt.Fprintf(c.err(), "afference telemetry flush: %v\n", err)
			return ExitError, false
		}
		if asJSON {
			enc := json.NewEncoder(c.out())
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"sent": sent, "endpoint": pol.Endpoint})
			return ExitOK, false
		}
		fmt.Fprintf(c.out(), "Exported %d telemetry event(s) to %s\n", sent, pol.Endpoint)
		return ExitOK, false

	default:
		fmt.Fprint(c.err(), telemetryUsage)
		return ExitUsage, false
	}
}

func (c *CLI) printTelemetryStats(rep *telemetry.LocalReport) {
	if rep.TotalEvents == 0 {
		fmt.Fprintf(c.out(), "No telemetry events found at %s (run `afference telemetry enable` to start local tracking)\n", rep.EventsPath)
		return
	}
	fmt.Fprintf(c.out(), "Telemetry Summary (%s · %d events)\n", rep.EventsPath, rep.TotalEvents)
	fmt.Fprintf(c.out(), "Usage:     turns=%d (ephemeral=%d)  in=%d  out=%d  cache=%d  cost=$%.4f\n",
		rep.TotalTurns, rep.EphemeralTurns, rep.InputTokens, rep.OutputTokens, rep.CacheTokens, rep.TotalCostUSD)

	if len(rep.ByModel) > 0 {
		fmt.Fprintln(c.out(), "\nBy Model:")
		for _, m := range rep.ByModel {
			fmt.Fprintf(c.out(), "  %-36s turns=%-4d err=%-3d avg=%dms cost=$%.4f\n",
				m.Model, m.Turns, m.ErrorTurns, m.AvgTurnMs, m.CostUSD)
		}
	}
	if len(rep.ByWeek) > 0 {
		fmt.Fprintln(c.out(), "\nBy Week:")
		for _, w := range rep.ByWeek {
			fmt.Fprintf(c.out(), "  %-10s turns=%-4d tokens=%-9d signals=%-3d cost=$%.4f\n",
				w.Week, w.Turns, w.TotalTokens, w.Signals, w.CostUSD)
		}
	}
	if len(rep.Providers) > 0 {
		fmt.Fprintln(c.out(), "\nProvider Reliability:")
		for _, p := range rep.Providers {
			fmt.Fprintf(c.out(), "  %-14s calls=%-4d ok=%-4d 401=%-2d 429=%-2d 5xx=%-2d drops=%-2d err=%.1f%% avg=%dms p95=%dms\n",
				p.Provider, p.Calls, p.OKCount, p.HTTP401, p.HTTP429, p.HTTP5xx, p.StreamDrops, p.ErrorRate*100, p.AvgLatencyMs, p.P95LatencyMs)
		}
	}
	if len(rep.CLICommands) > 0 || len(rep.SlashCommands) > 0 {
		fmt.Fprintln(c.out(), "\nWorkflows:")
		for _, cstat := range rep.CLICommands {
			fmt.Fprintf(c.out(), "  cli   %-14s count=%-4d errors=%-3d avg=%dms\n",
				cstat.Name, cstat.Count, cstat.Errors, cstat.AvgDurMs)
		}
		for _, sstat := range rep.SlashCommands {
			fmt.Fprintf(c.out(), "  slash %-14s count=%-4d\n", sstat.Name, sstat.Count)
		}
	}
	if len(rep.Hotspots) > 0 {
		fmt.Fprintln(c.out(), "\nTop Failure Hotspots:")
		for i, h := range rep.Hotspots {
			if i >= 10 {
				break
			}
			fmt.Fprintf(c.out(), "  %-18s model=%-12s tool=%-8s os=%-8s count=%d\n",
				h.FailureClass, h.ModelFamily, nonEmptyCLI(h.Tool, "-"), h.OS, h.Count)
		}
	}
}

func telemetryEventDetail(ev telemetry.Event) string {
	switch ev.Type {
	case telemetry.EventCLICommand:
		code := 0
		if ev.ExitCode != nil {
			code = *ev.ExitCode
		}
		return fmt.Sprintf("cmd=%s exit=%d %dms", ev.Command, code, ev.DurationMs)
	case telemetry.EventSlashCommand:
		return fmt.Sprintf("slash=%s surface=%s", ev.SlashCommand, ev.Surface)
	case telemetry.EventProviderCall:
		return fmt.Sprintf("provider=%s model=%s status=%d kind=%s %dms",
			ev.Provider, ev.ModelID, ev.HTTPStatus, ev.ErrorKind, ev.LatencyMs)
	case telemetry.EventTurnUsage:
		return fmt.Sprintf("model=%s/%s hrn=%s status=%s in=%d out=%d $%.4f",
			ev.Provider, ev.ModelID, nonEmptyCLI(ev.HarnessVersion, "-"), ev.TurnStatus, ev.InputTokens, ev.OutputTokens, ev.CostUSD)
	case telemetry.EventFailureSignal:
		return fmt.Sprintf("class=%s model=%s tool=%s hrn=%s",
			ev.FailureClass, ev.ModelFamily, nonEmptyCLI(ev.Tool, "-"), nonEmptyCLI(ev.HarnessVersion, "-"))
	default:
		return ev.Type
	}
}

func formatTelemetryDoctorDetail(cfg *config.Config, dataDir string, disabledByFlag bool) (status, detail string) {
	if disabledByFlag {
		return "PASS", "disabled (--no-telemetry)"
	}
	if cfg != nil && cfg.Offline {
		return "PASS", "disabled (offline mode)"
	}
	var tcfg *config.TelemetryConfig
	if cfg != nil {
		tcfg = &cfg.Telemetry
	}
	pol := telemetry.ResolvePolicy(tcfg)
	if !pol.Enabled {
		if pol.DisabledBy != "" && pol.DisabledBy != "config" {
			return "PASS", "disabled by " + pol.DisabledBy
		}
		return "PASS", "disabled (opt-in via `afference telemetry enable`)"
	}
	evPath := paths.TelemetryEventsPath(dataDir)
	count := 0
	if evs, err := telemetry.ReadEvents(evPath); err == nil {
		count = len(evs)
	}
	if pol.Mode == telemetry.ModeRemote && pol.Endpoint == "" {
		return "WARN", fmt.Sprintf("mode=remote without telemetry.endpoint; buffering locally (%d events)", count)
	}
	if pol.Mode == telemetry.ModeRemote {
		return "PASS", fmt.Sprintf("remote -> %s (%d local events)", pol.Endpoint, count)
	}
	return "PASS", fmt.Sprintf("local (%d events in %s)", count, evPath)
}

func formatUnixMs(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
}

func nonEmptyCLI(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
