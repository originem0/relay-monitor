package checker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"relay-monitor/internal/provider"
)

const (
	demoOrder          = "DEMO-214"
	lookupTool         = "lookup_pickup_code"
	pickupInstructions = "Look up the requested order's pickup code. After receiving the tool result, reply with only its pickup_code, copied exactly."
	maxReplayBytes     = 64 << 10
	maxReplayItems     = 32
)

type ProbeTurnTiming struct {
	FirstOutput time.Duration // First text or tool data, excluding headers and SSE keepalives.
	Elapsed     time.Duration
	Deltas      int // Nonempty text or function-argument delta events.
}

type ToolRoundTripResult struct {
	Passed *bool // nil when the round trip could not be observed
	Reason string
	Turns  []ProbeTurnTiming
}

func pickupHistory(turns int) []any {
	message := func(role, text string) any { return map[string]string{"role": role, "content": text} }
	question := "Please look up the pickup code for order " + demoOrder + "."
	var history []any
	if turns >= 2 {
		history = append(history, message("user", "My pickup order is "+demoOrder+"."), message("assistant", "I have the order number."))
		question = "Please look up the pickup code for the order I gave you."
	}
	if turns >= 3 {
		history = append(history, message("user", "I will collect it at the counter."), message("assistant", "You can use the pickup code there."))
	}
	return append(history, message("user", question))
}

func pickupTools(count int) []any {
	definitions := []struct{ name, argument, description string }{
		{"get_counter_hours", "location", "Get the opening hours at a pickup counter."},
		{"get_locker_size", "location", "Get the locker dimensions at a pickup location."},
		{"get_counter_address", "location", "Get the street address of a pickup counter."},
		{lookupTool, "order_id", "Look up the pickup code for the specified order."},
	}
	var tools []any
	for _, d := range definitions[len(definitions)-count:] {
		tools = append(tools, map[string]any{
			"type": "function", "name": d.name, "description": d.description,
			"parameters": map[string]any{
				"type": "object", "required": []string{d.argument}, "additionalProperties": false,
				"properties": map[string]any{d.argument: map[string]string{"type": "string"}},
			},
		})
	}
	return tools
}

// Keep only this synthetic turn's output in memory. A terminal output array
// supersedes earlier item.done events. Some relays send only the latter.
type roundTripTurn struct {
	start      time.Time
	first      time.Duration
	deltaCount int
	items      []json.RawMessage
	itemBytes  int
	overBudget bool
	deltas     strings.Builder
	doneText   strings.Builder
}

func (t *roundTripTurn) putItem(index int, raw json.RawMessage) {
	if index < 0 || index >= maxReplayItems {
		t.overBudget = true
		return
	}
	for len(t.items) <= index {
		t.items = append(t.items, nil)
	}
	t.itemBytes += len(raw) - len(t.items[index])
	if t.itemBytes > maxReplayBytes {
		t.overBudget = true
		return
	}
	t.items[index] = raw
}

func (t *roundTripTurn) collect(data string) {
	if t.overBudget || data == "" || strings.TrimSpace(data) == "[DONE]" {
		return
	}
	var e struct {
		Type, Delta, Text string
		Index             *int `json:"output_index"`
		Item              json.RawMessage
		OutputItem        json.RawMessage `json:"output_item"`
		Response          struct{ Output []json.RawMessage }
	}
	if json.Unmarshal([]byte(data), &e) != nil {
		return
	}
	var newItems []json.RawMessage
	progress := false
	switch e.Type {
	case "response.output_text.delta":
		if len(e.Delta) > maxReplayBytes-t.deltas.Len() {
			t.overBudget = true
			return
		}
		t.deltas.WriteString(e.Delta)
		progress = e.Delta != ""
	case "response.function_call_arguments.delta":
		progress = e.Delta != ""
	case "response.output_text.done":
		if len(e.Text) > maxReplayBytes-t.doneText.Len() {
			t.overBudget = true
			return
		}
		t.doneText.WriteString(e.Text)
		progress = e.Text != ""
	case "response.output_item.done":
		raw := e.Item
		if len(raw) == 0 {
			raw = e.OutputItem
		}
		if len(raw) == 0 {
			return
		}
		index := len(t.items)
		if e.Index != nil {
			index = *e.Index
		}
		t.putItem(index, raw)
		newItems = []json.RawMessage{raw}
	case "response.completed":
		if len(e.Response.Output) > 0 {
			t.items, t.itemBytes = nil, 0
			for i, raw := range e.Response.Output {
				t.putItem(i, raw)
				if t.overBudget {
					return
				}
			}
			newItems = e.Response.Output
		}
	}
	if progress && (e.Type == "response.output_text.delta" || e.Type == "response.function_call_arguments.delta") {
		t.deltaCount++
	}
	if t.first == 0 {
		for _, raw := range newItems {
			var item probeCall
			if json.Unmarshal(raw, &item) == nil && (item.Type == "function_call" && item.Name != "" || itemText(item) != "") {
				progress = true
			}
		}
		if progress {
			t.first = time.Since(t.start)
		}
	}
}

