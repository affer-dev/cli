package tools

import (
	"reflect"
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
