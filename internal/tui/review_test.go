package tui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initReviewGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.go")
	run("commit", "-m", "initial")
}

func TestBuildReviewPromptModesAndCleanTree(t *testing.T) {
	app, root := newTestApp(t)
	initReviewGitRepo(t, root)

	// Clean working tree -> empty prompt, no error.
	prompt, err := app.BuildReviewPrompt("")
	if err != nil {
		t.Fatalf("clean tree BuildReviewPrompt error: %v", err)
	}
	if prompt != "" {
		t.Fatalf("expected empty prompt on clean tree, got %q", prompt)
	}

	// Flag-like target rejected safely.
	if _, err := app.BuildReviewPrompt("--exec=bad"); err == nil {
		t.Fatal("expected error for flag-like review target")
	}

	// Unstaged modification.
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() { println(\"unstaged\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt, err = app.BuildReviewPrompt("unstaged")
	if err != nil || !strings.Contains(prompt, "unstaged") || !strings.Contains(prompt, "main.go") {
		t.Fatalf("unstaged review prompt unexpected: err=%v prompt=%q", err, prompt)
	}

	// Staged modification.
	stageCmd := exec.Command("git", "add", "main.go")
	stageCmd.Dir = root
	if out, err := stageCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, out)
	}
	prompt, err = app.BuildReviewPrompt("staged")
	if err != nil || !strings.Contains(prompt, "staged changes") || !strings.Contains(prompt, "main.go") {
		t.Fatalf("staged review prompt unexpected: err=%v prompt=%q", err, prompt)
	}

	// Commit staged change and review against HEAD~1.
	commitCmd := exec.Command("git", "commit", "-m", "second")
	commitCmd.Dir = root
	commitCmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v\n%s", err, out)
	}
	prompt, err = app.BuildReviewPrompt("HEAD~1")
	if err != nil || !strings.Contains(prompt, "HEAD~1...HEAD") || !strings.Contains(prompt, "main.go") {
		t.Fatalf("base-ref review prompt unexpected: err=%v prompt=%q", err, prompt)
	}
}

func TestReviewCommandHeadlessAndCleanTreeDispatch(t *testing.T) {
	// Headless fake controller without BuildReviewPrompt hits NotImplemented (DECISIONS D1).
	fake := &fakeController{}
	Dispatch(ParseInput("/review"), fake)
	if len(fake.notImpl) != 1 || fake.notImpl[0] != "review" {
		t.Fatalf("expected NotImplemented(review) on minimal controller, got %v", fake.notImpl)
	}

	// Real App with clean git repo prints clean-tree notice.
	app, root := newTestApp(t)
	initReviewGitRepo(t, root)
	Dispatch(ParseInput("/review"), app)
	found := false
	for _, m := range app.VM.Messages {
		if strings.Contains(m.Text, "nothing to review") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected 'nothing to review' notice on clean repo, got messages: %+v", app.VM.Messages)
	}
}
