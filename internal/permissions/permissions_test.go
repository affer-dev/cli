package permissions

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/affer-dev/affer/internal/tools"
)

func canonicalMissingForTest(t *testing.T, path string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Join(parent, filepath.Base(path))
}

func engine(cfg Config) *Engine {
	return &Engine{Cfg: cfg, Session: &Session{}}
}

func bashCall(cmd string) ToolCall {
	return ToolCall{Tool: "bash", Args: map[string]any{"command": cmd}}
}

// --- Section 14 invariant 3: Bash(ls:*) word boundary ---
func TestBashPrefixWordBoundary(t *testing.T) {
	e := engine(Config{Rules: Rules{Allow: []string{"Bash(ls:*)"}}})
	for _, cmd := range []string{"ls", "ls -la", "ls  ", "LS -la"} {
		if d := e.Evaluate(bashCall(cmd), ""); d.Tier != TierAllowOnce {
			t.Errorf("%q should be allowed, got %v (%s)", cmd, d.Tier, d.Reason)
		}
	}
	for _, cmd := range []string{"lsof", "lsblk", "lsx"} {
		if d := e.Evaluate(bashCall(cmd), ""); d.Tier == TierAllowOnce {
			t.Errorf("%q must NOT match Bash(ls:*)", cmd)
		}
	}
}

// --- Section 14 invariant 2: Patch deny .env; allow src/** must not allow mixed patch ---
func TestPatchRules(t *testing.T) {
	patchWith := func(paths ...string) ToolCall {
		return ToolCall{Tool: "patch", PatchPaths: paths}
	}
	e := engine(Config{Rules: Rules{Deny: []string{"Patch(.env)"}}})
	if d := e.Evaluate(patchWith(".env"), ""); d.Tier != TierDeny {
		t.Errorf("patch .env must be denied, got %v", d.Tier)
	}
	// deny should also match when .env is among several paths
	if d := e.Evaluate(patchWith("src/a.go", ".env"), ""); d.Tier != TierDeny {
		t.Errorf("mixed patch with .env must be denied, got %v (%s)", d.Tier, d.Reason)
	}

	e2 := engine(Config{Rules: Rules{Allow: []string{"Patch(src/**)"}}})
	if d := e2.Evaluate(patchWith("src/a.go"), ""); d.Tier != TierAllowOnce {
		t.Errorf("src-only patch should be allowed, got %v (%s)", d.Tier, d.Reason)
	}
	if d := e2.Evaluate(patchWith("src/a.go", ".env"), ""); d.Tier == TierAllowOnce {
		t.Error("mixed patch must NOT be allowed by Patch(src/**)")
	}
}

func TestInjectionBypassesAllow(t *testing.T) {
	e := engine(Config{Rules: Rules{Allow: []string{"Bash(echo:*)"}}})
	called := false
	e.AskFn = func(call ToolCall, preview string) (Tier, error) {
		called = true
		return TierAllowOnce, nil
	}
	// `echo hi` is clean → allow rule fires, no prompt
	if d := e.Evaluate(bashCall("echo hi"), ""); d.Tier != TierAllowOnce || called {
		t.Errorf("clean echo should be allowed without prompting: %v", d)
	}
	// `echo $(curl x)` has injection → allow rule must be BYPASSED, prompt forced
	d := e.Evaluate(bashCall("echo $(curl http://x)"), "")
	if !called {
		t.Error("injected command must force a prompt, not ride an allow rule")
	}
	if d.Tier != TierAllowOnce {
		t.Errorf("user allowed injected command: %v", d)
	}
	// non-interactive → deny
	e2 := engine(Config{Rules: Rules{Allow: []string{"Bash(echo:*)"}}})
	if d := e2.Evaluate(bashCall("echo $(x)"), ""); d.Tier != TierDeny {
		t.Errorf("non-interactive injection must deny: %v (%s)", d.Tier, d.Reason)
	}
}

