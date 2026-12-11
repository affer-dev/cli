package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/affer-dev/affer/internal/schema"
)

// DefaultMaxVerifyGateAttempts is the default maximum number of pre-completion
// review gate bounces per user turn.
const DefaultMaxVerifyGateAttempts = 1

// maxPreCompleteCheckBytes caps file reads during DefaultPreCompleteCheck so
// large generated Go files or JSON fixtures do not cause memory spikes or
// turn-end stalls (overridable in tests).
var maxPreCompleteCheckBytes int64 = 8 << 20

func readPreCompleteBounded(path string, maxBytes int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, true, nil
	}
	return raw, false, nil
}

// PreCompleteInfo summarizes turn edits and verification state for the
// pre-completion review gate.
type PreCompleteInfo struct {
	ProjectDir        string
	EditedFiles       []string
	VerifiedAfterEdit bool
	Rounds            int
	FinalText         string
}

var fileMutatingTools = map[string]bool{
	"write":      true,
	"edit":       true,
	"patch":      true,
	"multi_edit": true,
}

var verificationShellTools = map[string]bool{
	"bash":  true,
	"shell": true,
}

func isFileMutatingTool(name string) bool {
	return fileMutatingTools[name]
}

func isVerificationShellTool(name string) bool {
	return verificationShellTools[name]
}

// DefaultPreCompleteCheck runs fast, deterministic stdlib-only syntax and
// integrity checks on files edited during the turn (zero subprocess spawns).
func DefaultPreCompleteCheck(info PreCompleteInfo) []string {
	var issues []string
	for _, p := range info.EditedFiles {
		if strings.TrimSpace(p) == "" {
			continue
		}
		display := p
		if info.ProjectDir != "" {
			if rel, err := filepath.Rel(info.ProjectDir, p); err == nil && !strings.HasPrefix(rel, "..") {
				display = rel
			}
		}

		fi, err := os.Stat(p)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s: file missing after edit (%v)", display, err))
			continue
		}
		if fi.IsDir() {
			continue
		}
		limit := maxPreCompleteCheckBytes
		if limit <= 0 {
			limit = 8 << 20
		}
		if fi.Size() > limit {
			continue
		}

		switch strings.ToLower(filepath.Ext(p)) {
		case ".go":
			raw, tooLarge, rerr := readPreCompleteBounded(p, limit)
			if rerr != nil {
				issues = append(issues, fmt.Sprintf("%s: unreadable Go file (%v)", display, rerr))
				continue
			}
			if tooLarge {
				continue
			}
			fset := token.NewFileSet()
			if _, perr := parser.ParseFile(fset, p, raw, parser.AllErrors); perr != nil {
				msg := perr.Error()
				if el, ok := perr.(scanner.ErrorList); ok && len(el) > 0 {
					msg = el[0].Error()
				}
				issues = append(issues, fmt.Sprintf("%s: Go syntax error: %s", display, msg))
			}
		case ".json":
			raw, tooLarge, rerr := readPreCompleteBounded(p, limit)
			if rerr != nil {
				issues = append(issues, fmt.Sprintf("%s: unreadable JSON file (%v)", display, rerr))
				continue
			}
			if tooLarge {
				continue
			}
			if !json.Valid(raw) {
				issues = append(issues, fmt.Sprintf("%s: invalid JSON syntax", display))
			}
		}
	}
	return issues
}

// runPreCompleteGate evaluates deterministic and hook-provided pre-completion
// checks when files were edited in this turn. Returns true if issues were found
// and a bounded recovery bounce was queued for the model.
func (a *Agent) runPreCompleteGate(ctx context.Context, st *sessionRunState, cleanText string, stopReason schema.StopReason) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	opts := st.opts
	if opts.DisableVerifyGate || stopReason == schema.StopMaxTokens {
		return false
	}
	maxAttempts := opts.MaxVerifyGateAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxVerifyGateAttempts
	}
	if st.verifyGateAttempts >= maxAttempts {
		return false
	}

	edited, verified := st.editedFilesSnapshot()
	if len(edited) == 0 {
		return false
	}

	info := PreCompleteInfo{
		ProjectDir:        opts.ProjectDir,
		EditedFiles:       edited,
		VerifiedAfterEdit: verified,
		Rounds:            st.turnRounds,
		FinalText:         cleanText,
	}

	issues := DefaultPreCompleteCheck(info)
	if opts.Hooks.PreCompleteCheck != nil {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		for _, issue := range opts.Hooks.PreCompleteCheck(ctx, info) {
			if trimmed := strings.TrimSpace(issue); trimmed != "" {
				issues = append(issues, trimmed)
			}
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if len(issues) == 0 {
		return false
	}

	st.verifyGateAttempts++
	detail := strings.Join(issues, "; ")
	feedback := "[Pre-Completion Review Gate]: Fix the following issue(s) before finishing:\n- " + strings.Join(issues, "\n- ")

	fb := &schema.Message{
		ID:          newID("msg"),
		SessionID:   st.sessionID,
		Role:        schema.RoleUser,
		TimeCreated: time.Now().UnixMilli(),
		Parts: append(
			[]schema.Part{{ID: newID("part"), Type: schema.PartText, Text: feedback}},
			a.contextParts(st.sessionID, nil)...,
		),
	}
	if aerr := opts.Store.AppendMessage(fb); aerr == nil {
		st.histMsgs = append(st.histMsgs, *fb)
		st.histCount++
	}
	st.ev(schema.AgentEvent{Type: "notice", Message: "[Review Gate]: " + detail})
	return true
}
