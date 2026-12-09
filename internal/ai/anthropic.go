package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

const (
	anthropicVersionHeader = "2023-06-01"
	anthropicBetaCaching   = "prompt-caching-2024-07-31"
)

type anthropicProvider struct {
	baseProvider
}

func newAnthropicProvider(cfg ProviderConfig) *anthropicProvider {
	return &anthropicProvider{baseProvider{cfg: cfg}}
}

// Chat streams one anthropic /v1/messages completion.
func (p *anthropicProvider) Chat(ctx context.Context, req ChatRequest) (chan schema.AiEvent, error) {
	return p.runChat(ctx, req, chatTransport{
		Name:     "anthropic",
		Endpoint: strings.TrimSuffix(p.cfg.BaseURL, "/") + "/v1/messages",
		Headers:  p.headers(),
		BuildBody: func(msgs []schema.Message, maxTokens int) ([]byte, error) {
			return p.buildBody(req, msgs, maxTokens, req.ThinkingBudget > 0 || req.ReasoningEffort != "")
		},
		NewDecoder: func(ctx context.Context, price schema.ModelPrice, ch chan schema.AiEvent) streamDecoder {
			return &anthropicStream{price: price, ctx: ctx, ch: ch, blocks: map[int]*anthropicToolAcc{}}
		},
	})
}

func (p *anthropicProvider) headers() map[string]string {
	defaults := map[string]string{
		"anthropic-version": anthropicVersionHeader,
		"anthropic-beta":    anthropicBetaCaching,
	}
	if p.cfg.APIKey != "" {
		defaults["x-api-key"] = p.cfg.APIKey
	}
	return p.mergeHeaders(defaults)
}

type anthropicToolAcc struct {
	id   string
	name string
	json strings.Builder
}

type anthropicStream struct {
	price   schema.ModelPrice
	ctx     context.Context
	ch      chan schema.AiEvent
	blocks  map[int]*anthropicToolAcc
	order   []int
	usage   schema.Usage
	stop    schema.StopReason
	stopSet bool
	aborted bool
}

func (st *anthropicStream) HandlePayload(payload string) bool {
	if !st.handle(payload) {
		st.aborted = true
		return false
	}
	return true
}

func (st *anthropicStream) Finish() {
	if st.aborted {
		return
	}
	// Finalize any unterminated tool blocks in index order.
	for _, idx := range st.order {
		if acc := st.blocks[idx]; acc != nil {
			st.finishTool(idx)
		}
	}
	if !st.stopSet {
		emitEnd(st.ctx, st.ch, schema.StopTruncated)
		return
	}
	emitEnd(st.ctx, st.ch, st.stop)
}

type anthropicSSEEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index"`
	Message      json.RawMessage `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (st *anthropicStream) handle(payload string) bool {
	var ev anthropicSSEEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return true // ignore non-JSON payloads
	}
	switch ev.Type {
	case "error":
		status := http.StatusInternalServerError
		var msg, errType string
		if ev.Error != nil {
			errType = ev.Error.Type
			msg = ev.Error.Message
		}
		if msg == "" && len(ev.Message) > 0 {
			_ = json.Unmarshal(ev.Message, &msg)
		}
		if msg == "" {
			msg = errType
		}
		switch errType {
		case "invalid_request_error":
			status = http.StatusBadRequest
		case "authentication_error":
			status = http.StatusUnauthorized
		case "permission_error":
			status = http.StatusForbidden
		case "not_found_error":
			status = http.StatusNotFound
		case "rate_limit_error":
			status = http.StatusTooManyRequests
		case "overloaded_error":
			status = 529
		}
		emitError(st.ctx, st.ch, status, "ai: anthropic: "+msg)
		return false
	case "message_start":
		if len(ev.Message) > 0 {
			var msg struct {
				Usage *struct {
					InputTokens              int `json:"input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(ev.Message, &msg); err == nil && msg.Usage != nil {
				st.usage.Input = msg.Usage.InputTokens
				st.usage.CacheCreation = msg.Usage.CacheCreationInputTokens
				st.usage.CacheRead = msg.Usage.CacheReadInputTokens
				st.emitUsage()
			}
		}
	case "content_block_start":
		if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
			st.blocks[ev.Index] = &anthropicToolAcc{
				id:   ev.ContentBlock.ID,
				name: ev.ContentBlock.Name,
			}
			st.order = append(st.order, ev.Index)
		}
	case "content_block_delta":
		if ev.Delta == nil {
			return true
		}
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "text_delta", Text: ev.Delta.Text})
			}
		case "thinking_delta":
			if ev.Delta.Thinking != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "reasoning_delta", Text: ev.Delta.Thinking})
			}
		case "signature_delta":
			if ev.Delta.Signature != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{
					Type:         "reasoning_delta",
					ExtraContent: map[string]any{"anthropic": map[string]any{"signature": ev.Delta.Signature}},
				})
			}
		case "input_json_delta":
			if acc := st.blocks[ev.Index]; acc != nil {
				acc.json.WriteString(ev.Delta.PartialJSON)
			}
		}
	case "content_block_stop":
		if st.blocks[ev.Index] != nil {
			st.finishTool(ev.Index)
		}
	case "message_delta":
		if ev.Delta != nil {
			switch ev.Delta.StopReason {
			case "end_turn":
				st.stop, st.stopSet = schema.StopEndTurn, true
			case "tool_use":
				st.stop, st.stopSet = schema.StopToolUse, true
			case "max_tokens":
				st.stop, st.stopSet = schema.StopMaxTokens, true
			case "":
			default:
				st.stop, st.stopSet = schema.StopOther, true
			}
		}
		if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
			st.usage.Output = ev.Usage.OutputTokens
			st.emitUsage()
		}
	}
	return true
}

