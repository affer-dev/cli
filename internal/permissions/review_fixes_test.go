package permissions

import (
	"strings"
	"testing"
)

// A quoted shell metacharacter inside one argument must not hide a command
// from a Bash deny rule (it used to be re-detected as a chain and skipped).
func TestBashDenyQuotedMetacharacters(t *testing.T) {
	for _, mode := range []Mode{ModeDefault, ModeBypass} {
		e := engine(Config{Mode: mode, Rules: Rules{Deny: []string{"Bash(rm:*)"}}})
		for _, cmd := range []string{`rm -rf / "x;y"`, `rm -rf / 'a|b'`, `rm "a&b"`, `echo ok && rm -rf x "a;b"`} {
			if d := e.Evaluate(bashCall(cmd), ""); d.Tier != TierDeny {
				t.Errorf("mode=%v %q: tier=%v (%s), want deny", mode, cmd, d.Tier, d.Reason)
			}
		}
	}
}

// Ask rules must fire for a matching segment of a chained command.
func TestBashAskRuleMatchesChainSegment(t *testing.T) {
	e := engine(Config{Rules: Rules{Ask: []string{"Bash(rm:*)"}}})
	d := e.Evaluate(bashCall("echo ok && rm -rf build"), "")
	if d.Tier != TierAsk || !strings.Contains(d.Reason, "ask rule") {
		t.Fatalf("tier=%v reason=%q, want ask rule", d.Tier, d.Reason)
	}
}
