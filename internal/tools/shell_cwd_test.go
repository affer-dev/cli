package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBashStartsInRootDespiteMismatchedInheritedPWD(t *testing.T) {
	otherDir := t.TempDir()
	projectDir := t.TempDir()

	// Resolve symlinks on macOS/Linux (e.g., /var -> /private/var) for canonical comparison.
	wantDir, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		wantDir = projectDir
	}
	wantDir = filepath.Clean(wantDir)

	// Poison the parent process PWD/OLDPWD with an unrelated directory.
	t.Setenv("PWD", otherDir)
	t.Setenv("OLDPWD", otherDir)

	reg := NewRegistry()

	check := func(t *testing.T, label string, ctx *Context) {
		t.Helper()
		res := reg.Run(ctx, "bash", `{"command":"pwd -P; echo ENV_PWD=$PWD"}`)
		if res.IsErr {
			t.Fatalf("%s: bash failed: %s", label, res.Output)
		}
		lines := strings.Split(strings.TrimSpace(res.Output), "\n")
		if len(lines) < 2 {
			t.Fatalf("%s: unexpected output %q", label, res.Output)
		}
		gotPwdP := filepath.Clean(filepath.FromSlash(normalizeMSYSDrive(strings.TrimSpace(lines[0]))))
		if resolved, err := filepath.EvalSymlinks(gotPwdP); err == nil {
			gotPwdP = filepath.Clean(resolved)
		}
		gotEnvPwd := strings.TrimPrefix(strings.TrimSpace(lines[1]), "ENV_PWD=")
		gotEnvPwd = filepath.Clean(filepath.FromSlash(normalizeMSYSDrive(gotEnvPwd)))
		if resolved, err := filepath.EvalSymlinks(gotEnvPwd); err == nil {
			gotEnvPwd = filepath.Clean(resolved)
		}

		samePath := func(a, b string) bool {
			if runtime.GOOS == "windows" {
				return strings.EqualFold(a, b)
			}
			return a == b
		}
		if !samePath(gotPwdP, wantDir) {
			t.Fatalf("%s: pwd -P = %q, want %q (stale PWD=%q)", label, gotPwdP, wantDir, otherDir)
		}
		if !samePath(gotEnvPwd, wantDir) {
			t.Fatalf("%s: $PWD = %q, want %q (stale inherited PWD leaked!)", label, gotEnvPwd, wantDir)
		}
		// Ensure relative file check sees a file created in projectDir.
		marker := filepath.Join(projectDir, "root-marker.txt")
		if err := os.WriteFile(marker, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2 := reg.Run(ctx, "bash", `{"command":"cat root-marker.txt"}`)
		if res2.IsErr || !strings.Contains(res2.Output, "ok") {
			t.Fatalf("%s: relative path check failed: err=%v out=%q", label, res2.IsErr, res2.Output)
		}
	}

	t.Run("persistent_shell", func(t *testing.T) {
		shells := newShellTable()
		defer shells.Close()
		cwd := ""
		ctx := &Context{
			Root:      projectDir,
			Cwd:       &cwd,
			SessionID: "sess-cwd-persist",
			Shells:    shells,
		}
		check(t, "persistent", ctx)
	})

	t.Run("one_shot_shell", func(t *testing.T) {
		cwd := ""
		ctx := &Context{
			Root: projectDir,
			Cwd:  &cwd,
			// Empty SessionID forces the one-shot runForeground path.
		}
		check(t, "one_shot", ctx)
	})
}
