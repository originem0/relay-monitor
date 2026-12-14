package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay-monitor/internal/provider"
)

func probeEvent(w http.ResponseWriter, v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
}
func completedProbeEvent(w http.ResponseWriter, items ...map[string]any) {
	resp := map[string]any{"status": "completed"}
	if len(items) > 0 {
		resp["output"] = items
	}
	probeEvent(w, map[string]any{"type": "response.completed", "response": resp})
}
func pickupCall() map[string]any {
	return map[string]any{"type": "function_call", "id": "item-from-model", "call_id": "call-from-model", "name": lookupTool, "arguments": `{"order_id":"DEMO-214"}`}
}
func probeText(s string) map[string]any {
	return map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": s}}}
}

func TestToolRoundTripUsesReturnedCallAndLocalResult(t *testing.T) {
	for _, test := range []struct {
		name                   string
		required, fullTerminal bool
	}{
		{"auto with compact terminal", false, false}, {"required with full terminal", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var attempts atomic.Int32
			history := make(chan []json.RawMessage, 1)
			reasoning := map[string]any{"type": "reasoning", "id": "reason", "summary": []any{}, "encrypted_content": "opaque-sample"}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				turn := attempts.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Accept") != "text/event-stream" {
					t.Error("unexpected probe request")
				}
				var b struct {
					Input               []json.RawMessage
					Model, Instructions string
					Choice              string `json:"tool_choice"`
					Stream              bool
					Store               *bool
					Max                 int    `json:"max_output_tokens"`
					Previous            string `json:"previous_response_id"`
					Tools               []struct{ Type, Name string }
					Include             []string
				}
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
					t.Error(err)
					return
				}
				if b.Model != "sample" || b.Instructions == "" || !b.Stream || b.Store == nil || *b.Store || b.Max != 200 || b.Previous != "" || len(b.Tools) != 4 || !reflect.DeepEqual(b.Include, []string{"reasoning.encrypted_content"}) {
					t.Error("incorrect stateless tool workflow envelope")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, ": keepalive\n\n")
				probeEvent(w, map[string]any{"type": "response.created"})
				switch turn {
				case 1:
					initial := b.Input
					history <- initial
					if len(initial) != 5 || !bytes.Contains(initial[0], []byte(demoOrder)) || bytes.Contains(initial[len(initial)-1], []byte(demoOrder)) {
						t.Error("order was not taken from earlier user context")
					}
					if test.required != (b.Choice == "required") {
						t.Error("wrong initial tool choice")
					}
					probeEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": reasoning})
					probeEvent(w, map[string]any{"type": "response.function_call_arguments.delta", "delta": `{"order_id":`})
					probeEvent(w, map[string]any{"type": "response.function_call_arguments.delta", "delta": `"DEMO-214"}`})
					probeEvent(w, map[string]any{"type": "response.output_item.done", "output_index": 1, "item": pickupCall()})
					if test.fullTerminal {
						completedProbeEvent(w, reasoning, pickupCall())
					} else {
						completedProbeEvent(w)
					}
				case 2:
					initial := <-history
					if len(b.Input) != len(initial)+3 {
						t.Errorf("unexpected number of continuation items %d", len(b.Input))
						return
					}
					if b.Choice != "" || !reflect.DeepEqual(initial, b.Input[:len(initial)]) {
						t.Error("follow-up changed history or forced another tool")
					}
					if !bytes.Contains(b.Input[len(initial)], []byte("opaque-sample")) || !bytes.Contains(b.Input[len(initial)+1], []byte("item-from-model")) {
						t.Error("previous output items lost or duplicated")
					}
					var last struct {
						Type, Output string
						CallID       string `json:"call_id"`
					}
					json.Unmarshal(b.Input[len(b.Input)-1], &last)
					var output struct {
						Code string `json:"pickup_code"`
					}
					if err := json.Unmarshal([]byte(last.Output), &output); err != nil || len(output.Code) < 8 || last.Type != "function_call_output" || last.CallID != "call-from-model" {
						t.Error("incorrect call binding or result")
						return
					}
					for _, item := range b.Input[:len(b.Input)-1] {
						if bytes.Contains(item, []byte(output.Code)) {
							t.Error("tool result was leaked into conversation history")
						}
					}
					probeEvent(w, map[string]any{"type": "response.output_text.delta", "delta": output.Code[:4]})
					probeEvent(w, map[string]any{"type": "response.output_text.delta", "delta": output.Code[4:]})
					completedProbeEvent(w, probeText(output.Code))
				default:
					t.Error("unexpected extra request")
				}
			}))
			defer up.Close()
			report := ProbeToolRoundTrip(context.Background(), up.Client(), provider.Provider{BaseURL: up.URL + "/v1", APIKey: "test-key"}, "sample", test.required, provider.ResponsesWorkload{UserTurns: 3, FunctionTools: 4})
			if report.Passed == nil || !*report.Passed || report.Reason != "" || len(report.Turns) != 2 || attempts.Load() != 2 {
				t.Fatalf("unexpected result %+v", report)
			}
			for _, m := range report.Turns {
				if m.FirstOutput <= 0 || m.Elapsed < m.FirstOutput || m.Deltas != 2 {
					t.Errorf("invalid timing %+v", m)
				}
			}
		})
	}
}

