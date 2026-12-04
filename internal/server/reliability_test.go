package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/store"
)

func TestAdminBoundaryAndCredentialRedaction(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	prov := provider.Provider{Name: "薄荷 API", BaseURL: "https://demo.example/v1", APIKey: "secret-provider-key", AccessToken: "secret-panel-token"}
	if _, err := st.BindProvider(prov.Name, prov); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, st, nil, []provider.Provider{prov})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Proxy.Enabled = true
	cfg.Proxy.APIKey = "secret-proxy-key"
	p := proxy.New(&cfg.Proxy, http.DefaultClient, st)
	s.SetProxy(p)
	defer p.Traces().Stop()
	h := s.handler()
	name := url.PathEscape(prov.Name)
	for _, path := range []string{"/provider/" + name, "/api/v1/providers/" + name + "/config", "/proxy"} {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("%s without admin: %d", path, rec.Code)
		}
		req.SetBasicAuth("admin", cfg.AdminPassword)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s authenticated: %d", path, rec.Code)
		}
		for _, key := range []string{prov.APIKey, prov.AccessToken, cfg.Proxy.APIKey} {
			if strings.Contains(rec.Body.String(), key) {
				t.Fatalf("%s disclosed a credential", path)
			}
		}
	}

	credentialPath := "/api/v1/providers/" + name + "/credentials/"
	for _, tc := range []struct {
		field, auth, origin string
		status              int
		value               string
	}{
		{field: "api_key", status: http.StatusUnauthorized},
		{field: "api_key", auth: "bearer", status: http.StatusUnauthorized},
		{field: "api_key", auth: "admin", origin: "https://other.example", status: http.StatusForbidden},
		{field: "api_key", auth: "admin", status: http.StatusOK, value: prov.APIKey},
		{field: "access_token", auth: "admin", status: http.StatusOK, value: prov.AccessToken},
		{field: "unknown", auth: "admin", status: http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodPost, credentialPath+tc.field, nil)
		if tc.auth == "admin" {
			req.SetBasicAuth("admin", cfg.AdminPassword)
		} else if tc.auth == "bearer" {
			req.Header.Set("Authorization", "Bearer "+cfg.Proxy.APIKey)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s with auth=%q origin=%q: status %d, want %d", tc.field, tc.auth, tc.origin, rec.Code, tc.status)
		}
		if tc.status == http.StatusOK && (rec.Body.String() != tc.value || rec.Header().Get("Cache-Control") != "no-store") {
			t.Fatal("credential response must contain just the selected value and disable caching")
		}
	}
}

func TestSavedOutboundProxyAppliesToChecksAndForwarding(t *testing.T) {
	var directRequests, proxiedCatalogs atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directRequests.Add(1)
		http.Error(w, "direct", http.StatusForbidden)
	}))
	defer direct.Close()
	const model = "test-model"
	outbound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			proxiedCatalogs.Add(1)
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
		case "/v1/chat/completions":
			var body struct{ Messages []struct{ Content string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			answer := "forwarded"
			for _, question := range checker.TestPromptPool {
				if len(body.Messages) > 0 && body.Messages[0].Content == question.Prompt {
					answer = fmt.Sprint(question.Expected)
					break
				}
			}
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer outbound.Close()

	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(dir, "providers.json")
	cfg.OutboundProxyURL = outbound.URL
	cfg.Proxy.APIKey = "relay-key"
	client, err := checker.NewClient(nil, outbound.URL)
	if err != nil {
		t.Fatal(err)
	}
	prov := provider.Provider{Name: "station", BaseURL: direct.URL + "/v1", APIKey: "test-key"}
	s, err := New(cfg, st, &checker.Engine{Client: client}, []provider.Provider{prov})
	if err != nil {
		t.Fatal(err)
	}
	p := proxy.New(&cfg.Proxy, client, st)
	defer p.Traces().Stop()
	s.SetProxy(p)
	h := s.handler()

	edit := httptest.NewRequest(http.MethodPost, "/api/v1/providers/station/edit", strings.NewReader("use_outbound_proxy=1"))
	edit.RemoteAddr = "127.0.0.1:12345"
	edit.Host = "localhost"
	edit.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, edit)
	if rec.Code != http.StatusOK {
		t.Fatalf("save outbound proxy: %d %s", rec.Code, rec.Body.String())
	}
	s.jobs.Wait()
	loaded, err := config.LoadProviders(cfg.ProvidersFile)
	if err != nil || len(loaded) != 1 || !loaded[0].UseOutboundProxy || loaded[0].EvidenceKey() == prov.EvidenceKey() {
		t.Fatal("outbound setting or evidence key did not persist", err)
	}

	forward := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`"}`))
	forward.Header.Set("Authorization", "Bearer "+cfg.Proxy.APIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, forward)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "forwarded") || proxiedCatalogs.Load() != 1 || directRequests.Load() != 0 {
		t.Fatalf("expected proxied check and inference, got %d %s, catalogue %d direct %d", rec.Code, rec.Body.String(), proxiedCatalogs.Load(), directRequests.Load())
	}
	resp, err := client.Get(direct.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || directRequests.Load() != 1 || proxiedCatalogs.Load() != 1 {
		t.Fatal("unmarked request should still go direct")
	}
}

