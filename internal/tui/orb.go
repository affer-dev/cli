package tui

import (
	"math"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// OrbState identifies the semantic motion pattern of the Braille Thinking Orb.
type OrbState string

const (
	OrbWorking    OrbState = "working"    // particles on tilted orbits
	OrbSearching  OrbState = "searching"  // bright vertical meridian sweeping across dotted globe
	OrbSolving    OrbState = "solving"    // latitude bands scrambling, then snapping back aligned
	OrbShaping    OrbState = "shaping"    // counter-rotating equatorial rings pulsing
	OrbComposing  OrbState = "composing"  // smooth horizontal wave rolling across dotted sphere
	OrbListening  OrbState = "listening"  // slow radial breathing pulse (permission wait)
	OrbCompacting OrbState = "compacting" // dots contracting inward toward center and expanding
)

var brailleBits = [4][2]rune{
	{0x01, 0x08},
	{0x02, 0x10},
	{0x04, 0x20},
	{0x40, 0x80},
}

// OrbStateForViewModel maps Affer's current agent phase and active tool context
// to a semantic Braille orb state.
func OrbStateForViewModel(vm *ViewModel) OrbState {
	if vm == nil {
		return OrbWorking
	}
	switch vm.Status {
	case schema.PhaseWaitingPermission:
		return OrbListening
	case schema.PhaseGenerating:
		return OrbComposing
	case schema.PhaseThinking:
		if strings.Contains(strings.ToLower(vm.StatusDetail), "compact") {
			return OrbCompacting
		}
		return OrbSolving
	case schema.PhaseTool:
		if tool := activeOrbToolName(vm); tool != "" {
			if st, ok := orbStateForTool(tool); ok {
				return st
			}
		}
		if detail := strings.ToLower(vm.StatusDetail); detail != "" {
			if st, ok := orbStateForDetail(detail); ok {
				return st
			}
		}
		return OrbWorking
	default:
		return OrbWorking
	}
}

func activeOrbToolName(vm *ViewModel) string {
	// Scan from newest message backward for a running tool row; fall back to
	// the most recent tool row on the active assistant message.
	for i := len(vm.Messages) - 1; i >= 0; i-- {
		mv := vm.Messages[i]
		if mv == nil || len(mv.ToolRows) == 0 {
			continue
		}
		for j := len(mv.ToolRows) - 1; j >= 0; j-- {
			if mv.ToolRows[j] != nil && mv.ToolRows[j].State == ToolRunning && mv.ToolRows[j].Tool != "" {
				return mv.ToolRows[j].Tool
			}
		}
		if mv.Role == schema.RoleAssistant {
			if last := mv.ToolRows[len(mv.ToolRows)-1]; last != nil && last.Tool != "" {
				return last.Tool
			}
		}
	}
	return ""
}

func orbStateForTool(tool string) (OrbState, bool) {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "grep", "glob", "find", "read", "read_file", "list_dir", "ls", "web_search", "web_fetch", "search":
		return OrbSearching, true
	case "edit", "edit_file", "write", "write_file", "patch", "patch_file", "apply_patch", "shell", "bash", "exec":
		return OrbShaping, true
	default:
		return "", false
	}
}

func orbStateForDetail(detail string) (OrbState, bool) {
	for _, kw := range []string{"grep", "glob", "find", "read_file", "list_dir", "web_search", "web_fetch"} {
		if strings.Contains(detail, kw) {
			return OrbSearching, true
		}
	}
	for _, kw := range []string{"edit", "write", "patch", "shell", "bash"} {
		if strings.Contains(detail, kw) {
			return OrbShaping, true
		}
	}
	return "", false
}