func TestToolRoundTripRejectsFalseSuccess(t *testing.T) {
	for _, tt := range []struct {
		name     string
		required bool
		calls    int32
		want     string
		reason   string
	}{
		{"direct answer", false, 1, "unknown", "未观察到"},
		{"direct answer", true, 1, "fail", "缺少必需"},
		{"wrong order", true, 1, "fail", "订单参数"},
		{"duplicate tool", true, 1, "fail", "调用次数"},
		{"first turn cut short", true, 1, "unknown", "协议终态"},
		{"oversized history", true, 1, "unknown", "预算"},
		{"missing follow-up", true, 2, "unknown", "Server error (503)"},
		{"upstream failure event", true, 2, "unknown", "上游返回失败事件"},
		{"wrong final answer", true, 2, "fail", "取件码"},
		{"follow-up cut short", true, 2, "unknown", "工具结果回传"},
	} {
		t.Run(fmt.Sprintf("%s/required=%v", tt.name, tt.required), func(t *testing.T) {
			var attempts atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				turn := attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				if turn == 1 {
					call := pickupCall()
					switch tt.name {
					case "direct answer":
						completedProbeEvent(w, probeText("hello"))
						return
					case "wrong order":
						probeEvent(w, map[string]any{"type": "response.output_item.done", "item": pickupCall()})
						call["arguments"] = `{"order_id":"different"}`
					case "duplicate tool":
						completedProbeEvent(w, call, call)
						return
					case "first turn cut short":
						probeEvent(w, map[string]any{"type": "response.output_item.done", "item": call})
						return
					case "oversized history":
						completedProbeEvent(w, map[string]any{"type": "reasoning", "encrypted_content": strings.Repeat("x", maxReplayBytes)}, call)
						return
					}
					completedProbeEvent(w, call)
					return
				}
				switch tt.name {
				case "missing follow-up":
					w.WriteHeader(503)
				case "upstream failure event":
					probeEvent(w, map[string]any{"type": "response.failed"})
				case "follow-up cut short":
					probeEvent(w, map[string]any{"type": "response.output_text.delta", "delta": "partial"})
				default:
					completedProbeEvent(w, probeText("a plausible but unrelated answer"))
				}
			}))
			defer up.Close()
			result := ProbeToolRoundTrip(context.Background(), up.Client(), provider.Provider{BaseURL: up.URL, APIKey: "k"}, "m", tt.required, provider.ResponsesWorkload{UserTurns: 2, FunctionTools: 2})
			got := "unknown"
			if result.Passed != nil {
				got = "fail"
				if *result.Passed {
					got = "pass"
				}
			}
			if got != tt.want || attempts.Load() != tt.calls || len(result.Turns) != int(tt.calls) || !strings.Contains(result.Reason, tt.reason) {
				t.Fatalf("got %s, calls=%d, %+v", got, attempts.Load(), result)
			}
		})
	}
}

type testProbeTransport func(*http.Request) (*http.Response, error)

func (f testProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cancelOnClose struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelOnClose) Close() error { r.cancel(); return nil }

func TestToolRoundTripCancellationStopsContinuation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var requests int
	client := &http.Client{Transport: testProbeTransport(func(*http.Request) (*http.Response, error) {
		requests++
		var body strings.Builder
		payload, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{pickupCall()}}})
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&body, "data: %s\n\n", payload)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: cancelOnClose{strings.NewReader(body.String()), cancel}}, nil
	})}
	report := ProbeToolRoundTrip(ctx, client, provider.Provider{BaseURL: "http://example.invalid/v1"}, "sample", true, provider.ResponsesWorkload{UserTurns: 1, FunctionTools: 1})
	if requests != 1 || report.Passed != nil || len(report.Turns) != 1 || !strings.Contains(report.Reason, "取消") {
		t.Fatalf("canceled probe: %+v, requests=%d", report, requests)
	}
}

func TestRoundTripTimingIgnoresHeadersAndHeartbeats(t *testing.T) {
	s := roundTripTurn{start: time.Now()}
	for _, data := range []string{"", `{"type":"response.created"}`, `{"type":"response.output_item.done","item":{"type":"reasoning","summary":[]}}`} {
		s.collect(data)
	}
	if s.first != 0 {
		t.Fatal("metadata counted as a visible output")
	}
	s.collect(`{"type":"response.output_text.delta","delta":"first"}`)
	first := s.first
	s.collect(`{"type":"response.output_text.delta","delta":"later"}`)
	if first <= 0 || first != s.first {
		t.Fatal("first-output clock did not retain the first model output")
	}
}
