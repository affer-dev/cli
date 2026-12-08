package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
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
	json string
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

func strFromAny(v any) string {
	s, _ := v.(string)
	return s
}

func (st *anthropicStream) handle(payload string) bool {
	var ev map[string]any
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return true // ignore non-JSON payloads
	}
	switch ev["type"] {
	case "error":
		msg := strFromAny(ev["message"])
		if m, ok := ev["error"].(map[string]any); ok {
			msg = strFromAny(m["message"])
		}
		emitError(st.ctx, st.ch, http.StatusInternalServerError, "ai: anthropic: "+msg)
		return false
	case "message_start":
		if m, ok := ev["message"].(map[string]any); ok {
			if u, ok := m["usage"].(map[string]any); ok {
				st.usage.Input = intFromAny(u["input_tokens"])
				st.usage.CacheCreation = intFromAny(u["cache_creation_input_tokens"])
				st.usage.CacheRead = intFromAny(u["cache_read_input_tokens"])
				st.emitUsage()
			}
		}
	case "content_block_start":
		idx := intFromAny(ev["index"])
		if cb, ok := ev["content_block"].(map[string]any); ok && cb["type"] == "tool_use" {
			st.blocks[idx] = &anthropicToolAcc{
				id:   strFromAny(cb["id"]),
				name: strFromAny(cb["name"]),
			}
			st.order = append(st.order, idx)
		}
	case "content_block_delta":
		idx := intFromAny(ev["index"])
		d, _ := ev["delta"].(map[string]any)
		if d == nil {
			return true
		}
		switch d["type"] {
		case "text_delta":
			if txt := strFromAny(d["text"]); txt != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "text_delta", Text: txt})
			}
		case "thinking_delta":
			if txt := strFromAny(d["thinking"]); txt != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "reasoning_delta", Text: txt})
			}
		case "signature_delta":
			if sig := strFromAny(d["signature"]); sig != "" {
				sendEvent(st.ctx, st.ch, schema.AiEvent{
					Type:         "reasoning_delta",
					ExtraContent: map[string]any{"anthropic": map[string]any{"signature": sig}},
				})
			}
		case "input_json_delta":
			if acc := st.blocks[idx]; acc != nil {
				acc.json += strFromAny(d["partial_json"])
			}
		}
	case "content_block_stop":
		idx := intFromAny(ev["index"])
		if st.blocks[idx] != nil {
			st.finishTool(idx)
		}
	case "message_delta":
		if d, ok := ev["delta"].(map[string]any); ok {
			switch strFromAny(d["stop_reason"]) {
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
		if u, ok := ev["usage"].(map[string]any); ok {
			if out := intFromAny(u["output_tokens"]); out > 0 {
				st.usage.Output = out
				st.emitUsage()
			}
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
	raw := strings.TrimSpace(acc.json)
	if raw == "" {
		ev.Args = map[string]any{}
	} else {
		var args any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			ev.InvalidArgs = acc.json
		} else {
			ev.Args = args
		}
	}
	sendEvent(st.ctx, st.ch, ev)
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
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
	for _, t := range req.Tools {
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
				data, err := os.ReadFile(part.Path)
				if err != nil {
					return nil, fmt.Errorf("read attachment %q: %w", part.Path, err)
				}
				mime := part.Mime
				if mime == "" {
					mime = "image/png"
				}
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mime,
						"data":       base64.StdEncoding.EncodeToString(data),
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
