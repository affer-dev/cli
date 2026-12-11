package local

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultProbeTimeout  = 1200 * time.Millisecond
	probeCacheTTL        = 60 * time.Second
	probeErrorCacheTTL   = 5 * time.Second
	maxProbeCacheEntries = 256
)

var sharedProbeClient = &http.Client{
	Timeout: defaultProbeTimeout,
	Transport: &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
	},
}

type probeCacheKey struct {
	provider string
	baseURL  string
	modelID  string
}

type probeCacheEntry struct {
	model     *DiscoveredModel
	err       error
	fetchedAt time.Time
}

var (
	probeCacheMu sync.Mutex
	probeCache   = map[probeCacheKey]probeCacheEntry{}
	probeNowFn   = time.Now
)

// InvalidateProbeCache clears the in-memory local model probe cache.
func InvalidateProbeCache() {
	probeCacheMu.Lock()
	clear(probeCache)
	probeCacheMu.Unlock()
}

func cloneDiscoveredModel(m *DiscoveredModel) *DiscoveredModel {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.RawCapabilities) > 0 {
		cp.RawCapabilities = append([]string(nil), m.RawCapabilities...)
	}
	return &cp
}

// DiscoveredModel describes capabilities discovered from a local inference server.
type DiscoveredModel struct {
	Provider         string   `json:"provider"`
	ModelID          string   `json:"modelId"`
	Family           string   `json:"family,omitempty"`
	ParameterSize    string   `json:"parameterSize,omitempty"`
	Quantization     string   `json:"quantization,omitempty"`
	ContextWindow    int      `json:"contextWindow,omitempty"`
	SupportsTools    bool     `json:"supportsTools"`
	ToolsKnown       bool     `json:"toolsKnown,omitempty"`
	SupportsThinking bool     `json:"supportsThinking"`
	SupportsVision   bool     `json:"supportsVision"`
	RawCapabilities  []string `json:"rawCapabilities,omitempty"`
}

// RuntimeStatus summarizes reachability and discovered models for a local runtime.
type RuntimeStatus struct {
	Provider  string            `json:"provider"`
	Kind      string            `json:"kind"` // ollama | llamacpp | vllm | local
	RootURL   string            `json:"rootUrl"`
	Reachable bool              `json:"reachable"`
	Error     string            `json:"error,omitempty"`
	Models    []DiscoveredModel `json:"models,omitempty"`
}

// ProbeAll checks Ollama, llama.cpp, vLLM, and any custom local endpoints in parallel.
func ProbeAll(ctx context.Context, customBaseURLs map[string]string) []RuntimeStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	type target struct {
		provider string
		kind     string
		baseURL  string
	}
	targets := []target{
		{"ollama", "ollama", DefaultOllamaBaseURL},
		{"llamacpp", "llamacpp", DefaultLlamaCppBaseURL},
		{"vllm", "vllm", DefaultVLLMBaseURL},
	}
	idxByName := map[string]int{"ollama": 0, "llamacpp": 1, "vllm": 2}
	customNames := make([]string, 0, len(customBaseURLs))
	for name := range customBaseURLs {
		customNames = append(customNames, name)
	}
	sort.Strings(customNames)
	for _, name := range customNames {
		rawURL := customBaseURLs[name]
		if !IsLocalProvider(name, rawURL) || strings.TrimSpace(rawURL) == "" {
			continue
		}
		norm := normalizeLocalProviderKey(name)
		if idx, exists := idxByName[norm]; exists {
			targets[idx].baseURL = rawURL
		} else {
			kind := inferKindFromNameOrURL(name, rawURL)
			idxByName[norm] = len(targets)
			targets = append(targets, target{name, kind, rawURL})
		}
	}

	out := make([]RuntimeStatus, len(targets))
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(pos int, t target) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
			defer cancel()
			out[pos] = ProbeServer(pctx, t.provider, t.kind, t.baseURL)
		}(i, tgt)
	}
	wg.Wait()
	return out
}

