package proxy

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay-monitor/internal/responsefmt"
)

func TestResponsesRequiresTerminalEventAndRequiredTool(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		required, wantOK bool
	}{
		{"empty", "", false, false},
		{"only created", "data: {\"type\":\"response.created\"}\n\n", false, false},
		{"missing tool", "data: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n", true, false},
		{"multiline", ": ping\n\ndata: {\"type\":\n" + "data: \"response.output_text.delta\",\"delta\":\"hi\"}\n\ndata: {\"type\":\"response.completed\"}\n\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			got, _, _ := (&Proxy{}).pipeResponsesStream(rec, resp, newTestProxyCfg(), tc.required)
			if (got == forwardOK) != tc.wantOK {
				t.Fatalf("result %v, body %q", got, rec.Body.String())
			}
		})
	}
	if err := responsefmt.ValidatePayload([]byte(`{"status":"completed","output":[{"type":"web_search_call","status":"completed"}]}`), true); err != nil {
		t.Fatal(err)
	}
	if err := responsefmt.ValidatePayload([]byte(`{"status":"failed","output":[]}`), false); err == nil {
		t.Fatal("failed response accepted")
	}
}

func TestEndpointHealthAndDownstreamCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/responses" {
			http.NotFound(w, r)
			return
		}
		respondJSON(w)
	}))
	defer srv.Close()
	p := New(newTestProxyCfg(), srv.Client(), nil)
	t.Cleanup(p.Traces().Stop)
	buildTable(p, []struct {
		id        int64
		name, url string
	}{{1, "site", srv.URL}})
	for i := 0; i < 3; i++ {
		p.proxyRequest(httptest.NewRecorder(), proxyReq("m1"), "responses", "/responses")
	}
	if p.breakers.GetState(routeKey{1, "m1", "responses"}) != BreakerOpen || p.breakers.GetState(routeKey{1, "m1", "chat"}) != BreakerHealthy {
		t.Fatal("breaker crossed endpoint boundary")
	}
	req := proxyReq("m1")
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	p.proxyRequest(httptest.NewRecorder(), req.WithContext(ctx), "chat", "/chat/completions")
	if _, ok := p.stats.snapshot(routeKey{1, "m1", "chat"}); ok {
		t.Fatal("cancelled client changed upstream health")
	}
}

func TestWindowExpiresWithoutMoreTraffic(t *testing.T) {
	s := NewStats()
	now := time.Unix(1800000000, 0)
	s.now = func() time.Time { return now }
	key := routeKey{1, "m", "responses"}
	for i := 0; i < 5; i++ {
		s.Record(key, 80, true)
	}
	now = now.Add(11 * time.Minute)
	if _, ok := s.snapshot(key); ok || len(s.Snapshot()) != 0 {
		t.Fatal("expired traffic is still counted")
	}
}

func TestContinuationUsesOriginalStation(t *testing.T) {
	makeSite := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"`+id+`","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`)
		}))
	}
	a, b := makeSite("resp_a"), makeSite("resp_b")
	defer a.Close()
	defer b.Close()
	p := New(newTestProxyCfg(), a.Client(), nil)
	t.Cleanup(p.Traces().Stop)
	type site = struct {
		id        int64
		name, url string
	}
	buildTable(p, []site{{1, "first", a.URL}})
	call := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		p.proxyRequest(rec, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body)), "responses", "/responses")
		return rec
	}
	if r := call(`{"model":"m1","input":"hello"}`); r.Code != 200 {
		t.Fatalf("first call: %d", r.Code)
	}
	buildTable(p, []site{{2, "second", b.URL}, {1, "first", a.URL}})
	req := `{"model":"m1","previous_response_id":"resp_a","input":"continue"}`
	for i := 0; i < 5; i++ {
		r := call(req)
		if !strings.Contains(r.Body.String(), "resp_a") {
			t.Fatalf("wrong continuation owner: %q", r.Body.String())
		}
	}
	buildTable(p, []site{{2, "second", b.URL}})
	if r := call(req); r.Code != 503 {
		t.Fatalf("unavailable owner: %d", r.Code)
	}
}

func TestVerifiedToolStreamFailsOverBeforeFirstEvent(t *testing.T) {
	var rejected, served atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rejected.Add(1); w.WriteHeader(503) }))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","call_id":"c1","name":"relay_echo","arguments":"{}"}]}}`+"\n\n")
	}))
	defer good.Close()
	cfg := newTestProxyCfg()
	cfg.APIKey = "test"
	p := New(cfg, good.Client(), nil)
	defer p.Traces().Stop()
	var rows []store.CheckResultRow
	var ps []store.ProviderRow
	var cfgs []provider.Provider
	caps := map[int64]map[string]store.CapabilityRow{}
	yes := true
	for i, up := range []*httptest.Server{bad, good} {
		id := int64(i + 1)
		name := []string{"primary", "backup"}[i]
		rows = append(rows, store.CheckResultRow{ProviderID: id, ProviderName: name, Model: "m", Status: "ok", Correct: true, CheckedAt: time.Now()})
		ps = append(ps, store.ProviderRow{ID: id, Name: name, BaseURL: up.URL, APIFormat: "chat", Status: "ok", Health: 100})
		cfgs = append(cfgs, provider.Provider{Name: name, BaseURL: up.URL, APIKey: "test", Priority: []float64{4, 1}[i]})
		caps[id] = map[string]store.CapabilityRow{"m": {ResponsesStreamTools: &yes, ResponsesStreamToolsAt: sql.NullTime{Time: time.Now(), Valid: true}}}
	}
	p.RebuildTable(rows, ps, cfgs, nil, caps)
	body := `{"model":"m","stream":true,"tools":[{"type":"function","name":"relay_echo"}],"tool_choice":"required","input":"test"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	p.HandleResponses()(rec, req)
	if rec.Code != 200 || rejected.Load() != 1 || served.Load() != 1 || !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatalf("failover status=%d attempts=%d/%d", rec.Code, rejected.Load(), served.Load())
	}
}
