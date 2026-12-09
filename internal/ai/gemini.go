package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
	"github.com/google/uuid"
)

type geminiProvider struct {
	baseProvider
}

func newGeminiProvider(cfg ProviderConfig) *geminiProvider {
	return &geminiProvider{baseProvider{cfg: cfg}}
}

// Chat streams one gemini :streamGenerateContent completion.
func (p *geminiProvider) Chat(ctx context.Context, req ChatRequest) (chan schema.AiEvent, error) {
	useThinking := req.ThinkingBudget > 0 || req.ReasoningEffort != ""
	return p.runChat(ctx, req, chatTransport{
		Name:     "gemini",
		Endpoint: strings.TrimSuffix(p.cfg.BaseURL, "/") + "/models/" + url.PathEscape(strings.TrimPrefix(req.Model, "models/")) + ":streamGenerateContent?alt=sse",
		Headers:  p.headers(),
		BuildBody: func(msgs []schema.Message, maxTokens int) ([]byte, error) {
			return p.buildBody(req, msgs, maxTokens, useThinking)
		},
		OnHTTPError: func(status int, text string) bool {
			// Legacy budget-only callers retain the compatibility retry. An
			// explicit effort must never be silently discarded on an API error.
			if (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) &&
				useThinking && req.ReasoningEffort == "" &&
				strings.Contains(strings.ToLower(text), "thinking") {
				if req.OnStatus != nil {
					req.OnStatus("Gemini rejected the thinking budget; retrying with provider defaults")
				}
				useThinking = false
				return true
			}
			return false
		},
		NewDecoder: func(ctx context.Context, price schema.ModelPrice, ch chan schema.AiEvent) streamDecoder {
			return &geminiStream{ctx: ctx, ch: ch, price: price}
		},
	})
}

func (p *geminiProvider) headers() map[string]string {
	var defaults map[string]string
	if p.cfg.APIKey != "" {
		defaults = map[string]string{"x-goog-api-key": p.cfg.APIKey}
	}
	return p.mergeHeaders(defaults)
}

func (p *geminiProvider) stream(ctx context.Context, body io.ReadCloser, price schema.ModelPrice, onStatus func(string), ch chan schema.AiEvent) {
	runSSEStream(ctx, body, "gemini", onStatus, ch, &geminiStream{ctx: ctx, ch: ch, price: price})
}

type geminiStream struct {
	ctx     context.Context
	ch      chan schema.AiEvent
	price   schema.ModelPrice
	usage   schema.Usage
	stop    schema.StopReason
	stopSet bool
	aborted bool
	calls   []schema.AiEvent
}

type geminiSSEFunctionCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args any    `json:"args"`
}

type geminiSSEPart struct {
	Text             string                 `json:"text"`
	Thought          bool                   `json:"thought"`
	ThoughtSignature string                 `json:"thoughtSignature"`
	FunctionCall     *geminiSSEFunctionCall `json:"functionCall"`
}

