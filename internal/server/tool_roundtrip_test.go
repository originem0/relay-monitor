package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/store"
)

func TestRoundTripJobUsesRealProxyShapeAndKeepsSingleTurnEvidence(t *testing.T) {
	const model = "sample"
	const privateText = "private-fixture-conversation"
	const privateTool = "private_fixture_fn"
	const privateSchema = "private-fixture-schema"
	const privateArgs = "private-fixture-arguments"
	// First send a normal inference request through the authenticated HTTP mux.
	// Its output is distinct from the subsequent manual diagnostic.
	var syntheticRequests atomic.Int32
	var singleRequests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw := string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(raw, privateText) {
			if !strings.Contains(raw, privateTool) || !strings.Contains(raw, privateSchema) || !strings.Contains(raw, privateArgs) {
				t.Error("proxy did not preserve original request")
			}
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
			return
		}
		if strings.Contains(raw, "Say hello briefly.") {
			singleRequests.Add(1)
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
			return
		}
		n := syntheticRequests.Add(1)
		for _, secret := range []string{privateTool, privateSchema, privateArgs} {
			if strings.Contains(raw, secret) {
				t.Error("replayed private business data in a probe")
			}
		}
		var b struct {
			Tools []json.RawMessage
			Input []struct {
				Role   string
				Type   string
				CallID string `json:"call_id"`
			}
		}
		if err := json.Unmarshal(body, &b); err != nil {
			t.Error(err)
			return
		}
		users := 0
		for _, item := range b.Input {
			if item.Role == "user" {
				users++
			}
		}
		if len(b.Tools) != 4 || users != 3 {
			t.Errorf("wrong synthetic shape %d tools, %d user turns", len(b.Tools), users)
		}
		switch n {
		case 1:
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","name":"lookup_pickup_code","arguments":"{\"order_id\":\"DEMO-214\"}","call_id":"call-local"}]}}`+"\n\n")
		case 2:
			last := b.Input[len(b.Input)-1]
			if last.Type != "function_call_output" || last.CallID != "call-local" {
				t.Error("missing bound tool output")
			}
			fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"unrelated answer"}`+"\n\ndata: {\"type\":\"response.completed\"}\n\n")
		default:
			t.Error("unexpected probe request")
		}
	}))
	defer up.Close()
	st, err := store.New(filepath.Join(t.TempDir(), "sample.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prov := provider.Provider{Name: "workstation", BaseURL: up.URL + "/v1", APIKey: "upstream-test-key"}
	pid, err := st.BindProvider(prov.Name, prov)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApplyProviderCheck("baseline", pid, []store.CheckResultInput{{Model: model, Status: "ok", Correct: true, Vendor: "Other"}}, true, true, "ok", 100, ""); err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertStreamTools(pid, model, false, true); err != nil {
		t.Fatal(err)
	}
	beforeCaps, err := st.GetCapabilities(pid)
	if err != nil || len(beforeCaps) != 1 {
		t.Fatal("missing single-turn evidence", err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	cfg.Proxy.APIKey = "test-proxy"
	cfg.Proxy.Enabled = true
	s, err := New(cfg, st, &checker.Engine{Client: up.Client()}, []provider.Provider{prov})
	if err != nil {
		t.Fatal(err)
	}
	p := proxy.New(&cfg.Proxy, up.Client(), st)
	defer p.Traces().Stop()
	defer s.StopJobs()
	s.SetProxy(p)
	s.LoadRoutingTable()
	h := s.handler()
	var tools []any
	for i := range 6 {
		tools = append(tools, map[string]string{"type": "function", "name": fmt.Sprint(privateTool, i), "description": privateSchema})
	}
	var input []any
	for range 5 {
		input = append(input, map[string]string{"role": "user", "content": privateText})
	}
	input = append(input, map[string]string{"type": "function_call_output", "call_id": "private-call-id", "output": privateArgs})
	raw, _ := json.Marshal(map[string]any{"model": model, "stream": true, "store": false, "input": input, "tools": tools, "instructions": privateText})
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+cfg.Proxy.APIKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("inference returned %d", rec.Code)
	}
	p.Traces().Stop() // flush this request to the temporary SQLite store
	detail, err := st.GetTraceDetail(rec.Header().Get("X-Request-Id"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{privateText, privateTool, privateSchema, privateArgs, "private-call-id", prov.APIKey, cfg.Proxy.APIKey} {
		if strings.Contains(string(detail), secret) {
			t.Fatal("trace retained a payload value or a credential")
		}
	}
	admin := func(method, path, form string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form))
		r.SetBasicAuth("admin", cfg.AdminPassword)
		r.RemoteAddr = "127.0.0.1:12345"
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := admin("POST", "/api/v1/check/stream-tools", "model=sample&scenario=invalid"); w.Code != 400 {
		t.Fatalf("invalid scenario accepted: %d", w.Code)
	}
	form := url.Values{"model": {model}, "tool_choice": {"auto"}, "scenario": {"roundtrip"}}
	job := admin("POST", "/api/v1/check/stream-tools", form.Encode())
	if job.Code != 202 {
		t.Fatalf("job status %d", job.Code)
	}
	s.jobs.Wait()
	location := job.Header().Get("Location")
	run, rows, err := st.CheckRun(strings.TrimPrefix(location, "/checks/"))
	if err != nil || run.Mode != "responses_tool_roundtrip_auto" || run.Status != "completed" || run.Correct != 0 || len(rows) != 1 || syntheticRequests.Load() != 2 || !strings.Contains(run.Summary, "1 条同档轨迹") {
		t.Fatalf("unexpected run %+v, rows %d, error %v", run, len(rows), err)
	}
	if !strings.Contains(rows[0].ErrorMsg, "工具结果回传") || !strings.Contains(rows[0].Answer, "第 2 轮") {
		t.Fatalf("missing phase or timing: %+v", rows[0])
	}
	caps, err := st.GetCapabilities(pid)
	if err != nil || len(caps) != 1 || caps[0].ResponsesOptionalTools == nil || !*caps[0].ResponsesOptionalTools || caps[0].ResponsesOptionalToolsAt != beforeCaps[0].ResponsesOptionalToolsAt {
		t.Fatal("workflow changed single-turn routing evidence", err)
	}
	current, err := st.GetResultsByModel(model)
	if err != nil || len(current) != 1 || current[0].RunID != "baseline" || !current[0].Correct {
		t.Fatal("workflow overwrote current snapshot", err)
	}
	page := admin("GET", location, "")
	if page.Code != 200 || !strings.Contains(page.Body.String(), "分轮耗时") || !strings.Contains(page.Body.String(), "工具结果回传") {
		t.Error("workflow diagnostics missing from run page")
	}
	if w := admin("GET", "/models", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `value="roundtrip"`) {
		t.Error("manual workflow missing from model page")
	}
	single := admin("POST", "/api/v1/check/stream-tools", "model=sample&tool_choice=auto")
	if single.Code != 202 {
		t.Fatalf("legacy single-turn endpoint returned %d", single.Code)
	}
	s.jobs.Wait()
	one, _, err := st.CheckRun(strings.TrimPrefix(single.Header().Get("Location"), "/checks/"))
	if err != nil || one.Mode != "responses_stream_tools_auto" || one.Correct != 1 || singleRequests.Load() != 1 || syntheticRequests.Load() != 2 {
		t.Fatalf("single-turn contract changed: %+v, %v", one, err)
	}
}
