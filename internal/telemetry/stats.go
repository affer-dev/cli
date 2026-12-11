package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// StatsOptions narrows local telemetry summaries.
type StatsOptions struct {
	SinceDays int
	Model     string
	Provider  string
}

// ModelUsageStat aggregates cross-project turns, tokens, and spend per model.
type ModelUsageStat struct {
	Model        string  `json:"model"`
	Turns        int     `json:"turns"`
	ErrorTurns   int     `json:"errorTurns"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CacheTokens  int64   `json:"cacheTokens"`
	CostUSD      float64 `json:"costUsd"`
	AvgTurnMs    int64   `json:"avgTurnMs"`
}

// WeekUsageStat tracks weekly spend, turns, and friction signals.
type WeekUsageStat struct {
	Week        string  `json:"week"`
	Turns       int     `json:"turns"`
	TotalTokens int64   `json:"totalTokens"`
	CostUSD     float64 `json:"costUsd"`
	Signals     int     `json:"signals"`
}

// ProviderHealthStat summarizes reliability and latency for one provider.
type ProviderHealthStat struct {
	Provider     string  `json:"provider"`
	Calls        int     `json:"calls"`
	OKCount      int     `json:"okCount"`
	HTTP401      int     `json:"http401"`
	HTTP429      int     `json:"http429"`
	HTTP5xx      int     `json:"http5xx"`
	StreamDrops  int     `json:"streamDrops"`
	OtherErrors  int     `json:"otherErrors"`
	ErrorRate    float64 `json:"errorRate"`
	AvgLatencyMs int64   `json:"avgLatencyMs"`
	P95LatencyMs int64   `json:"p95LatencyMs"`
}

// CommandStat summarizes CLI or slash command frequency and duration.
type CommandStat struct {
	Name     string `json:"name"`
	Count    int    `json:"count"`
	Errors   int    `json:"errors,omitempty"`
	AvgDurMs int64  `json:"avgDurMs,omitempty"`
}

// HotspotStat aggregates failure hotspots by class, model family, tool, and OS.
type HotspotStat struct {
	FailureClass    string `json:"failureClass"`
	ModelFamily     string `json:"modelFamily"`
	Tool            string `json:"tool,omitempty"`
	OS              string `json:"os"`
	Count           int    `json:"count"`
	SampleSignature string `json:"sampleSignature,omitempty"`
}

// LocalReport summarizes all offline JSONL telemetry for usage, reliability, and failure hotspots.
type LocalReport struct {
	EventsPath      string               `json:"eventsPath"`
	TotalEvents     int                  `json:"totalEvents"`
	WindowDays      int                  `json:"windowDays,omitempty"`
	OldestAt        int64                `json:"oldestAt,omitempty"`
	NewestAt        int64                `json:"newestAt,omitempty"`
	TotalTurns      int                  `json:"totalTurns"`
	EphemeralTurns  int                  `json:"ephemeralTurns"`
	InputTokens     int64                `json:"inputTokens"`
	OutputTokens    int64                `json:"outputTokens"`
	CacheTokens     int64                `json:"cacheTokens"`
	TotalCostUSD    float64              `json:"totalCostUsd"`
	TotalSignals    int                  `json:"totalSignals"`
	HeadlessRuns    int                  `json:"headlessRuns"`
	InteractiveRuns int                  `json:"interactiveRuns"`
	ByModel         []ModelUsageStat     `json:"byModel,omitempty"`
	ByWeek          []WeekUsageStat      `json:"byWeek,omitempty"`
	Providers       []ProviderHealthStat `json:"providers,omitempty"`
	CLICommands     []CommandStat        `json:"cliCommands,omitempty"`
	SlashCommands   []CommandStat        `json:"slashCommands,omitempty"`
	Platforms       []CommandStat        `json:"platforms,omitempty"`
	Versions        []CommandStat        `json:"versions,omitempty"`
	Hotspots        []HotspotStat        `json:"hotspots,omitempty"`
}

const maxTelemetryLineBytes = 4 * 1024 * 1024

// readBoundedLine reads a single '\n'-delimited line up to maxBytes. If a line
// exceeds maxBytes, the remainder of that line is discarded cleanly until '\n'
// (or EOF) and oversized=true is returned so subsequent lines can still be read.
func readBoundedLine(r *bufio.Reader, maxBytes int) (line []byte, oversized bool, err error) {
	chunk, err := r.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return chunk, false, err
	}
	var buf []byte
	if len(chunk) > maxBytes {
		oversized = true
	} else {
		buf = append(buf, chunk...)
	}
	for err == bufio.ErrBufferFull {
		chunk, err = r.ReadSlice('\n')
		if !oversized {
			if len(buf)+len(chunk) > maxBytes {
				oversized = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
	}
	if oversized {
		return nil, true, err
	}
	return buf, false, err
}

// ReadEvents reads stored JSONL telemetry oldest-first, including one rotated .1 archive if present.
func ReadEvents(eventsPath string) ([]Event, error) {
	if strings.TrimSpace(eventsPath) == "" {
		return nil, nil
	}
	var out []Event
	for _, p := range []string{eventsPath + ".1", eventsPath} {
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("telemetry: open %s: %w", p, err)
		}
		r := bufio.NewReaderSize(f, 64*1024)
		var readErr error
		for {
			rawLine, oversized, lerr := readBoundedLine(r, maxTelemetryLineBytes)
			if !oversized {
				ln := bytes.TrimSpace(rawLine)
				if len(ln) > 0 {
					var ev Event
					if json.Unmarshal(ln, &ev) == nil {
						out = append(out, ev)
					}
				}
			}
			if lerr != nil {
				if !errors.Is(lerr, io.EOF) {
					readErr = lerr
				}
				break
			}
		}
		_ = f.Close()
		if readErr != nil {
			return nil, fmt.Errorf("telemetry: scan %s: %w", p, readErr)
		}
	}
	return out, nil
}

// Inspect returns up to limit most recent telemetry events (newest first).
func Inspect(eventsPath string, limit int) ([]Event, error) {
	events, err := ReadEvents(eventsPath)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if len(events) > limit {
		events = events[len(events)-limit:]
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

// Clear removes local telemetry JSONL log and rotated backup if present.
func Clear(eventsPath string) (bool, error) {
	removed := false
	for _, p := range []string{eventsPath, eventsPath + ".1"} {
		if strings.TrimSpace(p) == "" {
			continue
		}
		err := os.Remove(p)
		if err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
	}
	return removed, nil
}

// Summarize aggregates local telemetry into spend, reliability, feature, and hotspot views.
func Summarize(eventsPath string, opts StatsOptions) (*LocalReport, error) {
	all, err := ReadEvents(eventsPath)
	if err != nil {
		return nil, err
	}
	rep := &LocalReport{
		EventsPath: eventsPath,
		WindowDays: opts.SinceDays,
	}

	var minTS int64
	if opts.SinceDays > 0 {
		minTS = time.Now().Add(-time.Duration(opts.SinceDays) * 24 * time.Hour).UnixMilli()
	}
	modelFilter := strings.ToLower(strings.TrimSpace(opts.Model))
	provFilter := strings.ToLower(strings.TrimSpace(opts.Provider))

	type modelAcc struct {
		ModelUsageStat
		durSum int64
	}
	type provAcc struct {
		ProviderHealthStat
		latencies []int64
		latSum    int64
	}
	models := map[string]*modelAcc{}
	weeks := map[string]*WeekUsageStat{}
	provs := map[string]*provAcc{}
	cliCmds := map[string]*cmdAcc{}
	slashCmds := map[string]*cmdAcc{}
	platforms := map[string]*cmdAcc{}
	versions := map[string]*cmdAcc{}
	hotspots := map[string]*HotspotStat{}

	for _, ev := range all {
		if minTS > 0 && ev.Timestamp > 0 && ev.Timestamp < minTS {
			continue
		}
		if provFilter != "" && (ev.Provider == "" || !strings.EqualFold(ev.Provider, provFilter)) {
			continue
		}
		if modelFilter != "" {
			var modelTarget string
			if ev.ModelID != "" {
				modelTarget = strings.ToLower(formatModelRef(ev.Provider, ev.ModelID))
			} else if ev.ModelFamily != "" {
				modelTarget = strings.ToLower(ev.ModelFamily)
			}
			if modelTarget == "" || !strings.Contains(modelTarget, modelFilter) {
				continue
			}
		}

		rep.TotalEvents++
		if ev.Timestamp > 0 {
			if rep.OldestAt == 0 || ev.Timestamp < rep.OldestAt {
				rep.OldestAt = ev.Timestamp
			}
			if ev.Timestamp > rep.NewestAt {
				rep.NewestAt = ev.Timestamp
			}
		}

		platKey := nonEmpty(ev.OS, "unknown") + "/" + nonEmpty(ev.Arch, "unknown")
		incCmd(platforms, platKey, 0, false)
		if ev.CLIVersion != "" {
			incCmd(versions, ev.CLIVersion, 0, false)
		}

		weekKey := isoWeekKey(ev.Timestamp)

		switch ev.Type {
		case EventCLICommand:
			isErr := ev.ExitCode != nil && *ev.ExitCode != 0
			incCmd(cliCmds, nonEmpty(ev.Command, "(root)"), ev.DurationMs, isErr)
			if ev.Headless {
				rep.HeadlessRuns++
			} else {
				rep.InteractiveRuns++
			}

		case EventSlashCommand:
			incCmd(slashCmds, nonEmpty(ev.SlashCommand, "/unknown"), 0, false)

		case EventProviderCall:
			pName := nonEmpty(ev.Provider, "unknown")
			pa := provs[pName]
			if pa == nil {
				pa = &provAcc{ProviderHealthStat: ProviderHealthStat{Provider: pName}}
				provs[pName] = pa
			}
			pa.Calls++
			pa.latSum += ev.LatencyMs
			pa.latencies = append(pa.latencies, ev.LatencyMs)
			switch ev.ErrorKind {
			case "", "ok":
				pa.OKCount++
			case "http_401":
				pa.HTTP401++
			case "http_429":
				pa.HTTP429++
			case "http_5xx":
				pa.HTTP5xx++
			case "stream_drop":
				pa.StreamDrops++
			default:
				pa.OtherErrors++
			}

		case EventTurnUsage:
			rep.TotalTurns++
			if ev.Ephemeral {
				rep.EphemeralTurns++
			}
			rep.InputTokens += ev.InputTokens
			rep.OutputTokens += ev.OutputTokens
			rep.CacheTokens += ev.CacheTokens
			rep.TotalCostUSD += ev.CostUSD

			mName := formatModelRef(ev.Provider, ev.ModelID)
			ma := models[mName]
			if ma == nil {
				ma = &modelAcc{ModelUsageStat: ModelUsageStat{Model: mName}}
				models[mName] = ma
			}
			ma.Turns++
			ma.InputTokens += ev.InputTokens
			ma.OutputTokens += ev.OutputTokens
			ma.CacheTokens += ev.CacheTokens
			ma.CostUSD += ev.CostUSD
			ma.durSum += ev.DurationMs
			if ev.TurnStatus != "" && ev.TurnStatus != "done" {
				ma.ErrorTurns++
			}

			wk := ensureWeek(weeks, weekKey)
			wk.Turns++
			wk.TotalTokens += ev.InputTokens + ev.OutputTokens + ev.CacheTokens
			wk.CostUSD += ev.CostUSD

		case EventFailureSignal:
			rep.TotalSignals++
			wk := ensureWeek(weeks, weekKey)
			wk.Signals++

			hKey := strings.Join([]string{ev.FailureClass, nonEmpty(ev.ModelFamily, "unknown"), ev.Tool, nonEmpty(ev.OS, "unknown")}, "|")
			hs := hotspots[hKey]
			if hs == nil {
				hs = &HotspotStat{
					FailureClass:    ev.FailureClass,
					ModelFamily:     nonEmpty(ev.ModelFamily, "unknown"),
					Tool:            ev.Tool,
					OS:              nonEmpty(ev.OS, "unknown"),
					SampleSignature: ev.Signature,
				}
				hotspots[hKey] = hs
			}
			hs.Count++
			if hs.SampleSignature == "" && ev.Signature != "" {
				hs.SampleSignature = ev.Signature
			}
		}
	}

	for _, ma := range models {
		if ma.Turns > 0 {
			ma.AvgTurnMs = ma.durSum / int64(ma.Turns)
		}
		rep.ByModel = append(rep.ByModel, ma.ModelUsageStat)
	}
	sort.Slice(rep.ByModel, func(i, j int) bool {
		if rep.ByModel[i].CostUSD != rep.ByModel[j].CostUSD {
			return rep.ByModel[i].CostUSD > rep.ByModel[j].CostUSD
		}
		if rep.ByModel[i].Turns != rep.ByModel[j].Turns {
			return rep.ByModel[i].Turns > rep.ByModel[j].Turns
		}
		return rep.ByModel[i].Model < rep.ByModel[j].Model
	})

	for _, wk := range weeks {
		rep.ByWeek = append(rep.ByWeek, *wk)
	}
	sort.Slice(rep.ByWeek, func(i, j int) bool { return rep.ByWeek[i].Week > rep.ByWeek[j].Week })

	for _, pa := range provs {
		if pa.Calls > 0 {
			pa.AvgLatencyMs = pa.latSum / int64(pa.Calls)
			pa.ErrorRate = float64(pa.Calls-pa.OKCount) / float64(pa.Calls)
			sort.Slice(pa.latencies, func(i, j int) bool { return pa.latencies[i] < pa.latencies[j] })
			idx := (95*len(pa.latencies)+99)/100 - 1
			if idx < 0 {
				idx = 0
			}
			if idx >= len(pa.latencies) {
				idx = len(pa.latencies) - 1
			}
			pa.P95LatencyMs = pa.latencies[idx]
		}
		rep.Providers = append(rep.Providers, pa.ProviderHealthStat)
	}
	sort.Slice(rep.Providers, func(i, j int) bool {
		if rep.Providers[i].Calls != rep.Providers[j].Calls {
			return rep.Providers[i].Calls > rep.Providers[j].Calls
		}
		return rep.Providers[i].Provider < rep.Providers[j].Provider
	})

	rep.CLICommands = finishCmdMap(cliCmds)
	rep.SlashCommands = finishCmdMap(slashCmds)
	rep.Platforms = finishCmdMap(platforms)
	rep.Versions = finishCmdMap(versions)

	for _, hs := range hotspots {
		rep.Hotspots = append(rep.Hotspots, *hs)
	}
	sort.Slice(rep.Hotspots, func(i, j int) bool {
		if rep.Hotspots[i].Count != rep.Hotspots[j].Count {
			return rep.Hotspots[i].Count > rep.Hotspots[j].Count
		}
		return rep.Hotspots[i].FailureClass < rep.Hotspots[j].FailureClass
	})

	return rep, nil
}

type cmdAcc struct {
	CommandStat
	durSum int64
}

func incCmd(m map[string]*cmdAcc, name string, dur int64, isErr bool) {
	a := m[name]
	if a == nil {
		a = &cmdAcc{CommandStat: CommandStat{Name: name}}
		m[name] = a
	}
	a.Count++
	a.durSum += dur
	if isErr {
		a.Errors++
	}
}

func finishCmdMap(m map[string]*cmdAcc) []CommandStat {
	out := make([]CommandStat, 0, len(m))
	for _, a := range m {
		if a.Count > 0 && a.durSum > 0 {
			a.AvgDurMs = a.durSum / int64(a.Count)
		}
		out = append(out, a.CommandStat)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func ensureWeek(m map[string]*WeekUsageStat, week string) *WeekUsageStat {
	w := m[week]
	if w == nil {
		w = &WeekUsageStat{Week: week}
		m[week] = w
	}
	return w
}

func isoWeekKey(tsMs int64) string {
	t := time.Now()
	if tsMs > 0 {
		t = time.UnixMilli(tsMs)
	}
	y, w := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

func formatModelRef(provider, modelID string) string {
	switch {
	case provider != "" && modelID != "":
		return provider + "/" + modelID
	case modelID != "":
		return modelID
	case provider != "":
		return provider
	default:
		return "unknown"
	}
}
