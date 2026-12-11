package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAtomicWriteOverwriteLeavesNoLeftovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "affer.json")

	if err := atomicWrite(path, []byte(`{"first": true}`+"\n"), 0o600); err != nil {
		t.Fatalf("first atomicWrite: %v", err)
	}
	if err := atomicWrite(path, []byte(`{"second": true}`+"\n"), 0o600); err != nil {
		t.Fatalf("second atomicWrite: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "{\"second\": true}\n" {
		t.Fatalf("content = %q, want %q", string(got), "{\"second\": true}\n")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "affer.json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("unexpected leftover files in dir: %v", names)
	}
}

func TestSetInFile_BoundedRegularFile(t *testing.T) {
	dir := t.TempDir()

	// Missing file preserves os.ErrNotExist.
	missing := filepath.Join(dir, "missing.json")
	if err := SetInFile(missing, "default_model", "openai/gpt-5"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file err = %v, want os.ErrNotExist", err)
	}

	// Directory is rejected as non-regular file.
	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := SetInFile(sub, "default_model", "openai/gpt-5"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory err = %v, want not a regular file", err)
	}

	// Oversized file exceeding maxConfigFileBytes is rejected.
	big := filepath.Join(dir, "big.json")
	payload := make([]byte, maxConfigFileBytes+128)
	for i := range payload {
		payload[i] = ' '
	}
	payload[0] = '{'
	payload[len(payload)-1] = '}'
	if err := os.WriteFile(big, payload, 0o600); err != nil {
		t.Fatalf("write big.json: %v", err)
	}
	if err := SetInFile(big, "default_model", "openai/gpt-5"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized file err = %v, want exceeds limit error", err)
	}
}

func TestWriteKeys_AtomicInMemoryAndCommentPreservation(t *testing.T) {
	t.Run("multi-key preserves comments", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "affer.json")
		orig := "// top comment\n{\n  // model comment\n  \"model\": \"anthropic/claude-sonnet-4-6\",\n  \"autoCompact\": true\n}\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write initial: %v", err)
		}
		err := WriteKeys(cfgPath,
			KeyUpdate{Key: "model", Value: "openai/gpt-5"},
			KeyUpdate{Key: "autoCompact", Value: false},
		)
		if err != nil {
			t.Fatalf("WriteKeys: %v", err)
		}
		got, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		s := string(got)
		if !strings.Contains(s, "// top comment") || !strings.Contains(s, "// model comment") {
			t.Fatalf("comments lost in %q", s)
		}
		if !strings.Contains(s, `"openai/gpt-5"`) || !strings.Contains(s, `false`) {
			t.Fatalf("updated values missing in %q", s)
		}
	})

	t.Run("validation failure leaves existing file untouched with no temp files", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "affer.json")
		orig := "// keep me\n{\n  \"model\": \"anthropic/claude-sonnet-4-6\"\n}\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write initial: %v", err)
		}
		// Key #1 is valid, key #2 has invalid type (autoCompact expects bool).
		err := WriteKeys(cfgPath,
			KeyUpdate{Key: "model", Value: "openai/gpt-5"},
			KeyUpdate{Key: "autoCompact", Value: "not-a-bool"},
		)
		if err == nil {
			t.Fatalf("expected validation error for invalid autoCompact type")
		}
		got, rerr := os.ReadFile(cfgPath)
		if rerr != nil {
			t.Fatalf("read after failed WriteKeys: %v", rerr)
		}
		if string(got) != orig {
			t.Fatalf("existing file mutated on failure: got %q, want %q", string(got), orig)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "affer.json" {
			t.Fatalf("leftover files after failed WriteKeys: %v", entries)
		}
	})

	t.Run("validation failure on new file creates nothing", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "new-affer.json")
		err := WriteKeys(cfgPath,
			KeyUpdate{Key: "model", Value: "openai/gpt-5"},
			KeyUpdate{Key: "autoCompact", Value: 12345},
		)
		if err == nil {
			t.Fatalf("expected validation error on new file")
		}
		if _, statErr := os.Stat(cfgPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected new file not to be created, stat err = %v", statErr)
		}
	})
}

func TestRemoveKey(t *testing.T) {
	dir := t.TempDir()

	// Middle key removal preserves comments and other keys.
	midPath := filepath.Join(dir, "mid.json")
	midSrc := "// header\n{\n  \"mcpServers\": {\n    \"first\": {\"command\": \"a\"},\n    \"second\": {\"command\": \"b\"},\n    \"third\": {\"command\": \"c\"}\n  }\n}\n"
	if err := os.WriteFile(midPath, []byte(midSrc), 0o600); err != nil {
		t.Fatalf("write mid: %v", err)
	}
	if err := RemoveKey(midPath, []string{"mcpServers", "second"}); err != nil {
		t.Fatalf("RemoveKey middle: %v", err)
	}
	gotMid, _ := os.ReadFile(midPath)
	if !strings.Contains(string(gotMid), "// header") || strings.Contains(string(gotMid), `"second"`) || !strings.Contains(string(gotMid), `"first"`) || !strings.Contains(string(gotMid), `"third"`) {
		t.Fatalf("unexpected mid result: %q", string(gotMid))
	}

	// Last key removal strips preceding comma cleanly.
	if err := RemoveKey(midPath, []string{"mcpServers", "third"}); err != nil {
		t.Fatalf("RemoveKey last: %v", err)
	}
	gotLast, _ := os.ReadFile(midPath)
	if strings.Contains(string(gotLast), `"third"`) || !strings.Contains(string(gotLast), `"first"`) {
		t.Fatalf("unexpected last result: %q", string(gotLast))
	}

	// Missing key returns error.
	if err := RemoveKey(midPath, []string{"mcpServers", "missing"}); err == nil {
		t.Fatalf("expected error for missing key")
	}

	// Directory rejected as non-regular.
	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := RemoveKey(sub, []string{"mcpServers", "a"}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory err = %v, want not a regular file", err)
	}

	// Oversized file rejected.
	big := filepath.Join(dir, "big.json")
	payload := make([]byte, maxConfigFileBytes+128)
	for i := range payload {
		payload[i] = ' '
	}
	payload[0] = '{'
	payload[len(payload)-1] = '}'
	if err := os.WriteFile(big, payload, 0o600); err != nil {
		t.Fatalf("write big: %v", err)
	}
	if err := RemoveKey(big, []string{"mcpServers", "a"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized err = %v, want exceeds limit", err)
	}
}

func TestOffsetAtLineCol_UTF8(t *testing.T) {
	utf8Src := "{\n  // 日本語 🚀 comment\n  \"café\": \"val\"\n}\n"
	off, ok := offsetAtLineCol(utf8Src, 2, 10)
	if !ok || !strings.HasPrefix(utf8Src[off:], "🚀") {
		t.Fatalf("offsetAtLineCol(line 2, col 10) = (%d, %v), rest=%q", off, ok, utf8Src[off:])
	}
	off3, ok := offsetAtLineCol(utf8Src, 3, 8)
	if !ok || utf8Src[off3] != '"' {
		t.Fatalf("offsetAtLineCol(line 3, col 8) = (%d, %v), byte=%q", off3, ok, utf8Src[off3])
	}
	if _, ok := offsetAtLineCol(utf8Src, 3, 100); ok {
		t.Fatalf("expected out-of-bounds col to return ok=false")
	}
}
