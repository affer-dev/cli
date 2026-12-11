package tui

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	tea "github.com/charmbracelet/bubbletea"
)

// RunInteractive starts the interactive TUI (or the piped renderer when
// opts.PipedMode is set).
func RunInteractive(opts Options) error {
	app, err := NewApp(opts)
	if err != nil {
		return err
	}
	defer app.Close()

	if opts.PipedMode {
		return runPiped(app, opts.InitialPrompt, os.Stdin, os.Stdout)
	}

	m := newModel(app)
	m.initialPrompt = opts.InitialPrompt
	m.showSessionPicker = opts.ShowSessionPicker
	progOpts := []tea.ProgramOption{
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithFPS(120),
	}
	if supportsSyncOutput(os.Stdout) {
		progOpts = append(progOpts, tea.WithOutput(&syncOutputFile{
			File: os.Stdout,
			sync: newSyncOutputWriter(os.Stdout),
		}))
	}
	p := tea.NewProgram(m, progOpts...)
	if _, err := p.Run(); err != nil {
		return err
	}
	return nil
}

func pipedWidth() int {
	if cols, err := strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS"))); err == nil && cols >= 20 {
		return cols
	}
	return defaultWidth
}

// runPiped runs one prompt (from args or stdin) headless, printing the
// stitched conversation once complete.
func runPiped(app *App, initial string, stdin io.Reader, stdout io.Writer) error {
	prevHeadless := app.headless
	app.headless = true
	defer func() { app.headless = prevHeadless }()
	prompt := initial
	if prompt == "" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		prompt = strings.TrimSpace(string(data))
	}
	if p := ParseInput(prompt); p.Kind == InputShell {
		m := newModel(app)
		cmd := m.startShell(p.Text)
		if cmd == nil {
			return fmt.Errorf("empty shell command or session is busy")
		}
		result := cmd().(shellDoneMsg)
		app.mu.Lock()
		app.expanding, app.cancel, app.runCtx = false, nil, nil
		app.mu.Unlock()
		fmt.Fprintln(stdout, result.result.Output)
		if result.result.IsErr {
			return fmt.Errorf("shell command failed")
		}
		return nil
	}
	resolveFiles := true
	if prompt == "" {
		return fmt.Errorf("no prompt provided on stdin")
	}

	if p := ParseInput(prompt); p.Kind == InputSlash {
		prevHeadless := app.headless
		app.headless = true
		defer func() { app.headless = prevHeadless }()

		spec, ok := FindCommandSpec(app, p.Name)
		if !ok {
			if out, found := app.RunCustomCommand(p.Name, p.Args); found {
				prompt = out
				resolveFiles = false
			} else {
				hint := ClosestCommand(app, p.Name)
				if hint != "" {
					return fmt.Errorf("unknown command: /%s (did you mean /%s?)", p.Name, hint)
				}
				return fmt.Errorf("unknown command: /%s", p.Name)
			}
		} else if spec.Interactive && p.Args == "" {
			return fmt.Errorf("command /%s requires interactive TUI mode (%s)", spec.Name, spec.Usage)
		} else if !spec.Queueable && spec.Name != "plan" {
			app.VM.Notice = ""
			Dispatch(p, app)
			if strings.TrimSpace(app.VM.Notice) != "" {
				fmt.Fprintln(stdout, app.VM.Notice)
			}
			return nil
		} else {
			// Prompt-expanding or /plan slash commands resolve their prompt via submitAsync capture.
			app.VM.Notice = ""
			app.mu.Lock()
			app.pendingSubmit = ""
			app.mu.Unlock()
			prevSubmit := app.submitAsync
			app.submitAsync = func(text string) {
				app.mu.Lock()
				app.pendingSubmit = text
				app.mu.Unlock()
			}
			Dispatch(p, app)
			app.submitAsync = prevSubmit
			app.mu.Lock()
			expanded := app.pendingSubmit
			app.pendingSubmit = ""
			app.mu.Unlock()
			if strings.TrimSpace(expanded) == "" {
				if strings.TrimSpace(app.VM.Notice) != "" {
					fmt.Fprintln(stdout, app.VM.Notice)
				}
				return nil
			}
			prompt = expanded
			resolveFiles = false
		}
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case req, ok := <-app.reqCh:
				if !ok {
					return
				}
				if req.kind == "ask" {
					req.reply <- uiReply{abort: true}
				} else {
					req.reply <- uiReply{tier: permissions.TierDeny}
				}
			case <-done:
				return
			}
		}
	}()
	ch, ok := app.submitPrompt(prompt, resolveFiles)
	if !ok {
		return fmt.Errorf("a generation is already running")
	}
	app.VM.Apply(schema.AgentEvent{Type: "user_message", Text: prompt})
	for ev := range ch {
		app.VM.Apply(ev)
	}
	out := RenderConversation(app.VM, app.Theme, pipedWidth(), "")
	fmt.Fprint(stdout, out+"\n")
	if app.VM.Error != "" {
		return fmt.Errorf("%s", app.VM.Error)
	}
	return nil
}

const (
	syncOutputBegin = "\x1b[?2026h"
	syncOutputEnd   = "\x1b[?2026l"
)

// syncOutputWriter wraps each non-empty Write payload in DEC mode 2026
// synchronized-output sequences (BSU/ESU) so terminals present each frame
// atomically without mid-frame tearing.
type syncOutputWriter struct {
	mu  sync.Mutex
	dst io.Writer
	buf []byte
}

func newSyncOutputWriter(dst io.Writer) *syncOutputWriter {
	return &syncOutputWriter{dst: dst}
}

func (w *syncOutputWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	need := len(syncOutputBegin) + len(p) + len(syncOutputEnd)
	if cap(w.buf) < need {
		w.buf = make([]byte, 0, need)
	}
	w.buf = append(w.buf[:0], syncOutputBegin...)
	w.buf = append(w.buf, p...)
	w.buf = append(w.buf, syncOutputEnd...)
	if _, err := w.dst.Write(w.buf); err != nil {
		return 0, err
	}
	return len(p), nil
}

// syncOutputFile wraps an *os.File with synchronized output while preserving
// io.ReadWriteCloser and Fd() uintptr so Bubble Tea still recognizes the real
// terminal for window-size queries and Windows Virtual Terminal setup.
type syncOutputFile struct {
	*os.File
	sync *syncOutputWriter
}

func (f *syncOutputFile) Write(p []byte) (int, error) {
	return f.sync.Write(p)
}

func supportsSyncOutput(out *os.File) bool {
	if out == nil {
		return false
	}
	fi, err := out.Stat()
	if err != nil {
		return false
	}
	isTTY := fi.Mode()&os.ModeCharDevice != 0
	return supportsSyncOutputEnv(isTTY, os.Getenv)
}

func supportsSyncOutputEnv(isTTY bool, getenv func(string) string) bool {
	if !isTTY {
		return false
	}
	if getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(getenv("TERM")), "dumb") {
		return false
	}
	return true
}
