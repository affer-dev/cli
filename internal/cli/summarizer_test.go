package cli

import (
	"context"
	"testing"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
)

func TestAgentSummarizerPropagatesStreamedOverflow(t *testing.T) {
	summarize := makeAgentSummarizer("test/model", func(string) (ai.Provider, schema.ModelPrice, error) {
		return &overflowSummarizerProvider{}, schema.ModelPrice{ContextWindow: 8000}, nil
	})
	text, err := summarize(context.Background(), "transcript")
	if text != "" || err == nil || !ai.IsContextOverflow(err.Error()) {
		t.Fatalf("summarizer hid overflow: text=%q err=%v", text, err)
	}
}

type overflowSummarizerProvider struct{}

func (*overflowSummarizerProvider) Chat(context.Context, ai.ChatRequest) (chan schema.AiEvent, error) {
	ch := make(chan schema.AiEvent, 1)
	ch <- schema.AiEvent{Type: "error", Status: 413, Message: "request rejected"}
	close(ch)
	return ch, nil
}
func (*overflowSummarizerProvider) Close() error { return nil }
