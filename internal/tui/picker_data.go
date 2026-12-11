package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/local"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/permissions"
	"github.com/affer-dev/affer/internal/schema"
	"github.com/affer-dev/affer/internal/store"
)

// ModelChoice is one selectable model entry for the model picker modal.
type ModelChoice struct {
	Ref       string
	Provider  string
	ModelID   string
	Price     schema.ModelPrice
	Connected bool
	Active    bool
	Recent    bool
	Favorite  bool
}

// ProviderChoice is one provider integration row for the /connect modal.
type ProviderChoice struct {
	Name         string
	DisplayName  string
	Type         string
	EnvVar       string
	Connected    bool
	LocalRunning bool
	NoAuth       bool
	Popular      bool
}

type tuiState = modelselect.State

func isValidPermMode(mode string) bool {
	switch permissions.NormalizeMode(permissions.Mode(mode)) {
	case permissions.ModeDefault, permissions.ModeAcceptEdits, permissions.ModePlan, permissions.ModeBypass:
		return true
	}
	return false
}

func pickInitialPermMode(cfg *config.Config, dataDir string) permissions.Mode {
	if cfg != nil && cfg.Permissions.DefaultMode != "" {
		return permissions.NormalizeMode(permissions.Mode(cfg.Permissions.DefaultMode))
	}
	if dataDir != "" {
		st := modelselect.LoadState(dataDir)
		if st.LastPermMode != "" && isValidPermMode(st.LastPermMode) {
			return permissions.NormalizeMode(permissions.Mode(st.LastPermMode))
		}
	}
	return permissions.ModeDefault
}

func (a *App) recordPermMode(mode string) {
	if mode == "" || !isValidPermMode(mode) {
		return
	}
	st := a.loadTUIState()
	st.LastPermMode = string(permissions.NormalizeMode(permissions.Mode(mode)))
	a.saveTUIState(st)
}
func (a *App) loadTUIState() tuiState {
	return modelselect.LoadState(a.dataDir)
}

func (a *App) saveTUIState(st tuiState) {
	modelselect.SaveState(a.dataDir, st)
}

func (a *App) recordModelChoice(ref string) {
	modelselect.RecordRecentModel(a.dataDir, ref)
}

// ToggleFavoriteModel toggles star/favorite status on modelRef and returns the new state.
func (a *App) ToggleFavoriteModel(ref string) bool {
	st := a.loadTUIState()
	fav := false
	var next []string
	found := false
	for _, f := range st.Favorites {
		if f == ref {
			found = true
			continue
		}
		next = append(next, f)
	}
	if !found {
		next = append([]string{ref}, next...)
		fav = true
	}
	st.Favorites = next
	a.saveTUIState(st)
	return fav
}

// cachedAuth returns the in-memory auth.json snapshot, loading from disk only
// on the first lookup, after InvalidateAuthCache, or when paths.AuthPath()
// changes. A non-nil empty map is cached on load failure so config.ResolveKey
// never falls back to per-frame disk reads.
func (a *App) cachedAuth() (config.AuthStore, string) {
	path := paths.AuthPath()
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.authLoaded && a.authPath == path {
		return a.authStore, path
	}
	loader := a.authLoader
	if loader == nil {
		loader = config.LoadAuth
	}
	store_, _ := loader(path)
	if store_ == nil {
		store_ = config.AuthStore{}
	}
	a.authStore = store_
	a.authPath = path
	a.authLoaded = true
	return a.authStore, path
}

// InvalidateAuthCache clears the in-memory auth.json cache so the next
// credential lookup reloads from disk.
func (a *App) InvalidateAuthCache() {
	a.authMu.Lock()
	a.authLoaded = false
	a.authStore = nil
	a.authPath = ""
	a.authMu.Unlock()
}

// IsLocalProviderReachable reports whether the last local server probe
// confirmed provider is running and reachable.
func (a *App) IsLocalProviderReachable(provider string) bool {
	if provider == "" {
		return false
	}
	a.catalogMu.RLock()
	reach := a.localReachable[provider]
	a.catalogMu.RUnlock()
	return reach
}