func TestConcurrentProviderWritesAndFailedSave(t *testing.T) {
	cfg := config.DefaultConfig()
	dir := t.TempDir()
	cfg.ProvidersFile = filepath.Join(dir, "providers.json")
	st, err := store.New(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ps := []provider.Provider{{Name: "a", BaseURL: "https://a.example/v1", APIKey: "a"}, {Name: "b", BaseURL: "https://b.example/v1", APIKey: "b"}}
	s, err := New(cfg, st, nil, ps)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name, verb string, v url.Values, handle http.HandlerFunc) int {
		req := httptest.NewRequest(verb, "/", strings.NewReader(v.Encode()))
		req.SetPathValue("name", name)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		handle(rec, req)
		return rec.Code
	}
	if got := call("a", "POST", url.Values{"name": {"b"}}, s.handleEditProvider); got != 409 {
		t.Fatalf("rename collision: %d", got)
	}
	var wg sync.WaitGroup
	wg.Go(func() { call("b", "DELETE", nil, s.handleDeleteProvider) })
	for i := range 12 {
		wg.Go(func() { call("a", "POST", url.Values{"note": {fmt.Sprint(i)}}, s.handleUpdateNote) })
	}
	wg.Wait()
	disk, err := config.LoadProviders(cfg.ProvidersFile)
	if err != nil || len(disk) != 1 || disk[0] != s.ProvidersSnapshot()[0] {
		t.Fatalf("inconsistent committed state: %v", err)
	}
	fi, err := os.Stat(cfg.ProvidersFile)
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("configuration permissions: %v %v", fi, err)
	}
	cfg.ProvidersFile = filepath.Join(dir, "missing", "providers.json")
	if got := call("a", "POST", nil, s.handleToggleDisable); got != 500 || s.ProvidersSnapshot()[0].Disabled {
		t.Fatalf("failed write was published: %d", got)
	}
}

func TestObservedResponsesShapeDrivesBothStations(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultConfig()
	traces := []store.TraceRow{
		{TraceID: "auto", DetailJSON: []byte(`{"tool_required":false}`)},
		{TraceID: "required", DetailJSON: []byte(`{"tool_required":true}`)},
	}
	for i := range traces {
		r := &traces[i]
		r.Model = "grok-4.6"
		r.Endpoint = "responses"
		r.Stream = true
		r.HasTools = true
		r.ReceivedAt = time.Now()
		r.FinalStatus = "ok"
	}
	if err = st.InsertTraces(traces); err != nil {
		t.Fatal(err)
	}
	fake := func(jointWorks bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				if strings.HasSuffix(r.URL.Path, "/models") {
					io.WriteString(w, `{"data":[{"id":"grok-4.6"},{"id":"cold-model"}]}`)
				} else {
					io.WriteString(w, `{"platform":"new-api"}`)
				}
				return
			}
			var body struct {
				Stream   bool
				Tools    []any
				Input    json.RawMessage
				Messages []struct{ Content string }
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			if r.URL.Path == "/v1/chat/completions" {
				if body.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
					return
				}
				answer := "hi"
				for _, q := range checker.TestPromptPool {
					if len(body.Messages) > 0 && q.Prompt == body.Messages[0].Content {
						answer = fmt.Sprint(q.Expected)
					}
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
				return
			}
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				if len(body.Tools) > 0 && jointWorks {
					io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","name":"relay_echo","call_id":"c1","arguments":"{\"value\":\"ok\"}"}}`+"\n\n")
				} else {
					io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n")
				}
				io.WriteString(w, `data: {"type":"response.completed"}`+"\n\n")
				return
			}
			io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}]}`)
		}))
	}
	a, b := fake(true), fake(false)
	defer a.Close()
	defer b.Close()
	ps := []provider.Provider{{Name: "a", BaseURL: a.URL + "/v1", APIKey: "k"}, {Name: "b", BaseURL: b.URL + "/v1", APIKey: "k"}}
	eng := &checker.Engine{Client: a.Client(), MaxConcurrency: 2, MaxModelsPerProvider: 1}
	s, err := New(cfg, st, eng, ps)
	if err != nil {
		t.Fatal(err)
	}
	p := proxy.New(&cfg.Proxy, a.Client(), st)
	defer p.Traces().Stop()
	s.SetProxy(p)
	s.RunCheckAndStore(context.Background(), ps, "scheduled", checker.ModeFull)
	caps, err := st.GetAllCapabilities()
	if err != nil {
		t.Fatal(err)
	}
	for i, prov := range ps {
		dp, err := st.GetProviderByName(prov.Name)
		if err != nil {
			t.Fatal(err)
		}
		r := caps[dp.ID]["grok-4.6"]
		if r.ResponsesOptionalTools == nil || !*r.ResponsesOptionalTools || r.ResponsesStreamTools == nil || *r.ResponsesStreamTools != (i == 0) {
			t.Fatalf("wrong joint evidence for %s: %+v", prov.Name, r)
		}
	}
	candidates := p.Table().DebugSelection("grok-4.6", "responses", proxy.RequestRequirements{NeedsStreaming: true, NeedsTools: true, NeedsToolCall: true}, p.Stats(), p.Breakers())
	if len(candidates) != 1 || candidates[0].ProviderName != "a" {
		t.Fatalf("incorrect candidate count %d", len(candidates))
	}
	optional := p.Table().DebugSelection("grok-4.6", "responses", proxy.RequestRequirements{NeedsStreaming: true, NeedsTools: true}, p.Stats(), p.Breakers())
	if len(optional) != 2 || optional[0].MatchRank != 0 || optional[1].MatchRank != 0 {
		t.Fatal("required-tool evidence contaminated optional routing")
	}
	run, rows, err := st.CheckRun("latest")
	if err != nil || run.Status != "completed" || len(rows) != 2 {
		t.Fatalf("run %s with %d rows: %v", run.Status, len(rows), err)
	}
}
