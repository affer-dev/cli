package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

type responsesItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Status    string `json:"status"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

type responsesResult struct {
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
	Error  *responsesError   `json:"error"`
	Usage  *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
	IncompleteDetails struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

type responsesError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesStream struct {
	ctx   context.Context
	ch    chan schema.AiEvent
	price schema.ModelPrice
	// Index identifies output order, item ID identifies deltas. CallID is the
	// separate identifier used for function_call_output and tool execution.
	items    map[int]json.RawMessage
	calls    map[int]*responsesItem
	byID     map[string]int
	text     map[string]string
	terminal bool
}

func newResponsesStream(ctx context.Context, price schema.ModelPrice, ch chan schema.AiEvent) streamDecoder {
	return &responsesStream{
		ctx:   ctx,
		ch:    ch,
		price: price,
		items: map[int]json.RawMessage{},
		calls: map[int]*responsesItem{},
		byID:  map[string]int{},
		text:  map[string]string{},
	}
}

func (st *responsesStream) HandlePayload(payload string) bool {
	return st.handle(payload)
}

func (st *responsesStream) Finish() {
	if !st.terminal {
		// Never execute accumulated tool calls after a disconnected stream.
		emitEnd(st.ctx, st.ch, schema.StopTruncated)
	}
}

func (st *responsesStream) fail(code, message string) bool {
	st.terminal = true
	status := http.StatusInternalServerError
	switch code {
	case "context_length_exceeded":
		status = http.StatusRequestEntityTooLarge
	case "rate_limit_exceeded":
		status = http.StatusTooManyRequests
	case "invalid_prompt", "invalid_request_error", "session_turn_limit_exceeded":
		status = http.StatusBadRequest
	}
	if message == "" {
		message = code
	} else if code == "session_turn_limit_exceeded" && !strings.Contains(strings.ToLower(message), code) {
		message = code + ": " + message
	}
	emitError(st.ctx, st.ch, status, "ai: responses: "+message)
	return false
}

func (st *responsesStream) delta(kind string, index, part int, text string, final bool) bool {
	key := fmt.Sprintf("%s:%d:%d", kind, index, part)
	if final {
		prior := st.text[key]
		if !strings.HasPrefix(text, prior) {
			return true
		}
		text = strings.TrimPrefix(text, prior)
	}
	st.text[key] += text
	if text == "" {
		return true
	}
	return sendEvent(st.ctx, st.ch, schema.AiEvent{Type: kind, Text: text})
}

func (st *responsesStream) handle(payload string) bool {
	if strings.TrimSpace(payload) == "[DONE]" {
		return false // Responses requires an actual terminal response event.
	}
	var ev struct {
		Type         string           `json:"type"`
		OutputIndex  int              `json:"output_index"`
		ContentIndex int              `json:"content_index"`
		SummaryIndex int              `json:"summary_index"`
		ItemID       string           `json:"item_id"`
		Delta        string           `json:"delta"`
		Text         string           `json:"text"`
		Refusal      string           `json:"refusal"`
		Arguments    string           `json:"arguments"`
		Item         json.RawMessage  `json:"item"`
		Response     *responsesResult `json:"response"`
		Code         string           `json:"code"`
		Message      string           `json:"message"`
		Error        *responsesError  `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return st.fail("invalid_response", "invalid streaming event: "+err.Error())
	}
	index := ev.OutputIndex
	if known, ok := st.byID[ev.ItemID]; ok {
		index = known
	}
	switch ev.Type {
	case "response.output_text.delta", "response.refusal.delta":
		return st.delta("text_delta", index, ev.ContentIndex, ev.Delta, false)
	case "response.output_text.done":
		return st.delta("text_delta", index, ev.ContentIndex, ev.Text, true)
	case "response.refusal.done":
		return st.delta("text_delta", index, ev.ContentIndex, ev.Refusal, true)
	case "response.reasoning_summary_text.delta":
		return st.delta("reasoning_delta", index, ev.SummaryIndex, ev.Delta, false)
	case "response.reasoning_text.delta":
		return st.delta("reasoning_delta", index, ev.ContentIndex, ev.Delta, false)
	case "response.reasoning_summary_text.done":
		return st.delta("reasoning_delta", index, ev.SummaryIndex, ev.Text, true)
	case "response.reasoning_text.done":
		return st.delta("reasoning_delta", index, ev.ContentIndex, ev.Text, true)
	case "response.output_item.added", "response.output_item.done":
		var item responsesItem
		if err := json.Unmarshal(ev.Item, &item); err != nil {
			return st.fail("invalid_response", "invalid output item: "+err.Error())
		}
		if item.ID != "" {
			st.byID[item.ID] = index
		}
		st.items[index] = ev.Item
		if item.Type == "function_call" {
			st.calls[index] = &item
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		call := st.calls[index]
		if call == nil {
			return st.fail("invalid_response", "function arguments without a function call item")
		}
		if ev.Type == "response.function_call_arguments.done" {
			call.Arguments = ev.Arguments
		} else {
			call.Arguments += ev.Delta
		}
	case "error":
		if ev.Error != nil {
			return st.fail(ev.Error.Code, ev.Error.Message)
		}
		return st.fail(ev.Code, ev.Message)
	case "response.completed", "response.incomplete", "response.failed":
		if ev.Response == nil {
			return st.fail("invalid_response", "terminal event has no response")
		}
		return st.finish(ev.Type, ev.Response)
	}
	return true
}