// HasProviderAuth reports whether provider has an API key configured, or (for
// no-auth local presets) is either reachable locally or explicitly configured
// with models in affer.json.
func (a *App) HasProviderAuth(provider string) bool {
	if !modelselect.IsProviderKnown(a.Cfg, provider) {
		return false
	}
	var cp *config.ProviderConfig
	if a.Cfg != nil {
		if p, ok := a.Cfg.Providers[provider]; ok && p != nil {
			cp = p
		}
	}
	if p, ok := ai.Presets[provider]; ok && p.NoAuth {
		if cp != nil && len(cp.Models) > 0 {
			return true
		}
		return a.IsLocalProviderReachable(provider)
	}
	auth, path := a.cachedAuth()
	return config.ResolveKey(provider, a.Cfg, auth, path).Key != ""
}

func recentSessionModels(st *store.Store) []string {
	if st == nil {
		return nil
	}
	sessList, err := st.ListSessionsWithFilter(store.ListSessionsFilter{AllProjects: true, Limit: 15, SortBy: "updated"})
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(sessList))
	for _, s := range sessList {
		if s.Model != "" {
			out = append(out, s.Model)
		}
	}
	return out
}

// pickInitialModel chooses the active model from explicit config, recent
// connected history (tui-state.json / sessions), or connected providers,
// returning "" when no provider is connected.
func pickInitialModel(cfg *config.Config, dataDir string, st *store.Store) string {
	return modelselect.ResolveInitial(modelselect.ResolveOptions{
		Cfg:           cfg,
		DataDir:       dataDir,
		SessionModels: recentSessionModels(st),
	})
}

func (a *App) pickModelForProvider(provider string) string {
	return modelselect.PickModelForProvider(a.Cfg, a.dataDir, provider, recentSessionModels(a.Store))
}

func providerDisplayName(name string) string {
	switch name {
	case "gemini":
		return "Google Gemini"
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "openrouter":
		return "OpenRouter"
	case "groq":
		return "Groq"
	case "deepseek":
		return "DeepSeek"
	case "ollama":
		return "Ollama (Local)"
	default:
		if len(name) == 0 {
			return ""
		}
		r, size := utf8.DecodeRuneInString(name)
		return string(unicode.ToUpper(r)) + name[size:]
	}
}

// ProviderList returns preset and custom providers sorted with Popular first.
func (a *App) ProviderList() []ProviderChoice {
	popular := []string{"gemini", "anthropic", "openai", "openrouter"}
	popularSet := map[string]bool{}
	for _, p := range popular {
		popularSet[p] = true
	}

	seen := map[string]bool{}
	var out []ProviderChoice
	add := func(name string, p ai.ProviderConfig, isPopular bool) {
		if seen[name] {
			return
		}
		seen[name] = true
		env := p.EnvVar
		if env == "" {
			switch p.Type {
			case "anthropic":
				env = "ANTHROPIC_API_KEY"
			case "gemini":
				env = "GEMINI_API_KEY"
			case "openai-compatible":
				if !p.NoAuth {
					env = strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_API_KEY"
				}
			}
		}
		out = append(out, ProviderChoice{
			Name:         name,
			DisplayName:  providerDisplayName(name),
			Type:         p.Type,
			EnvVar:       env,
			Connected:    a.HasProviderAuth(name),
			LocalRunning: p.NoAuth && a.IsLocalProviderReachable(name),
			NoAuth:       p.NoAuth,
			Popular:      isPopular,
		})
	}

	for _, name := range popular {
		if p, ok := ai.Presets[name]; ok {
			add(name, p, true)
		}
	}
	var rest []string
	for name := range ai.Presets {
		if !popularSet[name] {
			rest = append(rest, name)
		}
	}
	for name := range a.Cfg.Providers {
		if !popularSet[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	for _, name := range rest {
		if p, ok := ai.Presets[name]; ok {
			add(name, p, false)
			continue
		}
		if cp := a.Cfg.Providers[name]; cp != nil && !cp.Disabled {
			typ := string(cp.Type)
			if typ == "" {
				typ = "openai-compatible"
			}
			add(name, ai.ProviderConfig{Type: typ, Name: name, BaseURL: cp.BaseURL}, false)
		}
	}
	return out
}

// SaveProviderKey stores an API key for provider in auth.json, activates a
// starter model if the current provider has no auth, and returns that new model (if switched).
func (a *App) SaveProviderKey(provider, key string) (switchedTo string, err error) {
	provider = strings.TrimSpace(provider)
	key = strings.TrimSpace(key)
	if provider == "" {
		return "", fmt.Errorf("provider required")
	}
	if key != "" {
		path := paths.AuthPath()
		if dir := filepath.Dir(path); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", err
			}
		}
		store_, err := config.LoadAuth(path)
		if err != nil {
			// Don't overwrite an unreadable auth.json and lose other keys.
			return "", fmt.Errorf("cannot read %s: %w", path, err)
		}
		store_[provider] = key
		if err := config.SaveAuth(path, store_); err != nil {
			return "", err
		}
		a.InvalidateAuthCache()
	}
	curProv, _ := ai.ParseModelRef(a.ModelRef())
	if a.ModelRef() == "" || !a.HasProviderAuth(curProv) {
		if chosen := a.pickModelForProvider(provider); chosen != "" {
			a.SetModel(chosen)
			switchedTo = chosen
		}
	}
	return switchedTo, nil
}

