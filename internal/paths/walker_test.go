package paths

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func writeFakeFile(t *testing.T, root, rel, body string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func TestWalkerSymlinkEscapeBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	workspace := t.TempDir()
	outside := t.TempDir()
	extra := t.TempDir()

	writeFakeFile(t, workspace, "src/ok.go", "package src")
	outsideFile := writeFakeFile(t, outside, "secret.go", "package secret")
	outsideDir := filepath.Join(outside, "escaped_dir")
	writeFakeFile(t, outsideDir, "hidden.go", "package hidden")
	extraFile := writeFakeFile(t, extra, "allowed_extra.go", "package extra")

	if err := os.Symlink(outsideFile, filepath.Join(workspace, "src", "escape_file.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workspace, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extraFile, filepath.Join(workspace, "src", "extra_link.go")); err != nil {
		t.Fatal(err)
	}

	policy := CompilePathPolicy(PathPolicyConfig{
		Root:           workspace,
		AdditionalDirs: []string{extra},
	})
	if policy.HasReadRules() {
		t.Fatal("expected zero-cost fast path (HasReadRules == false) when no read rules configured")
	}

	var got []string
	err := DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:    workspace,
		Policy:  policy,
		Pattern: "**/*.go",
	}, func(e WalkEntry) error {
		got = append(got, e.Rel)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{"src/extra_link.go", "src/ok.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v (symlink escapes must be blocked, AdditionalDirs allowed)", got, want)
	}
}

func TestWalkerDeniedDirectoryPruning(t *testing.T) {
	root := t.TempDir()
	writeFakeFile(t, root, "public/app.go", "package public")
	writeFakeFile(t, root, "secrets/keys.go", "package secrets")
	writeFakeFile(t, root, "secrets/nested/token.go", "package nested")
	writeFakeFile(t, root, "nested/private/creds.go", "package creds")
	writeFakeFile(t, root, "nested/open/main.go", "package open")

	policy := CompilePathPolicy(PathPolicyConfig{
		Root:             root,
		ReadDenyPatterns: []string{"secrets/**", "**/private/**"},
	})
	if !policy.HasReadRules() {
		t.Fatal("expected HasReadRules == true")
	}

	var visited []string
	err := DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:   root,
		Policy: policy,
	}, func(e WalkEntry) error {
		visited = append(visited, e.Rel)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, rel := range visited {
		if rel == "secrets" || strings.HasPrefix(rel, "secrets/") ||
			rel == "nested/private" || strings.HasPrefix(rel, "nested/private/") {
			t.Fatalf("denied directory was not pruned at entry: saw %q in %v", rel, visited)
		}
	}
	foundOpen := false
	for _, rel := range visited {
		if rel == "nested/open/main.go" {
			foundOpen = true
		}
	}
	if !foundOpen {
		t.Fatalf("expected sibling nested/open/main.go, got %v", visited)
	}
}

func TestWalkerHomeSkipDirs(t *testing.T) {
	root := t.TempDir()
	skipList := []string{
		"Library/Caches/foo.go",
		".Trash/deleted.go",
		".cache/pip/wheel.go",
		".cargo/registry/crate.go",
		".rustup/toolchains/tc.go",
		".npm/_cacache/pkg.go",
		".gradle/caches/a.go",
		".m2/repository/b.go",
		".docker/buildx/c.go",
		"AppData/Local/d.go",
	}
	for _, rel := range skipList {
		writeFakeFile(t, root, rel, "package skip")
	}
	writeFakeFile(t, root, "projects/affer/main.go", "package main")

	var got []string
	err := DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:    root,
		Pattern: "**/*.go",
	}, func(e WalkEntry) error {
		got = append(got, e.Rel)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"projects/affer/main.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("$HOME skip dirs leaked into walk: got %v, want %v", got, want)
	}
}

func TestWalkerEACCESMidWalkContinues(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("EACCES chmod 0000 test requires non-root POSIX user")
	}
	root := t.TempDir()
	writeFakeFile(t, root, "a_before/ok.go", "package a")
	lockedDir := filepath.Join(root, "b_locked")
	writeFakeFile(t, root, "b_locked/hidden.go", "package b")
	writeFakeFile(t, root, "c_after/ok.go", "package c")

	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(lockedDir, 0o755)

	var got []string
	err := DefaultWalker().Walk(context.Background(), WalkRequest{
		Root:    root,
		Pattern: "**/*.go",
	}, func(e WalkEntry) error {
		got = append(got, e.Rel)
		return nil
	})
	if err != nil {
		t.Fatalf("EACCES mid-walk aborted traversal: %v", err)
	}
	want := []string{"a_before/ok.go", "c_after/ok.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestWalkerEarlyExitCapAndDeterministicTruncation(t *testing.T) {
	root := t.TempDir()
	for d := 0; d < 12; d++ {
		for f := 0; f < 20; f++ {
			rel := fmt.Sprintf("dir_%02d/file_%02d.go", d, f)
			writeFakeFile(t, root, rel, "package p")
		}
	}

	const capN = 25
	var baseline []string
	for run := 0; run < 10; run++ {
		var got []string
		err := DefaultWalker().Walk(context.Background(), WalkRequest{
			Root:       root,
			Pattern:    "**/*.go",
			MaxMatches: capN,
			Workers:    4,
		}, func(e WalkEntry) error {
			got = append(got, e.Rel)
			return nil
		})
		if !errors.Is(err, ErrWalkMatchCap) {
			t.Fatalf("run %d: expected ErrWalkMatchCap, got %v", run, err)
		}
		if len(got) != capN {
			t.Fatalf("run %d: expected exactly %d matches, got %d", run, capN, len(got))
		}
		if run == 0 {
			baseline = got
		} else if !reflect.DeepEqual(got, baseline) {
			t.Fatalf("run %d: non-deterministic truncation order:\ngot:  %v\nwant: %v", run, got, baseline)
		}
	}

	// Verify the deterministic prefix is the exact lexicographically first 25 files.
	if baseline[0] != "dir_00/file_00.go" || baseline[24] != "dir_01/file_04.go" {
		t.Fatalf("unexpected lexicographical prefix: first=%q last=%q", baseline[0], baseline[24])
	}
}
