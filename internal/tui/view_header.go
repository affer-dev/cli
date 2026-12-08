package tui

import (
	"os/user"
	"sync"

	"github.com/affer-dev/affer/internal/version"
)

// appVersion matches the CLI version banner.
const appVersion = version.Version

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	defaultWidth  = 100
	defaultHeight = 24
)

var userNameOnce sync.Once
var userName string

// currentUserName returns the OS username once (stripping Windows domain prefixes), "" on failure.
func currentUserName() string {
	userNameOnce.Do(func() {
		if u, err := user.Current(); err == nil {
			userName = cleanUserName(u.Username)
		}
	})
	return userName
}

// renderBanner assembles the welcome banner info from app state.
func (m model) renderBanner(t Theme) string {
	in := BannerInfo{
		AppName: "affer",
		Version: appVersion,
		User:    currentUserName(),
		Model:   m.app.ModelRef(),
		Cwd:     m.app.Root,
	}
	if ag, ok := m.app.Cfg.Agents["main"]; ok {
		in.Effort = ag.ReasoningEffort
	}
	return RenderBannerAnimated(in, t, m.width, introPhase(m.introFrame, m.introActive))
}
