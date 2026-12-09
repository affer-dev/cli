package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// responsesProvider uses stateless Responses requests. Complete output items are
// persisted through ExtraContent, including encrypted reasoning and assistant
// phase, so tool continuations work after a session reload without server state.
// https://developers.openai.com/api/docs/guides/reasoning
type responsesProvider struct{ openaiProvider }

func newResponsesProvider(cfg ProviderConfig) *responsesProvider {
	return &responsesProvider{openaiProvider{baseProvider{cfg: cfg}}}
}

func (p *responsesProvider) Chat(ctx context.Context, req ChatRequest) (chan schema.AiEvent, error) {
	return p.runChat(ctx, req, chatTransport{
		Name:     "responses",
		Endpoint: strings.TrimRight(p.cfg.BaseURL, "/") + "/responses",
		Headers:  p.headers(),
		BuildBody: func(msgs []schema.Message, maxTokens int) ([]byte, error) {
			return p.buildBody(req, msgs, maxTokens)
		},
		NewDecoder: newResponsesStream,
	})
}

const responsesReplayKey = "openai_responses"

// A single envelope preserves the original output order despite the agent's
// text/reasoning coalescing. No plaintext reasoning is reconstructed for replay.
type responsesReplay struct {
	Output []json.RawMessage `json:"output"`
}

type responsesReplayEnvelope struct {
	OpenAIResponses *responsesReplay `json:"openai_responses"`
}

func responsesOutput(parts []schema.Part) ([]json.RawMessage, bool, error) {
	for _, part := range parts {
		if part.ExtraContent == nil {
			continue
		}
		if ec, ok := part.ExtraContent.(map[string]any); ok {
			raw, exists := ec[responsesReplayKey]
			if !exists || raw == nil {
				continue
			}
			switch v := raw.(type) {
			case responsesReplay:
				if len(v.Output) > 0 {
					return v.Output, true, nil
				}
				continue
			case *responsesReplay:
				if v != nil && len(v.Output) > 0 {
					return v.Output, true, nil
				}
				continue
			}
			data, err := json.Marshal(raw)
			if err != nil {
				return nil, false, err
			}
			var replay responsesReplay
			if err := json.Unmarshal(data, &replay); err != nil {
				return nil, false, fmt.Errorf("invalid Responses history: %w", err)
			}
			if len(replay.Output) > 0 {
				return replay.Output, true, nil
			}
			continue
		}
		data, err := json.Marshal(part.ExtraContent)
		if err != nil {
			return nil, false, err
		}
		var env responsesReplayEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, false, fmt.Errorf("invalid Responses history: %w", err)
		}
		if env.OpenAIResponses != nil && len(env.OpenAIResponses.Output) > 0 {
			return env.OpenAIResponses.Output, true, nil
		}
	}
	return nil, false, nil
}

func (p *responsesProvider) buildBody(req ChatRequest, msgs []schema.Message, maxTokens int) ([]byte, error) {
	body := map[string]any{
		"model": req.Model, "stream": true, "store": false,
		"max_output_tokens": maxTokens,
		// Also supported by older Responses deployments that require include.
		"include": []string{"reasoning.encrypted_content"},
	}
	if req.System != "" {
		body["instructions"] = req.System
	}
	if req.CacheKey != "" {
		body["prompt_cache_key"] = req.CacheKey
	}
	reasoning := map[string]any{}
	if effort := openAIReasoningEffort("openai", req.Model, req.ReasoningEffort); effort != "" {
		reasoning["effort"] = effort
	}
	if p.cfg.Models[req.Model].CanReason && responsesSupportsSummary(req.Model) {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	input := make([]any, 0, len(msgs))
	for _, msg := range msgs {
		if msg.Role == schema.RoleAssistant {
			output, ok, err := responsesOutput(msg.Parts)
			if err != nil {
				return nil, err
			}
			if ok {
				for _, item := range output {
					input = append(input, item)
				}
				continue
			}
		}
		// Flush content around function calls/results to retain part ordering,
		// including attachments returned alongside tool outputs.
		var content []map[string]any
		flush := func() {
			if len(content) > 0 {
				input = append(input, map[string]any{"role": msg.Role, "content": content})
				content = nil
			}
		}
		for _, part := range msg.Parts {
			switch part.Type {
			case schema.PartText, schema.PartContext:
				content = append(content, map[string]any{"type": "input_text", "text": part.Text})
			case schema.PartToolCall:
				if msg.Role == schema.RoleAssistant {
					flush()
					input = append(input, map[string]any{"type": "function_call", "call_id": part.CallID, "name": part.Tool, "arguments": argsRaw(part.Args, part.InvalidArgs)})
				}
			case schema.PartToolResult:
				flush()
				input = append(input, map[string]any{"type": "function_call_output", "call_id": part.CallID, "output": capReplay(part.Output)})
			case schema.PartAttachment:
				attachment, err := responsesAttachment(part)
				if err != nil {
					return nil, err
				}
				content = append(content, attachment)
			}
		}
		flush()
	}
	body["input"] = input
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range sortToolDefs(req.Tools) {
			params := tool.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			// Existing affer schemas have optional parameters. Responses otherwise
			// normalizes them into strict schemas, changing tool semantics.
			tools = append(tools, map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": params, "strict": false})
		}
		body["tools"] = tools
	}
	return json.Marshal(body)
}

// Summaries are a separate, optional capability from reasoning itself. Keep
// their opt-in conservative: legacy o1/o3-mini and unknown deployments must
// still work with effort and opaque reasoning continuation, without receiving
// an unsupported summary parameter. Snapshot IDs inherit their base contract.
// https://developers.openai.com/api/docs/guides/reasoning#reasoning-summaries
func responsesSupportsSummary(model string) bool {
	switch strings.TrimPrefix(effortModelID(model), "openai/") {
	case "o3", "o3-pro", "o4-mini",
		"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-pro", "gpt-5-codex",
		"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-mini", "gpt-5.1-codex-max",
		"gpt-5.2", "gpt-5.2-pro", "gpt-5.2-codex", "gpt-5.3-codex",
		"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.4-pro", "gpt-5.5", "gpt-5.5-pro",
		"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
		"gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-astra", "gpt-6.2-sol":
		return true
	default:
		return false
	}
}

func responsesAttachment(part schema.Part) (map[string]any, error) {
	if strings.HasPrefix(part.Mime, "text/") {
		return map[string]any{"type": "input_text", "text": "[Attached file: " + part.Path + "]\n" + part.Text}, nil
	}
	b64, mime, err := readAttachmentBase64(part.Path, part.Mime, "")
	if err != nil {
		return nil, fmt.Errorf("attachment %q: %w", part.Path, err)
	}
	encoded := "data:" + mime + ";base64," + b64
	if strings.HasPrefix(mime, "image/") {
		return map[string]any{"type": "input_image", "image_url": encoded}, nil
	}
	return map[string]any{"type": "input_file", "filename": filepath.Base(part.Path), "file_data": encoded}, nil
}
