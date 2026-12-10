package tools

import (
	"path/filepath"
	"strings"
)

const maxShellParseDepth = 32

// ShellInvocations inspects executable positions, nested shell scripts, and
// common wrappers. This command-policy guardrail is not an OS sandbox.
func ShellInvocations(script string) [][]string {
	return shellInvocations(script, 0)
}

func shellInvocations(script string, depth int) [][]string {
	if depth > maxShellParseDepth {
		return nil
	}
	var commands [][]string
	var nested [][]string
	var words []string
	var word strings.Builder
	quote := byte(0)
	started := false
	flushWord := func() {
		if started {
			words = append(words, word.String())
			word.Reset()
			started = false
		}
	}
	flush := func() {
		flushWord()
		if len(words) > 0 {
			commands = append(commands, words)
			words = nil
		}
	}
	for i := 0; i < len(script); i++ {
		c := script[i]
		if quote != '\'' && c == '$' && i+1 < len(script) && script[i+1] == '(' {
			if end, ok := scanCommandSubst(script, i+2, 0); ok {
				nested = append(nested, shellInvocations(script[i+2:end-1], depth+1)...)
				word.WriteString("$()")
				started = true
				i = end - 1
				continue
			}
		}
		if quote != '\'' && c == '`' {
			if end, inner, ok := scanBacktickSubst(script, i+1, quote == '"'); ok {
				nested = append(nested, shellInvocations(inner, depth+1)...)
				word.WriteString("$()")
				started = true
				i = end - 1
				continue
			}
		}
		if c == '\\' && quote != '\'' && i+1 < len(script) {
			n := script[i+1]
			if n == '\n' {
				i++ // shell line continuation removes both bytes
				continue
			}
			if n == '\r' && i+2 < len(script) && script[i+2] == '\n' {
				i += 2 // CRLF line continuation removes backslash + CRLF
				continue
			}
			windowsPath := len(word.String()) >= 2 && word.String()[1] == ':'
			if quote == 0 && !windowsPath || strings.ContainsRune("\"\\$`", rune(n)) {
				word.WriteByte(n)
				started = true
				i++
				continue
			}
		}
		if c == '\'' || c == '"' {
			if quote == 0 {
				quote = c
				started = true
				continue
			}
			if quote == c {
				quote = 0
				continue
			}
		}
		if quote == 0 {
			if c == '>' || c == '<' {
				if i+1 < len(script) && script[i+1] == '(' {
					flushWord()
					continue // the parenthesis starts a separately scanned command
				}
				if started && strings.Trim(word.String(), "0123456789") == "" {
					word.Reset() // optional file descriptor before the redirect
					started = false
				}
				flushWord()
				op := string(c)
				if i+1 < len(script) && (script[i+1] == c || script[i+1] == '&' || script[i+1] == '|') {
					i++
					op += string(script[i])
					if i+1 < len(script) && c == '<' && script[i+1] == '<' {
						i++
						op += "<"
					}
				}
				words = append(words, op)
				continue
			}
			if c == '#' && !started {
				for i < len(script) && script[i] != '\n' {
					i++
				}
				flush()
				continue
			}
			if strings.ContainsRune(";&|()\n\r", rune(c)) {
				flush()
				continue
			}
			if c == ' ' || c == '\t' {
				flushWord()
				continue
			}
		}
		word.WriteByte(c)
		started = true
	}
	flush()
	out := nested
	for _, argv := range commands {
		out = append(out, unwrapInvocation(argv, depth)...)
	}
	return out
}

const maxSubstDepth = 64