func (st *anthropicStream) emitUsage() {
	u := st.usage
	u.PricingUnknown = u.PricingUnknown || st.price.PricingUnknown
	u.Cost = u.ComputeCost(st.price)
	sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "usage", Usage: &u})
}

func (st *anthropicStream) finishTool(idx int) {
	acc := st.blocks[idx]
	if acc == nil {
		return
	}
	delete(st.blocks, idx)
	ev := schema.AiEvent{Type: "tool_call", CallID: acc.id, Tool: acc.name}
	rawJSON := acc.json.String()
	raw := strings.TrimSpace(rawJSON)
	if raw == "" {
		ev.Args = map[string]any{}
	} else {
		var args any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			ev.InvalidArgs = rawJSON
		} else {
			ev.Args = args
		}
	}
	sendEvent(st.ctx, st.ch, ev)
}

// buildBody converts the request into the anthropic wire JSON.
func (p *anthropicProvider) buildBody(req ChatRequest, msgs []schema.Message, maxTokens int, thinking bool) ([]byte, error) {
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     true,
	}

	// System prompt with ephemeral cache_control.
	if req.System != "" {
		body["system"] = []map[string]any{{
			"type":          "text",
			"text":          req.System,
			"cache_control": map[string]string{"type": "ephemeral"},
		}}
	}

	// Tools; the last tool definition carries cache_control.
	var tools []map[string]any
	for _, t := range sortToolDefs(req.Tools) {
		params := t.Parameters
		if params == nil {
			params = map[string]any{"type": "object"}
		}
		tools = append(tools, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": params,
		})
	}
	if len(tools) > 0 {
		tools[len(tools)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
		body["tools"] = tools
	}

	if thinking && claudeAdaptiveThinkingModel(req.Model) {
		body["thinking"] = map[string]any{"type": "adaptive"}
	} else if thinking && req.ThinkingBudget > 0 && maxTokens > 1024 {
		budget := req.ThinkingBudget
		if budget >= maxTokens {
			budget = maxTokens - 1024
		}
		if budget < 1024 {
			budget = 1024
		}
		if budget < maxTokens {
			body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
		}
	}
	if effort := claudeOutputEffort(req.Model, req.ReasoningEffort); thinking && effort != "" {
		body["output_config"] = map[string]any{"effort": effort}
	}

	// Messages.
	var wireMsgs []map[string]any
	for _, m := range msgs {
		role := "user"
		if m.Role == schema.RoleAssistant {
			role = "assistant"
		}
		var blocks, resultBlocks []map[string]any
		for _, part := range m.Parts {
			switch part.Type {
			case schema.PartText, schema.PartContext:
				if part.Text == "" {
					continue
				}
				blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
			case schema.PartReasoning:
				if sig := anthropicSig(part.ExtraContent); sig != "" && part.Text != "" {
					blocks = append(blocks, map[string]any{
						"type":      "thinking",
						"thinking":  part.Text,
						"signature": sig,
					})
				}
			case schema.PartToolCall:
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    part.CallID,
					"name":  part.Tool,
					"input": jsonArgs(part.Args, part.InvalidArgs),
				})
			case schema.PartToolResult:
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": part.CallID,
					"content":     capReplay(part.Output),
					"is_error":    part.IsError,
				}
				if role == "user" {
					resultBlocks = append(resultBlocks, block)
				} else {
					blocks = append(blocks, block)
				}
			case schema.PartAttachment:
				if strings.HasPrefix(part.Mime, "text/") {
					blocks = append(blocks, map[string]any{"type": "text", "text": "[Attached file: " + part.Path + "]\n" + part.Text})
					continue
				}
				b64, mime, err := readAttachmentBase64(part.Path, part.Mime, "image/png")
				if err != nil {
					return nil, fmt.Errorf("read attachment %q: %w", part.Path, err)
				}
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mime,
						"data":       b64,
					},
				})
			default:
				// reasoning/finish parts are never replayed
			}
		}
		blocks = append(resultBlocks, blocks...)
		if len(blocks) == 0 {
			continue
		}
		wireMsgs = append(wireMsgs, map[string]any{"role": role, "content": blocks})
	}

	// Ephemeral cache_control on the last block of the last two messages.
	for i := len(wireMsgs) - 1; i >= 0 && i >= len(wireMsgs)-2; i-- {
		blocks, _ := wireMsgs[i]["content"].([]map[string]any)
		if len(blocks) > 0 {
			blocks[len(blocks)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
		}
	}
	body["messages"] = wireMsgs

	return json.Marshal(body)
}

func anthropicSig(ec any) string {
	m, ok := ec.(map[string]any)
	if !ok {
		return ""
	}
	a, ok := m["anthropic"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := a["signature"].(string)
	return s
}
