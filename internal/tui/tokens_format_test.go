package tui

import (
	"strings"
	"testing"
)

func TestHumanTokens(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1k"},
		{1200, "1.2k"},
		{12499, "12.5k"},
		{200000, "200k"},
		{999999, "1000k"},
		{1000000, "1M"},
		{1100000, "1.1M"},
	}
	for _, c := range cases {
		if got := humanTokens(c.in); got != c.want {
			t.Errorf("humanTokens(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The composer meter is the TUI surface where raw token counts used to spill
// the full number; it must stay compact at every size.
func TestContextMeterIsCompact(t *testing.T) {
	app, _ := newTestApp(t)
	app.mu.Lock()
	app.contextTok = 1234567
	app.mu.Unlock()
	m := model{app: app, width: 120}
	footer := m.renderFooter(0)
	if !strings.Contains(footer, "context 1.2M/") {
		t.Fatalf("meter not compact: %q", footer)
	}
	if strings.Contains(footer, "1234567") {
		t.Fatalf("meter leaked a raw token count: %q", footer)
	}
}
