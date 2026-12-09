package ai

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

func TestAttachmentBase64CacheHitAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "shot.png")
	payload1 := []byte("\x89PNG\r\n\x1a\nfirst-image-bytes")
	if err := os.WriteFile(imgPath, payload1, 0o644); err != nil {
		t.Fatal(err)
	}

	origRead := attachmentReadFileFn
	invalidateAttachmentCache()
	t.Cleanup(func() {
		attachmentReadFileFn = origRead
		invalidateAttachmentCache()
	})

	var reads atomic.Int32
	attachmentReadFileFn = func(p string) ([]byte, error) {
		reads.Add(1)
		return os.ReadFile(p)
	}

	// First call reads and caches.
	b64, mime, err := readAttachmentBase64(imgPath, "", "image/png")
	if err != nil {
		t.Fatalf("first readAttachmentBase64: %v", err)
	}
	if b64 != base64.StdEncoding.EncodeToString(payload1) || mime != "image/png" || reads.Load() != 1 {
		t.Fatalf("unexpected first result: mime=%q reads=%d", mime, reads.Load())
	}

	// Concurrent reads hit the cache without re-reading disk.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotB64, gotMime, gerr := readAttachmentBase64(imgPath, "", "")
			if gerr != nil || gotB64 != b64 || gotMime != "image/png" {
				t.Errorf("cached read mismatch: err=%v mime=%q", gerr, gotMime)
			}
		}()
	}
	wg.Wait()
	if reads.Load() != 1 {
		t.Fatalf("expected 1 disk read across cached calls, got %d", reads.Load())
	}

	// Modifying file content & mtime invalidates cache.
	time.Sleep(15 * time.Millisecond)
	payload2 := []byte("\x89PNG\r\n\x1a\nsecond-updated-image-bytes-longer")
	if err := os.WriteFile(imgPath, payload2, 0o644); err != nil {
		t.Fatal(err)
	}
	b64v2, _, err := readAttachmentBase64(imgPath, "image/webp", "image/png")
	if err != nil {
		t.Fatalf("second readAttachmentBase64: %v", err)
	}
	if b64v2 != base64.StdEncoding.EncodeToString(payload2) || reads.Load() != 2 {
		t.Fatalf("expected cache invalidation on file edit, reads=%d", reads.Load())
	}
}

func BenchmarkFetchCatalog(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"data":[`)
	for i := 0; i < 200; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id":"vendor/model-%03d","context_length":128000,"pricing":{"prompt":"0.000002","completion":"0.000010"},"supported_parameters":["reasoning"],"architecture":{"input_modalities":["text","image"]}}`, i)
	}
	sb.WriteString(`]}`)
	body := []byte(sb.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	cfg := ProviderConfig{Name: "openrouter", Type: "openai-compatible", BaseURL: srv.URL, APIKey: "k"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := FetchCatalog(context.Background(), cfg)
		if len(got) != 200 {
			b.Fatalf("expected 200 models, got %d", len(got))
		}
	}
}

func BenchmarkEstimateInputTokens(b *testing.B) {
	msgs := make([]schema.Message, 0, 40)
	bigOut := strings.Repeat("line of tool output text\n", 1000)
	for i := 0; i < 40; i++ {
		msgs = append(msgs, schema.Message{
			Role: schema.RoleAssistant,
			Parts: []schema.Part{
				{Type: schema.PartText, Text: "Inspecting workspace files and running checks."},
				{
					Type: schema.PartToolCall,
					Tool: "edit",
					Args: map[string]any{
						"path":       "internal/agent/loop.go",
						"old_string": "func oldImpl() error { return nil }",
						"new_string": "func newImpl() error { return nil }",
						"options":    []any{"fast", "atomic", 3, true},
					},
				},
				{Type: schema.PartToolResult, Tool: "read", Output: bigOut},
			},
		})
	}
	tools := make([]ToolDef, 0, 15)
	for i := 0; i < 15; i++ {
		tools = append(tools, ToolDef{
			Name:        fmt.Sprintf("tool_%02d", i),
			Description: "Perform a structured workspace operation with bounded output.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":  map[string]any{"type": "string", "description": "Target file path"},
					"limit": map[string]any{"type": "integer", "description": "Maximum lines"},
				},
				"required": []any{"path"},
			},
		})
	}
	req := ChatRequest{
		System:   strings.Repeat("System prompt guidance. ", 200),
		Messages: msgs,
		Tools:    tools,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if tok := estimateInputTokens(req); tok <= 0 {
			b.Fatal("expected positive token estimate")
		}
	}
}