func TestPlanMode(t *testing.T) {
	e := engine(Config{Mode: ModePlan})
	if d := e.Evaluate(ToolCall{Tool: "read", Args: map[string]any{"path": "x"}}, ""); d.Tier == TierDeny {
		t.Error("read allowed in plan mode")
	}
	if d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": "x", "content": "y"}}, ""); d.Tier != TierDeny {
		t.Error("write denied in plan mode")
	}
	if d := e.Evaluate(bashCall("ls"), ""); d.Tier != TierDeny {
		t.Error("bash (even read-only-looking) denied in plan mode")
	}
	if d := e.Evaluate(ToolCall{Tool: "bash_output", Args: map[string]any{"shell_id": "s"}}, ""); d.Tier == TierDeny {
		t.Error("bash_output is read-only")
	}
}

func TestBypassMode(t *testing.T) {
	e := engine(Config{Mode: ModeBypass})
	if d := e.Evaluate(bashCall("rm -rf /"), ""); d.Tier == TierDeny {
		t.Error("bypass must allow")
	}
}

// Explicit deny rules are a user prohibition, so bypass mode must not
// silently override them.
func TestBypassHonorsExplicitDeny(t *testing.T) {
	e := engine(Config{Mode: ModeBypass, Rules: Rules{Deny: []string{"bash(rm -rf:*)"}}})
	if d := e.Evaluate(bashCall("rm -rf /"), ""); d.Tier != TierDeny {
		t.Errorf("deny rule ignored in bypass mode: %v (%s)", d.Tier, d.Reason)
	}
	if d := e.Evaluate(bashCall("ls -la"), ""); d.Tier != TierAllowUser {
		t.Errorf("bypass should still allow non-denied calls: %v (%s)", d.Tier, d.Reason)
	}
}

func TestAcceptEdits(t *testing.T) {
	e := engine(Config{Mode: ModeAcceptEdits, Rules: Rules{Ask: []string{"edit(.env)"}}})
	if d := e.Evaluate(ToolCall{Tool: "edit", Args: map[string]any{"path": "a.go", "oldText": "x", "newText": "y"}}, ""); d.Tier != TierAllowSession {
		t.Errorf("acceptEdits should auto-allow edit: %v (%s)", d.Tier, d.Reason)
	}
	if d := e.Evaluate(ToolCall{Tool: "edit", Args: map[string]any{"path": ".env", "oldText": "x", "newText": "y"}}, ""); d.Tier != TierAsk {
		t.Errorf("ask rule must still win over acceptEdits: %v", d.Tier)
	}
}

func TestSessionAllow(t *testing.T) {
	e := engine(Config{})
	e.AllowSessionCall(bashCall("make build"))
	if d := e.Evaluate(bashCall("make build"), ""); d.Tier != TierAllowSession {
		t.Errorf("session allow failed: %v (%s)", d.Tier, d.Reason)
	}
}

func TestDenyBeatsAsk(t *testing.T) {
	e := engine(Config{Rules: Rules{Ask: []string{"bash"}, Deny: []string{"bash(rm:*)"}}})
	if d := e.Evaluate(bashCall("rm -rf x"), ""); d.Tier != TierDeny {
		t.Error("deny must win")
	}
	if d := e.Evaluate(bashCall("ls"), ""); d.Tier != TierAsk {
		t.Errorf("broad ask should ask: %v", d.Tier)
	}
}

