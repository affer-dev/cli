package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestMain(m *testing.M) {
	if IsLandlockHelper(os.Args[1:]) {
		os.Exit(RunLandlockHelperFromEnv())
	}
	os.Exit(m.Run())
}

func TestParseMode(t *testing.T) {
	cases := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"read-only", ModeReadOnly, false},
		{"workspace-write", ModeWorkspaceWrite, false},
		{"danger-full-access", ModeDangerFullAccess, false},
		{" WORKSPACE-WRITE ", ModeWorkspaceWrite, false},
		{"", "", true},
		{"unrestricted", "", true},
	}
	for _, tc := range cases {
		got, err := ParseMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseMode(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("ParseMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildBwrapArgsTable(t *testing.T) {
	// BuildBwrapArgs skips non-existent ExtraWritable paths on Linux so bwrap
	// does not fail mounting missing optional cache dirs; use a real temp dir
	// so the --bind assertion is portable across Linux and macOS.
	extraCache := filepath.Join(t.TempDir(), "go-build")
	if err := os.MkdirAll(extraCache, 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		spec      Spec
		wantFlags []string
		denyFlags []string
		wantErr   bool
	}{
		{
			name: "workspace-write blocks net by default",
			spec: Spec{
				WorkspaceRoot: "/home/dev/repo",
				Mode:          ModeWorkspaceWrite,
				AllowNetwork:  false,
				ExtraWritable: []string{extraCache},
				Command:       "bash",
				Args:          []string{"-c", "go test ./..."},
			},
			wantFlags: []string{
				"--ro-bind / /",
				"--proc /proc",
				"--dev /dev",
				"--tmpfs /tmp",
				"--die-with-parent",
				"--new-session",
				"--unshare-net",
				"--bind /home/dev/repo /home/dev/repo",
				"--bind " + extraCache + " " + extraCache,
				"-- bash -c go test ./...",
			},
		},
		{
			name: "workspace-write allows network when AllowNetwork=true",
			spec: Spec{
				WorkspaceRoot: "/home/dev/repo",
				Mode:          ModeWorkspaceWrite,
				AllowNetwork:  true,
				Command:       "bash",
				Args:          []string{"-c", "echo ok"},
			},
			wantFlags: []string{"--bind /home/dev/repo /home/dev/repo"},
			denyFlags: []string{"--unshare-net"},
		},
		{
			name: "read-only under /tmp binds workspace ro and omits rw binds",
			spec: Spec{
				WorkspaceRoot: "/tmp/test-ws",
				Mode:          ModeReadOnly,
				AllowNetwork:  false,
				ExtraWritable: []string{"/tmp/extra"},
				Command:       "bash",
				Args:          []string{"-c", "ls"},
			},
			wantFlags: []string{"--unshare-net", "--ro-bind /tmp/test-ws /tmp/test-ws"},
			denyFlags: []string{"--bind /tmp/test-ws", "--bind /tmp/extra"},
		},
		{
			name: "danger-full-access rejected for bwrap",
			spec: Spec{
				WorkspaceRoot: "/home/dev/repo",
				Mode:          ModeDangerFullAccess,
				Command:       "bash",
			},
			wantErr: true,
		},
		{
			name:    "empty command rejected",
			spec:    Spec{WorkspaceRoot: "/home/dev/repo", Mode: ModeWorkspaceWrite},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildBwrapArgs(tc.spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			joined := strings.Join(args, " ")
			for _, w := range tc.wantFlags {
				if !strings.Contains(joined, w) {
					t.Errorf("bwrap args %q missing %q", joined, w)
				}
			}
			for _, d := range tc.denyFlags {
				if strings.Contains(joined, d) {
					t.Errorf("bwrap args %q unexpectedly contains %q", joined, d)
				}
			}
		})
	}
}

func TestBuildSBPLProfileTable(t *testing.T) {
	cases := []struct {
		name    string
		spec    Spec
		want    []string
		notWant []string
		wantErr bool
	}{
		{
			name: "workspace-write denies network by default",
			spec: Spec{
				WorkspaceRoot: "/Users/alice/project",
				Mode:          ModeWorkspaceWrite,
				AllowNetwork:  false,
				ExtraWritable: []string{"/Users/alice/Library/Caches"},
				Command:       "bash",
			},
			want: []string{
				"(version 1)",
				"deprecated",
				"(deny default)",
				"(allow file-read*)",
				`(subpath "/Users/alice/project")`,
				`(subpath "/tmp")`,
				`(subpath "/Users/alice/Library/Caches")`,
				"(deny network*)",
			},
			notWant: []string{"(allow network*)"},
		},
		{
			name: "workspace-write allows network when enabled",
			spec: Spec{
				WorkspaceRoot: "/Users/alice/project",
				Mode:          ModeWorkspaceWrite,
				AllowNetwork:  true,
				Command:       "bash",
			},
			want:    []string{"(allow network*)", `(subpath "/Users/alice/project")`},
			notWant: []string{"(deny network*)"},
		},
		{
			name: "read-only allows /dev/null only and omits workspace writes",
			spec: Spec{
				WorkspaceRoot: "/Users/alice/project",
				Mode:          ModeReadOnly,
				AllowNetwork:  false,
				ExtraWritable: []string{"/Users/alice/extra"},
				Command:       "bash",
			},
			want:    []string{"(deny default)", `(literal "/dev/null")`, "(deny network*)"},
			notWant: []string{`/Users/alice/project`, `/Users/alice/extra`, `"/tmp"`},
		},
		{
			name: "SBPL escapes quotes safely",
			spec: Spec{
				WorkspaceRoot: `/Users/alice/my "quoted"\repo`,
				Mode:          ModeWorkspaceWrite,
				Command:       "bash",
			},
			want: []string{`\"quoted\"\\repo`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildSBPLProfile(tc.spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("SBPL missing %q:\n%s", w, got)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("SBPL unexpectedly contains %q:\n%s", nw, got)
				}
			}
		})
	}
}

func TestOSSandboxDriverSelection(t *testing.T) {
	ctx := context.Background()

	t.Run("linux bwrap primary", func(t *testing.T) {
		sb := &OS{
			GOOS:       "linux",
			LookPath:   func(name string) (string, error) { return "/usr/bin/" + name, nil },
			ProbeBwrap: func(context.Context, string) error { return nil },
		}
		execSpec, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: "/home/u/ws",
			Mode:          ModeWorkspaceWrite,
			Command:       "bash",
			Args:          []string{"-c", "echo hi"},
		})
		defer cleanup()
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if execSpec.Backend != "bwrap" || execSpec.Program != "/usr/bin/bwrap" {
			t.Fatalf("unexpected ExecSpec: %+v", execSpec)
		}
	})

	t.Run("linux bwrap absent falls back to landlock", func(t *testing.T) {
		tmp := t.TempDir()
		sb := &OS{
			GOOS:          "linux",
			LookPath:      func(string) (string, error) { return "", errors.New("not found") },
			ProbeLandlock: func() (int, error) { return 3, nil },
			Executable:    func() (string, error) { return "/usr/local/bin/affer", nil },
			TempDir:       tmp,
		}
		execSpec, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: "/home/u/ws",
			Mode:          ModeWorkspaceWrite,
			Command:       "bash",
			Args:          []string{"-c", "echo hi"},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if execSpec.Backend != "landlock" || execSpec.Program != "/usr/local/bin/affer" || len(execSpec.Args) != 1 || execSpec.Args[0] != LandlockHelperArg {
			t.Fatalf("unexpected Landlock ExecSpec: %+v", execSpec)
		}
		if !strings.Contains(execSpec.Warning, "Landlock ABI v3") {
			t.Fatalf("expected ABI < 4 network caveat warning, got %q", execSpec.Warning)
		}
		cleanup()
	})

	t.Run("linux bwrap restricted falls back to landlock v4 without network caveat", func(t *testing.T) {
		sb := &OS{
			GOOS:          "linux",
			LookPath:      func(name string) (string, error) { return "/usr/bin/" + name, nil },
			ProbeBwrap:    func(context.Context, string) error { return errors.New("Permission denied") },
			ProbeLandlock: func() (int, error) { return 4, nil },
			Executable:    func() (string, error) { return "/usr/local/bin/affer", nil },
			TempDir:       t.TempDir(),
		}
		execSpec, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: "/home/u/ws",
			Mode:          ModeWorkspaceWrite,
			Command:       "bash",
		})
		defer cleanup()
		if err != nil || execSpec.Backend != "landlock" || execSpec.Warning != "" {
			t.Fatalf("got execSpec=%+v err=%v", execSpec, err)
		}
	})

	t.Run("linux fails closed when both bwrap and landlock unavailable", func(t *testing.T) {
		sb := &OS{
			GOOS:          "linux",
			LookPath:      func(string) (string, error) { return "", errors.New("not found") },
			ProbeLandlock: func() (int, error) { return 0, errors.New("ENOSYS") },
		}
		_, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: "/home/u/ws",
			Mode:          ModeWorkspaceWrite,
			Command:       "bash",
		})
		cleanup()
		if err == nil || !strings.Contains(err.Error(), "bwrap") || !strings.Contains(err.Error(), "Landlock") {
			t.Fatalf("expected explicit fail-closed error, got %v", err)
		}
	})

	t.Run("darwin sandbox-exec creates and cleans SBPL file", func(t *testing.T) {
		tmp := t.TempDir()
		sb := &OS{
			GOOS:      "darwin",
			LookPath:  func(name string) (string, error) { return "/usr/bin/" + name, nil },
			TempDir:   tmp,
			CacheDirs: func() []string { return []string{"/Users/u/Library/Caches"} },
		}
		execSpec, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: "/Users/u/repo",
			Mode:          ModeWorkspaceWrite,
			Command:       "bash",
			Args:          []string{"-c", "echo hi"},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if execSpec.Backend != "sandbox-exec" || execSpec.Program != "/usr/bin/sandbox-exec" || len(execSpec.Args) < 3 || execSpec.Args[0] != "-f" {
			t.Fatalf("unexpected darwin ExecSpec: %+v", execSpec)
		}
		profPath := execSpec.Args[1]
		if _, err := os.Stat(profPath); err != nil {
			t.Fatalf("expected temp profile file %s: %v", profPath, err)
		}
		cleanup()
		if _, err := os.Stat(profPath); !os.IsNotExist(err) {
			t.Fatalf("expected cleanup to remove %s", profPath)
		}
	})

	t.Run("windows emits warning and keeps behavior", func(t *testing.T) {
		sb := &OS{GOOS: "windows"}
		execSpec, cleanup, err := sb.Prepare(ctx, Spec{
			WorkspaceRoot: `C:\repo`,
			Mode:          ModeWorkspaceWrite,
			Command:       "bash.exe",
			Args:          []string{"-c", "echo ok"},
		})
		defer cleanup()
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if execSpec.Backend != "none" || execSpec.Program != "bash.exe" || execSpec.Warning == "" {
			t.Fatalf("unexpected windows ExecSpec: %+v", execSpec)
		}
	})

	t.Run("danger-full-access bypasses sandbox everywhere", func(t *testing.T) {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			sb := &OS{GOOS: goos}
			execSpec, cleanup, err := sb.Prepare(ctx, Spec{
				WorkspaceRoot: "/repo",
				Mode:          ModeDangerFullAccess,
				Command:       "bash",
				Args:          []string{"-c", "echo ok"},
			})
			cleanup()
			if err != nil || execSpec.Backend != "none" || execSpec.Warning != "" {
				t.Fatalf("%s: got execSpec=%+v err=%v", goos, execSpec, err)
			}
		}
	})
}

func TestSandboxIntegrationEscapeAndBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("OS command sandbox is not available on Windows")
	}

	sb := Default()
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/sbtest\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(ws, "escape_link")
	if err := os.Symlink(outside, sym); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	run := func(mode Mode, script string) ([]byte, error) {
		execSpec, cleanup, err := sb.Prepare(context.Background(), Spec{
			WorkspaceRoot: ws,
			Mode:          mode,
			AllowNetwork:  false,
			Command:       "sh",
			Args:          []string{"-c", script},
		})
		if err != nil {
			t.Skipf("sandbox driver unavailable in current host kernel/environment: %v", err)
		}
		defer cleanup()
		cmd := exec.Command(execSpec.Program, execSpec.Args...)
		cmd.Dir = ws
		if len(execSpec.Env) > 0 {
			cmd.Env = append(os.Environ(), execSpec.Env...)
		}
		return cmd.CombinedOutput()
	}

	// 1. Direct write outside workspace fails.
	outsideTarget := filepath.Join(outside, "direct.txt")
	if out, err := run(ModeWorkspaceWrite, fmt.Sprintf("echo pwn > %q", outsideTarget)); err == nil {
		t.Fatalf("sandbox allowed write outside workspace (out=%s)", string(out))
	}
	if _, statErr := os.Stat(outsideTarget); statErr == nil {
		t.Fatalf("sandbox allowed write outside workspace at %s", outsideTarget)
	}

	// 2. Parent traversal ../ escape fails.
	dotdotTarget := filepath.Join("..", "outside", "dotdot.txt")
	if out, err := run(ModeWorkspaceWrite, fmt.Sprintf("echo pwn > %q", dotdotTarget)); err == nil {
		t.Fatalf("sandbox allowed ../ traversal write (out=%s)", string(out))
	}
	if _, statErr := os.Stat(filepath.Join(outside, "dotdot.txt")); statErr == nil {
		t.Fatalf("sandbox allowed ../ traversal write outside workspace")
	}

	// 3. Symlink escape fails.
	symTarget := filepath.Join("escape_link", "sym.txt")
	if out, err := run(ModeWorkspaceWrite, fmt.Sprintf("echo pwn > %q", symTarget)); err == nil {
		t.Fatalf("sandbox allowed symlink escape write (out=%s)", string(out))
	}
	if _, statErr := os.Stat(filepath.Join(outside, "sym.txt")); statErr == nil {
		t.Fatalf("sandbox allowed symlink escape write outside workspace")
	}

	// 4. Read-only mode denies workspace writes.
	roFile := filepath.Join(ws, "ro.txt")
	if out, err := run(ModeReadOnly, fmt.Sprintf("echo nope > %q", roFile)); err == nil {
		t.Fatalf("read-only mode allowed write inside workspace (out=%s)", string(out))
	}
	if _, statErr := os.Stat(roFile); statErr == nil {
		t.Fatalf("read-only mode allowed write inside workspace at %s", roFile)
	}

	// 5. Normal write and build inside workspace succeeds.
	if out, err := run(ModeWorkspaceWrite, "echo ok > inside.txt && go build ./..."); err != nil {
		t.Fatalf("normal workspace build failed under sandbox: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(filepath.Join(ws, "inside.txt")); err != nil {
		t.Fatalf("expected inside.txt created in workspace: %v", err)
	}
}

