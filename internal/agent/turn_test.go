package agent

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/schema"
)

type mockTitleProvider struct {
	chunks []string
	stall  bool
}

func (m *mockTitleProvider) Name() string { return "mock" }
func (m *mockTitleProvider) Close() error { return nil }
func (m *mockTitleProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	ch := make(chan schema.AiEvent, len(m.chunks))
	for _, s := range m.chunks {
		ch <- schema.AiEvent{Type: "text_delta", Text: s}
	}
	if !m.stall {
		close(ch)
	}
	return ch, nil
}

func TestGenerateTitleUTF8TruncationAndCRLF(t *testing.T) {
	// >80-byte multi-byte UTF-8 title (CJK + emoji straddling byte 80).
	longTitle := strings.Repeat("日本語テスト", 5) + "🚀🔥✨" + strings.Repeat("追加", 5)
	factory := func(string) (ai.Provider, schema.ModelPrice, error) {
		return &mockTitleProvider{chunks: []string{longTitle}}, schema.ModelPrice{}, nil
	}
	got := GenerateTitle(context.Background(), factory, "mock/m1", "hi")
	if got == "" {
		t.Fatal("expected non-empty truncated UTF-8 title")
	}
	if len(got) > 80 {
		t.Fatalf("len(title) = %d, want <= 80", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("GenerateTitle produced invalid UTF-8: %q", got)
	}

	// CRLF and bare CR sanitization.
	crlfFactory := func(string) (ai.Provider, schema.ModelPrice, error) {
		return &mockTitleProvider{chunks: []string{"\"Fix\r\nAuth\rFlow.\"\r\n"}}, schema.ModelPrice{}, nil
	}
	gotCRLF := GenerateTitle(context.Background(), crlfFactory, "mock/m1", "hi")
	if strings.ContainsAny(gotCRLF, "\r\n") {
		t.Fatalf("GenerateTitle retained CR/LF: %q", gotCRLF)
	}
	if gotCRLF != "Fix Auth Flow" {
		t.Fatalf("GenerateTitle(CRLF) = %q, want %q", gotCRLF, "Fix Auth Flow")
	}
}

func TestGenerateTitleReturnsPromptlyOnCanceledOrStalledStream(t *testing.T) {
	// 1. Pre-canceled context returns immediately without calling factory.
	called := false
	preCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	got := GenerateTitle(preCanceled, func(string) (ai.Provider, schema.ModelPrice, error) {
		called = true
		return &mockTitleProvider{stall: true}, schema.ModelPrice{}, nil
	}, "mock/m1", "hi")
	if got != "" || called {
		t.Fatalf("pre-canceled GenerateTitle = %q (called=%v), want empty without calling factory", got, called)
	}

	// 2. Stalled provider stream that never closes returns promptly when ctx cancels.
	ctx, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	start := time.Now()
	got = GenerateTitle(ctx, func(string) (ai.Provider, schema.ModelPrice, error) {
		return &mockTitleProvider{chunks: []string{"Partial Title"}, stall: true}, schema.ModelPrice{}, nil
	}, "mock/m1", "hi")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("GenerateTitle hung for %v on stalled stream", elapsed)
	}
	if got != "" && got != "Partial Title" {
		t.Fatalf("unexpected title from stalled stream: %q", got)
	}
}
