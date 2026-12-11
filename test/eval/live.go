package eval

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/affer-dev/affer/internal/ai"
	"github.com/affer-dev/affer/internal/config"
	"github.com/affer-dev/affer/internal/modelselect"
	"github.com/affer-dev/affer/internal/runtime"
	"github.com/affer-dev/affer/internal/schema"
)

// recordingProvider wraps any ai.Provider, transparently forwarding Chat calls
// while recording every ChatRequest in a thread-safe slice for eval telemetry
// and trace export.
type recordingProvider struct {
	inner     ai.Provider
	mu        sync.Mutex
	requests  []ai.ChatRequest
	closeOnce sync.Once
	closeErr  error
}

func newRecordingProvider(inner ai.Provider) *recordingProvider {
	return &recordingProvider{inner: inner}
}

func (p *recordingProvider) Name() string {
	if named, ok := p.inner.(interface{ Name() string }); ok {
		return named.Name()
	}
	return "recording"
}

func (p *recordingProvider) Close() error {
	p.closeOnce.Do(func() {
		if p.inner != nil {
			p.closeErr = p.inner.Close()
		}
	})
	return p.closeErr
}

func (p *recordingProvider) RecordedRequests() []ai.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ai.ChatRequest(nil), p.requests...)
}

func (p *recordingProvider) Chat(ctx context.Context, req ai.ChatRequest) (chan schema.AiEvent, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	if p.inner == nil {
		return nil, fmt.Errorf("recording provider has nil inner provider")
	}
	in, err := p.inner.Chat(ctx, req)
	if err != nil {
		return nil, err
	}

	out := make(chan schema.AiEvent, 32)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

// ResolveLiveModel resolves an explicit or configured default model using
// afference's standard config and model-selection pipeline.
func ResolveLiveModel(explicit string) (string, error) {
	cfg, err := config.Load(config.Options{})
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	dataDir := runtime.EffectiveDataDir("", cfg)
	model := modelselect.ResolveInitial(modelselect.ResolveOptions{
		ExplicitModel: strings.TrimSpace(explicit),
		Cfg:           cfg,
		DataDir:       dataDir,
	})
	if strings.TrimSpace(model) == "" {
		return "", fmt.Errorf("no live eval model configured: set AFFER_EVAL_MODEL or configure a default model")
	}
	return model, nil
}

// ResolveLiveProvider resolves a real ai.Provider via afference's standard
// config/auth/runtime pipeline and wraps it in a recordingProvider so the eval
// harness captures full request/round telemetry and traces.
func ResolveLiveProvider(model string, ctxWin int) (ai.Provider, schema.ModelPrice, error) {
	cfg, err := config.Load(config.Options{})
	if err != nil {
		return nil, schema.ModelPrice{}, fmt.Errorf("load config: %w", err)
	}
	dataDir := runtime.EffectiveDataDir("", cfg)
	resolvedModel := modelselect.ResolveInitial(modelselect.ResolveOptions{
		ExplicitModel: strings.TrimSpace(model),
		Cfg:           cfg,
		DataDir:       dataDir,
	})
	if strings.TrimSpace(resolvedModel) == "" {
		return nil, schema.ModelPrice{}, fmt.Errorf("no live eval model configured: set AFFER_EVAL_MODEL or configure a default model")
	}
	prov, price, err := runtime.ResolveProvider(cfg, dataDir, resolvedModel, nil)
	if err != nil {
		return nil, schema.ModelPrice{}, err
	}
	if ctxWin > 0 && price.ContextWindow <= 0 {
		price.ContextWindow = ctxWin
	}
	return newRecordingProvider(prov), price, nil
}

// LiveTasks returns only the tasks marked LiveCompatible for live-model runs.
func LiveTasks(tasks []TaskSpec) []TaskSpec {
	out := make([]TaskSpec, 0, len(tasks))
	for _, t := range tasks {
		if t.LiveCompatible {
			out = append(out, t)
		}
	}
	return out
}
