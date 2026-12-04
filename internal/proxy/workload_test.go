package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/provider"
)

func TestResponsesWorkloadCountsOnlyComparableRequests(t *testing.T) {
	const fn = `[{"type":"function","name":"private_name"}]`
	for _, tc := range []struct {
		name, format, input, tools, choice, previous string
		stream                                       bool
		turns                                        int
	}{
		{"string", "responses", `"customer text"`, fn, `"auto"`, "", true, 1},
		{"bounded history", "responses", `[{"role":"user"},{"role":"developer"},{"role":"assistant"},{"role":"user"},{"role":"user"},{"role":"user"}]`, fn, `"required"`, "", true, 3},
		{"named function", "responses", `[{"role":"user"}]`, fn, `{"type":"function","name":"private_name"}`, "", true, 1},
		{"tools disabled", "responses", `"text"`, fn, `"none"`, "", true, 0},
		{"hosted tool", "responses", `"text"`, `[{"type":"function"},{"type":"web_search"}]`, `"auto"`, "", true, 0},
		{"stored continuation", "responses", `"text"`, fn, `"auto"`, "private-id", true, 0},
		{"tool output alone", "responses", `[{"type":"function_call_output","output":"private-result"}]`, fn, `"auto"`, "", true, 0},
		{"other input", "responses", `{"private":"object"}`, fn, `"auto"`, "", true, 0},
		{"nonstream", "responses", `"text"`, fn, `"auto"`, "", false, 0},
		{"chat", "chat", `"text"`, fn, `"auto"`, "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r proxyRequestMeta
			if err := json.Unmarshal([]byte(`{"input":`+tc.input+`,"tools":`+tc.tools+`,"tool_choice":`+tc.choice+`}`), &r); err != nil {
				t.Fatal(err)
			}
			r.Stream, r.PreviousResponseID = tc.stream, tc.previous
			hosted, w := r.toolProfile(tc.format, requiresToolCall(r.ToolChoice))
			if hosted != (tc.name == "hosted tool") {
				t.Fatalf("wrong hosted-tool retry classification %v", hosted)
			}
			if tc.turns == 0 {
				if w != nil {
					t.Fatalf("unexpected workload %v", w)
				}
				return
			}
			if w == nil || w.UserTurns != tc.turns || w.FunctionTools != 1 {
				t.Fatalf("workload = %v", w)
			}
		})
	}
}

func TestToolWorkflowThroughPublicResponses(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer k" {
			t.Error("wrong upstream destination or credential")
		}
		var b struct {
			Input []struct {
				Type, Output string
				CallID       string `json:"call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			fmt.Fprint(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"from-origin","name":"lookup_pickup_code","arguments":"{\"order_id\":\"DEMO-214\"}"}}`+"\n\n")
		case 2:
			if len(b.Input) == 0 {
				t.Error("missing stateless history")
				return
			}
			last := b.Input[len(b.Input)-1]
			var output struct {
				Code string `json:"pickup_code"`
			}
			if last.Type != "function_call_output" || last.CallID != "from-origin" || json.Unmarshal([]byte(last.Output), &output) != nil || output.Code == "" {
				t.Error("tool result was not forwarded")
				return
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", output.Code)
		default:
			t.Error("unexpected additional provider request")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer up.Close()
	cfg := newTestProxyCfg()
	cfg.APIKey = "local-client-key"
	p := New(cfg, up.Client(), nil)
	defer p.Traces().Stop()
	buildTable(p, []struct {
		id        int64
		name, url string
	}{{1, "origin", up.URL}})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", p.HandleResponses())
	relay := httptest.NewServer(mux)
	defer relay.Close()
	result := checker.ProbeToolRoundTrip(context.Background(), relay.Client(), provider.Provider{BaseURL: relay.URL + "/v1", APIKey: cfg.APIKey}, "m1", false, provider.ResponsesWorkload{UserTurns: 2, FunctionTools: 2})
	if result.Passed == nil || !*result.Passed || calls.Load() != 2 {
		t.Fatalf("proxy workflow failed: %+v (%d attempts)", result, calls.Load())
	}
	p.Traces().Stop()
	recent := p.Traces().Recent(2)
	if len(recent) != 2 {
		t.Fatalf("recorded %d proxy requests", len(recent))
	}
	for _, r := range recent {
		if r.FinalStatus != "ok" || r.FinalProvider != "origin" {
			t.Fatalf("unexpected trace %+v", r)
		}
	}
}