// RenderThinkingOrb renders a 3-cell wide (6x4 Braille dot matrix) 3D-projected
// thinking orb driven by frame (100ms tick) using only the active theme palette.
//
// When t.NoColor is true it returns a 1-cell ASCII "*" with zero ANSI escapes.
// When !animate it returns a deterministic static 3-cell Braille orb.
func RenderThinkingOrb(state OrbState, frame int, t Theme, animate bool) string {
	if t.NoColor {
		return "*"
	}
	hiColor := t.Palette.Accent
	if state == OrbListening {
		hiColor = mixHexColor(t.Palette.Error, t.Palette.Warning, breathe(frame, 14))
	}
	if !animate {
		if state == OrbListening {
			return t.Error.Render("⣠⣾⣄")
		}
		return t.Accent.Render("⣠⣾⣄")
	}

	var grid [4][6]bool
	var depthSum [3]float64
	var depthCnt [3]int

	plot := func(px, py, pz float64, weight float64) {
		gx := int(math.Round(2.5 + px*2.45))
		gy := int(math.Round(1.5 + py*1.45))
		if gx < 0 || gx >= 6 || gy < 0 || gy >= 4 {
			return
		}
		grid[gy][gx] = true
		cell := gx / 2
		z := clamp01(0.5+0.5*pz) * clamp01(weight)
		depthSum[cell] += z
		depthCnt[cell]++
	}

	phase := float64(frame) * 0.28

	switch state {
	case OrbSearching:
		// Dotted globe with a bright vertical meridian sweeping across longitude.
		meridian := math.Mod(phase*1.15, 2*math.Pi)
		for latIdx := -1; latIdx <= 1; latIdx++ {
			lat := float64(latIdx) * 0.62
			r := math.Cos(lat)
			y := math.Sin(lat)
			for k := 0; k < 6; k++ {
				lon := float64(k)*(math.Pi/3) + phase*0.25
				x := r * math.Sin(lon)
				z := r * math.Cos(lon)
				if z >= -0.25 {
					plot(x, y, z, 0.45)
				}
			}
			// Sweeping bright meridian highlight.
			mx := r * math.Sin(meridian)
			mz := r * math.Cos(meridian)
			plot(mx, y, math.Abs(mz)*0.6+0.4, 1.0)
		}
		// Poles along the meridian.
		plot(0.25*math.Sin(meridian), -0.95, 0.85, 0.9)
		plot(0.25*math.Sin(meridian), 0.95, 0.85, 0.9)

	case OrbSolving:
		// Latitude bands scramble out of phase then snap back into alignment.
		scramble := math.Sin(phase * 0.55)
		scramble = scramble * scramble * scramble // dwell near aligned state
		for row := 0; row < 4; row++ {
			lat := (float64(row) - 1.5) * 0.55
			r := math.Cos(lat)
			y := math.Sin(lat)
			bandShift := scramble * float64((row%2)*2-1) * 1.4
			for k := 0; k < 4; k++ {
				lon := float64(k)*(math.Pi/2) + phase*0.4 + bandShift
				x := r * math.Sin(lon)
				z := r * math.Cos(lon)
				if z >= -0.15 {
					plot(x, y, z, 0.95)
				}
			}
		}

	case OrbShaping:
		// Counter-rotating equatorial rings with a rhythmic radial pulse.
		pulse := 0.78 + 0.22*math.Sin(phase*0.9)
		for k := 0; k < 6; k++ {
			a1 := float64(k)*(math.Pi/3) + phase*1.0
			plot(pulse*math.Cos(a1), -0.35*math.Sin(a1), math.Sin(a1), 0.95)

			a2 := float64(k)*(math.Pi/3) - phase*1.15
			plot(pulse*math.Cos(a2), 0.35*math.Sin(a2), math.Sin(a2), 0.9)
		}

	case OrbComposing:
		// Smooth horizontal wave rolling across the dotted sphere.
		for k := 0; k < 10; k++ {
			u := float64(k)/9.0*2.0 - 1.0 // -1 .. +1
			wave := 0.55 * math.Sin(u*2.4-phase*1.35)
			z := math.Cos(u * 1.1)
			plot(u, wave, z, 0.95)
			// Subtle secondary harmonic crest.
			wave2 := -0.45 * math.Sin(u*2.4-phase*1.35+0.9)
			plot(u, wave2, z*0.6, 0.6)
		}

	case OrbListening:
		// Slow radial breathing pulse.
		r := 0.42 + 0.56*(0.5-0.5*math.Cos(phase*0.65))
		for k := 0; k < 10; k++ {
			ang := float64(k)*(2*math.Pi/10.0) + phase*0.18
			x := r * math.Cos(ang)
			y := r * math.Sin(ang)
			z := math.Sqrt(math.Max(0, 1.0-x*x*0.5-y*y*0.5))
			plot(x, y, z, 0.6+0.4*r)
		}

	case OrbCompacting:
		// Dots contract inward toward center and expand rhythmically.
		r := 0.22 + 0.76*(0.5+0.5*math.Cos(phase*1.05))
		for k := 0; k < 8; k++ {
			ang := float64(k)*(math.Pi/4.0) + phase*0.45
			x := r * math.Cos(ang)
			y := r * math.Sin(ang)
			z := 1.0 - r*0.5
			plot(x, y, z, 0.95)
		}
		// Core anchor dot when contracted.
		if r < 0.55 {
			plot(0, 0, 1.0, 1.0)
		}

	default: // OrbWorking
		// Particles orbiting on 3 tilted 3D rings.
		tilts := [3]float64{0.35, -0.58, 1.05}
		speeds := [3]float64{1.0, -1.25, 0.85}
		for ring := 0; ring < 3; ring++ {
			tilt := tilts[ring]
			ct, st := math.Cos(tilt), math.Sin(tilt)
			for p := 0; p < 3; p++ {
				ang := phase*speeds[ring] + float64(p)*(2*math.Pi/3.0) + float64(ring)*0.7
				cx := math.Cos(ang)
				cy := math.Sin(ang) * st
				cz := math.Sin(ang) * ct
				plot(cx, cy, cz, 0.95)
			}
		}
	}

	var b strings.Builder
	b.Grow(64)
	for cell := 0; cell < 3; cell++ {
		var mask rune
		for row := 0; row < 4; row++ {
			if grid[row][cell*2] {
				mask |= brailleBits[row][0]
			}
			if grid[row][cell*2+1] {
				mask |= brailleBits[row][1]
			}
		}
		depth := 0.25
		if depthCnt[cell] > 0 {
			depth = depthSum[cell] / float64(depthCnt[cell])
		}
		b.WriteString(mixStyle(t.Palette.Dim, hiColor, depth).Render(string(rune(0x2800 | mask))))
	}
	return b.String()
}