func TestFetchDomainRule(t *testing.T) {
	e := engine(Config{Rules: Rules{Deny: []string{"WebFetch(domain:evil.com)"}}})
	if d := e.Evaluate(ToolCall{Tool: "fetch", Args: map[string]any{"url": "https://evil.com/x"}}, ""); d.Tier != TierDeny {
		t.Error("exact host must be denied")
	}
	if d := e.Evaluate(ToolCall{Tool: "fetch", Args: map[string]any{"url": "https://sub.evil.com/x"}}, ""); d.Tier != TierDeny {
		t.Error("subdomain must be denied")
	}
	e3 := engine(Config{Rules: Rules{Deny: []string{"WebFetch(domain:evil.com)"}, Allow: []string{"fetch"}}})
	if d := e3.Evaluate(ToolCall{Tool: "fetch", Args: map[string]any{"url": "https://good.com/x"}}, ""); d.Tier != TierAllowOnce {
		t.Errorf("other host must fall through to allow: %v (%s)", d.Tier, d.Reason)
	}
}

func TestMcpPrefixRule(t *testing.T) {
	e := engine(Config{Rules: Rules{Allow: []string{"mcp__server"}}})
	if d := e.Evaluate(ToolCall{Tool: "mcp__server__tool1"}, ""); d.Tier != TierAllowOnce {
		t.Errorf("mcp prefix allow failed: %v", d.Tier)
	}
	if d := e.Evaluate(ToolCall{Tool: "mcp__other__tool1"}, ""); d.Tier == TierAllowOnce {
		t.Error("different server must not match")
	}
}

func TestAliases(t *testing.T) {
	e := engine(Config{Rules: Rules{Deny: []string{"View(.secrets)"}}})
	if d := e.Evaluate(ToolCall{Tool: "read", Args: map[string]any{"path": ".secrets"}}, ""); d.Tier != TierDeny {
		t.Error("View alias must map to read")
	}
	e2 := engine(Config{Rules: Rules{Deny: []string{"TodoWrite"}}})
	if d := e2.Evaluate(ToolCall{Tool: "todo"}, ""); d.Tier != TierDeny {
		t.Error("TodoWrite alias must map to todo")
	}
}

func TestNonInteractiveDeny(t *testing.T) {
	e := engine(Config{})
	if d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": "x", "content": "y"}}, ""); d.Tier != TierDeny {
		t.Errorf("non-interactive default must deny: %v (%s)", d.Tier, d.Reason)
	}
}

func TestInteractivePromptPersistence(t *testing.T) {
	e := engine(Config{})
	e.AskFn = func(call ToolCall, preview string) (Tier, error) {
		return TierAllowSession, nil
	}
	if d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": "x", "content": "y"}}, ""); d.Tier != TierAllowSession {
		t.Errorf("user session-allow failed: %v", d.Tier)
	}
}

// Deny rules must catch a banned command anywhere in a shell chain, even when
// the chain as a whole is not a prefix match and even in bypass mode.
func TestBashDenyMatchesChainedSegments(t *testing.T) {
	for _, mode := range []Mode{ModeDefault, ModeBypass} {
		e := engine(Config{Mode: mode, Rules: Rules{Deny: []string{"Bash(rm:*)"}}})
		for _, cmd := range []string{
			"echo ok && rm -rf /",
			"bash -c 'rm -rf /'",
			"bash --norc -c 'rm -rf /'",
			"bash --rcfile /tmp/rc -c 'rm -rf /'",
			"echo ok && sh -c 'rm file'",
			"eval 'rm -rf /'",
			"echo ok; rm file",
			"$(rm file)",
			"`rm file`",
			"echo ok || rm file",
			"echo ok | rm file",
			"echo ok & rm file",
			"echo ok\nrm file",
		} {
			d := e.Evaluate(bashCall(cmd), "")
			if d.Tier != TierDeny || !strings.Contains(d.Reason, "matched deny rule") {
				t.Errorf("mode %v: %q must be denied, got %v (%s)", mode, cmd, d.Tier, d.Reason)
			}
		}
		// A chain that never invokes the banned command stays allowed.
		if d := e.Evaluate(bashCall("echo ok && ls -la"), ""); strings.Contains(d.Reason, "matched deny rule") {
			t.Errorf("mode %v: harmless chain hit the deny rule: %s", mode, d.Reason)
		}
	}
}