func inferKindFromNameOrURL(name, rawURL string) string {
	low := strings.ToLower(name + " " + rawURL)
	switch {
	case strings.Contains(low, "ollama") || strings.Contains(low, ":11434"):
		return "ollama"
	case strings.Contains(low, "llamacpp") || strings.Contains(low, "llama.cpp") || strings.Contains(low, ":8080"):
		return "llamacpp"
	case strings.Contains(low, "vllm") || strings.Contains(low, ":8000"):
		return "vllm"
	default:
		return "local"
	}
}

func normalizeLocalProviderKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "llama.cpp" {
		return "llamacpp"
	}
	return n
}

// ProbeServer inspects one local runtime endpoint.
func ProbeServer(ctx context.Context, providerName, kind, baseURL string) RuntimeStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	if kind == "" {
		kind = inferKindFromNameOrURL(providerName, baseURL)
	}
	root := EndpointRoot(NormalizeBaseURL(kind, baseURL))
	st := RuntimeStatus{
		Provider: providerName,
		Kind:     kind,
		RootURL:  root,
	}
	client := sharedProbeClient

	switch kind {
	case "ollama":
		models, err := probeOllama(ctx, client, providerName, root)
		if err != nil {
			st.Error = err.Error()
			return st
		}
		st.Reachable = true
		st.Models = models
		return st
	case "llamacpp":
		models, err := probeLlamaCpp(ctx, client, providerName, root)
		if err != nil {
			st.Error = err.Error()
			return st
		}
		st.Reachable = true
		st.Models = models
		return st
	default:
		models, err := probeOpenAIModels(ctx, client, providerName, root)
		if err != nil {
			st.Error = err.Error()
			return st
		}
		st.Reachable = true
		st.Models = models
		return st
	}
}

// ProbeModel inspects live metadata for one specific model on a local server,
// caching results in memory for 60s to avoid redundant per-turn HTTP probes.
func ProbeModel(ctx context.Context, providerName, baseURL, modelID string) (*DiscoveredModel, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(modelID) == "" || strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("missing modelID or baseURL")
	}
	root := EndpointRoot(baseURL)
	key := probeCacheKey{
		provider: strings.ToLower(strings.TrimSpace(providerName)),
		baseURL:  root,
		modelID:  strings.TrimSpace(modelID),
	}
	now := probeNowFn()

	probeCacheMu.Lock()
	if entry, ok := probeCache[key]; ok && now.Sub(entry.fetchedAt) < probeEntryTTL(entry) {
		probeCacheMu.Unlock()
		return cloneDiscoveredModel(entry.model), entry.err
	}
	probeCacheMu.Unlock()

	dm, err := probeModelUncached(ctx, providerName, baseURL, root, modelID)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return dm, err
	}

	fetchedAt := probeNowFn()
	probeCacheMu.Lock()
	storeProbeCacheLocked(key, probeCacheEntry{
		model:     cloneDiscoveredModel(dm),
		err:       err,
		fetchedAt: fetchedAt,
	}, fetchedAt)
	probeCacheMu.Unlock()
	return dm, err
}

func probeModelUncached(ctx context.Context, providerName, baseURL, root, modelID string) (*DiscoveredModel, error) {
	kind := inferKindFromNameOrURL(providerName, baseURL)
	client := sharedProbeClient

	switch kind {
	case "ollama":
		m, err := showOllamaModel(ctx, client, providerName, root, modelID)
		if err != nil {
			return nil, err
		}
		return &m, nil
	case "llamacpp":
		models, err := probeLlamaCpp(ctx, client, providerName, root)
		if err != nil {
			return nil, err
		}
		for _, m := range models {
			if m.ModelID == modelID || strings.EqualFold(m.ModelID, modelID) {
				cp := m
				return &cp, nil
			}
		}
		if len(models) > 0 {
			cp := models[0]
			return &cp, nil
		}
		return nil, fmt.Errorf("no llama.cpp model metadata returned")
	default:
		models, err := probeOpenAIModels(ctx, client, providerName, root)
		if err != nil {
			return nil, err
		}
		for _, m := range models {
			if m.ModelID == modelID {
				cp := m
				return &cp, nil
			}
		}
		return nil, fmt.Errorf("model %q not listed by %s", modelID, root)
	}
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	_ = body.Close()
}

