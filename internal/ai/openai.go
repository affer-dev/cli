package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

type openaiProvider struct {
	baseProvider
}

func newOpenAIProvider(cfg ProviderConfig) *openaiProvider {
	return &openaiProvider{baseProvider{cfg: cfg}}
}

// Chat streams one openai-compatible /chat/completions completion.
func (p *openaiProvider) Chat(ctx context.Context, req ChatRequest) (chan schema.AiEvent, error) {
	return p.runChat(ctx, req, chatTransport{
		Name:     "openai",
		Endpoint: strings.TrimSuffix(p.cfg.BaseURL, "/") + "/chat/completions",
		Headers:  p.headers(),
		BuildBody: func(msgs []schema.Message, maxTokens int) ([]byte, error) {
			return p.buildBody(req, msgs, maxTokens)
		},
		NewDecoder: func(ctx context.Context, price schema.ModelPrice, ch chan schema.AiEvent) streamDecoder {
			return &openaiStream{
				price:   price,
				ctx:     ctx,
				ch:      ch,
				byID:    map[string]*openaiToolAcc{},
				byIndex: map[int]*openaiToolAcc{},
			}
		},
	})
}

func (p *openaiProvider) headers() map[string]string {
	var defaults map[string]string
	if p.cfg.APIKey != "" {
		defaults = map[string]string{"Authorization": "Bearer " + p.cfg.APIKey}
	}
	return p.mergeHeaders(defaults)
}

// openaiToolAcc accumulates one streamed tool_call. Chunks are stitched
// keyed by id AND index because gateways reuse index 0 for parallel calls.
type openaiToolAcc struct {
	id       string
	name     string
	args     strings.Builder
	depth    int
	inString bool
	escaped  bool
	sawOpen  bool
}

func (a *openaiToolAcc) writeArgs(chunk string) {
	a.args.WriteString(chunk)
	for i := 0; i < len(chunk); i++ {
		b := chunk[i]
		if a.inString {
			if a.escaped {
				a.escaped = false
				continue
			}
			if b == '\\' {
				a.escaped = true
			} else if b == '"' {
				a.inString = false
			}
			continue
		}
		switch b {
		case '"':
			a.inString = true
		case '{':
			a.sawOpen = true
			a.depth++
		case '}':
			if a.depth > 0 {
				a.depth--
			}
		}
	}
}

func (a *openaiToolAcc) looksComplete() bool {
	return a.sawOpen && a.depth == 0 && !a.inString && a.args.Len() > 0
}

type openaiStream struct {
	price   schema.ModelPrice
	ctx     context.Context
	ch      chan schema.AiEvent
	byID    map[string]*openaiToolAcc
	byIndex map[int]*openaiToolAcc
	order   []*openaiToolAcc
	usage   schema.Usage
	stop    schema.StopReason
	stopSet bool
	aborted bool
}

func (st *openaiStream) HandlePayload(payload string) bool {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return true
	}
	if payload == "[DONE]" {
		return false
	}
	if !st.handle(payload) {
		st.aborted = true
		return false
	}
	return true
}

func (st *openaiStream) Finish() {
	if st.aborted {
		return
	}
	for _, acc := range st.order {
		rawArgs := acc.args.String()
		raw := strings.TrimSpace(rawArgs)
		if raw == "" {
			sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "tool_call", CallID: acc.id, Tool: acc.name, Args: map[string]any{}})
			continue
		}
		if objs := splitConcatenatedJSONObjects(raw); len(objs) > 1 {
			for idx, obj := range objs {
				cid := acc.id
				if idx > 0 {
					cid = fmt.Sprintf("%s_%d", acc.id, idx+1)
				}
				sendEvent(st.ctx, st.ch, schema.AiEvent{
					Type:   "tool_call",
					CallID: cid,
					Tool:   acc.name,
					Args:   obj,
				})
			}
			continue
		}
		ev := schema.AiEvent{Type: "tool_call", CallID: acc.id, Tool: acc.name}
		var args any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			ev.InvalidArgs = rawArgs
		} else {
			ev.Args = args
		}
		sendEvent(st.ctx, st.ch, ev)
	}
	if !st.stopSet {
		emitEnd(st.ctx, st.ch, schema.StopTruncated)
		return
	}
	emitEnd(st.ctx, st.ch, st.stop)
}