func itemText(item probeCall) string {
	var text strings.Builder
	if item.Type == "message" {
		for _, part := range item.Content {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			}
		}
	}
	return text.String()
}

func (t *roundTripTurn) finalText() string {
	var text strings.Builder
	sawMessage := false
	for _, raw := range t.items {
		var item probeCall
		if json.Unmarshal(raw, &item) == nil && item.Type == "message" {
			sawMessage = true
			text.WriteString(itemText(item))
		}
	}
	if sawMessage {
		return text.String()
	}
	if t.doneText.Len() != 0 {
		return t.doneText.String()
	}
	return t.deltas.String()
}

// One local lookup is the entire tool contract. Never dispatch a name or
// operation supplied by the upstream.
func (t *roundTripTurn) lookupCall() (id, problem string) {
	for _, raw := range t.items {
		var call probeCall
		if json.Unmarshal(raw, &call) != nil {
			return "", "缺少完整的输出项"
		}
		switch call.Type {
		case "message", "reasoning":
			continue
		case "function_call":
			var args map[string]string
			if id != "" || call.Name != lookupTool || strings.TrimSpace(call.CallID) == "" || len(call.CallID) > 512 ||
				json.Unmarshal([]byte(call.Arguments), &args) != nil || len(args) != 1 || args["order_id"] != demoOrder {
				return "", "工具名、调用次数、调用 ID 或订单参数不符"
			}
			id = call.CallID
		default:
			return "", "上游返回了场景以外的输出项"
		}
	}
	return id, ""
}

// ProbeToolRoundTrip simulates a stateless Responses client. The only source
// for the final answer is a local tool result generated after the first turn.
func ProbeToolRoundTrip(ctx context.Context, client *http.Client, p provider.Provider, model string, required bool, shape provider.ResponsesWorkload) ToolRoundTripResult {
	var result ToolRoundTripResult
	if shape.UserTurns < 1 || shape.UserTurns > provider.MaxProbeUserTurns || shape.FunctionTools < 1 || shape.FunctionTools > provider.MaxProbeFunctions {
		result.Reason = "合成请求规模无效"
		return result
	}
	probe := responsesProbe{client, p.BaseURL, p.APIKey, model, p.ClientProfile()}
	input := pickupHistory(shape.UserTurns)
	tools := pickupTools(shape.FunctionTools)
	send := func(stage string, force bool) (*roundTripTurn, streamOutcome) {
		fields := map[string]any{"instructions": pickupInstructions, "input": input, "tools": tools, "include": []string{"reasoning.encrypted_content"}}
		if force {
			fields["tool_choice"] = "required"
		}
		turn := &roundTripTurn{start: time.Now()}
		outcome := probe.send(ctx, fields, force, turn.collect)
		result.Turns = append(result.Turns, ProbeTurnTiming{FirstOutput: turn.first, Elapsed: time.Since(turn.start), Deltas: turn.deltaCount})
		// Some relays omit an intermediate reasoning item but keep its output
		// index reserved. Only items actually delivered belong in the next input.
		turn.items = slices.DeleteFunc(turn.items, func(raw json.RawMessage) bool { return len(raw) == 0 })
		if turn.overBudget {
			outcome = streamOutcome{reason: "上游输出超过合成会话预算"}
		}
		result.Passed = outcome.ok
		if outcome.reason != "" {
			result.Reason = stage + " · " + outcome.reason
		}
		return turn, outcome
	}
	if ctx.Err() != nil {
		result.Reason = "任务已取消"
		return result
	}
	first, outcome := send("工具选择", required)
	if outcome.ok == nil || !*outcome.ok {
		return result
	}
	callID, problem := first.lookupCall()
	if problem != "" {
		result.Passed, result.Reason = boolPtr(false), "工具选择 · "+problem
		return result
	}
	if callID == "" {
		if required {
			result.Passed, result.Reason = boolPtr(false), "工具选择 · 最终输出缺少必需的取件码查询"
		} else {
			result.Passed, result.Reason = nil, "工具选择 · 模型直接作答，本次未观察到工具往返"
		}
		return result
	}
	if ctx.Err() != nil {
		result.Passed, result.Reason = nil, "工具结果回传前任务已取消"
		return result
	}
	for _, item := range first.items {
		input = append(input, item)
	}
	code := "P-" + rand.Text()[:10]
	output, _ := json.Marshal(map[string]string{"pickup_code": code})
	input = append(input, map[string]string{"type": "function_call_output", "call_id": callID, "output": string(output)})
	last, outcome := send("工具结果回传", false)
	if outcome.ok == nil || !*outcome.ok {
		return result
	}
	if outcome.hasTool || strings.TrimSpace(last.finalText()) != code {
		result.Passed, result.Reason = boolPtr(false), "工具结果回传 · 最终答复未按约定返回取件码"
	}
	return result
}
