package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/schema"
)

func TestRemoveKeyInFileJSONCEdgeCases(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		segs           []string
		wantAbsent     []string
		wantPresent    []string
		wantRemainingK []string // expected remaining keys in parent object
	}{
		{
			name: "string value with escapes, quotes, braces, and slashes",
			input: `{
  // top comment
  "target": "hello \"world\" \\ { } // /* */",
  "keep": "still-here"
}
`,
			segs:           []string{"target"},
			wantAbsent:     []string{"target", "hello"},
			wantPresent:    []string{"// top comment", `"keep": "still-here"`},
			wantRemainingK: []string{"keep"},
		},
		{
			name: "object with line and block comments containing unmatched braces and quotes",
			input: `{
  // header comment
  "mcpServers": {
    "commented": {
      // { unmatched open brace and " quote
      "command": "node",
      /* } unmatched close brace and " quote and [ bracket */
      "args": [
        // [ unmatched bracket and " quote
        "server.js" /* ] " */
      ]
    },
    "keep": {
      "command": "echo"
    }
  }
}
`,
			segs:           []string{"mcpServers", "commented"},
			wantAbsent:     []string{"commented", "server.js"},
			wantPresent:    []string{"// header comment", `"keep"`, `"command": "echo"`},
			wantRemainingK: []string{"keep"},
		},
		{
			name: "array value containing comments with brackets and quotes",
			input: `{
  "items": [
    // [ unmatched bracket and " quote
    "one",
    /* ] } " block comment */
    "two"
  ],
  "keep": true
}
`,
			segs:           []string{"items"},
			wantAbsent:     []string{"items", `"one"`, `"two"`},
			wantPresent:    []string{`"keep": true`},
			wantRemainingK: []string{"keep"},
		},
		{
			name: "primitive followed by inline block comment before comma",
			input: `{
  "flag": true /* keep inline comment */,
  "count": 42
}
`,
			segs:           []string{"flag"},
			wantAbsent:     []string{`"flag"`, "true"},
			wantPresent:    []string{"/* keep inline comment */", `"count": 42`},
			wantRemainingK: []string{"count"},
		},
		{
			name: "primitive followed by inline line comment at end of object",
			input: `{
  "keep": "ok",
  "num": 123 // preserve trailing line comment
}
`,
			segs:           []string{"num"},
			wantAbsent:     []string{`"num"`, "123"},
			wantPresent:    []string{`"keep": "ok"`, "// preserve trailing line comment"},
			wantRemainingK: []string{"keep"},
		},
		{
			name: "null primitive followed by inline block comment",
			input: `{
  "a": 1,
  "b": null /* keep inline comment */
}
`,
			segs:           []string{"b"},
			wantAbsent:     []string{`"b"`, "null"},
			wantPresent:    []string{`"a": 1`, "/* keep inline comment */"},
			wantRemainingK: []string{"a"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "affer.json")
			if err := os.WriteFile(path, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := removeKeyInFile(path, tc.segs); err != nil {
				t.Fatalf("removeKeyInFile(%v): %v", tc.segs, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			out := string(raw)
			root, err := schema.ParseJSONC(out)
			if err != nil {
				t.Fatalf("resulting JSONC invalid: %v\n--- output ---\n%s", err, out)
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(out, absent) {
					t.Errorf("output still contains %q:\n%s", absent, out)
				}
			}
			for _, present := range tc.wantPresent {
				if !strings.Contains(out, present) {
					t.Errorf("output lost %q:\n%s", present, out)
				}
			}
			parent := root
			for _, seg := range tc.segs[:len(tc.segs)-1] {
				parent = parent.Props[seg]
			}
			if len(parent.Keys) != len(tc.wantRemainingK) {
				t.Fatalf("remaining keys = %v, want %v\n--- output ---\n%s", parent.Keys, tc.wantRemainingK, out)
			}
			for i, wantK := range tc.wantRemainingK {
				if parent.Keys[i] != wantK {
					t.Errorf("remaining key[%d] = %q, want %q", i, parent.Keys[i], wantK)
				}
			}
		})
	}
}

func TestMCPRemovePositionsAndComments(t *testing.T) {
	initial := `{
  // global comment to keep
  "mcpServers": {
    "first": {
      // { brace and " quote inside comment
      "command": "cmd1",
      "args": ["--msg", "a \"quoted\" } arg"]
    },
    "middle": {
      /* } unmatched close brace and " quote */
      "command": "cmd2",
      "disabled": false // inline primitive comment
    },
    "last": {
      "command": "cmd3"
    }
  }
}
`
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	runRemove := func(name string, wantRemaining []string) {
		t.Helper()
		var outBuf, errBuf strings.Builder
		c := New(IO{Stdout: &outBuf, Stderr: &errBuf, Stdin: strings.NewReader("")},
			[]string{"--config", cfgPath, "mcp", "remove", name})
		if code := c.Run(); code != ExitOK {
			t.Fatalf("mcp remove %s: exit=%d stderr=%s", name, code, errBuf.String())
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if !strings.Contains(text, "// global comment to keep") {
			t.Fatalf("after removing %s: global comment was lost:\n%s", name, text)
		}
		root, err := schema.ParseJSONC(text)
		if err != nil {
			t.Fatalf("after removing %s: invalid JSONC: %v\n%s", name, err, text)
		}
		servers := root.Props["mcpServers"]
		if servers == nil || len(servers.Keys) != len(wantRemaining) {
			t.Fatalf("after removing %s: servers=%v, want %v\n%s", name, servers, wantRemaining, text)
		}
		for i, k := range wantRemaining {
			if servers.Keys[i] != k {
				t.Errorf("after removing %s: key[%d]=%q, want %q", name, i, servers.Keys[i], k)
			}
		}
	}

	// Remove middle, then last (preceding comma), then first (only remaining entry).
	runRemove("middle", []string{"first", "last"})
	runRemove("last", []string{"first"})
	runRemove("first", nil)

	// Also verify removing the first entry directly from a multi-entry object.
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	runRemove("first", []string{"middle", "last"})
}

func TestMCPFlagValidationAndOffsetAtLineCol(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "affer.json")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("AFFER_DATA_DIR", filepath.Join(tmp, "data"))
	t.Setenv("HOME", tmp)
	t.Setenv("NO_COLOR", "1")

	runMCP := func(args ...string) (int, string, string) {
		var outBuf, errBuf strings.Builder
		full := append([]string{"--config", cfgPath, "mcp"}, args...)
		c := New(IO{Stdout: &outBuf, Stderr: &errBuf, Stdin: strings.NewReader("")}, full)
		return c.Run(), outBuf.String(), errBuf.String()
	}

	// --flag=value syntax succeeds for transport, url, header, env.
	if code, _, errS := runMCP("add", "srv", "--transport=http", "--url=https://example.com", "--header=Authorization=Bearer tok", "--env=A=1"); code != ExitOK {
		t.Fatalf("mcp add --flag=value failed code=%d err=%q", code, errS)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{`"transport": "http"`, `"url": "https://example.com"`, `"Authorization": "Bearer tok"`, `"A": "1"`} {
		if !strings.Contains(text, want) {
			t.Errorf("cfg missing %q:\n%s", want, text)
		}
	}

	// --transport=http without --url must fail with ExitUsage.
	if code, _, _ := runMCP("add", "badhttp", "--transport=http", "somecmd"); code != ExitUsage {
		t.Fatalf("mcp add --transport=http without --url code=%d want %d", code, ExitUsage)
	}

	// --env==val (empty key) and --header==val must fail with ExitUsage.
	if code, _, _ := runMCP("add", "badenv", "--env==val", "echo"); code != ExitUsage {
		t.Fatalf("mcp add --env==val code=%d want %d", code, ExitUsage)
	}
	if code, _, _ := runMCP("add", "badhdr", "--header==val", "--url=https://example.com"); code != ExitUsage {
		t.Fatalf("mcp add --header==val code=%d want %d", code, ExitUsage)
	}

	// list/remove/get reject unknown flags and wrong arg counts.
	if code, _, _ := runMCP("list", "--bogus"); code != ExitUsage {
		t.Fatalf("mcp list --bogus code=%d want %d", code, ExitUsage)
	}
	if code, _, _ := runMCP("remove", "--bogus"); code != ExitUsage {
		t.Fatalf("mcp remove --bogus code=%d want %d", code, ExitUsage)
	}
	if code, _, _ := runMCP("remove", "srv", "extra"); code != ExitUsage {
		t.Fatalf("mcp remove extra arg code=%d want %d", code, ExitUsage)
	}
	if code, _, _ := runMCP("get", "--bogus"); code != ExitUsage {
		t.Fatalf("mcp get --bogus code=%d want %d", code, ExitUsage)
	}

	// offsetAtLineCol handles multi-byte UTF-8 lines accurately.
	utf8Src := "{\n  // 日本語 🚀 comment\n  \"café\": \"val\"\n}\n"
	// Line 2: ' ' (1), ' ' (2), '/' (3), '/' (4), ' ' (5), '日' (6), '本' (7), '語' (8), ' ' (9), '🚀' (10)
	off, ok := offsetAtLineCol(utf8Src, 2, 10)
	if !ok || !strings.HasPrefix(utf8Src[off:], "🚀") {
		t.Fatalf("offsetAtLineCol(line 2, col 10) = (%d, %v), rest=%q", off, ok, utf8Src[off:])
	}
	// Line 3: ' ' (1), ' ' (2), '"' (3), 'c' (4), 'a' (5), 'f' (6), 'é' (7), '"' (8)
	off3, ok := offsetAtLineCol(utf8Src, 3, 8)
	if !ok || utf8Src[off3] != '"' {
		t.Fatalf("offsetAtLineCol(line 3, col 8) = (%d, %v), byte=%q", off3, ok, utf8Src[off3])
	}
	if _, ok := offsetAtLineCol(utf8Src, 3, 100); ok {
		t.Fatalf("expected out-of-bounds col to return ok=false")
	}
}