// CatalogModels returns all known models (builtin + cached + custom config),
// annotated with connection, active, recent, and favorite status.
func (a *App) CatalogModels() []ModelChoice {
	a.catalogMu.RLock()
	merged := ai.MergeCatalog(ai.AllBuiltinCatalog(), a.catalog)
	localDiscovered := make(map[string]bool, len(a.localDiscovered))
	for k, v := range a.localDiscovered {
		localDiscovered[k] = v
	}
	a.catalogMu.RUnlock()

	configuredLocalModels := map[string]bool{}
	for provName, cp := range a.Cfg.Providers {
		if cp == nil || cp.Disabled {
			continue
		}
		for _, id := range cp.Models {
			ref := provName + "/" + id
			configuredLocalModels[ref] = true
			if _, ok := merged[ref]; !ok {
				merged[ref] = schema.ModelPrice{PricingUnknown: !local.IsLocalProvider(provName, cp.BaseURL)}
			}
		}
	}

	cur := a.ModelRef()
	st := a.loadTUIState()
	recentSet := map[string]bool{}
	for _, r := range st.Recent {
		rProv, _ := ai.ParseModelRef(r)
		if modelselect.IsProviderKnown(a.Cfg, rProv) || r == cur {
			recentSet[r] = true
		}
	}
	favSet := map[string]bool{}
	for _, f := range st.Favorites {
		fProv, _ := ai.ParseModelRef(f)
		if modelselect.IsProviderKnown(a.Cfg, fProv) || f == cur {
			favSet[f] = true
		}
	}
	if cur != "" {
		if _, ok := merged[cur]; !ok {
			prov, _ := ai.ParseModelRef(cur)
			merged[cur] = schema.ModelPrice{PricingUnknown: !local.IsLocalProvider(prov, "")}
		}
	}
	cfgModel := ""
	if a.Cfg != nil && !a.Cfg.Model.IsZero() {
		cfgModel = a.Cfg.Model.String()
	}

	authCache := map[string]bool{}
	hasAuth := func(p string) bool {
		if v, ok := authCache[p]; ok {
			return v
		}
		v := a.HasProviderAuth(p)
		authCache[p] = v
		return v
	}

	out := make([]ModelChoice, 0, len(merged))
	for ref, price := range merged {
		prov, id := ai.ParseModelRef(ref)
		if !modelselect.IsProviderKnown(a.Cfg, prov) && ref != cur {
			continue
		}
		if p, ok := ai.Presets[prov]; ok && p.NoAuth {
			// Filter out phantom built-in local catalog entries unless the model
			// was actually discovered by ProbeServer, explicitly configured in
			// affer.json, is the active/configured model, or appears in recent history.
			if !localDiscovered[ref] && !configuredLocalModels[ref] && ref != cur && ref != cfgModel && !recentSet[ref] {
				continue
			}
		}
		out = append(out, ModelChoice{
			Ref:       ref,
			Provider:  prov,
			ModelID:   id,
			Price:     price,
			Connected: hasAuth(prov),
			Active:    ref == cur,
			Recent:    recentSet[ref],
			Favorite:  favSet[ref],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Connected != out[j].Connected {
			return out[i].Connected
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].ModelID < out[j].ModelID
	})
	return out
}

// ConnectedCatalogModels returns only models whose provider is currently connected
// (has an API key configured or requires no auth).
func (a *App) ConnectedCatalogModels() []ModelChoice {
	all := a.CatalogModels()
	out := make([]ModelChoice, 0, len(all))
	for _, mc := range all {
		if mc.Connected {
			out = append(out, mc)
		}
	}
	return out
}

// RefreshConnectedCatalogs fetches live /models lists for connected providers.
func (a *App) RefreshConnectedCatalogs(ctx context.Context) int {
	auth, authPath := a.cachedAuth()
	added := 0
	updated := ai.AllBuiltinCatalog()

	a.catalogMu.RLock()
	updated = ai.MergeCatalog(updated, a.catalog)
	a.catalogMu.RUnlock()

	probedReachable := map[string]bool{}
	discoveredLocal := map[string]bool{}

	for name, preset := range ai.Presets {
		cfg := preset
		if cp, ok := a.Cfg.Providers[name]; ok && cp != nil {
			if cp.Disabled {
				if preset.NoAuth {
					probedReachable[name] = false
				}
				continue
			}
			if cp.BaseURL != "" {
				cfg.BaseURL = cp.BaseURL
			}
			if cp.Type != "" {
				cfg.Type = string(cp.Type)
			}
			cfg.Headers = cp.ResolveHeaders(os.Getenv)
		}
		if !cfg.NoAuth {
			rr := config.ResolveKey(name, a.Cfg, auth, authPath)
			if rr.Key == "" {
				continue
			}
			cfg.APIKey = rr.Key
		}
		if a.Cfg != nil && a.Cfg.Offline && local.CheckEndpointAllowed(cfg.BaseURL, true) != nil {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var fetched map[string]schema.ModelPrice
		if local.IsLocalProvider(name, cfg.BaseURL) {
			st := local.ProbeServer(fctx, name, "", cfg.BaseURL)
			probedReachable[name] = st.Reachable
			if st.Reachable {
				fetched = map[string]schema.ModelPrice{}
				for i := range st.Models {
					m := st.Models[i]
					prof := local.ResolveProfile(name, m.ModelID, &m, a.Cfg.MapBudget)
					ref := name + "/" + m.ModelID
					fetched[ref] = local.ToModelPrice(prof)
					discoveredLocal[ref] = true
				}
				if len(fetched) == 0 {
					for ref, price := range ai.FetchCatalog(fctx, cfg) {
						fetched[ref] = price
						discoveredLocal[ref] = true
					}
				}
			}
		} else {
			fetched = ai.FetchCatalog(fctx, cfg)
		}
		cancel()
		for k := range fetched {
			if _, ok := updated[k]; !ok {
				added++
			}
		}
		updated = ai.MergeCatalog(updated, fetched)
	}

	a.catalogMu.Lock()
	if len(updated) > 0 {
		a.catalog = updated
	}
	a.localReachable = probedReachable
	a.localDiscovered = discoveredLocal
	a.catalogMu.Unlock()
	if len(updated) > 0 && a.dataDir != "" {
		_ = ai.SaveCatalog(a.dataDir, updated)
	}
	return added
}

func toolCallArgsForReplay(p schema.Part) any {
	if p.Args != nil {
		return p.Args
	}
	if strings.TrimSpace(p.InvalidArgs) != "" {
		return map[string]any{"raw": p.InvalidArgs}
	}
	return nil
}

func buildViewModelFromHistory(msgs []schema.Message) *ViewModel {
	vm := NewViewModel()
	for _, m := range msgs {
		switch m.Role {
		case schema.RoleUser:
			var txt strings.Builder
			replayedToolResult := false
			for _, p := range m.Parts {
				switch p.Type {
				case schema.PartToolResult:
					replayedToolResult = true
					vm.Apply(schema.AgentEvent{
						Type:    "tool_result",
						CallID:  p.CallID,
						Tool:    p.Tool,
						Output:  p.Output,
						IsError: p.IsError,
					})
				case schema.PartText:
					txt.WriteString(p.Text)
				}
			}
			if replayedToolResult {
				vm.Apply(schema.AgentEvent{Type: "round_end"})
			}
			if s := txt.String(); s != "" {
				vm.Apply(schema.AgentEvent{Type: "user_message", Text: s})
			}
		case schema.RoleAssistant:
			canceled := false
			for _, p := range m.Parts {
				switch p.Type {
				case schema.PartReasoning:
					if p.Text != "" {
						vm.Apply(schema.AgentEvent{Type: "reasoning_delta", MessageID: m.ID, Text: p.Text})
					}
				case schema.PartText:
					if p.Text != "" {
						vm.Apply(schema.AgentEvent{Type: "text_delta", MessageID: m.ID, Text: p.Text})
					}
				case schema.PartToolCall:
					vm.Apply(schema.AgentEvent{
						Type:      "tool_start",
						MessageID: m.ID,
						CallID:    p.CallID,
						Tool:      p.Tool,
						Args:      toolCallArgsForReplay(p),
					})
				case schema.PartToolResult:
					vm.Apply(schema.AgentEvent{
						Type:    "tool_result",
						CallID:  p.CallID,
						Tool:    p.Tool,
						Output:  p.Output,
						IsError: p.IsError,
					})
				case schema.PartFinish:
					if p.Reason == schema.FinishCanceled {
						canceled = true
					}
				}
			}
			if canceled {
				if cur := vm.assistantByID(m.ID); cur != nil {
					cur.Interrupt = true
				}
			}
		}
	}
	for _, r := range vm.rows {
		if r.State == ToolRunning {
			r.State = ToolPending
		}
	}
	vm.closeAssistant()
	vm.Done = true
	vm.Status = schema.PhaseDone
	return vm
}

// ResumeSession loads an existing session from the store into the live TUI.
func (a *App) ResumeSession(id string) error {
	a.mu.Lock()
	if a.running || a.compacting || a.expanding {
		a.mu.Unlock()
		return fmt.Errorf("cannot switch session while generation is running")
	}
	a.mu.Unlock()

	sess, err := a.Store.GetSession(id)
	if err != nil {
		return err
	}
	msgs, err := a.Store.History(id, false)
	if err != nil {
		return err
	}

	vm := buildViewModelFromHistory(msgs)
	vm.InputTokens = sess.PromptTokens
	vm.OutputTokens = sess.CompletionTokens
	vm.CacheTokens = sess.CacheReadTokens
	vm.PricingUnknown = sess.PricingUnknown

	a.mu.Lock()
	a.sessionID = sess.ID
	a.sessionTitle = sess.Title
	a.sessionDeferred = false
	a.inTok = sess.PromptTokens
	a.outTok = sess.CompletionTokens
	a.cacheTok = sess.CacheReadTokens
	a.contextTok = int(sess.LastInputTokens)
	a.cost = sess.Cost
	a.pricingUnknown = sess.PricingUnknown
	if sess.Model != "" {
		a.modelRef = sess.Model
	}
	modelToUse := a.modelRef
	a.mu.Unlock()

	if a.Agent != nil && modelToUse != "" {
		a.Agent.SetModel(modelToUse)
	}
	a.restoreSessionPermissions(sess)
	if a.Subagents != nil {
		a.Subagents.HydrateFromStore(a.Store, sess.ID)
	}
	a.VM = vm
	a.attachVM()
	a.refreshQueuedCount()
	title := sess.Title
	if title == "" {
		title = sess.ID
	}
	a.Print("resumed session " + title)
	return nil
}
