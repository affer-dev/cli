package ai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func withShortStreamTimeouts(t *testing.T, first, idle, notice time.Duration) {
	t.Helper()
	oldFirst := streamFirstEventTimeout
	oldIdle := streamIdleTimeout
	oldNotice := streamWaitNoticeAfter
	streamFirstEventTimeout = first
	streamIdleTimeout = idle
	streamWaitNoticeAfter = notice
	t.Cleanup(func() {
		streamFirstEventTimeout = oldFirst
		streamIdleTimeout = oldIdle
		streamWaitNoticeAfter = oldNotice
	})
}

func TestSSEKeepaliveOnlyTimesOutAndReportsStatus(t *testing.T) {
	withShortStreamTimeouts(t, 120*time.Millisecond, 120*time.Millisecond, 25*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		tkr := time.NewTicker(15 * time.Millisecond)
		defer tkr.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tkr.C:
				_, _ = w.Write([]byte(": OPENROUTER PROCESSING\n\n"))
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "openrouter",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var statuses []string
	req := ChatRequest{
		Model: "nvidia/nemotron-3.5-lightning:free",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
		OnStatus: func(msg string) {
			mu.Lock()
			statuses = append(statuses, msg)
			mu.Unlock()
		},
	}

	start := time.Now()
	ch, err := p.Chat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var evs []schema.AiEvent
	for ev := range ch {
		evs = append(evs, ev)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("expected bounded keepalive timeout, took %v", time.Since(start))
	}

	mu.Lock()
	gotStatuses := append([]string(nil), statuses...)
	mu.Unlock()
	if len(gotStatuses) == 0 || !strings.Contains(gotStatuses[0], "OPENROUTER PROCESSING") {
		t.Fatalf("expected queue status notice during keepalives, got %v", gotStatuses)
	}

	var errEv *schema.AiEvent
	for i := range evs {
		if evs[i].Type == "error" {
			errEv = &evs[i]
			break
		}
	}
	if errEv == nil || !strings.Contains(errEv.Message, "timed out") || !strings.Contains(errEv.Message, "OPENROUTER PROCESSING") {
		t.Fatalf("expected actionable keepalive timeout error, got %+v", evs)
	}
}

func TestSSESilentBodyBeforeFirstDataTimesOutAcrossProviders(t *testing.T) {
	withShortStreamTimeouts(t, 80*time.Millisecond, 80*time.Millisecond, 20*time.Millisecond)

	for _, typ := range []string{"openai-compatible", "anthropic", "gemini"} {
		t.Run(typ, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
			}))
			defer srv.Close()

			p, err := NewProvider(ProviderConfig{
				Type:    typ,
				Name:    typ,
				BaseURL: srv.URL,
				APIKey:  "test-key",
			})
			if err != nil {
				t.Fatal(err)
			}
			ch, err := p.Chat(context.Background(), ChatRequest{
				Model: "m-1",
				Messages: []schema.Message{{
					Role:  schema.RoleUser,
					Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var evs []schema.AiEvent
			for ev := range ch {
				evs = append(evs, ev)
			}
			if len(evs) == 0 || evs[len(evs)-1].Type != "error" || !strings.Contains(evs[len(evs)-1].Message, "timed out") {
				t.Fatalf("%s: expected first-chunk timeout error, got %+v", typ, evs)
			}
		})
	}
}

func TestSSEMidStreamIdleTimeout(t *testing.T) {
	withShortStreamTimeouts(t, 120*time.Millisecond, 90*time.Millisecond, 20*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "openrouter",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Chat(context.Background(), ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotText string
	var gotErr string
	for ev := range ch {
		if ev.Type == "text_delta" {
			gotText += ev.Text
		}
		if ev.Type == "error" {
			gotErr = ev.Message
		}
	}
	if gotText != "hello" {
		t.Fatalf("expected initial delta before stall, got %q", gotText)
	}
	if !strings.Contains(gotErr, "stream stalled with no data") {
		t.Fatalf("expected mid-stream idle timeout error, got %q", gotErr)
	}
}

func TestSSEKeepaliveBeforeValidDataSucceeds(t *testing.T) {
	withShortStreamTimeouts(t, 300*time.Millisecond, 300*time.Millisecond, 10*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 0; i < 2; i++ {
			_, _ = w.Write([]byte(": OPENROUTER PROCESSING\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(20 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ready\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "openrouter",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawStatus bool
	ch, err := p.Chat(context.Background(), ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
		OnStatus: func(s string) {
			if strings.Contains(s, "OPENROUTER PROCESSING") {
				sawStatus = true
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotText string
	var gotStop schema.StopReason
	for ev := range ch {
		switch ev.Type {
		case "text_delta":
			gotText += ev.Text
		case "end":
			gotStop = ev.StopReason
		case "error":
			t.Fatalf("unexpected error: %s", ev.Message)
		}
	}
	if !sawStatus || gotText != "ready" || gotStop != schema.StopEndTurn {
		t.Fatalf("status=%v text=%q stop=%v", sawStatus, gotText, gotStop)
	}
}

func TestSSEContextCancelUnblocksKeepaliveStream(t *testing.T) {
	withShortStreamTimeouts(t, 5*time.Second, 5*time.Second, 10*time.Millisecond)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		tkr := time.NewTicker(15 * time.Millisecond)
		defer tkr.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tkr.C:
				_, _ = w.Write([]byte(": OPENROUTER PROCESSING\n\n"))
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	p, err := NewProvider(ProviderConfig{
		Type:    "openai-compatible",
		Name:    "openrouter",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := p.Chat(ctx, ChatRequest{
		Model: "m-1",
		Messages: []schema.Message{{
			Role:  schema.RoleUser,
			Parts: []schema.Part{{Type: schema.PartText, Text: "hi"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	time.AfterFunc(40*time.Millisecond, cancel)
	start := time.Now()
	for range ch {
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancel took too long to close keepalive stream: %v", time.Since(start))
	}
}