// A resolved path outside Root (and outside AdditionalDirs) is denied, and
// bypassPermissions does not widen the workspace.
func TestWorkspaceBoundary(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	escaped := filepath.Join(outside, "x.txt")
	relEscape := filepath.Join("..", filepath.Base(outside), "x.txt")

	e := engine(Config{Root: root})
	for _, raw := range []string{escaped, relEscape} {
		d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": raw}}, "")
		if d.Tier != TierDeny || !strings.Contains(d.Reason, "path outside workspace") {
			t.Errorf("%q must be outside the workspace, got %v (%s)", raw, d.Tier, d.Reason)
		}
	}
	if d := e.Evaluate(ToolCall{Tool: "patch", PatchPaths: []string{relEscape}}, ""); d.Tier != TierDeny || !strings.Contains(d.Reason, "path outside workspace") {
		t.Errorf("patch escape must be denied, got %v (%s)", d.Tier, d.Reason)
	}
	inside := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join("sub", "ok.txt")}}, "")
	if strings.Contains(inside.Reason, "path outside workspace") {
		t.Errorf("inside path wrongly treated as escape: %s", inside.Reason)
	}

	bypass := engine(Config{Mode: ModeBypass, Root: root})
	if d := bypass.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": escaped}}, ""); d.Tier != TierDeny {
		t.Errorf("bypass must not allow an escape, got %v (%s)", d.Tier, d.Reason)
	}

	withDir := engine(Config{Root: root, AdditionalDirs: []string{outside}})
	if d := withDir.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": escaped}}, ""); strings.Contains(d.Reason, "path outside workspace") {
		t.Errorf("AdditionalDirs entry must be allowed, got %v (%s)", d.Tier, d.Reason)
	}
}

// Rules written relative to the repo must match an absolute call path, and
// traversal segments must not fool them.
func TestPathRulesMatchCanonicalForms(t *testing.T) {
	root := t.TempDir()
	e := engine(Config{Root: root, Rules: Rules{Allow: []string{"Write(src/**)"}}})
	for _, raw := range []string{
		filepath.Join(root, "src", "a.go"),
		filepath.Join("src", "a.go"),
		filepath.Join("src", "..", "src", "a.go"),
	} {
		d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": raw}}, "")
		if d.Tier != TierAllowOnce {
			t.Errorf("%q should match Write(src/**), got %v (%s)", raw, d.Tier, d.Reason)
		}
	}
	if d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(root, "src", "..", "other", "a.go")}}, ""); d.Tier == TierAllowOnce {
		t.Error("path outside src must not match Write(src/**)")
	}

	deny := engine(Config{Root: root, Rules: Rules{Deny: []string{"Write(src/secret/**)"}}})
	if d := deny.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(root, "src", "secret", "key")}}, ""); d.Tier != TierDeny {
		t.Errorf("absolute path must match relative deny rule, got %v (%s)", d.Tier, d.Reason)
	}
}

// A symlinked directory pointing outside the workspace must not launder an
// escape into an apparently relative path.
func TestWorkspaceBoundarySymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	e := engine(Config{Root: root})
	d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join("link", "x.txt")}}, "")
	if d.Tier != TierDeny || !strings.Contains(d.Reason, "path outside workspace") {
		t.Errorf("symlink escape must be denied, got %v (%s)", d.Tier, d.Reason)
	}
}

func TestCheckFetchRedirect(t *testing.T) {
	e := engine(Config{Rules: Rules{Deny: []string{"Fetch(domain:evil.example)"}}})
	if err := e.CheckFetchRedirect("https://evil.example/x"); err == nil {
		t.Error("deny rule must block a redirect target")
	}
	if err := e.CheckFetchRedirect("https://good.example/x"); err != nil {
		t.Errorf("unrelated redirect blocked: %v", err)
	}
	ask := engine(Config{Rules: Rules{Ask: []string{"Fetch(domain:ask.example)"}}})
	if err := ask.CheckFetchRedirect("https://ask.example/x"); err == nil {
		t.Error("ask rule must block an unattended redirect")
	}
}

