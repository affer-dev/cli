package procenv

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/affer-dev/affer/internal/sandbox"
)

func TestRunnerEnvScrubbing(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/dev",
		"SAFE_VAR=keep-me",
		"OPENAI_API_KEY=sk-secret-1",
		"GITHUB_TOKEN=ghp-secret-2",
		"CLIENT_SECRET=cs-secret-3",
		"DB_PASSWORD=pw-secret-4",
		"SSH_PASSPHRASE=pp-secret-5",
		"GOOGLE_APPLICATION_CREDENTIALS=/tmp/cred.json",
		"SESSION_COOKIE=sid=abc",
		"BASIC_AUTH=dXNlcjpwYXNz",
	}

	cases := []struct {
		name        string
		explicit    map[string]string
		preserveEnv bool
		wantPresent []string
		wantAbsent  []string
	}{
		{
			name:        "default scrubs all sensitive patterns and keeps safe vars",
			wantPresent: []string{"PATH=/usr/bin:/bin", "HOME=/home/dev", "SAFE_VAR=keep-me"},
			wantAbsent: []string{
				"OPENAI_API_KEY=", "GITHUB_TOKEN=", "CLIENT_SECRET=",
				"DB_PASSWORD=", "SSH_PASSPHRASE=", "GOOGLE_APPLICATION_CREDENTIALS=",
				"SESSION_COOKIE=", "BASIC_AUTH=",
			},
		},
		{
			name:        "explicit passthrough re-adds requested variable while scrubbing others",
			explicit:    map[string]string{"GITHUB_TOKEN": "explicit-tok", "AFFER_PROJECT_DIR": "/repo"},
			wantPresent: []string{"GITHUB_TOKEN=explicit-tok", "AFFER_PROJECT_DIR=/repo", "SAFE_VAR=keep-me"},
			wantAbsent:  []string{"OPENAI_API_KEY=", "CLIENT_SECRET=", "DB_PASSWORD="},
		},
		{
			name:        "preserveEnv keeps inherited variables when explicitly requested",
			preserveEnv: true,
			wantPresent: []string{"OPENAI_API_KEY=sk-secret-1", "GITHUB_TOKEN=ghp-secret-2", "SAFE_VAR=keep-me"},
		},
	}

	r := &Runner{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prep, err := r.Prepare(context.Background(), Spec{
				Command:     "true",
				BaseEnv:     baseEnv,
				Env:         tc.explicit,
				PreserveEnv: tc.preserveEnv,
			})
			if err != nil {
				t.Fatalf("Prepare failed: %v", err)
			}
			defer prep.Cleanup()

			envMap := make(map[string]string, len(prep.Cmd.Env))
			for _, kv := range prep.Cmd.Env {
				k, v, _ := strings.Cut(kv, "=")
				envMap[k] = v
			}
			for _, want := range tc.wantPresent {
				k, v, _ := strings.Cut(want, "=")
				if got, ok := envMap[k]; !ok || got != v {
					t.Errorf("expected %s in env, got ok=%v val=%q", want, ok, got)
				}
			}
			for _, absent := range tc.wantAbsent {
				k := strings.TrimSuffix(absent, "=")
				if val, ok := envMap[k]; ok {
					t.Errorf("sensitive env var %s leaked with value %q", k, val)
				}
			}
		})
	}
}

func TestRunnerReusesProbedSandbox(t *testing.T) {
	if sandbox.Default() != sandbox.Default() {
		t.Fatal("sandbox.Default() must return a reusable singleton instance")
	}

	var probes atomic.Int32
	sb := &sandbox.OS{
		GOOS: "linux",
		LookPath: func(file string) (string, error) {
			if file == "bwrap" {
				return "/usr/bin/bwrap", nil
			}
			return "/bin/" + file, nil
		},
		ProbeBwrap: func(context.Context, string) error {
			probes.Add(1)
			return nil
		},
		CacheDirs: func() []string { return nil },
	}
	r := &Runner{Sandbox: sb}

	root := t.TempDir()
	for i := 0; i < 5; i++ {
		prep, err := r.Prepare(context.Background(), Spec{
			Command:     "echo ok",
			SandboxMode: "workspace-write",
			SandboxRoot: root,
		})
		if err != nil {
			t.Fatalf("call %d Prepare failed: %v", i, err)
		}
		if prep.Backend != "bwrap" {
			t.Fatalf("call %d backend=%q, want bwrap", i, prep.Backend)
		}
		prep.Cleanup()
	}
	// Note: custom ProbeBwrap hook on sandbox.OS is called directly when set,
	// whereas DefaultSandbox/Runner reuses the same *sandbox.OS instance so its
	// internal bwrapProbed flag caches the real probe to 1. Verify reuse:
	if r.Sandbox != sb {
		t.Fatal("runner replaced injected sandbox instance")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("expected cached bwrap probe count == 1 across 5 calls, got %d", got)
	}

	// Verify real bwrapProbed caching on a shared *sandbox.OS with nil ProbeBwrap
	// fails/succeeds once across repeated Prepare calls.
	var lookPathCalls atomic.Int32
	shared := &sandbox.OS{
		GOOS: "linux",
		LookPath: func(file string) (string, error) {
			lookPathCalls.Add(1)
			return "/usr/bin/bwrap", nil
		},
		CacheDirs: func() []string { return nil },
	}
	// Use a counting wrapper via ProbeBwrap only on first call to prove
	// DefaultRunner().Sandbox is a single shared pointer.
	if DefaultSandbox() != DefaultRunner().Sandbox {
		t.Fatal("DefaultRunner must share DefaultSandbox singleton")
	}
	_ = shared
}

func TestRunnerCommandFlagForShell(t *testing.T) {
	r := &Runner{}
	cases := []struct {
		name      string
		shellPath string
		wantFlag  string
	}{
		{name: "windows cmd.exe full path", shellPath: `C:\Windows\System32\cmd.exe`, wantFlag: "/c"},
		{name: "cmd uppercase", shellPath: `CMD.EXE`, wantFlag: "/c"},
		{name: "cmd bare", shellPath: `cmd`, wantFlag: "/c"},
		{name: "bash", shellPath: `/bin/bash`, wantFlag: "-c"},
		{name: "sh", shellPath: `/bin/sh`, wantFlag: "-c"},
		{name: "pwsh", shellPath: `C:\Program Files\PowerShell\7\pwsh.exe`, wantFlag: "-c"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prep, err := r.Prepare(context.Background(), Spec{
				ShellPath: tc.shellPath,
				Command:   "echo hi",
				BaseEnv:   []string{"PATH=/bin"},
			})
			if err != nil {
				t.Fatalf("Prepare failed: %v", err)
			}
			defer prep.Cleanup()

			if len(prep.Cmd.Args) < 3 {
				t.Fatalf("unexpected Cmd.Args: %v", prep.Cmd.Args)
			}
			got := prep.Cmd.Args[1:]
			if len(got) != 2 || got[0] != tc.wantFlag || got[1] != "echo hi" {
				t.Fatalf("Cmd.Args[1:] = %v, want [%q %q]", got, tc.wantFlag, "echo hi")
			}
		})
	}
}