func (st *geminiStream) HandlePayload(payload string) bool {
	var ev struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
		PromptFeedback *struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Candidates []struct {
			Content struct {
				Parts []geminiSSEPart `json:"parts"`
			} `json:"content"`
			FinishReason *string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata *struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
			ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return true
	}
	if ev.Error != nil && (ev.Error.Message != "" || ev.Error.Code != 0) {
		status := ev.Error.Code
		if status == 0 {
			status = http.StatusInternalServerError
		}
		msg := ev.Error.Message
		if msg == "" {
			msg = ev.Error.Status
		}
		emitError(st.ctx, st.ch, status, "ai: gemini: "+msg)
		st.aborted = true
		return false
	}
	if ev.PromptFeedback != nil && ev.PromptFeedback.BlockReason != "" && len(ev.Candidates) == 0 {
		emitError(st.ctx, st.ch, http.StatusBadRequest, "ai: gemini: prompt blocked: "+ev.PromptFeedback.BlockReason)
		st.aborted = true
		return false
	}
	if ev.UsageMetadata != nil {
		u := ev.UsageMetadata
		prompt := max(u.PromptTokenCount, 0)
		cached := min(max(u.CachedContentTokenCount, 0), prompt)
		cand := max(u.CandidatesTokenCount, 0)
		thoughts := max(u.ThoughtsTokenCount, 0)
		st.usage.Input = prompt - cached
		st.usage.CacheRead = cached
		if cand > 0 || thoughts > 0 {
			st.usage.Output = cand + thoughts
		}
		st.usage.Cost = st.usage.ComputeCost(st.price)
		st.usage.PricingUnknown = st.price.PricingUnknown
		currentUsage := st.usage
		sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "usage", Usage: &currentUsage})
	}
	for _, c := range ev.Candidates {
		if c.FinishReason != nil && *c.FinishReason != "" {
			switch *c.FinishReason {
			case "CONTINUATION":
				emitError(st.ctx, st.ch, http.StatusNotImplemented, "ai: gemini: response requires unsupported long-decode continuation; increase the thinking efficiency or use a shorter request")
				st.aborted = true
				return false
			case "STOP":
				st.stop, st.stopSet = schema.StopEndTurn, true
			case "MAX_TOKENS":
				st.stop, st.stopSet = schema.StopMaxTokens, true
			default:
				st.stop, st.stopSet = schema.StopOther, true
			}
		}
		for _, part := range c.Content.Parts {
			sig := part.ThoughtSignature
			if fc := part.FunctionCall; fc != nil {
				args := fc.Args
				if args == nil {
					args = map[string]any{}
				}
				callID := fc.ID
				if callID == "" {
					callID = geminiCallID()
				}
				tEv := schema.AiEvent{
					Type:   "tool_call",
					CallID: callID,
					Tool:   fc.Name,
					Args:   args,
				}
				if sig != "" {
					tEv.ExtraContent = map[string]any{
						"google": map[string]any{"thought_signature": sig},
					}
				}
				// A later MAX_TOKENS or CONTINUATION can invalidate the
				// call. Release calls only after a complete response.
				st.calls = append(st.calls, tEv)
				continue
			}
			if part.Text == "" && sig == "" {
				continue
			}
			typ := "text_delta"
			if part.Thought {
				typ = "reasoning_delta"
			}
			dEv := schema.AiEvent{Type: typ, Text: part.Text}
			if sig != "" {
				dEv.ExtraContent = map[string]any{
					"google": map[string]any{"thought_signature": sig},
				}
			}
			sendEvent(st.ctx, st.ch, dEv)
		}
	}
	return true
}

func (st *geminiStream) Finish() {
	if st.aborted {
		return
	}
	if !st.stopSet {
		emitEnd(st.ctx, st.ch, schema.StopTruncated)
		return
	}
	if st.stop == schema.StopEndTurn {
		for _, call := range st.calls {
			sendEvent(st.ctx, st.ch, call)
		}
	}
	emitEnd(st.ctx, st.ch, st.stop)
}

// geminiCallID produces a collision-free call id from a fresh uuid.
func geminiCallID() string {
	u := uuid.New()
	return "call_g_" + hexN(u, 12)
}

func hexN(u uuid.UUID, n int) string {
	var buf [32]byte
	const hexdigits = "0123456789abcdef"
	for i, b := range u {
		buf[i*2] = hexdigits[b>>4]
		buf[i*2+1] = hexdigits[b&0x0f]
	}
	return string(buf[:n])
}

