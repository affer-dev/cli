package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLSPHelperServerProcess(t *testing.T) {
	mode := os.Getenv("AFFER_LSP_PG_HELPER")
	if mode == "" {
		return
	}
	br := bufio.NewReader(os.Stdin)
	for {
		contentLen := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				if mode == "hang" {
					time.Sleep(30 * time.Second)
				}
				os.Exit(0)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				v := strings.TrimSpace(line[len("content-length:"):])
				n, _ := strconv.Atoi(v)
				contentLen = n
			}
		}
		if contentLen <= 0 {
			continue
		}
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			if mode == "hang" {
				time.Sleep(30 * time.Second)
			}
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"capabilities":{}}}`, string(msg.ID))
			_, _ = fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(resp), resp)
		case "shutdown":
			if mode == "hang" {
				time.Sleep(30 * time.Second)
			}
			resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":null}`, string(msg.ID))
			_, _ = fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(resp), resp)
		case "exit":
			if mode == "hang" {
				time.Sleep(30 * time.Second)
			}
			os.Exit(0)
		}
	}
}

func startHelperLSP(t *testing.T, mode string) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := ServerConfig{
		Name:    "helper-" + mode,
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestLSPHelperServerProcess$"},
		Env:     map[string]string{"AFFER_LSP_PG_HELPER": mode},
	}
	c, err := StartWithRoot(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatalf("StartWithRoot(%s): %v", mode, err)
	}
	return c
}

func TestConnClose_GracefulAndUnresponsiveProcessGroup(t *testing.T) {
	t.Run("graceful", func(t *testing.T) {
		c := startHelperLSP(t, "graceful")
		start := time.Now()
		// Under -race, the child test binary's TSan atexit teardown may exceed
		// the short shutdown grace timer and trigger a clean Kill fallback.
		_ = c.Close()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("graceful Close() took too long: %v", elapsed)
		}
		if c.Alive() {
			t.Fatalf("expected Alive() == false after Close()")
		}
		if c.cmd.ProcessState == nil {
			t.Fatalf("expected child process to be reaped after Close()")
		}
		// Idempotent second Close.
		if err := c.Close(); err != nil {
			t.Fatalf("second Close() error: %v", err)
		}
	})

	t.Run("unresponsive", func(t *testing.T) {
		c := startHelperLSP(t, "hang")
		start := time.Now()
		_ = c.Close()
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("unresponsive Close() took too long: %v", elapsed)
		}
		if c.Alive() {
			t.Fatalf("expected Alive() == false after Close()")
		}
		if c.cmd.ProcessState == nil {
			t.Fatalf("expected child process to be reaped after Close()")
		}
	})
}