func (st *responsesStream) finish(eventType string, result *responsesResult) bool {
	st.terminal = true
	if result.Usage != nil {
		cached := min(max(result.Usage.InputTokensDetails.CachedTokens, 0), max(result.Usage.InputTokens, 0))
		usage := schema.Usage{Input: max(result.Usage.InputTokens-cached, 0), CacheRead: cached, Output: result.Usage.OutputTokens, PricingUnknown: st.price.PricingUnknown}
		// output_tokens already includes reasoning tokens; adding the detail
		// count again would double bill them.
		usage.Cost = usage.ComputeCost(st.price)
		sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "usage", Usage: &usage})
	}
	if result.Error != nil {
		return st.fail(result.Error.Code, result.Error.Message)
	}
	if eventType == "response.failed" || result.Status == "failed" {
		return st.fail("server_error", "response failed")
	}
	complete := eventType == "response.completed" && (result.Status == "" || result.Status == "completed")
	output := result.Output
	if output == nil {
		indices := make([]int, 0, len(st.items))
		for index := range st.items {
			indices = append(indices, index)
		}
		sort.Ints(indices)
		for _, index := range indices {
			item := st.items[index]
			if call := st.calls[index]; call != nil {
				// Preserve any unknown fields from the full item while applying
				// finalized arguments when output_item.done was not delivered.
				var fields map[string]any
				if err := json.Unmarshal(item, &fields); err != nil {
					return st.fail("invalid_response", "invalid function call item: "+err.Error())
				}
				if fields == nil {
					return st.fail("invalid_response", "invalid function call item: expected JSON object")
				}
				fields["arguments"] = call.Arguments
				encoded, err := json.Marshal(fields)
				if err != nil {
					return st.fail("invalid_response", "marshal function call item: "+err.Error())
				}
				item = encoded
			}
			output = append(output, item)
		}
	}
	var replay []json.RawMessage
	var calls []schema.AiEvent
	for index, raw := range output {
		var item responsesItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return st.fail("invalid_response", "invalid final output item: "+err.Error())
		}
		switch item.Type {
		case "message":
			for part, content := range item.Content {
				text := content.Text
				if content.Type == "refusal" {
					text = content.Refusal
				}
				st.delta("text_delta", index, part, text, true)
			}
		case "reasoning":
			for part, summary := range item.Summary {
				st.delta("reasoning_delta", index, part, summary.Text, true)
			}
		case "function_call":
			// Incomplete responses may end inside a tool argument. Even valid
			// JSON at a premature EOF must not cause a tool to run.
			if !complete || item.Status == "incomplete" || item.Status == "in_progress" {
				continue
			}
			if item.CallID == "" || item.Name == "" {
				return st.fail("invalid_response", "function call is missing call_id or name")
			}
			call := schema.AiEvent{Type: "tool_call", CallID: item.CallID, Tool: item.Name}
			if err := json.Unmarshal([]byte(item.Arguments), &call.Args); err != nil {
				call.InvalidArgs = item.Arguments
			}
			calls = append(calls, call)
		}
		replay = append(replay, raw)
	}
	if len(replay) > 0 {
		sendEvent(st.ctx, st.ch, schema.AiEvent{Type: "reasoning_delta", ExtraContent: map[string]any{responsesReplayKey: responsesReplay{Output: replay}}})
	}
	for _, call := range calls {
		sendEvent(st.ctx, st.ch, call)
	}
	stop := schema.StopEndTurn
	if !complete {
		stop = schema.StopOther
		if result.IncompleteDetails.Reason == "max_output_tokens" {
			stop = schema.StopMaxTokens
		}
	} else if len(calls) > 0 {
		stop = schema.StopToolUse
	}
	emitEnd(st.ctx, st.ch, stop)
	return false
}