// scanCommandSubst finds the matching ')' for a $(...) substitution starting at
// start (the byte immediately after "$("). It respects single quotes, double
// quotes, backslash escapes, shell comments, nested $(...) and backtick
// substitutions, and balanced unquoted (...) subshells.
func scanCommandSubst(script string, start, depth int) (int, bool) {
	if depth > maxSubstDepth {
		return 0, false
	}
	var quote byte
	parenDepth := 0
	wordStart := true
	for i := start; i < len(script); i++ {
		c := script[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(script) {
				n := script[i+1]
				if n == '"' || n == '\\' || n == '$' || n == '`' || n == '\n' {
					i++
				}
				continue
			}
			if c == '$' && i+1 < len(script) && script[i+1] == '(' {
				if end, ok := scanCommandSubst(script, i+2, depth+1); ok {
					i = end - 1
					continue
				}
			}
			if c == '`' {
				if end, _, ok := scanBacktickSubst(script, i+1, true); ok {
					i = end - 1
					continue
				}
			}
			if c == '"' {
				quote = 0
			}
			continue
		}
		// Unquoted context inside $(...).
		if c == '\\' && i+1 < len(script) {
			i++
			wordStart = false
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			wordStart = false
			continue
		}
		if c == '#' && wordStart {
			for i < len(script) && script[i] != '\n' {
				i++
			}
			wordStart = true
			continue
		}
		if c == '$' && i+1 < len(script) && script[i+1] == '(' {
			if end, ok := scanCommandSubst(script, i+2, depth+1); ok {
				i = end - 1
				wordStart = false
				continue
			}
		}
		if c == '`' {
			if end, _, ok := scanBacktickSubst(script, i+1, false); ok {
				i = end - 1
				wordStart = false
				continue
			}
		}
		if c == '(' {
			parenDepth++
			wordStart = true
			continue
		}
		if c == ')' {
			if parenDepth == 0 {
				return i + 1, true
			}
			parenDepth--
			wordStart = true
			continue
		}
		wordStart = c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';' || c == '&' || c == '|'
	}
	return 0, false
}

// scanBacktickSubst finds the matching unescaped '`' for a backtick command
// substitution starting at start (the byte immediately after '`') and returns
// the end offset and unescaped inner script per POSIX sh rules.
func scanBacktickSubst(script string, start int, inDoubleQuote bool) (int, string, bool) {
	var inner strings.Builder
	for i := start; i < len(script); i++ {
		c := script[i]
		if c == '\\' && i+1 < len(script) {
			n := script[i+1]
			if n == '$' || n == '`' || n == '\\' || (inDoubleQuote && n == '"') {
				inner.WriteByte(n)
				i++
				continue
			}
		}
		if c == '`' {
			return i + 1, inner.String(), true
		}
		inner.WriteByte(c)
	}
	return 0, "", false
}

func commandBase(word string) string {
	word = filepath.Base(strings.ReplaceAll(word, "\\", "/"))
	word = strings.TrimSuffix(strings.ToLower(word), ".exe")
	switch word {
	case "remove-item", "del", "erase", "rd", "rmdir":
		return "rm"
	case "invoke-webrequest", "invoke-restmethod", "iwr", "irm":
		return "curl"
	}
	return word
}

