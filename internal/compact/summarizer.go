package compact

import (
	"context"
	"fmt"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// CollectSummary reads a summarizer response, preserving provider errors so
// compaction can retry overflows instead of accepting an incomplete summary.
func CollectSummary(ctx context.Context, stream <-chan schema.AiEvent) (string, error) {
	var text strings.Builder
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case event, ok := <-stream:
			if !ok {
				return text.String(), nil
			}
			switch event.Type {
			case "text_delta":
				text.WriteString(event.Text)
			case "error":
				if event.Status == 413 {
					return "", fmt.Errorf("summarizer context window exceeded: %s", event.Message)
				}
				return "", fmt.Errorf("summarizer failed: %s", event.Message)
			}
		}
	}
}
