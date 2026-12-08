package compact

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
)

func TestCollectSummaryReportsStreamedOverflow(t *testing.T) {
	stream := make(chan schema.AiEvent, 2)
	stream <- schema.AiEvent{Type: "text_delta", Text: "incomplete"}
	stream <- schema.AiEvent{Type: "error", Status: 413, Message: "request rejected"}
	close(stream)
	text, err := CollectSummary(context.Background(), stream)
	if text != "" || err == nil || !ai.IsContextOverflow(err.Error()) {
		t.Fatalf("overflow must propagate without partial text: text=%q, err=%v", text, err)
	}
}

func TestCollectSummaryReportsStreamedError(t *testing.T) {
	stream := make(chan schema.AiEvent, 1)
	stream <- schema.AiEvent{Type: "error", Status: 500, Message: "service unavailable"}
	close(stream)
	_, err := CollectSummary(context.Background(), stream)
	if err == nil || !strings.Contains(err.Error(), "service unavailable") {
		t.Fatalf("streamed error lost: %v", err)
	}
}

func TestCollectSummaryCancellationUnblocksStalledStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stream := make(chan schema.AiEvent)
	result := make(chan error, 1)
	go func() {
		_, err := CollectSummary(ctx, stream)
		result <- err
	}()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation lost: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not unblock the summarizer stream")
	}
}

func TestCollectSummaryCombinesText(t *testing.T) {
	stream := make(chan schema.AiEvent, 3)
	stream <- schema.AiEvent{Type: "reasoning_delta", Text: "internal reasoning"}
	stream <- schema.AiEvent{Type: "text_delta", Text: "useful "}
	stream <- schema.AiEvent{Type: "text_delta", Text: "summary"}
	close(stream)
	text, err := CollectSummary(context.Background(), stream)
	if err != nil || text != "useful summary" {
		t.Fatalf("text=%q, err=%v", text, err)
	}
}
