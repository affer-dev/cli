package tui

import (
	"strings"
	"testing"

	afercontext "github.com/affer-dev/affer/internal/context"
)

type fakeMemoryController struct {
	fakeController
	store *afercontext.ProjectMemoryStore
}

func (f *fakeMemoryController) ProjectMemoryList() ([]string, string, error) {
	items, err := f.store.List()
	return items, f.store.Path(), err
}

func (f *fakeMemoryController) ProjectMemoryAdd(note string) (int, error) {
	return f.store.Add(note)
}

func (f *fakeMemoryController) ProjectMemoryForget(selector string) (string, error) {
	return f.store.Forget(selector)
}

func (f *fakeMemoryController) ProjectMemoryClear() (int, error) {
	return f.store.Clear()
}

func TestMemoryAndRememberCommands(t *testing.T) {
	fc := &fakeMemoryController{
		store: afercontext.NewProjectMemoryStore(t.TempDir(), t.TempDir()),
	}

	Dispatch(ParseInput("/memory add Always use table-driven tests"), fc)
	if len(fc.prints) == 0 || !strings.Contains(fc.prints[len(fc.prints)-1], "saved project memory #1") {
		t.Fatalf("unexpected /memory add output: %v", fc.prints)
	}

	Dispatch(ParseInput("/remember Keep zero external deps"), fc)
	if !strings.Contains(fc.prints[len(fc.prints)-1], "saved project memory #2") {
		t.Fatalf("unexpected /remember output: %v", fc.prints)
	}

	Dispatch(ParseInput("/memory forget table-driven"), fc)
	if !strings.Contains(fc.prints[len(fc.prints)-1], "forgot project memory: Always use table-driven tests") {
		t.Fatalf("unexpected /memory forget output: %v", fc.prints)
	}

	Dispatch(ParseInput("/memory clear"), fc)
	if !strings.Contains(fc.prints[len(fc.prints)-1], "cleared 1 project memory") {
		t.Fatalf("unexpected /memory clear output: %v", fc.prints)
	}
}

func TestMemoryCommandsHeadlessFallback(t *testing.T) {
	// Plain fakeController does not implement ProjectMemoryController (DECISIONS D1).
	fc := &fakeController{}
	Dispatch(ParseInput("/memory"), fc)
	if len(fc.prints) != 1 || fc.prints[0] != "mem" {
		t.Fatalf("/memory without args should print summary, got %v", fc.prints)
	}
	Dispatch(ParseInput("/remember test note"), fc)
	if len(fc.notImpl) != 1 || fc.notImpl[0] != "remember" {
		t.Fatalf("headless /remember should call NotImplemented, got %v", fc.notImpl)
	}
}