func probeOllama(ctx context.Context, client *http.Client, provider, root string) ([]DiscoveredModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		drainAndClose(resp.Body)
		return nil, fmt.Errorf("ollama /api/tags HTTP %d", resp.StatusCode)
	}
	var tags struct {
		Models []struct {
			Name    string `json:"name"`
			Details struct {
				Family            string `json:"family"`
				ParameterSize     string `json:"parameter_size"`
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&tags)
	drainAndClose(resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]DiscoveredModel, 0, len(tags.Models))
	var showIdxs []int
	for i, tm := range tags.Models {
		if tm.Name == "" {
			continue
		}
		pos := len(out)
		out = append(out, DiscoveredModel{
			Provider:      provider,
			ModelID:       tm.Name,
			Family:        tm.Details.Family,
			ParameterSize: tm.Details.ParameterSize,
			Quantization:  tm.Details.QuantizationLevel,
		})
		if i < 6 {
			showIdxs = append(showIdxs, pos)
		}
	}
	if len(showIdxs) > 0 {
		const maxWorkers = 4
		sem := make(chan struct{}, maxWorkers)
		var wg sync.WaitGroup
	showLoop:
		for _, idx := range showIdxs {
			select {
			case <-ctx.Done():
				break showLoop
			case sem <- struct{}{}:
			}
			wg.Add(1)
			go func(pos int) {
				defer wg.Done()
				defer func() { <-sem }()
				if shown, serr := showOllamaModel(ctx, client, provider, root, out[pos].ModelID); serr == nil {
					out[pos] = shown
				}
			}(idx)
		}
		wg.Wait()
	}
	return out, nil
}