func TestBwrapProbeCanceledDoesNotLatch(t *testing.T) {
	var calls atomic.Int32
	sb := &OS{
		GOOS:     "linux",
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		ProbeBwrap: func(ctx context.Context, _ string) error {
			calls.Add(1)
			if err := ctx.Err(); err != nil {
				return err
			}
			return nil
		},
		ProbeLandlock: func() (int, error) { return 0, errors.New("ENOSYS") },
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// Direct pre-canceled probeBwrapFn returns context.Canceled without invoking ProbeBwrap.
	if err := sb.probeBwrapFn(canceledCtx, "/usr/bin/bwrap"); !errors.Is(err, context.Canceled) {
		t.Fatalf("probeBwrapFn(canceledCtx) = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("ProbeBwrap called %d times on pre-canceled ctx, want 0", got)
	}

	// First Prepare with canceled context short-circuits without invoking ProbeBwrap or latching.
	if _, cleanup, err := sb.Prepare(canceledCtx, Spec{
		WorkspaceRoot: "/home/u/ws",
		Mode:          ModeWorkspaceWrite,
		Command:       "bash",
	}); err == nil {
		cleanup()
		t.Fatal("expected error when canceled probe falls through to unavailable Landlock")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("ProbeBwrap called %d times after canceled Prepare, want 0", got)
	}

	// Second call with a fresh context invokes ProbeBwrap and succeeds with bwrap.
	execSpec, cleanup, err := sb.Prepare(context.Background(), Spec{
		WorkspaceRoot: "/home/u/ws",
		Mode:          ModeWorkspaceWrite,
		Command:       "bash",
	})
	defer cleanup()
	if err != nil {
		t.Fatalf("second Prepare after canceled probe failed: %v", err)
	}
	if execSpec.Backend != "bwrap" {
		t.Fatalf("Backend = %q, want bwrap", execSpec.Backend)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("ProbeBwrap called %d times, want 1", got)
	}

	// Third call uses the cached successful probe result.
	execSpec2, cleanup2, err := sb.Prepare(context.Background(), Spec{
		WorkspaceRoot: "/home/u/ws",
		Mode:          ModeWorkspaceWrite,
		Command:       "bash",
	})
	defer cleanup2()
	if err != nil || execSpec2.Backend != "bwrap" {
		t.Fatalf("third Prepare: execSpec=%+v err=%v", execSpec2, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("ProbeBwrap called %d times after latch, want 1", got)
	}
}

func TestOSSandboxConcurrentPrepareRaceFree(t *testing.T) {
	var calls atomic.Int32
	sb := &OS{
		GOOS:     "linux",
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		ProbeBwrap: func(ctx context.Context, _ string) error {
			calls.Add(1)
			return nil
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			execSpec, cleanup, err := sb.Prepare(context.Background(), Spec{
				WorkspaceRoot: "/home/u/ws",
				Mode:          ModeWorkspaceWrite,
				Command:       "bash",
			})
			defer cleanup()
			if err != nil || execSpec.Backend != "bwrap" {
				t.Errorf("Prepare failed: execSpec=%+v err=%v", execSpec, err)
			}
		}()
	}
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("ProbeBwrap called %d times across concurrent Prepare calls, want 1", got)
	}
}

func TestBuildSBPLProfileRejectsControlCharsAndEscapes(t *testing.T) {
	badSpecs := []struct {
		name string
		spec Spec
		want string
	}{
		{
			name: "workspace LF",
			spec: Spec{WorkspaceRoot: "/Users/alice/bad\n(allow default)", Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "newline",
		},
		{
			name: "workspace CR",
			spec: Spec{WorkspaceRoot: "/Users/alice/bad\rpath", Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "newline",
		},
		{
			name: "workspace NUL",
			spec: Spec{WorkspaceRoot: "/Users/alice/bad\x00path", Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "NUL",
		},
		{
			name: "extra writable LF",
			spec: Spec{WorkspaceRoot: "/Users/alice/ws", ExtraWritable: []string{"/tmp/ok", "/tmp/evil\n(allow default)"}, Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "newline",
		},
		{
			name: "extra writable CR",
			spec: Spec{WorkspaceRoot: "/Users/alice/ws", ExtraWritable: []string{"/tmp/evil\r"}, Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "newline",
		},
		{
			name: "extra writable NUL",
			spec: Spec{WorkspaceRoot: "/Users/alice/ws", ExtraWritable: []string{"/tmp/evil\x00"}, Mode: ModeWorkspaceWrite, Command: "bash"},
			want: "NUL",
		},
	}
	for _, tc := range badSpecs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildSBPLProfile(tc.spec)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}

	got := escapeSBPLString("a\\b\"c\nd\re\tf")
	want := `a\\b\"c\nd\re\tf`
	if got != want {
		t.Fatalf("escapeSBPLString = %q, want %q", got, want)
	}
}

func TestOSPrepareCachesLandlockProbeConcurrently(t *testing.T) {
	var bwrapCalls, llCalls atomic.Int32
	tmpDir := t.TempDir()
	sb := &OS{
		GOOS:     "linux",
		LookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		ProbeBwrap: func(ctx context.Context, _ string) error {
			bwrapCalls.Add(1)
			return errors.New("userns disabled")
		},
		ProbeLandlock: func() (int, error) {
			llCalls.Add(1)
			return 4, nil
		},
		Executable: func() (string, error) { return "/usr/local/bin/affer", nil },
		TempDir:    tmpDir,
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			execSpec, cleanup, err := sb.Prepare(context.Background(), Spec{
				WorkspaceRoot: "/home/u/ws",
				Mode:          ModeWorkspaceWrite,
				Command:       "bash",
			})
			defer cleanup()
			if err != nil || execSpec.Backend != "landlock" {
				t.Errorf("Prepare failed: execSpec=%+v err=%v", execSpec, err)
			}
		}()
	}
	wg.Wait()

	if got := bwrapCalls.Load(); got != 1 {
		t.Fatalf("ProbeBwrap called %d times, want 1", got)
	}
	if got := llCalls.Load(); got != 1 {
		t.Fatalf("ProbeLandlock called %d times across concurrent Prepare calls, want 1", got)
	}
}

func TestBwrapAndPrepareLinuxRejectNULBytes(t *testing.T) {
	badSpecs := []struct {
		name string
		spec Spec
	}{
		{
			name: "workspace NUL",
			spec: Spec{
				WorkspaceRoot: "/home/u/bad\x00ws",
				Mode:          ModeWorkspaceWrite,
				Command:       "bash",
			},
		},
		{
			name: "extra writable NUL",
			spec: Spec{
				WorkspaceRoot: "/home/u/ws",
				ExtraWritable: []string{"/tmp/ok", "/tmp/bad\x00dir"},
				Mode:          ModeWorkspaceWrite,
				Command:       "bash",
			},
		},
	}

	for _, tc := range badSpecs {
		t.Run("BuildBwrapArgs/"+tc.name, func(t *testing.T) {
			if _, err := BuildBwrapArgs(tc.spec); err == nil || !strings.Contains(err.Error(), "NUL") {
				t.Fatalf("BuildBwrapArgs(%s) err = %v, want NUL error", tc.name, err)
			}
		})

		t.Run("prepareLinux/"+tc.name, func(t *testing.T) {
			scratchParent := t.TempDir()
			sb := &OS{
				GOOS:          "linux",
				LookPath:      func(string) (string, error) { return "", errors.New("not found") },
				ProbeLandlock: func() (int, error) { return 4, nil },
				Executable:    func() (string, error) { return "/usr/local/bin/affer", nil },
				TempDir:       scratchParent,
			}
			_, cleanup, err := sb.Prepare(context.Background(), tc.spec)
			defer cleanup()
			if err == nil || !strings.Contains(err.Error(), "NUL") {
				t.Fatalf("Prepare(%s) err = %v, want NUL error", tc.name, err)
			}
			entries, readErr := os.ReadDir(scratchParent)
			if readErr != nil {
				t.Fatalf("ReadDir: %v", readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("expected no scratch dir created on NUL validation failure, found %d entries", len(entries))
			}
		})
	}
}
