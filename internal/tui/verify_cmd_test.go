package tui

import (
	"strings"
	"testing"
)

type fakeVerifyController struct {
	fakeController
	nextSummary string
	nextPassed  bool
	nextErr     error
	lastCmd     string
	lastOut     string
	ranCmd      string
}

func (f *fakeVerifyController) RunVerifyCommand(cmdOverride string) (string, bool, error) {
	f.ranCmd = cmdOverride
	if !f.nextPassed && f.nextErr == nil {
		f.lastCmd = cmdOverride
		if f.lastCmd == "" {
			f.lastCmd = "go test ./..."
		}
		f.lastOut = "FAIL: TestCalc"
	} else if f.nextPassed {
		f.lastCmd = ""
		f.lastOut = ""
	}
	return f.nextSummary, f.nextPassed, f.nextErr
}

func (f *fakeVerifyController) LastVerifyFailure() (string, string, bool) {
	if f.lastCmd == "" {
		return "", "", false
	}
	return f.lastCmd, f.lastOut, true
}

func TestVerifyCommandPassFailAndFix(t *testing.T) {
	fc := &fakeVerifyController{nextSummary: "verify PASS: `go test ./...` (12ms)", nextPassed: true}
	Dispatch(ParseInput("/verify"), fc)
	if len(fc.prints) != 1 || !strings.Contains(fc.prints[0], "verify PASS") {
		t.Fatalf("unexpected pass print: %v", fc.prints)
	}

	// /verify fix with no failure prints guidance.
	Dispatch(ParseInput("/verify fix"), fc)
	if !strings.Contains(fc.prints[len(fc.prints)-1], "no recent verification failure") {
		t.Fatalf("expected guidance on /verify fix without failure, got %v", fc.prints)
	}

	// Failing verify prints hint and /verify fix submits prompt through submitOrQueue (D3).
	fc.nextSummary = "verify FAIL: `go test ./...` (exit 1, 20ms)\nFAIL: TestCalc"
	fc.nextPassed = false
	Dispatch(ParseInput("/verify go test ./..."), fc)
	if fc.ranCmd != "go test ./..." {
		t.Fatalf("expected cmd override, got %q", fc.ranCmd)
	}
	if !strings.Contains(fc.prints[len(fc.prints)-1], "/verify fix") {
		t.Fatalf("expected /verify fix hint on failure, got %v", fc.prints)
	}

	Dispatch(ParseInput("/verify fix"), fc)
	if len(fc.submits) != 1 || !strings.Contains(fc.submits[0], "FAIL: TestCalc") || !strings.Contains(fc.submits[0], "go test ./...") {
		t.Fatalf("expected /verify fix to submit failure output, got %v", fc.submits)
	}
}

func TestVerifyCommandHeadlessFallback(t *testing.T) {
	fc := &fakeController{}
	Dispatch(ParseInput("/verify"), fc)
	if len(fc.notImpl) != 1 || fc.notImpl[0] != "verify" {
		t.Fatalf("expected NotImplemented for headless /verify, got %v", fc.notImpl)
	}
}