func TestWorkspaceApprovalReturnsOnlyCallPaths(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	e := engine(Config{Root: root})
	e.AskFn = func(call ToolCall, preview string) (Tier, error) { return TierAllowOnce, nil }
	d := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(outside, "x.txt")}}, "")
	if d.Tier != TierAllowOnce || !strings.Contains(d.Reason, "outside workspace") {
		t.Fatalf("approval did not allow the path: %v (%s)", d.Tier, d.Reason)
	}
	if len(e.AdditionalDirsList()) != 0 || len(d.AllowedPaths) != 1 || d.AllowedPaths[0] != canonicalMissingForTest(t, filepath.Join(outside, "x.txt")) {
		t.Fatalf("one-time approval widened persistent directories or lost the exact grant: %+v dirs=%v", d, e.AdditionalDirsList())
	}
	e.AskFn = nil
	if got := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(outside, "x.txt")}}, ""); got.Tier != TierDeny {
		t.Fatalf("one-time outside grant was silently reused: %+v", got)
	}
}

func TestSessionShellAllowIsCommandScoped(t *testing.T) {
	e := engine(Config{})
	prompts := 0
	e.AskFn = func(ToolCall, string) (Tier, error) { prompts++; return TierAllowSession, nil }
	e.Evaluate(bashCall("go test ./internal/tools"), "")
	e.Evaluate(bashCall("go test ./internal/tools"), "")
	if prompts != 1 {
		t.Fatalf("exact command was not remembered: prompts=%d", prompts)
	}
	e.Evaluate(bashCall("go test ./..."), "")
	if prompts != 2 {
		t.Fatalf("allow for one command authorized a different command: prompts=%d", prompts)
	}
	e.SetSessionAllowed([]string{"bash", "run_shell"})
	if len(e.SessionAllowedList()) != 0 {
		t.Fatal("global shell grants must not be restored")
	}
}

func TestRestrictiveRulesCoverEquivalentTools(t *testing.T) {
	for _, rule := range []string{"Edit(.env)", "Read(.env)", "Bash(rm:*)"} {
		var calls []ToolCall
		switch rule {
		case "Edit(.env)":
			calls = []ToolCall{{Tool: "write", Args: map[string]any{"path": ".env"}}, {Tool: "patch", PatchPaths: []string{".env"}}}
		case "Read(.env)":
			calls = []ToolCall{{Tool: "view", Args: map[string]any{"path": ".env"}}, {Tool: "grep", Args: map[string]any{"path": ".env"}}}
		case "Bash(rm:*)":
			calls = []ToolCall{{Tool: "run_shell", Args: map[string]any{"command": "rm file"}}}
		}
		for _, call := range calls {
			e := engine(Config{Mode: ModeBypass, Rules: Rules{Deny: []string{rule}}})
			if got := e.Evaluate(call, ""); got.Tier != TierDeny {
				t.Errorf("%s did not deny %s: %+v", rule, call.Tool, got)
			}
			ask := engine(Config{Mode: ModeAcceptEdits, Rules: Rules{Ask: []string{rule}}})
			if got := ask.Evaluate(call, ""); got.Tier != TierAsk {
				t.Errorf("%s did not require approval for %s: %+v", rule, call.Tool, got)
			}
		}
	}
	for _, command := range []string{"if true; then rm file; fi", "{ rm file; }", ">out rm file", "r\\m file", "sudo -n rm file"} {
		e := engine(Config{Mode: ModeBypass, Rules: Rules{Deny: []string{"Bash(rm:*)"}}})
		if got := e.Evaluate(bashCall(command), ""); got.Tier != TierDeny {
			t.Errorf("explicit deny was bypassed by %q: %+v", command, got)
		}
	}
}

