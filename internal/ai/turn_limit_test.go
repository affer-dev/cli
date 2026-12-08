package ai

import (
	"context"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestSessionTurnLimitClassification(t *testing.T) {
	for _, text := range []string{"session_turn_limit_exceeded", "TURN_LIMIT_EXCEEDED", "This conversation reached 100 model turns", "已回复100轮，达到上限"} {
		if !IsSessionTurnLimit(text) {
			t.Errorf("missed turn limit: %q", text)
		}
	}
	for _, text := range []string{"", "rate_limit_exceeded", "insufficient_quota", "maximum context length exceeded"} {
		if IsSessionTurnLimit(text) {
			t.Errorf("misclassified: %q", text)
		}
	}
}

func TestResponsesStreamPreservesTurnLimitCode(t *testing.T) {
	ch := make(chan schema.AiEvent, 1)
	st := &responsesStream{ctx: context.Background(), ch: ch}
	st.fail("session_turn_limit_exceeded", "This conversation cannot continue")
	ev := <-ch
	if ev.Type != "error" || ev.Status != 400 || !IsSessionTurnLimit(ev.Message) {
		t.Fatalf("lost recoverable error code: %+v", ev)
	}
}
