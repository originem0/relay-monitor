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
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "localhost"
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
			req.RemoteAddr = "127.0.0.1:12345"
			req.Host = "localhost"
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

func TestRecoverPendingProviderCommitReplaysRenameIdempotently(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.json")
	dbPath := filepath.Join(dir, "monitor.db")
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := provider.Provider{Name: "old", BaseURL: "https://relay.example/v1", APIKey: "key"}
	id, err := st.BindProvider(old.Name, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProviders(path, []provider.Provider{old}); err != nil {
		t.Fatal(err)
	}
	next := old
	next.Name = "renamed"
	commit := pendingProviderCommit{
		Providers: []provider.Provider{next},
		Mutation:  providerMutation{Kind: "bind", OldName: old.Name, Provider: next},
	}
	data, err := json.Marshal(commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.AtomicWrite(pendingProviderPath(path), append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := RecoverProviderCommit(st, path); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := config.LoadProviders(path)
	if err != nil || len(loaded) != 1 || loaded[0].Name != next.Name {
		t.Fatalf("recovered file=%+v err=%v", loaded, err)
	}
	row, err := st.GetProviderByName(next.Name)
	if err != nil || row.ID != id {
		t.Fatalf("recovered provider=%+v err=%v, want id %d", row, err, id)
	}
	if _, err := os.Stat(pendingProviderPath(path)); !os.IsNotExist(err) {
		t.Fatalf("pending journal remains, err=%v", err)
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
				Stream     bool
				ToolChoice json.RawMessage `json:"tool_choice"`
				Input      json.RawMessage
				Messages   []struct{ Content string }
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
				var items []struct {
					Type   string
					CallID string `json:"call_id"`
					Output string
				}
				if len(body.Input) > 0 && body.Input[0] == '[' {
					if err := json.Unmarshal(body.Input, &items); err != nil {
						t.Error(err)
						return
					}
				}
				switch {
				case jointWorks && len(items) > 0 && items[len(items)-1].Type == "function_call_output":
					last := items[len(items)-1]
					var result map[string]string
					if last.CallID != "c1" || len(body.ToolChoice) != 0 || json.Unmarshal([]byte(last.Output), &result) != nil || result["pickup_code"] == "" {
						t.Error("invalid second turn")
						return
					}
					fmt.Fprintf(w, `data: {"type":"response.output_text.delta","delta":%q}`+"\n\n", result["pickup_code"])
				case jointWorks && string(body.ToolChoice) == `"required"`:
					io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","name":"lookup_pickup_code","call_id":"c1","arguments":"{\"order_id\":\"DEMO-214\"}"}}`+"\n\n")
				default:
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

func TestFingerprintUsesOnlyModelsFromLatestSuccessfulCheck(t *testing.T) {
	var catalogRequests, fingerprintRequests, deadSiteRequests atomic.Int32
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			catalogRequests.Add(1)
			http.Error(w, "catalog must not be fetched", http.StatusInternalServerError)
			return
		}
		fingerprintRequests.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("did not reuse verified chat endpoint: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"0"}}]}`)
	}))
	defer working.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadSiteRequests.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer dead.Close()

	st, err := store.New(filepath.Join(t.TempDir(), "fingerprint.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	providers := []provider.Provider{
		{Name: "working", BaseURL: working.URL + "/v1", APIKey: "k"},
		{Name: "dead", BaseURL: dead.URL + "/v1", APIKey: "k"},
	}
	ids := make(map[string]int64)
	for _, p := range providers {
		ids[p.Name], err = st.BindProvider(p.Name, p)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertCheckRun("previous-check", "full", "manual"); err != nil {
		t.Fatal(err)
	}
	workingRows := []store.CheckResultInput{
		{Model: "gpt-5.4", Vendor: "GPT", Status: "ok", Correct: true, ProbeFormat: "chat"},
		{Model: "gpt-5.5", Vendor: "GPT", Status: "ok", Correct: false},
		{Model: "claude-sonnet-4.6", Vendor: "Claude", Status: "error", ErrorMsg: "model unavailable"},
	}
	if err := st.ApplyProviderCheck("previous-check", ids["working"], workingRows, true, true, "ok", 50, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyProviderCheck("previous-check", ids["dead"], nil, false, true, "error", 0, "catalog unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := st.EndCheckRun("previous-check", "completed", 2, 2, 1, 1, "baseline"); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckRun("fingerprint-run", "fingerprint", "manual"); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	s, err := New(cfg, st, &checker.Engine{Client: working.Client()}, providers)
	if err != nil {
		t.Fatal(err)
	}
	defer s.StopJobs()
	s.runFingerprint(context.Background(), providers, "fingerprint-run")

	if got := catalogRequests.Load(); got != 0 {
		t.Fatalf("fingerprint fetched %d model catalogs", got)
	}
	if got := fingerprintRequests.Load(); got != 1 {
		t.Fatalf("fingerprint requests = %d, want 1 known-working model", got)
	}
	if got := deadSiteRequests.Load(); got != 0 {
		t.Fatalf("fingerprint contacted a provider with no working model %d times", got)
	}
	rows, err := st.GetLatestFingerprints()
	if err != nil || len(rows) != 1 || rows[0].ProviderName != "working" || rows[0].Model != "gpt-5.4" {
		t.Fatalf("unexpected fingerprint results %+v, %v", rows, err)
	}
	run, _, err := st.CheckRun("fingerprint-run")
	if err != nil || run.Status != "completed" || run.Models != 1 {
		t.Fatalf("fingerprint run %+v, %v", run, err)
	}
}

func TestEditClientCanDeferCheckAndOnboardingDoesNotPreflight(t *testing.T) {
	var calls atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer site.Close()
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(dir, "providers.json")
	s, err := New(cfg, st, &checker.Engine{Client: site.Client()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.StopJobs()
	post := func(path string, values url.Values) {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatalf("POST %s failed: %d", path, rec.Code)
		}
		s.jobs.Wait()
	}
	post("/api/v1/providers", url.Values{"name": {"site"}, "base_url": {site.URL}, "client_mode": {"auto"}, "api_key": {"test"}})
	if calls.Load() != 2 {
		t.Fatalf("auto-mode discovery should try both client profiles once, got %d requests", calls.Load())
	}
	post("/api/v1/providers/site/edit", url.Values{"client_mode": {"codex"}, "defer_check": {"1"}})
	ps, err := config.LoadProviders(cfg.ProvidersFile)
	if err != nil || len(ps) != 1 || ps[0].ClientMode != "codex" || s.ProvidersSnapshot()[0] != ps[0] || calls.Load() != 2 {
		t.Fatalf("deferred edit failed, calls=%d err=%v", calls.Load(), err)
	}
}

func TestDashboardObservationAndFingerprintPreview(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var ps []provider.Provider
	if err := st.InsertCheckRun("quick", "quick", "manual"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"catalog", "timeout", "wrong", "passed", "disabled"} {
		p := provider.Provider{Name: name, BaseURL: "https://" + name + ".example/v1", APIKey: "k", Disabled: name == "disabled", Pinned: name == "disabled" || name == "timeout"}
		ps = append(ps, p)
		id, err := st.BindProvider(name, p)
		if err != nil {
			t.Fatal(err)
		}
		var results []store.CheckResultInput
		status, msg := "down", ""
		switch name {
		case "timeout":
			status, msg = "error", "Get request: context deadline exceeded"
		case "wrong", "passed", "disabled":
			results = []store.CheckResultInput{{Model: "m", Status: "ok", ProbeFormat: "responses-stream", Correct: name != "wrong"}}
			if name != "wrong" {
				status = "ok"
			}
		}
		if err = st.ApplyProviderCheck("quick", id, results, false, false, status, 0, msg); err != nil {
			t.Fatal(err)
		}
	}
	if err = st.FinishCheckRun("quick", 5, 3, 3, 2, ""); err != nil {
		t.Fatal(err)
	}
	s, err := New(config.DefaultConfig(), st, nil, ps)
	if err != nil {
		t.Fatal(err)
	}
	defer s.StopJobs()
	for path, parts := range map[string][]string{
		"/":            {`data-group="catalog"`, `data-group="error"`, "目录超时", `data-group="failed"`, `data-group="passed"`, `data-group="disabled"`, "仅查目录", "</html>"},
		"/fingerprint": {"入选 1 / 5 站", "最多 11 次请求", "Responses · 流式", "上次巡检异常", "上次未测对话模型", "上次无通过模型", "已禁用", "</html>"},
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "localhost"
		r.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, r)
		for _, part := range parts {
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), part) {
				t.Errorf("%s missing %q (status %d)", path, part, rec.Code)
			}
		}
		if path == "/" {
			cards := strings.Split(rec.Body.String(), `data-name="`)
			if len(cards) < 3 || !strings.HasPrefix(cards[1], `timeout"`) || !strings.HasPrefix(cards[2], `disabled"`) {
				t.Error("expected both pinned stations first, enabled before disabled")
			}
		}
	}
}

func TestDisabledProviderPinInHeader(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "Embedding&Reranker", BaseURL: "https://example.test/v1", APIKey: "test", Disabled: true}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyProviderCheck("catalog", id, nil, true, true, noChatModelsStatus, 0, ""); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(dir, "providers.json")
	s, err := New(cfg, st, nil, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	defer s.StopJobs()
	h := s.handler()
	request := func(method, path string) string {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Host, req.RemoteAddr = "localhost", "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d", method, path, rec.Code)
		}
		return rec.Body.String()
	}
	for _, pinned := range []bool{false, true} {
		body := request(http.MethodGet, "/provider/"+p.Name)
		header, _, found := strings.Cut(body, `class="provider-hero"`)
		if !found || strings.Count(body, `/pin"`) != 1 || !strings.Contains(header, `/pin"`) ||
			!strings.Contains(header, "置顶") || strings.Contains(header, "取消置顶") != pinned {
			t.Fatalf("expected a single pin button in the header, pinned=%t", pinned)
		}
		request(http.MethodPost, "/api/v1/providers/"+p.Name+"/pin")
		if got := s.ProvidersSnapshot()[0]; got.Pinned == pinned || !got.Disabled {
			t.Fatalf("unexpected state after toggle: pinned=%t disabled=%t", got.Pinned, got.Disabled)
		}
	}
}