func showOllamaModel(ctx context.Context, client *http.Client, provider, root, modelID string) (DiscoveredModel, error) {
	payload, _ := json.Marshal(map[string]string{"model": modelID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, root+"/api/show", bytes.NewReader(payload))
	if err != nil {
		return DiscoveredModel{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return DiscoveredModel{}, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return DiscoveredModel{}, fmt.Errorf("ollama /api/show HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Parameters   string         `json:"parameters"`
		Capabilities []string       `json:"capabilities"`
		ModelInfo    map[string]any `json:"model_info"`
		Details      struct {
			Family            string `json:"family"`
			ParameterSize     string `json:"parameter_size"`
			QuantizationLevel string `json:"quantization_level"`
		} `json:"details"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc); err != nil {
		return DiscoveredModel{}, err
	}

	dm := DiscoveredModel{
		Provider:        provider,
		ModelID:         modelID,
		Family:          doc.Details.Family,
		ParameterSize:   doc.Details.ParameterSize,
		Quantization:    doc.Details.QuantizationLevel,
		RawCapabilities: append([]string(nil), doc.Capabilities...),
	}
	if len(doc.Capabilities) > 0 {
		dm.ToolsKnown = true
		for _, c := range doc.Capabilities {
			switch strings.ToLower(strings.TrimSpace(c)) {
			case "tools":
				dm.SupportsTools = true
			case "thinking", "reasoning":
				dm.SupportsThinking = true
			case "vision":
				dm.SupportsVision = true
			}
		}
	}
	// Deterministically select among *.context_length keys: prefer model-specific
	// (non-"general.") keys over "general.context_length", breaking ties lexicographically.
	var ctxKeys []string
	for k, v := range doc.ModelInfo {
		if strings.HasSuffix(k, ".context_length") {
			if n, ok := jsonInt(v); ok && n > 0 {
				ctxKeys = append(ctxKeys, k)
			}
		}
	}
	if len(ctxKeys) > 0 {
		sort.Slice(ctxKeys, func(i, j int) bool {
			iGen := strings.HasPrefix(ctxKeys[i], "general.")
			jGen := strings.HasPrefix(ctxKeys[j], "general.")
			if iGen != jGen {
				return !iGen
			}
			return ctxKeys[i] < ctxKeys[j]
		})
		if n, ok := jsonInt(doc.ModelInfo[ctxKeys[0]]); ok && n > 0 {
			dm.ContextWindow = n
		}
	}
	for _, line := range strings.Split(doc.Parameters, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "num_ctx" {
			if n, convErr := strconv.Atoi(fields[1]); convErr == nil && n > 0 {
				dm.ContextWindow = n
			}
		}
	}
	return dm, nil
}

func probeLlamaCpp(ctx context.Context, client *http.Client, provider, root string) ([]DiscoveredModel, error) {
	models, modelsErr := probeOpenAIModels(ctx, client, provider, root)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/props", nil)
	if err != nil {
		return models, modelsErr
	}
	resp, err := client.Do(req)
	if err != nil {
		if modelsErr == nil {
			return models, nil
		}
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		if modelsErr == nil {
			return models, nil
		}
		return nil, fmt.Errorf("llama.cpp /props HTTP %d", resp.StatusCode)
	}
	var props struct {
		ModelAlias                string `json:"model_alias"`
		ModelPath                 string `json:"model_path"`
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Modalities struct {
			Vision bool `json:"vision"`
		} `json:"modalities"`
		ChatTemplateCaps struct {
			SupportsTools *bool `json:"supports_tools"`
		} `json:"chat_template_caps"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&props); err != nil {
		return models, modelsErr
	}

	alias := strings.TrimSpace(props.ModelAlias)
	if alias == "" && props.ModelPath != "" {
		alias = path.Base(strings.ReplaceAll(props.ModelPath, `\`, "/"))
	}
	nCtx := props.DefaultGenerationSettings.NCtx

	if len(models) == 0 && alias != "" {
		models = append(models, DiscoveredModel{Provider: provider, ModelID: alias})
	}
	for i := range models {
		if nCtx > 0 {
			models[i].ContextWindow = nCtx
		}
		if props.Modalities.Vision {
			models[i].SupportsVision = true
		}
		if props.ChatTemplateCaps.SupportsTools != nil {
			models[i].ToolsKnown = true
			models[i].SupportsTools = *props.ChatTemplateCaps.SupportsTools
		}
	}
	return models, nil
}

func probeOpenAIModels(ctx context.Context, client *http.Client, provider, root string) ([]DiscoveredModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/v1/models HTTP %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"`
			ContextLen  int    `json:"context_length"`
			OwnedBy     string `json:"owned_by"`
			Meta        struct {
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]DiscoveredModel, 0, len(body.Data))
	for _, m := range body.Data {
		if m.ID == "" {
			continue
		}
		ctxLen := m.MaxModelLen
		if ctxLen <= 0 {
			ctxLen = m.ContextLen
		}
		if ctxLen <= 0 {
			ctxLen = m.Meta.NCtxTrain
		}
		out = append(out, DiscoveredModel{
			Provider:      provider,
			ModelID:       m.ID,
			ContextWindow: ctxLen,
		})
	}
	return out, nil
}

func jsonInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func probeEntryTTL(entry probeCacheEntry) time.Duration {
	if entry.err != nil {
		return probeErrorCacheTTL
	}
	return probeCacheTTL
}

func storeProbeCacheLocked(key probeCacheKey, entry probeCacheEntry, now time.Time) {
	if _, exists := probeCache[key]; !exists && len(probeCache) >= maxProbeCacheEntries {
		for k, v := range probeCache {
			if now.Sub(v.fetchedAt) >= probeEntryTTL(v) {
				delete(probeCache, k)
			}
		}
		if len(probeCache) >= maxProbeCacheEntries {
			var oldestKey probeCacheKey
			var oldestAt time.Time
			first := true
			for k, v := range probeCache {
				if first || v.fetchedAt.Before(oldestAt) {
					oldestKey = k
					oldestAt = v.fetchedAt
					first = false
				}
			}
			if !first {
				delete(probeCache, oldestKey)
			}
		}
	}
	probeCache[key] = entry
}