func TestAbsoluteGlobAndPlanBoundary(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	e := engine(Config{Root: root, Mode: ModeBypass})
	call := ToolCall{Tool: "glob", Args: map[string]any{"pattern": filepath.ToSlash(filepath.Join(outside, "**", "*.txt"))}}
	if got := e.Evaluate(call, ""); got.Tier != TierDeny || !strings.Contains(got.Reason, "outside workspace") {
		t.Fatalf("absolute glob bypassed workspace approval: %+v", got)
	}
	plan := engine(Config{Root: root, Mode: ModePlan})
	prompted := false
	plan.AskFn = func(ToolCall, string) (Tier, error) { prompted = true; return TierAllowOnce, nil }
	if got := plan.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(outside, "new.txt")}}, ""); got.Tier != TierDeny || prompted {
		t.Fatalf("boundary approval overrode plan mode: %+v, prompted=%v", got, prompted)
	}
}

func TestSavedOutputCanBeReadWithoutWideningWorkspace(t *testing.T) {
	root, output := t.TempDir(), t.TempDir()
	registry := tools.NewRegistry()
	registry.Add(tools.Def{Name: "external"}, func(*tools.Context, map[string]any) tools.Result {
		return tools.Result{Output: strings.Repeat("recoverable line\n", 3000)}
	})
	ctx := &tools.Context{Root: root, OutputDir: output}
	result := registry.Run(ctx, "external", "{}")
	if result.IsErr || !strings.Contains(result.Output, "saved to ") {
		t.Fatalf("output was not saved: %+v", result)
	}
	files, err := os.ReadDir(output)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one saved result, files=%d err=%v", len(files), err)
	}
	path := filepath.Join(output, files[0].Name())
	e := engine(Config{Root: root})
	call := ToolCall{Tool: "read", Args: map[string]any{"path": path}}
	if got := e.Evaluate(call, ""); got.Tier != TierAllowOnce || got.Reason != "saved tool output" {
		t.Fatalf("saved output needs an unrelated workspace prompt: %+v", got)
	}
	if !e.ReadPathAllowed(path) {
		t.Fatal("saved output failed the read callback")
	}
	if got := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": path}}, ""); got.Tier != TierDeny {
		t.Fatalf("saved-output exception granted writes: %+v", got)
	}
	e.Cfg.Rules.Deny = []string{"Read"}
	if got := e.Evaluate(call, ""); got.Tier != TierDeny {
		t.Fatalf("saved-output exception overrode explicit read deny: %+v", got)
	}
}

func TestMcpPrefixRequiresServerBoundary(t *testing.T) {
	e := engine(Config{Rules: Rules{Allow: []string{"mcp__server"}}})
	if got := e.Evaluate(ToolCall{Tool: "mcp__server_evil__tool"}, ""); got.Tier == TierAllowOnce {
		t.Fatalf("server prefix authorized another server: %+v", got)
	}
}

func TestSessionOutsideApprovalDoesNotGrantSiblings(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(outside, "allowed.txt")
	e := engine(Config{Root: root})
	e.AskFn = func(ToolCall, string) (Tier, error) { return TierAllowSession, nil }
	call := ToolCall{Tool: "write", Args: map[string]any{"path": path}}
	if got := e.Evaluate(call, ""); got.Tier != TierAllowSession || len(got.AllowedPaths) != 1 {
		t.Fatalf("missing initial scoped grant: %+v", got)
	}
	e.AskFn = nil
	if got := e.Evaluate(call, ""); got.Tier != TierAllowSession || len(got.AllowedPaths) != 1 || got.AllowedPaths[0] != canonicalMissingForTest(t, path) {
		t.Fatalf("exact outside grant was not remembered: %+v", got)
	}
	if got := e.Evaluate(ToolCall{Tool: "write", Args: map[string]any{"path": filepath.Join(outside, "sibling.txt")}}, ""); got.Tier != TierDeny {
		t.Fatalf("session grant authorized an unapproved sibling: %+v", got)
	}
	if len(e.AdditionalDirsList()) != 0 {
		t.Fatal("session call approval changed persistent workspace roots")
	}
}

