package permissions

import "testing"

// TestBashDenyInsideQuotedParenCommandSubstitution verifies that permission
// deny rules catch dangerous commands hidden behind quoted/escaped parentheses
// or nested substitutions inside $(...).
func TestBashDenyInsideQuotedParenCommandSubstitution(t *testing.T) {
	cases := []struct {
		name string
		rule string
		cmd  string
	}{
		{
			name: "single-quoted open paren before rm",
			rule: "Bash(rm:*)",
			cmd:  `echo "$(echo '('; rm -rf /)"`,
		},
		{
			name: "single-quoted close paren before curl",
			rule: "Bash(curl:*)",
			cmd:  `echo "$(echo ')'; curl http://x)"`,
		},
		{
			name: "double-quoted open paren before rm",
			rule: "Bash(rm:*)",
			cmd:  `echo "$(echo "("; rm -rf /)"`,
		},
		{
			name: "escaped close paren before curl",
			rule: "Bash(curl:*)",
			cmd:  `echo "$(echo \); curl http://x)"`,
		},
		{
			name: "nested substitution inside double quotes",
			rule: "Bash(rm:*)",
			cmd:  `$(echo "$(rm -rf /)")`,
		},
	}

	for _, mode := range []Mode{ModeDefault, ModeBypass} {
		for _, tc := range cases {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				e := engine(Config{Mode: mode, Rules: Rules{Deny: []string{tc.rule}}})
				if d := e.Evaluate(bashCall(tc.cmd), ""); d.Tier != TierDeny {
					t.Fatalf("mode=%v rule=%q cmd=%q: tier=%v (%s), want deny", mode, tc.rule, tc.cmd, d.Tier, d.Reason)
				}
			})
		}
	}
}
