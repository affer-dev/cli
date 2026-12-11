package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMCPHelperServerProcess(t *testing.T) {
	mode := os.Getenv("AFFER_MCP_PG_HELPER")
	if mode == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"helper","version":"1.0"}}}`+"\n", string(msg.ID))
		case "tools/list":
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`+"\n", string(msg.ID))
		}
	}
	if mode == "hang" {
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func startHelperMCP(t *testing.T, mode string) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := ServerConfig{
		Name:    "helper-" + mode,
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestMCPHelperServerProcess$"},
		Env:     map[string]string{"AFFER_MCP_PG_HELPER": mode},
	}
	c, err := Connect(ctx, cfg)
	if err != nil {
		t.Fatalf("Connect(%s): %v", mode, err)
	}
	return c
}

func TestConnClose_GracefulAndUnresponsiveProcessGroup(t *testing.T) {
	t.Run("graceful", func(t *testing.T) {
		c := startHelperMCP(t, "graceful")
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
		if err := c.Close(); err != nil {
			t.Fatalf("second Close() error: %v", err)
		}
	})

	t.Run("unresponsive", func(t *testing.T) {
		c := startHelperMCP(t, "hang")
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
