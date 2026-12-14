package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/responsefmt"
)

type probeCall struct {
	Type      string
	ID        string
	CallID    string `json:"call_id"`
	Name      string
	Arguments string
	Content   []struct{ Type, Text string }
}

type streamSample struct {
	reason  string
	text    strings.Builder
	calls   map[string]probeCall
	matched bool
}

func (s *streamSample) inspectCall(call probeCall) {
	if call.Type != "function_call" {
		return
	}
	if call.ID != "" {
		s.calls[call.ID] = call
	}
	var args map[string]string
	if call.CallID != "" && call.Name == "relay_echo" && json.Unmarshal([]byte(call.Arguments), &args) == nil && len(args) == 1 && args["value"] == "ok" {
		s.matched = true
	}
}

func (s *streamSample) collect(data string) {
	if data == "" || data == "[DONE]" {
		return
	}
	var e struct {
		Type, Delta, Text, Arguments string
		ItemID                       string `json:"item_id"`
		Item                         probeCall
		Response                     struct{ Output []probeCall }
	}
	if json.Unmarshal([]byte(data), &e) != nil {
		return
	}
	switch e.Type {
	case "response.output_text.delta":
		s.text.WriteString(e.Delta)
	case "response.output_text.done":
		if s.text.Len() == 0 {
			s.text.WriteString(e.Text)
		}
	case "response.output_item.added", "response.output_item.done":
		s.inspectCall(e.Item)
	case "response.function_call_arguments.done":
		if call, ok := s.calls[e.ItemID]; ok {
			call.Arguments = e.Arguments
			s.inspectCall(call)
		}
	case "response.completed":
		needText := s.text.Len() == 0
		for _, item := range e.Response.Output {
			s.inspectCall(item)
			if needText {
				for _, part := range item.Content {
					if part.Type == "output_text" {
						s.text.WriteString(part.Text)
					}
				}
			}
		}
	}
}

type streamToolMode int

const (
	withoutTools streamToolMode = iota
	optionalTools
	requiredTools
)

// responsesSample uses the production stream validator. A probe additionally
// checks its own tool contract; a heartbeat or an opened stream proves nothing.
func responsesSample(ctx context.Context, client *http.Client, baseURL, key, model, prompt string, profile clientprofile.Config, mode streamToolMode) (*streamSample, *bool) {
	body := map[string]any{"input": prompt}
	if mode != withoutTools {
		body["tools"] = []any{map[string]any{"type": "function", "name": "relay_echo", "parameters": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string", "enum": []string{"ok"}}}, "required": []string{"value"}, "additionalProperties": false}}}
		if mode == requiredTools {
			body["tool_choice"] = map[string]string{"type": "function", "name": "relay_echo"}
		}
	}
	sample := &streamSample{calls: make(map[string]probeCall)}
	probe := responsesProbe{client, baseURL, key, model, profile}
	outcome := probe.send(ctx, body, mode == requiredTools, sample.collect)
	sample.reason = outcome.reason
	if outcome.ok != nil && *outcome.ok && (mode == requiredTools || (mode == optionalTools && outcome.hasTool)) && !sample.matched {
		sample.reason = "工具名、调用 ID 或参数与请求不符"
		return sample, boolPtr(false)
	}
	return sample, outcome.ok
}

// Each turn uses the same endpoint, client profile, output budget and protocol
// validator as a single-turn check. Callers supply only their synthetic input.
type responsesProbe struct {
	client              *http.Client
	baseURL, key, model string
	profile             clientprofile.Config
}

type streamOutcome struct {
	ok      *bool
	reason  string
	hasTool bool
}

func (p responsesProbe) send(ctx context.Context, body map[string]any, requireTool bool, collect func(string)) streamOutcome {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body["model"], body["stream"], body["store"], body["max_output_tokens"] = p.model, true, false, 200
	payload, err := json.Marshal(body)
	if err != nil {
		return streamOutcome{reason: "无法生成合成请求"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.baseURL, "/")+"/responses", bytes.NewReader(payload))
	if err != nil {
		return streamOutcome{reason: "无法创建上游请求"}
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	p.profile.ApplyHeaders(req, p.model)
	resp, err := p.client.Do(req)
	if err != nil {
		return streamOutcome{reason: "无法连接上游或请求已超时"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _, _ := readLimited(resp.Body)
		return streamOutcome{ok: classifyCapabilityStatus(resp.StatusCode), reason: diagnoseResponse(resp, string(body), p.key)}
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if media != "text/event-stream" {
		return streamOutcome{ok: boolPtr(false), reason: "上游返回了非 SSE 响应"}
	}
	state := responsefmt.StreamState{Format: "responses", RequireTool: requireTool}
	reader := &io.LimitedReader{R: resp.Body, N: maxUpstreamBodyBytes}
	var validationErr error
	err = responsefmt.ReadEvents(reader, func(_, data string) (bool, error) {
		done, err := state.Observe(data)
		validationErr = err
		if err == nil {
			collect(data)
		}
		return done, err
	})
	if err != nil {
		if ctx.Err() != nil {
			return streamOutcome{reason: "请求取消或已超时"}
		}
		if reader.N == 0 {
			return streamOutcome{reason: "响应流超过探测读取预算"}
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return streamOutcome{reason: "连接关闭前未收到协议终态"}
		}
		if errors.Is(err, responsefmt.ErrIncomplete) {
			return streamOutcome{reason: "上游明确报告响应未完成"}
		}
		if errors.Is(err, responsefmt.ErrUpstreamEvent) {
			return streamOutcome{reason: "上游返回失败事件，未得到完整结果"}
		}
		if errors.Is(err, responsefmt.ErrToolMissing) {
			return streamOutcome{ok: boolPtr(false), reason: "响应结束时缺少必需的工具调用"}
		}
		if validationErr == nil && !errors.Is(err, responsefmt.ErrEventTooLarge) {
			return streamOutcome{reason: "读取上游响应流失败"}
		}
		return streamOutcome{ok: boolPtr(false), reason: "响应流未满足工具或协议约定"}
	}
	return streamOutcome{ok: boolPtr(true), hasTool: state.HasTool}
}

func ProbeResponsesStreamTools(ctx context.Context, client *http.Client, baseURL, key, model string, profile clientprofile.Config, required bool) (*bool, string) {
	mode := optionalTools
	prompt := "Say hello briefly. You may use relay_echo if helpful."
	if required {
		mode = requiredTools
		prompt = `Call relay_echo once with value "ok".`
	}
	sample, ok := responsesSample(ctx, client, baseURL, key, model, prompt, profile, mode)
	return ok, sample.reason
}

func completedStream(resp *http.Response, format string) *bool {
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return boolPtr(false)
	}
	state := responsefmt.StreamState{Format: format}
	err := responsefmt.ReadEvents(io.LimitReader(resp.Body, maxUpstreamBodyBytes), func(_, data string) (bool, error) { return state.Observe(data) })
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return boolPtr(err == nil)
}