func TestToolSearchAllowedInPlanMode(t *testing.T) {
	if !IsReadOnly("tool_search") {
		t.Fatal("tool_search must be read-only")
	}
	e := engine(Config{Mode: ModePlan})
	d := e.Evaluate(ToolCall{Tool: "tool_search", Args: map[string]any{"query": "github"}}, "")
	if d.Tier != TierAllowSession {
		t.Fatalf("tool_search in plan mode = %v (%s), want TierAllowSession", d.Tier, d.Reason)
	}
}

func TestRepoMapAllowedInPlanMode(t *testing.T) {
	if !IsReadOnly("repomap") {
		t.Fatal("repomap must be read-only")
	}
	e := engine(Config{Mode: ModePlan})
	d := e.Evaluate(ToolCall{Tool: "repomap", Args: map[string]any{"path": "internal"}}, "")
	if d.Tier != TierAllowSession {
		t.Fatalf("repomap in plan mode = %v (%s), want TierAllowSession", d.Tier, d.Reason)
	}
}

func TestWebSearchAliasAndDomainRules(t *testing.T) {
	if IsReadOnly("web_search") {
		t.Fatal("web_search must not be read-only in plan mode")
	}
	e := engine(Config{Mode: ModePlan})
	if d := e.Evaluate(ToolCall{Tool: "web_search", Args: map[string]any{"query": "affer"}}, ""); d.Tier != TierDeny {
		t.Fatalf("web_search in plan mode = %v, want TierDeny", d.Tier)
	}

	e2 := engine(Config{Rules: Rules{
		Deny:  []string{"WebSearch(domain:evil.com)"},
		Allow: []string{"WebSearch(domain:good.com)"},
	}})
	if d := e2.Evaluate(ToolCall{Tool: "web_search", Args: map[string]any{"domains": []any{"https://sub.evil.com/a"}}}, ""); d.Tier != TierDeny {
		t.Fatalf("web_search denied domain = %v (%s), want TierDeny", d.Tier, d.Reason)
	}
	if d := e2.Evaluate(ToolCall{Tool: "web_search", Args: map[string]any{"domains": "go.dev,evil.com"}}, ""); d.Tier != TierDeny {
		t.Fatalf("web_search comma-separated denied domain = %v (%s), want TierDeny", d.Tier, d.Reason)
	}
	if d := e2.Evaluate(ToolCall{Tool: "web_search", Args: map[string]any{"domains": []string{"good.com"}}}, ""); d.Tier != TierAllowOnce {
		t.Fatalf("web_search allowed domain = %v (%s), want TierAllowOnce", d.Tier, d.Reason)
	}
	if d := e2.Evaluate(ToolCall{Tool: "websearch", Args: map[string]any{"domain": "evil.com"}}, ""); d.Tier != TierDeny {
		t.Fatalf("websearch alias denied domain = %v (%s), want TierDeny", d.Tier, d.Reason)
	}
}

func TestDomainPrefixCaseInsensitiveDenyAndAsk(t *testing.T) {
	eng := &Engine{
		Cfg: Config{
			Mode: ModeBypass,
			Rules: Rules{
				Deny: []string{"Fetch(DOMAIN:evil.com)", "WebSearch(Domain:evil.com.)"},
			},
		},
	}

	for _, u := range []string{"https://evil.com/path", "https://sub.evil.com/"} {
		dec := eng.EvaluateNonInteractive(ToolCall{Tool: "fetch", Args: map[string]any{"url": u}}, "")
		if dec.Tier != TierDeny {
			t.Fatalf("fetch %s: got tier %v, want TierDeny", u, dec.Tier)
		}
		decWS := eng.EvaluateNonInteractive(ToolCall{Tool: "web_search", Args: map[string]any{"url": u}}, "")
		if decWS.Tier != TierDeny {
			t.Fatalf("web_search %s: got tier %v, want TierDeny", u, decWS.Tier)
		}
	}
}

