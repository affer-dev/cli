package tui

import (
	"os"

	"github.com/charmbracelet/lipgloss"
)

// Palette is a named color set for the UI. Colors are plain strings so
// the registry stays pure and testable without a terminal.
//
// Roles: Accent is the brand/headline color, Tool colors tool names and
// modal section headers, Surface is the elevated dark card background
// shared by modals, popups, and the composer, SelectFg is the high-contrast
// foreground on Accent-highlighted selection rows, UserBar is the highlighted
// user-message bar background, DiffAdd / DiffDel are the faint green/red
// backgrounds used in diff blocks.
type Palette struct {
	Name      string
	Accent    string
	Dim       string
	Secondary string
	Warning   string
	Error     string
	Success   string
	Border    string
	Text      string
	Bg        string
	Surface   string
	SelectFg  string
	Tool      string
	UserBar   string
	DiffAdd   string
	DiffDel   string
	Strong    string
	Em        string
	Code      string
	CodeBg    string
}

// Theme bundles a palette with ready-to-use lipgloss styles. When
// noColor is true every style is uncolored (NO_COLOR support).
type Theme struct {
	Palette   Palette
	NoColor   bool
	Text      lipgloss.Style
	Secondary lipgloss.Style
	Dim       lipgloss.Style
	Accent    lipgloss.Style
	Warning   lipgloss.Style
	Error     lipgloss.Style
	Success   lipgloss.Style
	Border    lipgloss.Style
	ToolRow   lipgloss.Style
	ToolName  lipgloss.Style // tool name in a tool row
	InputBox  lipgloss.Style
	UserMsg   lipgloss.Style // full-width highlighted bar
	Thinking  lipgloss.Style // dim + italic reasoning text
	StatusMsg lipgloss.Style
	DiffAdd   lipgloss.Style // green-tinted diff line
	DiffDel   lipgloss.Style // red-tinted diff line
	DiffNum   lipgloss.Style // dim gutter line number
	Bold      lipgloss.Style // colored strong emphasis
	Italic    lipgloss.Style // subtle tinted emphasis
	Code      lipgloss.Style // inline code highlight
	Heading1  lipgloss.Style
	Heading2  lipgloss.Style
	Heading3  lipgloss.Style
	Bullet    lipgloss.Style
	QuoteBar  lipgloss.Style
	QuoteText lipgloss.Style
	Link      lipgloss.Style
	Strike    lipgloss.Style
}

var builtinPalettes = map[string]Palette{
	"affer": {
		Name:      "affer",
		Accent:    "#E07A5F",
		Dim:       "#636976",
		Secondary: "#A6ACB8",
		Warning:   "#E5A93C",
		Error:     "#E06C75",
		Success:   "#9ECE6A",
		Border:    "#3A3F4B",
		Text:      "#ECEEF2",
		Bg:        "#181818",
		Surface:   "#1A1A1E",
		SelectFg:  "#141414",
		Tool:      "#7AA2F7",
		UserBar:   "#22252C",
		DiffAdd:   "#18261E",
		DiffDel:   "#2A191E",
		Strong:    "#F2B866",
		Em:        "#E89B7E",
		Code:      "#A6ACB8",
		CodeBg:    "#22252C",
	},
	"catppuccin": {
		Name:      "catppuccin",
		Accent:    "#CBA6F7",
		Dim:       "#6C7086",
		Secondary: "#BAC2DE",
		Warning:   "#F9E2AF",
		Error:     "#F38BA8",
		Success:   "#A6E3A1",
		Border:    "#45475A",
		Text:      "#CDD6F4",
		Bg:        "#1E1E2E",
		Surface:   "#181825",
		SelectFg:  "#11111B",
		Tool:      "#89B4FA",
		UserBar:   "#313244",
		DiffAdd:   "#1C2924",
		DiffDel:   "#2D1E28",
		Strong:    "#F9E2AF",
		Em:        "#F5C2E7",
		Code:      "#94E2D5",
		CodeBg:    "#313244",
	},
	"gruvbox": {
		Name:      "gruvbox",
		Accent:    "#FE8019",
		Dim:       "#928374",
		Secondary: "#BDAE93",
		Warning:   "#FABD2F",
		Error:     "#FB4934",
		Success:   "#B8BB26",
		Border:    "#504945",
		Text:      "#EBDBB2",
		Bg:        "#282828",
		Surface:   "#1D2021",
		SelectFg:  "#1D2021",
		Tool:      "#83A598",
		UserBar:   "#3C3836",
		DiffAdd:   "#242B1E",
		DiffDel:   "#33201E",
		Strong:    "#FABD2F",
		Em:        "#D3869B",
		Code:      "#8EC07C",
		CodeBg:    "#32302F",
	},
	"tokyonight": {
		Name:      "tokyonight",
		Accent:    "#7DCFFF",
		Dim:       "#565F89",
		Secondary: "#A9B1D6",
		Warning:   "#E0AF68",
		Error:     "#F7768E",
		Success:   "#9FE6A0",
		Border:    "#292E42",
		Text:      "#C0CAF5",
		Bg:        "#1A1B26",
		Surface:   "#16161E",
		SelectFg:  "#15161E",
		Tool:      "#7AA2F7",
		UserBar:   "#292E42",
		DiffAdd:   "#1A2524",
		DiffDel:   "#2B1C24",
		Strong:    "#E0AF68",
		Em:        "#BB9AF7",
		Code:      "#73DACA",
		CodeBg:    "#24283B",
	},
}

// ThemeNames returns the built-in theme names in registration order.
func ThemeNames() []string {
	return []string{"affer", "catppuccin", "gruvbox", "tokyonight"}
}

