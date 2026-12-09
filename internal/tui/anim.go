package tui

import (
	"math"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Motion design notes
//
// Every animation is frame-based and driven by Bubble Tea ticks that are only
// scheduled while something is moving: the 100ms spinner tick runs only while
// a turn is in flight, and the logo intro tick stops after introFrames. When
// idle the UI schedules no animation ticks at all.
//
// Animations never introduce new colors: every animated shade is a linear mix
// of two colors that already exist in the active Palette (mixHexColor), so the
// four built-in themes keep their exact identity.
//
// Motion is disabled (static rendering identical to the pre-animation UI) when
// any of these hold: NO_COLOR is set, AFFER_NO_ANIMATION or
// AFFER_REDUCED_MOTION is set to a non-"0" value, TERM=dumb, the TUI runs
// headless (piped stdin), or affer.json sets "tui": {"animations": false}.

// afferSpinnerFrames is Affer's rotating geometric prism spinner for active
// status lines and running tool rows (1-cell width, universal terminal support).
var afferSpinnerFrames = []string{"◢", "◣", "◤", "◥"}

func afferSpinnerGlyph(frame int) string {
	n := len(afferSpinnerFrames)
	i := frame % n
	if i < 0 {
		i += n
	}
	return afferSpinnerFrames[i]
}

const (
	introFrames   = 28 // logo intro length (28 × 50ms ≈ 1.4s)
	introInterval = 50 * time.Millisecond
)

type introTickMsg struct{}

func introTick() tea.Cmd {
	return tea.Tick(introInterval, func(time.Time) tea.Msg { return introTickMsg{} })
}

// envFlag reports whether an environment toggle is set to a non-"0" value.
func envFlag(name string) bool {
	v := strings.TrimSpace(os.Getenv(name))
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

// motionAllowedByEnv reports whether the environment permits animation.
func motionAllowedByEnv() bool {
	if NoColor() || envFlag("AFFER_NO_ANIMATION") || envFlag("AFFER_REDUCED_MOTION") {
		return false
	}
	return !strings.EqualFold(os.Getenv("TERM"), "dumb")
}

// AnimationsEnabled reports whether the interactive TUI should animate.
func (a *App) AnimationsEnabled() bool {
	if a == nil || a.headless || a.Theme.NoColor {
		return false
	}
	if a.Cfg != nil && a.Cfg.TUI.Animations != nil && !*a.Cfg.TUI.Animations {
		return false
	}
	return motionAllowedByEnv()
}

// breathe maps a frame counter to a smooth 0..1..0 wave with the given period
// (in frames). Used for pulsing borders and dots.
func breathe(frame, period int) float64 {
	if period <= 0 {
		return 0
	}
	ph := float64(frame%period) / float64(period)
	return 0.5 - 0.5*math.Cos(2*math.Pi*ph)
}

// mixStyle returns a foreground style mixing two palette colors. When either
// color is not a #RRGGBB hex the base color is used unchanged.
func mixStyle(base, hi string, ratio float64) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(lipgloss.Color(mixHexColor(base, hi, clamp01(ratio))))
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// shimmerText renders text with a soft highlight band sweeping left→right.
// base and hi are palette colors; frame advances the band one cell per tick.
func shimmerText(text, base, hi string, frame int, bold bool) string {
	runes := []rune(text)
	if len(runes) == 0 {
		return ""
	}
	const band = 3.0
	span := len(runes) + int(band)*4
	pos := float64(frame%span) - band*2
	var b strings.Builder
	// Group consecutive runes with the same mix to keep escape output small.
	prev := -1.0
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		st := mixStyle(base, hi, prev)
		if bold {
			st = st.Bold(true)
		}
		b.WriteString(st.Render(string(run)))
		run = run[:0]
	}
	for i, r := range runes {
		d := math.Abs(float64(i) - pos)
		in := 0.0
		if d < band {
			in = 1 - d/band
		}
		in = math.Round(in*4) / 4 // quantize to limit distinct escapes
		if in != prev {
			flush()
			prev = in
		}
		run = append(run, r)
	}
	flush()
	return b.String()
}

// introPhase converts the intro frame counter to 0..1, or -1 when no intro is
// running (static banner).
func introPhase(frame int, active bool) float64 {
	if !active {
		return -1
	}
	return clamp01(float64(frame) / float64(introFrames))
}
