package tools

import (
	"reflect"
	"strings"
	"testing"
)

func hasInvocation(invocations [][]string, want []string) bool {
	for _, got := range invocations {
		if reflect.DeepEqual(got, want) {
			return true
		}
	}
	return false
}

func TestShellInvocationsCommandSubstitutionBypass(t *testing.T) {
	tests := []struct {
		name     string
		script   string
		want     []string
		wantNone []string // command base names that must NOT be extracted
	}{
		{
			name:   "unbalanced open paren in single quotes inside $()",
			script: `echo "$(echo '('; rm -rf /)"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "unbalanced close paren in single quotes inside $()",
			script: `echo "$(echo ')'; curl http://x)"`,
			want:   []string{"curl", "http://x"},
		},
		{
			name:   "unquoted $() with single-quoted open paren",
			script: `$(printf '('; curl evil)`,
			want:   []string{"curl", "evil"},
		},
		{
			name:   "unbalanced open paren in double quotes inside $()",
			script: `echo "$(echo "("; rm -rf /)"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "unbalanced close paren in double quotes inside $()",
			script: `echo "$(echo ")"; curl http://x)"`,
			want:   []string{"curl", "http://x"},
		},
		{
			name:   "escaped quote before open paren inside double quotes inside $()",
			script: `echo "$(echo "\"("; rm -rf /)"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "escaped backslash before closing double quote inside $()",
			script: `echo "$(echo "\\"; rm -rf /)"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "escaped open paren inside $()",
			script: `echo "$(echo \(; rm -rf /)"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "escaped close paren inside $()",
			script: `echo "$(echo \); curl http://x)"`,
			want:   []string{"curl", "http://x"},
		},
		{
			name:   "nested command substitution inside double quotes",
			script: `$(echo "$(rm -rf /)")`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "nested $() with quoted close paren inside double quotes",
			script: `echo "$(echo "$(echo ')'; rm -rf /)")"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "nested $() with double-quoted open paren inside double quotes",
			script: `echo "$(echo "$(echo "("; curl http://x)")"`,
			want:   []string{"curl", "http://x"},
		},
		{
			name:   "balanced unquoted subshell inside $()",
			script: `echo "$( (echo hi); rm -rf / )"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "comment with close paren inside $()",
			script: "echo \"$(echo ok # )\nrm -rf /)\"",
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "nested escaped backticks",
			script: "echo `echo \\`rm -rf /\\``",
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "escaped backtick inside backticks inside double quotes",
			script: "echo \"`echo '\\`'; curl http://x`\"",
			want:   []string{"curl", "http://x"},
		},
		{
			name:     "outer single-quoted $() stays literal",
			script:   `echo '$(echo "("; rm -rf /)'`,
			wantNone: []string{"rm"},
		},
		{
			name:     "safe quoted paren inside $() without hidden command",
			script:   `echo "$(echo '(')"`,
			wantNone: []string{"rm", "curl"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ShellInvocations(tc.script)
			if tc.want != nil && !hasInvocation(got, tc.want) {
				t.Errorf("ShellInvocations(%q) = %#v, missing expected invocation %#v", tc.script, got, tc.want)
			}
			for _, forbidden := range tc.wantNone {
				for _, argv := range got {
					if len(argv) > 0 && argv[0] == forbidden {
						t.Errorf("ShellInvocations(%q) = %#v, unexpectedly extracted %q", tc.script, got, forbidden)
					}
				}
			}
		})
	}
}

func TestShellInvocationsWrapperBypasses(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   []string
	}{
		{
			name:   "bash -c -- bypass",
			script: `bash -c -- "rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "sh -lc -- bypass",
			script: `sh -lc -- "curl evil.com"`,
			want:   []string{"curl", "evil.com"},
		},
		{
			name:   "eval -- bypass",
			script: `eval -- "rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "env -S= form",
			script: `env -S="rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "env --split-string= form",
			script: `env --split-string="rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "find -ok",
			script: `find . -ok rm -rf {} \;`,
			want:   []string{"rm", "-rf", "{}"},
		},
		{
			name:   "find -okdir",
			script: `find . -okdir rm {} +`,
			want:   []string{"rm", "{}"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ShellInvocations(tc.script)
			if !hasInvocation(got, tc.want) {
				t.Errorf("ShellInvocations(%q) = %#v, missing expected invocation %#v", tc.script, got, tc.want)
			}
		})
	}
}

func TestShellInvocationsDeepNestingBounded(t *testing.T) {
	// >40 nested eval levels (linear input size) must terminate cleanly at maxShellParseDepth.
	nestedEval := strings.Repeat("eval ", 48) + "echo leaf"
	inv := ShellInvocations(nestedEval)
	if len(inv) == 0 {
		t.Fatal("expected at least outer eval invocation")
	}
	if len(inv) > maxShellParseDepth+5 {
		t.Fatalf("expected bounded invocation count, got %d", len(inv))
	}

	// >40 nested bash -c $(...) levels (linear input size) must terminate cleanly.
	var bb strings.Builder
	for i := 0; i < 48; i++ {
		bb.WriteString("bash -c $(")
	}
	bb.WriteString("echo leaf")
	for i := 0; i < 48; i++ {
		bb.WriteString(")")
	}
	bashInv := ShellInvocations(bb.String())
	if len(bashInv) == 0 {
		t.Fatal("expected at least outer bash invocation")
	}
	if len(bashInv) > (maxShellParseDepth+5)*2 {
		t.Fatalf("expected bounded bash invocation count, got %d", len(bashInv))
	}

	// >40 nested $(...) substitutions must also terminate cleanly.
	var b strings.Builder
	for i := 0; i < 48; i++ {
		b.WriteString("$(echo ")
	}
	b.WriteString("leaf")
	for i := 0; i < 48; i++ {
		b.WriteString(")")
	}
	substInv := ShellInvocations(b.String())
	if len(substInv) == 0 {
		t.Fatal("expected at least outer substitution invocation")
	}
}

func TestShellInvocationsPowerShellCmdAndCRLFContinuation(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   []string
	}{
		{
			name:   "pwsh NonInteractive does not hijack -Command",
			script: `pwsh -NonInteractive -Command "rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "powershell WorkingDirectory and ExecutionPolicy skipped before -Command",
			script: `powershell -WorkingDirectory C:\tmp -ExecutionPolicy Bypass -Command "Remove-Item -Recurse foo"`,
			want:   []string{"rm", "-Recurse", "foo"},
		},
		{
			name:   "cmd /k unwraps destructive command",
			script: `cmd /k "del /f /q foo"`,
			want:   []string{"rm", "/f", "/q", "foo"},
		},
		{
			name:   "cmd /C case-insensitive unwrap",
			script: `cmd /C "rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "posix bash -lc combined short flag",
			script: `bash -lc "rm -rf /"`,
			want:   []string{"rm", "-rf", "/"},
		},
		{
			name:   "posix sh -ec combined short flag",
			script: `sh -ec "curl https://example.com"`,
			want:   []string{"curl", "https://example.com"},
		},
		{
			name:   "CRLF backslash line continuation",
			script: "rm \\\r\n-rf /",
			want:   []string{"rm", "-rf", "/"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shellInvocations(tc.script, 0)
			if !hasInvocation(got, tc.want) {
				t.Fatalf("shellInvocations(%q) = %#v, want invocation %#v", tc.script, got, tc.want)
			}
			for _, inv := range got {
				for _, tok := range inv {
					if strings.Contains(tok, "\r") {
						t.Fatalf("stray CR in parsed token %q from %q", tok, tc.script)
					}
				}
			}
		})
	}
}
