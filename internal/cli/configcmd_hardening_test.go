package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
)

func TestWriteConfigKeys_RejectsNonRegularAndOversized(t *testing.T) {
	dir := t.TempDir()
	c := New(IO{}, nil)

	// Directory rejected as non-regular.
	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := c.writeConfigKeys(sub, configKeyUpdate{Key: "default_model", Value: "gpt-5"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory err = %v, want not a regular file", err)
	}

	// Oversized file exceeding 2<<20 rejected.
	big := filepath.Join(dir, "big.json")
	payload := make([]byte, 2<<20+128)
	for i := range payload {
		payload[i] = ' '
	}
	payload[0] = '{'
	payload[len(payload)-1] = '}'
	if err := os.WriteFile(big, payload, 0o600); err != nil {
		t.Fatalf("write big.json: %v", err)
	}
	if err := c.writeConfigKeys(big, configKeyUpdate{Key: "default_model", Value: "gpt-5"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized err = %v, want exceeds limit error", err)
	}
}

func TestWriteConfigKeys_AtomicRollbackOnInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "affer.json")
	orig := "// keep comment\n{\"default_model\": \"claude-sonnet-4-6\"}\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	c := New(IO{}, nil)
	// Invalid dot path or invalid config value type should trigger rollback.
	err := c.writeConfigKeys(cfgPath, configKeyUpdate{Key: "default_model", Value: 12345})
	if err == nil {
		t.Fatalf("expected error for invalid config value type")
	}
	got, rerr := os.ReadFile(cfgPath)
	if rerr != nil {
		t.Fatalf("read after rollback: %v", rerr)
	}
	if string(got) != orig {
		t.Fatalf("rollback content = %q, want %q", string(got), orig)
	}
}

func TestRemoveKeyInFile_RejectsNonRegularAndOversized(t *testing.T) {
	dir := t.TempDir()

	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := config.RemoveKey(sub, []string{"mcpServers", "demo"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory err = %v, want not a regular file", err)
	}

	big := filepath.Join(dir, "big.json")
	payload := make([]byte, 2<<20+128)
	for i := range payload {
		payload[i] = ' '
	}
	payload[0] = '{'
	payload[len(payload)-1] = '}'
	if err := os.WriteFile(big, payload, 0o600); err != nil {
		t.Fatalf("write big.json: %v", err)
	}
	if err := config.RemoveKey(big, []string{"mcpServers", "demo"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized err = %v, want exceeds limit error", err)
	}
}
