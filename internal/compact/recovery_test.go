package compact

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

func TestSummarizerOverflowShrinksSingleMessageBelowDefaultMinimum(t *testing.T) {
	msgs := []schema.Message{msg("long", schema.RoleUser, "BEGIN "+strings.Repeat("界", 20000)+" END")}
	var widths []int
	summary, err := summarizeWithRetry(context.Background(), Options{
		ContextWindow: 8000,
		Summarizer: func(_ context.Context, transcript string) (string, error) {
			widths = append(widths, len(transcript))
			if !utf8.ValidString(transcript) || !strings.Contains(transcript, "BEGIN") || !strings.Contains(transcript, "END") {
				t.Fatalf("retry must preserve valid text from both ends: %.100s", transcript)
			}
			if len(transcript) > 9000 {
				return "", errors.New("prompt is too long")
			}
			return "summary", nil
		},
	}, msgs, BuildSummarizerWindow(msgs, 8000))
	if err != nil || summary != "summary" {
		t.Fatalf("summary=%q, err=%v, widths=%v", summary, err, widths)
	}
	if len(widths) != 2 || widths[1] >= widths[0] || widths[1] > 8000 {
		t.Fatalf("retry did not shrink below the default minimum: %v", widths)
	}
}

func TestExplicitSummarizerWindowBudgetIncludesOmissionNotice(t *testing.T) {
	msgs := []schema.Message{msg("old", schema.RoleUser, strings.Repeat("x", 10000)),
		msg("summary", schema.RoleAssistant, SummaryMarker+"\nprevious decisions"),
		msg("current", schema.RoleUser, strings.Repeat("y", 10000))}
	w := buildSummarizerWindowWithin(msgs, 6000)
	if len(w.Transcript) > 6000 || !strings.Contains(w.Transcript, "previous decisions") || !strings.Contains(w.Transcript, "truncated") {
		t.Fatalf("explicit budget not respected: %d bytes, %.200s", len(w.Transcript), w.Transcript)
	}
}

func TestCanceledCompactionDoesNotChangeSession(t *testing.T) {
	for _, mode := range []string{"already canceled", "canceled during summary", "summarizer cancellation", "summarizer deadline"} {
		t.Run(mode, func(t *testing.T) {
			st, err := store.Open(t.TempDir() + "/state.db")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := st.CreateSession(&schema.Session{ID: "s", TimeCreated: 1, TimeUpdated: 1}); err != nil {
				t.Fatal(err)
			}
			original := msg("original", schema.RoleUser, "retain this prompt")
			if err := st.AppendMessage(&original); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "already canceled" {
				cancel()
			}
			wantErr := context.Canceled
			if mode == "summarizer deadline" {
				wantErr = context.DeadlineExceeded
			}
			calls := 0
			_, err = RecoverContext(ctx, Options{Store: st, SessionID: "s", ContextWindow: 8000,
				Summarizer: func(context.Context, string) (string, error) {
					calls++
					if mode == "canceled during summary" {
						cancel()
						return "partial summary", nil
					}
					return "", wantErr
				}})
			if !errors.Is(err, wantErr) {
				t.Fatalf("cancellation lost: %v", err)
			}
			if mode == "already canceled" && calls != 0 {
				t.Fatalf("summarizer ran on a canceled context")
			}
			history, err := st.History("s", true)
			if err != nil || len(history) != 1 || history[0].ID != original.ID {
				t.Fatalf("canceled compaction changed history: %+v, err=%v", history, err)
			}
			sess, err := st.GetSession("s")
			if err != nil || sess.SummaryMessageID != "" {
				t.Fatalf("canceled compaction rotated summary: %+v, err=%v", sess, err)
			}
		})
	}
}
