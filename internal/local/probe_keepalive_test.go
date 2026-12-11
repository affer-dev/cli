package local

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestProbeKeepAliveConnectionReuse(t *testing.T) {
	t.Run("ollama_tags_show_and_error", func(t *testing.T) {
		var (
			newConns atomic.Int32
			failOnce atomic.Bool
		)
		failOnce.Store(true)

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/tags":
				if failOnce.Swap(false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"warming up"}` + "\n\n"))
					return
				}
				// Include trailing whitespace/newlines after JSON so json.NewDecoder leaves unread bytes.
				_, _ = w.Write([]byte(`{"models":[{"name":"llama3:8b","details":{"family":"llama"}}]}` + "   \n\n"))
			case "/api/show":
				_, _ = w.Write([]byte(`{"capabilities":["tools"],"model_info":{"llama.context_length":8192}}` + "\n\n"))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("not found\n"))
			}
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		srv.Start()
		defer srv.Close()

		client := srv.Client()
		// 1. Non-200 error response drains body and returns socket to idle pool.
		if _, err := probeOllama(context.Background(), client, "ollama", srv.URL); err == nil {
			t.Fatal("first probeOllama expected 503 error, got nil")
		}
		// 2. Repeated /api/tags + /api/show probes reuse the single TCP connection.
		for i := 0; i < 3; i++ {
			models, err := probeOllama(context.Background(), client, "ollama", srv.URL)
			if err != nil {
				t.Fatalf("probeOllama %d: %v", i, err)
			}
			if len(models) != 1 || models[0].ContextWindow != 8192 {
				t.Fatalf("probeOllama %d models = %+v", i, models)
			}
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("ollama probes opened %d TCP connections (503 + 3x tags+show), want 1", got)
		}
	})

	t.Run("llamacpp_models_props_and_error", func(t *testing.T) {
		var (
			newConns atomic.Int32
			failProp atomic.Bool
		)
		failProp.Store(true)

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5-coder","max_model_len":32768}]}` + "\n\n"))
			case "/props":
				if failProp.Swap(false) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte("temporary props error body\n"))
					return
				}
				_, _ = w.Write([]byte(`{"model_alias":"qwen2.5-coder","default_generation_settings":{"n_ctx":32768}}` + "\n\n"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		srv.Start()
		defer srv.Close()

		client := srv.Client()
		for i := 0; i < 3; i++ {
			models, err := probeLlamaCpp(context.Background(), client, "llamacpp", srv.URL)
			if err != nil {
				t.Fatalf("probeLlamaCpp %d: %v", i, err)
			}
			if len(models) != 1 || models[0].ContextWindow != 32768 {
				t.Fatalf("probeLlamaCpp %d models = %+v", i, models)
			}
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("llama.cpp probes opened %d TCP connections (3x models+props incl. 500), want 1", got)
		}
	})
}
