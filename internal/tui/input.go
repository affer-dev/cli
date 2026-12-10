package tui

import (
	"strings"

	"github.com/affer-dev/affer/internal/commands"
)

// InputKind classifies submitted user input.
type InputKind int

const (
	InputEmpty InputKind = iota
	InputPrompt
	InputMultiline
	InputSlash
	InputShell
)

// ParsedInput is the classified result of one submitted input.
type ParsedInput struct {
	Kind InputKind
	// Name is the slash command name without the leading "/".
	Name string
	// Args is everything after the command name.
	Args string
	// Tokens contains quote-aware tokenized arguments for slash commands.
	Tokens []string
	// Text is the raw prompt text (prompt/multiline kinds).
	Text string
}

// ParseInput classifies raw submitted input: empty, single-line prompt,
// multi-line prompt, or a slash command ("/name args...").
func ParseInput(raw string) ParsedInput {
	s := strings.TrimRight(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if strings.TrimSpace(s) == "" {
		return ParsedInput{Kind: InputEmpty}
	}
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "!") && !strings.HasPrefix(trimmed, "!`") {
		return ParsedInput{Kind: InputShell, Text: strings.TrimSpace(trimmed[1:])}
	}
	if strings.HasPrefix(trimmed, "/") {
		rest := trimmed[1:]
		name, args := rest, ""
		if i := strings.IndexAny(rest, " \t\n"); i >= 0 {
			name, args = rest[:i], strings.TrimSpace(rest[i+1:])
		}
		name = strings.ToLower(name)
		var tokens []string
		if args != "" {
			tokens = commands.SplitArgs(args)
		}
		return ParsedInput{Kind: InputSlash, Name: name, Args: args, Tokens: tokens, Text: trimmed}
	}
	if strings.Contains(s, "\n") {
		return ParsedInput{Kind: InputMultiline, Text: s}
	}
	return ParsedInput{Kind: InputPrompt, Text: s}
}