func (st *openaiStream) handle(payload string) bool {
	var chunk struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			Delta struct {
				Content    string          `json:"content"`
				Reasoning  json.RawMessage `json:"reasoning_content"`
				Reasoning2 json.RawMessage `json:"reasoning"`
				ToolCalls  []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens         int `json:"prompt_tokens"`
			CompletionTokens     int `json:"completion_tokens"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
			PromptTokensDetails  *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		return true
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		emitError(st.ctx, st.ch, http.StatusInternalServerError, "ai: openai: "+chunk.Error.Message)
		return false
	}

	if chunk.Usage != nil {
		promptTok := max(chunk.Usage.PromptTokens, 0)
		var cached int
		if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
			cached = chunk.Usage.PromptTokensDetails.CachedTokens
		} else if chunk.Usage.PromptCacheHitTokens > 0 {
			cached = chunk.Usage.PromptCacheHitTokens
		}
		cached = min(max(cached, 0), promptTok)
		in := max(promptTok-cached, 0)
		st.usage.Input = in
		st.usage.CacheRead = cached
		st.usage.Output = chunk.Usage.CompletionTokens
		st.usage.PricingUnknown = st.price.PricingUnknown
		u := st.usage
		u.Cost = u.ComputeCost(st.price)
		sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "usage", Usage: &u})
	}

	for _, c := range chunk.Choices {
		d := c.Delta
		if len(d.Content) > 0 {
			// NEVER surface reasoning text here: only delta.content flows to
			// text_delta; reasoning fields are handled separately below.
			sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "text_delta", Text: d.Content})
		}
		if t := reasoningText(d.Reasoning); t != "" {
			sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "reasoning_delta", Text: t})
		} else if t := reasoningText(d.Reasoning2); t != "" {
			sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "reasoning_delta", Text: t})
		}
		for _, tc := range d.ToolCalls {
			var acc *openaiToolAcc
			reusedCompleted := false
			if tc.ID != "" {
				if a, ok := st.byID[tc.ID]; ok {
					acc = a
				} else {
					acc = &openaiToolAcc{id: tc.ID}
					st.byID[tc.ID] = acc
					st.order = append(st.order, acc)
					if _, occupied := st.byIndex[tc.Index]; !occupied {
						st.byIndex[tc.Index] = acc
					}
				}
			} else if a, ok := st.byIndex[tc.Index]; ok {
				acc = a
			} else {
				acc = &openaiToolAcc{}
				st.byIndex[tc.Index] = acc
				st.order = append(st.order, acc)
			}
			// Guard against gateways reusing the same index/id for a subsequent
			// parallel call once the prior JSON object is already complete.
			inTrim := strings.TrimSpace(tc.Function.Arguments)
			newName := tc.Function.Name != "" && !sameOrExtendsName(acc.name, tc.Function.Name)
			if (strings.HasPrefix(inTrim, "{") || newName) && acc.looksComplete() && isCompleteJSONObject(acc.args.String()) {
				reusedCompleted = true
			}
			if reusedCompleted {
				newID := tc.ID
				if newID == "" || newID == acc.id || st.byID[newID] != nil {
					base := acc.id
					if base == "" {
						base = fmt.Sprintf("call_idx_%d", tc.Index)
					}
					newID = fmt.Sprintf("%s_%d", base, len(st.order)+1)
				}
				acc = &openaiToolAcc{id: newID}
				st.byID[newID] = acc
				st.byIndex[tc.Index] = acc
				st.order = append(st.order, acc)
			}
			if tc.Function.Name != "" {
				acc.name = mergeToolName(acc.name, tc.Function.Name)
			}
			acc.writeArgs(tc.Function.Arguments)
		}
		if c.FinishReason != nil && *c.FinishReason != "" {
			st.stop = mapOpenAIFinish(*c.FinishReason)
			st.stopSet = true
		}
	}
	return true
}

// mergeToolName takes the longer string when one is a prefix of the other,
// otherwise concatenates.
func mergeToolName(cur, next string) string {
	if cur == "" {
		return next
	}
	if next == "" || cur == next {
		return cur
	}
	if strings.HasPrefix(next, cur) {
		return next
	}
	if strings.HasPrefix(cur, next) {
		return cur
	}
	return cur + next
}

func sameOrExtendsName(cur, next string) bool {
	if cur == "" || next == "" || cur == next {
		return true
	}
	return strings.HasPrefix(next, cur) || strings.HasPrefix(cur, next)
}

func isCompleteJSONObject(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return false
	}
	return json.Valid([]byte(trimmed))
}

func splitConcatenatedJSONObjects(raw string) []any {
	dec := json.NewDecoder(strings.NewReader(raw))
	var out []any
	for dec.More() {
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil {
			return nil
		}
		if obj == nil {
			obj = map[string]any{}
		}
		out = append(out, obj)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

func reasoningText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func mapOpenAIFinish(reason string) schema.StopReason {
	switch reason {
	case "stop":
		return schema.StopEndTurn
	case "tool_calls", "function_call":
		return schema.StopToolUse
	case "length":
		return schema.StopMaxTokens
	default:
		return schema.StopOther
	}
}

// buildBody converts the request into the openai wire JSON.
func (p *openaiProvider) buildBody(req ChatRequest, msgs []schema.Message, maxTokens int) ([]byte, error) {
	id := strings.ToLower(req.Model)
	useMaxCompletion := strings.HasPrefix(id, "o1") || strings.HasPrefix(id, "o3") ||
		strings.HasPrefix(id, "o4") || strings.HasPrefix(id, "gpt-5")
	tokKey := "max_tokens"
	if useMaxCompletion {
		tokKey = "max_completion_tokens"
	}

	body := map[string]any{
		"model":          req.Model,
		tokKey:           maxTokens,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if p.cfg.Name == "openai" && req.CacheKey != "" {
		body["prompt_cache_key"] = req.CacheKey
	}
	if p.cfg.Name == "openrouter" && strings.HasPrefix(strings.ToLower(req.Model), "anthropic/claude") {
		// OpenRouter forwards this automatic cache breakpoint to Anthropic.
		body["cache_control"] = map[string]any{"type": "ephemeral"}
	}
	if effort := openAIReasoningEffort(p.cfg.Name, req.Model, req.ReasoningEffort); effort != "" {
		if p.cfg.Name == "openrouter" {
			body["reasoning"] = map[string]any{"effort": effort}
		} else {
			body["reasoning_effort"] = effort
		}
	}

	var wireMsgs []map[string]any
	if req.System != "" {
		wireMsgs = append(wireMsgs, map[string]any{"role": "system", "content": req.System})
	}

	for _, m := range msgs {
		switch m.Role {
		case schema.RoleAssistant:
			msg := map[string]any{"role": "assistant"}
			var text strings.Builder
			var toolCalls []map[string]any
			for _, part := range m.Parts {
				switch part.Type {
				case schema.PartText, schema.PartContext:
					text.WriteString(part.Text)
				case schema.PartToolCall:
					toolCalls = append(toolCalls, map[string]any{
						"id":   part.CallID,
						"type": "function",
						"function": map[string]any{
							"name":      part.Tool,
							"arguments": argsRaw(part.Args, part.InvalidArgs),
						},
					})
				default:
					// reasoning and finish parts are never replayed
				}
			}
			msg["content"] = text.String()
			if len(toolCalls) > 0 {
				msg["tool_calls"] = toolCalls
			}
			wireMsgs = append(wireMsgs, msg)
		case schema.RoleUser:
			var textParts []map[string]any
			var plain strings.Builder
			hasImage := false
			hasToolResult := false
			for _, part := range m.Parts {
				switch part.Type {
				case schema.PartText, schema.PartContext:
					plain.WriteString(part.Text)
					textParts = append(textParts, map[string]any{"type": "text", "text": part.Text})
				case schema.PartToolResult:
					hasToolResult = true
					wireMsgs = append(wireMsgs, map[string]any{
						"role":         "tool",
						"tool_call_id": part.CallID,
						"content":      capReplay(part.Output),
					})
				case schema.PartAttachment:
					if strings.HasPrefix(part.Mime, "text/") {
						hasImage = true
						textParts = append(textParts, map[string]any{"type": "text", "text": "[Attached file: " + part.Path + "]\n" + part.Text})
						continue
					}
					b64, mime, err := readAttachmentBase64(part.Path, part.Mime, "image/png")
					if err != nil {
						return nil, err
					}
					hasImage = true
					textParts = append(textParts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": "data:" + mime + ";base64," + b64},
					})
				}
			}
			if hasImage {
				wireMsgs = append(wireMsgs, map[string]any{"role": "user", "content": textParts})
			} else if plain.Len() > 0 || !hasToolResult {
				wireMsgs = append(wireMsgs, map[string]any{"role": "user", "content": plain.String()})
			}
		}
	}
	body["messages"] = wireMsgs

	if len(req.Tools) > 0 {
		var tools []map[string]any
		for _, t := range sortToolDefs(req.Tools) {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object"}
			}
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		body["tools"] = tools
	}

	return json.Marshal(body)
}
