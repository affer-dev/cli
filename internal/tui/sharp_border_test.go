package tui

import (
	"strings"
	"testing"

	"github.com/affer-dev/affer/internal/config"
)

func TestTUI_NoRoundedCorners(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	th := GetTheme("affer")

	cfg := config.NewDefault()
	cfg.Model = config.ModelRef{Provider: "openai", ID: "gpt-4o"}
	app := &App{
		Cfg:      cfg,
		Theme:    th,
		VM:       NewViewModel(),
		Root:     "/tmp/proj",
		modelRef: "openai/gpt-4o",
		headless: true,
	}
	m := newModel(app)
	m.width = 90
	m.height = 30
	m.introActive = false

	samples := map[string]string{
		"welcome_banner": RenderBanner(BannerInfo{User: "dev", Model: "openai/gpt-4o", Cwd: "/tmp/proj"}, th, 90),
		"code_fence":     renderMarkdown("```go\npackage main\nfunc main() {}\n```", th, 80),
		"composer_card":  renderComposer("hello", 5, th, 80, "openai/gpt-4o", "auto", true, false, true, "", "context 120 │ $0.0000"),
		"trust_prompt":   trustPromptModel{root: "/tmp/proj"}.View(),
		"slash_popup":    renderNoMatchSlashPopup(80, th),
		"perm_card":      renderPermissionPrompt("bash", "echo hi", 0, "", 80, 24, th),
		"request_card":   renderRequestCard("Confirm", "Tool", "Run command?", "", "enter confirm", 80, th),
	}

	// Render a modal overlay via openModal + renderModalBox.
	m.openModal(modalTheme)
	if box := m.renderModalBox(); box != "" {
		samples["modal_overlay"] = box
	}

	rounded := []string{"╭", "╮", "╰", "╯"}
	for name, rendered := range samples {
		for _, g := range rounded {
			if strings.Contains(rendered, g) {
				t.Errorf("%s contains rounded corner %q:\n%s", name, g, rendered)
			}
		}
		if name == "code_fence" {
			if !strings.Contains(rendered, "┌─") || !strings.Contains(rendered, "└─") {
				t.Errorf("%s missing straight-line code fence framing:\n%s", name, rendered)
			}
			continue
		}
		for _, sharp := range []string{"┌", "┐", "└", "┘"} {
			if !strings.Contains(rendered, sharp) {
				t.Errorf("%s missing sharp corner %q:\n%s", name, sharp, rendered)
			}
		}
	}
}