func TestGlobAbsolutePatternMatchesReadAndGlobDeny(t *testing.T) {
	root := t.TempDir()
	for _, denyRule := range []string{"Read(/etc/**)", "Glob(/etc/**)"} {
		t.Run(denyRule, func(t *testing.T) {
			eng := &Engine{
				Cfg: Config{
					Root: root,
					Mode: ModeBypass,
					Rules: Rules{
						Deny: []string{denyRule},
					},
				},
			}
			dec := eng.EvaluateNonInteractive(ToolCall{
				Tool: "glob",
				Args: map[string]any{"pattern": "/etc/passwd"},
			}, "")
			if dec.Tier != TierDeny {
				t.Fatalf("denyRule %q failed to deny glob(/etc/passwd): %+v", denyRule, dec)
			}
		})
	}
}

func TestBashPrefixMatchesNormalizedWhitespace(t *testing.T) {
	eng := &Engine{
		Cfg: Config{
			Rules: Rules{
				Allow: []string{"Bash(git  status:*)"},
				Deny:  []string{"Bash(rm  -rf:*)"},
			},
		},
	}

	for _, cmd := range []string{"git\tstatus", "git   status", "git   status   -s"} {
		dec := eng.EvaluateNonInteractive(ToolCall{Tool: "bash", Args: map[string]any{"command": cmd}}, "")
		if dec.Tier < TierAllowOnce {
			t.Fatalf("expected %q to be allowed, got %+v", cmd, dec)
		}
	}
	if dec := eng.EvaluateNonInteractive(ToolCall{Tool: "bash", Args: map[string]any{"command": "rm -rf /tmp/x"}}, ""); dec.Tier != TierDeny {
		t.Fatalf("expected rm -rf /tmp/x to be denied, got %+v", dec)
	}
	if dec := eng.EvaluateNonInteractive(ToolCall{Tool: "bash", Args: map[string]any{"command": "git statusbar"}}, ""); dec.Tier >= TierAllowOnce {
		t.Fatalf("expected word boundary to block git statusbar, got %+v", dec)
	}
}

func TestReadPolicyCachingAndConcurrentAddAdditionalDir(t *testing.T) {
	root := t.TempDir()
	extra := t.TempDir()
	insideFile := filepath.Join(root, "main.go")
	extraFile := filepath.Join(extra, "lib.go")

	eng := &Engine{
		Cfg: Config{
			Root: root,
			Rules: Rules{
				Deny: []string{"Read(**/.env)"},
			},
		},
	}

	p1 := eng.CompileReadPolicy()
	p2 := eng.CompileReadPolicy()
	if p1 == nil || p1 != p2 {
		t.Fatalf("expected CompileReadPolicy to reuse cached *paths.PathPolicy pointer")
	}
	if !eng.ReadPathAllowed(insideFile) {
		t.Fatalf("expected insideFile allowed")
	}
	if eng.ReadPathAllowed(filepath.Join(root, ".env")) {
		t.Fatalf("expected .env denied by Read(**/.env)")
	}
	if eng.PathWithinWorkspace(extraFile) {
		t.Fatalf("expected extraFile outside workspace before AddAdditionalDir")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = eng.ReadPathAllowed(insideFile)
				_ = eng.ReadPathAllowed(extraFile)
			}
		}()
	}
	eng.AddAdditionalDir(extra)
	wg.Wait()

	p3 := eng.CompileReadPolicy()
	if p3 == p1 {
		t.Fatalf("expected AddAdditionalDir to invalidate cached policy")
	}
	if !eng.PathWithinWorkspace(extraFile) {
		t.Fatalf("expected extraFile inside workspace after AddAdditionalDir")
	}
}