func unwrapInvocation(argv []string, depth int) [][]string {
	if depth > maxShellParseDepth || len(argv) == 0 {
		return nil
	}
	var executable []string
	for i := 0; i < len(argv); i++ {
		if isShellRedirect(argv[i]) {
			i++ // redirection targets are data, not executable names
			continue
		}
		executable = append(executable, argv[i])
	}
	argv = executable
	for len(argv) > 0 {
		word := argv[0]
		if shellAssignment(word) {
			argv = argv[1:]
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "while", "until", "do", "!", "{", "}":
			argv = argv[1:]
			continue
		}
		break
	}
	if len(argv) == 0 {
		return nil
	}
	name := commandBase(argv[0])
	out := [][]string{append([]string{name}, argv[1:]...)}
	switch name {
	case "eval":
		argIdx := 1
		if argIdx < len(argv) && argv[argIdx] == "--" {
			argIdx++
		}
		if argIdx < len(argv) {
			out = append(out, shellInvocations(strings.Join(argv[argIdx:], " "), depth+1)...)
		}
	case "bash", "sh", "zsh", "dash", "ksh", "fish":
		for i := 1; i < len(argv); i++ {
			flag := strings.ToLower(argv[i])
			if flag == "--" {
				break
			}
			if flag == "--rcfile" || flag == "--init-file" {
				i++
				continue
			}
			if flag == "-command" || flag == "--command" ||
				(strings.HasPrefix(flag, "-") && !strings.HasPrefix(flag, "--") && strings.Contains(strings.TrimPrefix(flag, "-"), "c")) {
				argIdx := i + 1
				if argIdx < len(argv) && argv[argIdx] == "--" {
					argIdx++
				}
				if argIdx < len(argv) {
					out = append(out, shellInvocations(argv[argIdx], depth+1)...)
				}
				break
			}
		}
	case "pwsh", "powershell":
		for i := 1; i < len(argv); i++ {
			flag := strings.ToLower(argv[i])
			if flag == "--" {
				break
			}
			switch flag {
			case "-executionpolicy", "-ep", "-workingdirectory", "-configurationname",
				"-custompipename", "-inputformat", "-outputformat", "-windowstyle":
				i++
				continue
			}
			if flag == "-c" || flag == "-command" || flag == "--command" {
				argIdx := i + 1
				if argIdx < len(argv) && argv[argIdx] == "--" {
					argIdx++
				}
				if argIdx < len(argv) {
					out = append(out, shellInvocations(strings.Join(argv[argIdx:], " "), depth+1)...)
				}
				break
			}
		}
	case "cmd":
		for i := 1; i < len(argv); i++ {
			flag := strings.ToLower(argv[i])
			if flag == "--" {
				break
			}
			if flag == "/c" || flag == "/k" {
				argIdx := i + 1
				if argIdx < len(argv) && argv[argIdx] == "--" {
					argIdx++
				}
				if argIdx < len(argv) {
					out = append(out, shellInvocations(strings.Join(argv[argIdx:], " "), depth+1)...)
				}
				break
			}
		}
	case "sudo", "env", "command", "builtin", "exec", "nohup", "nice", "timeout", "xargs", "time":
		i := 1
		for ; i < len(argv); i++ {
			arg := argv[i]
			if arg == "--" {
				i++
				break
			}
			if strings.HasPrefix(arg, "-") {
				if name == "command" && !strings.HasPrefix(arg, "--") && strings.ContainsAny(arg[1:], "vV") {
					return out // command -v/-V performs lookup, not execution
				}
				if name == "env" {
					if (arg == "-S" || arg == "--split-string") && i+1 < len(argv) {
						out = append(out, shellInvocations(argv[i+1], depth+1)...)
						return out
					}
					if val, ok := strings.CutPrefix(arg, "-S="); ok {
						out = append(out, shellInvocations(val, depth+1)...)
						return out
					}
					if val, ok := strings.CutPrefix(arg, "--split-string="); ok {
						out = append(out, shellInvocations(val, depth+1)...)
						return out
					}
				}
				if wrapperOptionValue(name, arg) {
					i++
				}
				continue
			}
			if strings.Contains(arg, "=") && name == "env" {
				continue
			}
			if name == "timeout" {
				name = ""
				continue
			}
			break
		}
		out = append(out, unwrapInvocation(argv[min(i, len(argv)):], depth+1)...)
	case "find":
		for i, arg := range argv[1:] {
			if arg == "-delete" {
				out = append(out, []string{"rm", "-r", "[find -delete]"})
			}
			if arg == "-exec" || arg == "-execdir" || arg == "-ok" || arg == "-okdir" {
				end := i + 2
				for end < len(argv) && argv[end] != ";" && argv[end] != "+" {
					end++
				}
				out = append(out, unwrapInvocation(argv[i+2:end], depth+1)...)
			}
		}
	}
	return out
}

func shellAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		if r != '_' && !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func isShellRedirect(word string) bool {
	switch word {
	case ">", ">>", "<", "<<", "<<<", "<>", ">&", "<&", ">|":
		return true
	}
	return false
}

func wrapperOptionValue(name, flag string) bool {
	var flags string
	switch name {
	case "sudo":
		flags = " -u -g -C -t -r -D -h -p -R -T --user --group --chdir --host --prompt --role --type "
	case "env":
		flags = " -u -C --unset --chdir "
	case "exec":
		flags = " -a "
	case "nice":
		flags = " -n --adjustment "
	case "timeout":
		flags = " -s -k --signal --kill-after "
	case "xargs":
		flags = " -a -E -I -L -n -P -s --arg-file --eof --replace --max-lines --max-args --max-procs --max-chars "
	case "time":
		flags = " -f -o --format --output "
	}
	return flags != "" && strings.Contains(flags, " "+flag+" ")
}