// googleSig extracts a preserved gemini thought signature from ExtraContent.
func googleSig(ec any) string {
	m, ok := ec.(map[string]any)
	if !ok {
		return ""
	}
	g, ok := m["google"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := g["thought_signature"].(string)
	return s
}

// buildBody converts the request into the gemini wire JSON.
func (p *geminiProvider) buildBody(req ChatRequest, msgs []schema.Message, maxTokens int, thinking bool) ([]byte, error) {
	body := map[string]any{}

	if req.System != "" {
		body["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": req.System}},
		}
	}

	gc := map[string]any{"maxOutputTokens": maxTokens}
	model := geminiThinkingModel(req.Model)
	if thinking && !strings.HasPrefix(model, "gemini-2.0-") && !strings.HasPrefix(model, "gemini-1.") {
		tc := map[string]any{"includeThoughts": true}
		if !geminiUsesThinkingBudget(model) && req.ReasoningEffort != "" {
			// generateContent uses enum names; Interactions uses lowercase.
			tc["thinkingLevel"] = strings.ToUpper(geminiThinkingLevel(model, req.ReasoningEffort))
		} else if geminiUsesThinkingBudget(model) && req.ThinkingBudget > 0 {
			tc["thinkingBudget"] = req.ThinkingBudget
		} else if req.ThinkingBudget > 0 && req.ReasoningEffort == "" && !strings.HasPrefix(model, "gemini-") {
			// Preserve budget-only custom endpoints without guessing a future
			// Gemini model's budget support.
			tc["thinkingBudget"] = req.ThinkingBudget
		}
		gc["thinkingConfig"] = tc
	}
	body["generationConfig"] = gc

	callNames := make(map[string]string)
	for _, m := range msgs {
		for _, part := range m.Parts {
			if part.Type == schema.PartToolCall && part.CallID != "" && part.Tool != "" {
				callNames[part.CallID] = part.Tool
			}
		}
	}

	var contents []map[string]any
	for _, m := range msgs {
		role := "user"
		if m.Role == schema.RoleAssistant {
			role = "model"
		}
		var parts []map[string]any
		for _, part := range m.Parts {
			switch part.Type {
			case schema.PartText, schema.PartContext:
				if part.Text == "" && googleSig(part.ExtraContent) == "" {
					continue
				}
				pm := map[string]any{"text": part.Text}
				if sig := googleSig(part.ExtraContent); sig != "" {
					pm["thoughtSignature"] = sig
				}
				parts = append(parts, pm)
			case schema.PartReasoning:
				// reasoning text is only replayed when it carries a
				// thoughtSignature (otherwise gemini rejects it)
				if sig := googleSig(part.ExtraContent); sig != "" {
					parts = append(parts, map[string]any{
						"text":             part.Text,
						"thought":          true,
						"thoughtSignature": sig,
					})
				}
			case schema.PartToolCall:
				fc := map[string]any{"name": part.Tool, "args": jsonArgs(part.Args, part.InvalidArgs)}
				pm := map[string]any{"functionCall": fc}
				if sig := googleSig(part.ExtraContent); sig != "" {
					pm["thoughtSignature"] = sig
				}
				parts = append(parts, pm)
			case schema.PartToolResult:
				toolName := part.Tool
				if toolName == "" {
					toolName = callNames[part.CallID]
				}
				parts = append(parts, map[string]any{
					"functionResponse": map[string]any{
						"name": toolName,
						"response": map[string]any{
							"result": capReplay(part.Output),
						},
					},
				})
			case schema.PartAttachment:
				if strings.HasPrefix(part.Mime, "text/") {
					parts = append(parts, map[string]any{"text": "[Attached file: " + part.Path + "]\n" + part.Text})
					continue
				}
				b64, mime, err := readAttachmentBase64(part.Path, part.Mime, "image/png")
				if err != nil {
					return nil, fmt.Errorf("read attachment %q: %w", part.Path, err)
				}
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mime,
						"data":     b64,
					},
				})
			default:
			}
		}
		if len(parts) == 0 {
			continue
		}
		if len(contents) > 0 && contents[len(contents)-1]["role"] == role {
			prev := contents[len(contents)-1]["parts"].([]map[string]any)
			contents[len(contents)-1]["parts"] = append(prev, parts...)
		} else {
			contents = append(contents, map[string]any{"role": role, "parts": parts})
		}
	}
	body["contents"] = contents

	if len(req.Tools) > 0 {
		var decls []map[string]any
		for _, t := range sortToolDefs(req.Tools) {
			params := stripGeminiSchemaKeys(t.Parameters)
			if params == nil {
				params = map[string]any{"type": "object"}
			}
			decls = append(decls, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			})
		}
		body["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	return json.Marshal(body)
}

// stripGeminiSchemaKeys removes $schema and additionalProperties recursively.
func stripGeminiSchemaKeys(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k == "$schema" || k == "additionalProperties" {
			continue
		}
		switch tv := v.(type) {
		case map[string]any:
			out[k] = stripGeminiSchemaKeys(tv)
		case []any:
			out[k] = stripGeminiSchemaSlice(tv)
		default:
			out[k] = v
		}
	}
	return out
}

func stripGeminiSchemaSlice(s []any) []any {
	out := make([]any, 0, len(s))
	for _, v := range s {
		switch tv := v.(type) {
		case map[string]any:
			out = append(out, stripGeminiSchemaKeys(tv))
		case []any:
			out = append(out, stripGeminiSchemaSlice(tv))
		default:
			out = append(out, v)
		}
	}
	return out
}