// GetTheme returns the named built-in theme; unknown names fall back to
// "affer".
func GetTheme(name string) Theme {
	p, ok := builtinPalettes[name]
	if !ok {
		p = builtinPalettes["affer"]
	}
	return NewTheme(p, NoColor())
}

// NoColor reports whether color output is disabled via NO_COLOR.
func NoColor() bool {
	v := os.Getenv("NO_COLOR")
	return v != "" && v != "0"
}

// NewTheme builds the style set for a palette.
func NewTheme(p Palette, noColor bool) Theme {
	if noColor {
		p = Palette{Name: p.Name}
	}
	t := Theme{Palette: p, NoColor: noColor}
	c := func(s string) lipgloss.Color { return lipgloss.Color(s) }
	sec := p.Secondary
	if sec == "" {
		sec = p.Text
	}
	warn := p.Warning
	if warn == "" {
		warn = p.Error
	}
	t.Text = lipgloss.NewStyle().Foreground(c(p.Text))
	t.Secondary = lipgloss.NewStyle().Foreground(c(sec))
	t.Dim = lipgloss.NewStyle().Foreground(c(p.Dim))
	t.Accent = lipgloss.NewStyle().Foreground(c(p.Accent))
	t.Warning = lipgloss.NewStyle().Foreground(c(warn))
	t.Error = lipgloss.NewStyle().Foreground(c(p.Error))
	t.Success = lipgloss.NewStyle().Foreground(c(p.Success))
	t.Border = lipgloss.NewStyle().Foreground(c(p.Border))
	t.ToolRow = lipgloss.NewStyle().Foreground(c(p.Text))
	t.ToolName = lipgloss.NewStyle().Foreground(c(p.Tool))
	t.InputBox = lipgloss.NewStyle().Border(SharpBorder()).BorderForeground(c(p.Border)).Padding(0, 2)
	t.UserMsg = lipgloss.NewStyle().Background(c(p.UserBar)).Padding(0, 1)
	t.Thinking = lipgloss.NewStyle().Foreground(c(p.Dim))
	t.StatusMsg = lipgloss.NewStyle().Foreground(c(p.Dim))
	t.DiffAdd = lipgloss.NewStyle().Background(c(p.DiffAdd)).Foreground(c(p.Success))
	t.DiffDel = lipgloss.NewStyle().Background(c(p.DiffDel)).Foreground(c(p.Error))
	t.DiffNum = lipgloss.NewStyle().Foreground(c(p.Dim))

	if noColor {
		plain := lipgloss.NewStyle()
		t.Bold = plain
		t.Italic = plain
		t.Code = plain
		t.Heading1 = plain
		t.Heading2 = plain
		t.Heading3 = plain
		t.Bullet = plain
		t.QuoteBar = plain
		t.QuoteText = plain
		t.Link = plain
		t.Strike = plain
		return t
	}

	t.Thinking = t.Thinking.Italic(true)
	strong := p.Strong
	if strong == "" {
		strong = p.Accent
	}
	em := p.Em
	if em == "" {
		em = p.Text
	}
	codeFg := p.Code
	if codeFg == "" {
		codeFg = p.Tool
	}
	t.Bold = lipgloss.NewStyle().Foreground(c(strong)).Bold(true)
	t.Italic = lipgloss.NewStyle().Foreground(c(em)).Italic(true)
	t.Code = lipgloss.NewStyle().Foreground(c(codeFg))
	if p.CodeBg != "" {
		t.Code = t.Code.Background(c(p.CodeBg))
	}
	t.Heading1 = lipgloss.NewStyle().Foreground(c(p.Accent)).Bold(true)
	t.Heading2 = lipgloss.NewStyle().Foreground(c(p.Tool)).Bold(true)
	t.Heading3 = lipgloss.NewStyle().Foreground(c(strong)).Bold(true)
	t.Bullet = lipgloss.NewStyle().Foreground(c(p.Accent)).Bold(true)
	t.QuoteBar = lipgloss.NewStyle().Foreground(c(p.Accent))
	t.QuoteText = lipgloss.NewStyle().Foreground(c(em)).Italic(true)
	t.Link = lipgloss.NewStyle().Foreground(c(p.Tool)).Underline(true)
	t.Strike = lipgloss.NewStyle().Foreground(c(p.Dim)).Strikethrough(true)
	return t
}

// surfaceBg returns the elevated card/popup background color, or empty in NO_COLOR mode.
func (t Theme) surfaceBg() lipgloss.Color {
	if t.NoColor {
		return ""
	}
	if t.Palette.Surface != "" {
		return lipgloss.Color(t.Palette.Surface)
	}
	return lipgloss.Color("#1A1A1E")
}

// selectFg returns the foreground color for Accent-highlighted selection rows.
func (t Theme) selectFg() lipgloss.Color {
	if t.NoColor {
		return ""
	}
	if t.Palette.SelectFg != "" {
		return lipgloss.Color(t.Palette.SelectFg)
	}
	return lipgloss.Color("#141414")
}

// SharpBorder returns Affer's canonical straight-line box border (┌ ┐ └ ┘ ─ │).
func SharpBorder() lipgloss.Border {
	return lipgloss.NormalBorder()
}

// sharpBoxStyle builds a straight-line bordered box style honoring Theme.NoColor.
// When borderColor is empty, it defaults to t.Palette.Border.
func sharpBoxStyle(t Theme, borderColor lipgloss.Color, padY, padX int) lipgloss.Style {
	st := lipgloss.NewStyle().Border(SharpBorder()).Padding(padY, padX)
	if !t.NoColor {
		if borderColor == "" {
			borderColor = lipgloss.Color(t.Palette.Border)
		}
		st = st.BorderForeground(borderColor)
	}
	return st
}
