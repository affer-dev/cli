package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/charmbracelet/x/ansi"
)

func TestRenderThinkingOrb_WidthBrailleAndMotion(t *testing.T) {
	th := colorTheme()
	states := []OrbState{
		OrbWorking,
		OrbSearching,
		OrbSolving,
		OrbShaping,
		OrbComposing,
		OrbListening,
		OrbCompacting,
	}

	for _, st := range states {
		seen := make(map[string]struct{})
		for frame := 0; frame <= 30; frame++ {
			out := RenderThinkingOrb(st, frame, th, true)
			if w := ansi.StringWidth(out); w != 3 {
				t.Fatalf("state=%s frame=%d: visible width = %d, want 3 (out=%q)", st, frame, w, out)
			}
			stripped := ansi.Strip(out)
			runes := []rune(stripped)
			if len(runes) != 3 {
				t.Fatalf("state=%s frame=%d: rune count = %d, want 3 (%q)", st, frame, len(runes), stripped)
			}
			for _, r := range runes {
				if r < 0x2800 || r > 0x28FF {
					t.Fatalf("state=%s frame=%d: rune %U outside Braille block U+2800..U+28FF", st, frame, r)
				}
			}
			seen[stripped] = struct{}{}
		}
		if len(seen) < 2 {
			t.Fatalf("state=%s did not animate across frames 0..30 (only %d unique pattern)", st, len(seen))
		}
	}
}

func TestRenderThinkingOrb_NoColorAndStaticFallback(t *testing.T) {
	noColorTheme := NewTheme(builtinPalettes["affer"], true)
	for _, st := range []OrbState{OrbWorking, OrbListening, OrbComposing} {
		out := RenderThinkingOrb(st, 5, noColorTheme, true)
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("NoColor output contains ANSI escapes: %q", out)
		}
		if out != "*" {
			t.Fatalf("NoColor output = %q, want %q", out, "*")
		}
	}

	th := colorTheme()
	for _, st := range []OrbState{OrbWorking, OrbListening, OrbSolving} {
		f0 := RenderThinkingOrb(st, 0, th, false)
		f7 := RenderThinkingOrb(st, 7, th, false)
		if f0 != f7 {
			t.Fatalf("state=%s !animate was not static across frames: %q vs %q", st, f0, f7)
		}
		if w := ansi.StringWidth(f0); w != 3 {
			t.Fatalf("state=%s !animate width = %d, want 3", st, w)
		}
	}
}

func TestOrbStateForViewModel(t *testing.T) {
	if got := OrbStateForViewModel(nil); got != OrbWorking {
		t.Fatalf("nil vm -> %q, want %q", got, OrbWorking)
	}

	cases := []struct {
		name   string
		setup  func(*ViewModel)
		expect OrbState
	}{
		{
			name:   "waiting permission",
			setup:  func(vm *ViewModel) { vm.Status = schema.PhaseWaitingPermission },
			expect: OrbListening,
		},
		{
			name:   "generating",
			setup:  func(vm *ViewModel) { vm.Status = schema.PhaseGenerating },
			expect: OrbComposing,
		},
		{
			name:   "thinking default",
			setup:  func(vm *ViewModel) { vm.Status = schema.PhaseThinking },
			expect: OrbSolving,
		},
		{
			name: "thinking compacting",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseThinking
				vm.StatusDetail = "Compacting session history…"
			},
			expect: OrbCompacting,
		},
		{
			name: "tool grep searching",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseTool
				vm.Messages = []*MessageView{{
					Role:     schema.RoleAssistant,
					ToolRows: []*ToolRow{{Tool: "grep", State: ToolRunning}},
				}}
			},
			expect: OrbSearching,
		},
		{
			name: "tool read_file searching",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseTool
				vm.Messages = []*MessageView{{
					Role:     schema.RoleAssistant,
					ToolRows: []*ToolRow{{Tool: "read_file", State: ToolRunning}},
				}}
			},
			expect: OrbSearching,
		},
		{
			name: "tool edit_file shaping",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseTool
				vm.Messages = []*MessageView{{
					Role:     schema.RoleAssistant,
					ToolRows: []*ToolRow{{Tool: "edit_file", State: ToolRunning}},
				}}
			},
			expect: OrbShaping,
		},
		{
			name: "tool shell shaping",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseTool
				vm.Messages = []*MessageView{{
					Role:     schema.RoleAssistant,
					ToolRows: []*ToolRow{{Tool: "shell", State: ToolRunning}},
				}}
			},
			expect: OrbShaping,
		},
		{
			name: "tool unknown working",
			setup: func(vm *ViewModel) {
				vm.Status = schema.PhaseTool
				vm.Messages = []*MessageView{{
					Role:     schema.RoleAssistant,
					ToolRows: []*ToolRow{{Tool: "mcp_custom_tool", State: ToolRunning}},
				}}
			},
			expect: OrbWorking,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vm := NewViewModel()
			tc.setup(vm)
			if got := OrbStateForViewModel(vm); got != tc.expect {
				t.Fatalf("OrbStateForViewModel = %q, want %q", got, tc.expect)
			}
		})
	}
}
