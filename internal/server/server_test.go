package server

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

func boolPtr(v bool) *bool {
	return &v
}

func TestNewParsesClientModeTemplates(t *testing.T) {
	if _, err := New(config.DefaultConfig(), nil, nil, nil); err != nil {
		t.Fatalf("New failed to parse templates: %v", err)
	}
}

func TestAdminPasswordRejectsRemotePlainHTTP(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "secret"
	called := false
	h := adminHandler(cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://dashboard.example/", nil)
	req.RemoteAddr = "203.0.113.10:4000"
	req.SetBasicAuth("admin", cfg.AdminPassword)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || called {
		t.Fatalf("remote plain HTTP status=%d handlerCalled=%v, want forbidden before handler", rec.Code, called)
	}

	cfg.ExternalURL = "https://dashboard.example"
	h = adminHandler(cfg, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req = httptest.NewRequest(http.MethodGet, "http://dashboard.example/", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	req.SetBasicAuth("admin", cfg.AdminPassword)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("loopback HTTPS reverse proxy status=%d, want 204", rec.Code)
	}
}

func TestProviderPagesShowRecentQuickCheck(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "relay", BaseURL: "https://relay.example/v1", APIKey: "test"}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckRun("full-test", "full", "scheduled"); err != nil {
		t.Fatal(err)
	}
	full := []store.CheckResultInput{
		{Model: "full-model", Vendor: "Other", Status: "error", ErrorMsg: "old failure"},
		{Model: "quick-model", Vendor: "Other", Status: "error", ErrorMsg: "failure before quick check"},
	}
	if err := st.ApplyProviderCheckEx("full-test", id, full, time.Now().Add(-time.Hour), true, true, false, true, "down", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckRun("quick-test", "quick", "scheduled"); err != nil {
		t.Fatal(err)
	}
	quick := []store.CheckResultInput{{Model: "quick-model", Vendor: "Other", Status: "ok", Correct: true}}
	if err := st.ApplyProviderCheckEx("quick-test", id, quick, time.Now(), false, false, false, false, "ok", 100, ""); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	srv, err := New(cfg, st, nil, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	handler := srv.handler()
	checkQuickRow := func(body, label string) {
		t.Helper()
		const model = `data-name="quick-model"`
		_, rest, _ := strings.Cut(body, model)
		row, _, _ := strings.Cut(rest, "</tr>")
		if strings.Count(body, model) != 1 || !strings.Contains(row, ">quick-model</td>") ||
			!strings.Contains(row, "回答正确") || !strings.Contains(row, ">"+label+"</span>") ||
			strings.Contains(body, "failure before quick check") {
			t.Errorf("want one successful quick-model row marked %q in place of its old failure, got %s", label, row)
		}
	}
	for path, want := range map[string][]string{
		"/":               {"最近巡检", "快检", "1/1 正确", "全量结果"},
		"/provider/relay": {"最近巡检", "快检", "1/1 正确", "quick-model", "full-model", "old failure"},
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetBasicAuth("admin", cfg.AdminPassword)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, rec.Code)
		}
		for _, value := range want {
			if !strings.Contains(rec.Body.String(), value) {
				t.Errorf("%s is missing %q", path, value)
			}
		}
		if path == "/provider/relay" {
			checkQuickRow(rec.Body.String(), "本轮快检")
		}
	}
	if err := st.InsertCheckRun("catalog-only", "quick", "scheduled"); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyProviderCheckEx("catalog-only", id, nil, time.Now().Add(time.Second), false, false, false, false, "down", 0, ""); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/provider/relay", nil)
	req.SetBasicAuth("admin", cfg.AdminPassword)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "已读取目录，本轮未测模型") {
		t.Fatal("missing catalog-only check summary")
	}
	checkQuickRow(rec.Body.String(), "快检")
	models, err := st.GetProviderResults(id)
	if err != nil || len(models) != 2 || models[1].Model != "quick-model" || models[1].ErrorMsg != "failure before quick check" {
		t.Fatalf("quick check changed the routing snapshot: %v, %v", models, err)
	}
}

func TestProviderShowsSavedDiagnosticsAndRecordsLocalClientResult(t *testing.T) {
	var upstreamRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "Agent Router", BaseURL: upstream.URL + "/v1", APIKey: "sample-private-key", ClientMode: provider.ClientModeAuto, UseOutboundProxy: true}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	const run = "directory-failed"
	message := "claude_code: Auth failed (401): unauthorized client detected; codex: Auth failed (401): invalid token " + p.APIKey
	if err := st.InsertCheckRun(run, "full", "manual"); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyProviderCheckEx(run, id, nil, time.Now(), false, false, true, true, "error", 0, message); err != nil {
		t.Fatal(err)
	}
	if err := st.EndCheckRun(run, "completed", 1, 0, 0, 0, p.Name+": "+message); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	cfg.ProvidersFile = filepath.Join(dir, "providers.json")
	cfg.OutboundProxyURL = "http://127.0.0.1:10809"
	srv, err := New(cfg, st, &checker.Engine{Client: upstream.Client()}, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.handler()
	request := func(method, path string, values url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
		req.SetBasicAuth("admin", cfg.AdminPassword)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "localhost"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	path := "/provider/" + url.PathEscape(p.Name)
	page := request(http.MethodGet, path, nil)
	body := page.Body.String()
	if page.Code != http.StatusOK || strings.Count(body, "<td>401</td>") != 2 || strings.Contains(body, p.APIKey) ||
		!strings.Contains(body, "GET "+upstream.URL+"/v1/models") || !strings.Contains(body, `href="/checks/`+run+`"`) ||
		!strings.Contains(body, "unauthorized client detected") || !strings.Contains(body, "invalid token [redacted]") {
		t.Fatal("provider page must show both saved 401s and their source with credentials redacted")
	}

	comparePath := "/api/v1/providers/" + url.PathEscape(p.Name) + "/client-comparison"
	if rec := request(http.MethodPost, comparePath, url.Values{"client": {"codex"}, "model": {"gpt-test"}, "result": {"available"}}); rec.Code != http.StatusOK {
		t.Fatalf("save local comparison: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodPost, "/api/v1/providers/"+url.PathEscape(p.Name)+"/note", url.Values{"note": {"unrelated"}}); rec.Code != http.StatusOK {
		t.Fatalf("save provider after recording comparison: %d %s", rec.Code, rec.Body.String())
	}
	body = request(http.MethodGet, path, nil).Body.String()
	if !strings.Contains(body, `value="available" selected`) || !strings.Contains(body, `value="gpt-test"`) || upstreamRequests.Load() != 0 {
		t.Fatal("showing diagnostics or recording a local result must rely on local state")
	}
}

func TestProviderLoadsNonChatModelsOnDemand(t *testing.T) {
	var reads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("unexpected catalog request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reads.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"BAAI/bge-m3","kind":"embedding"},{"id":"cloudflare/clef","kind":"decision"},{"id":"legacy-chat"}]}`)
	}))
	defer upstream.Close()
	st, err := store.New(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "Embedding&Reranker", BaseURL: upstream.URL + "/v1", APIKey: "sample-secret"}
	if _, err := st.BindProvider(p.Name, p); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	srv, err := New(cfg, st, &checker.Engine{Client: upstream.Client()}, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	handler := srv.handler()
	request := func(path string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if authenticated {
			req.SetBasicAuth("admin", cfg.AdminPassword)
			req.RemoteAddr = "127.0.0.1:12345"
			req.Host = "localhost"
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	path := "/provider/" + url.PathEscape(p.Name)
	page := request(path, true)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "显示非对话模型") || reads.Load() != 0 {
		t.Fatal("initial provider page should present the optional catalog without fetching it")
	}
	if rejected := request(path+"/non-chat-models", false); rejected.Code != http.StatusUnauthorized || reads.Load() != 0 {
		t.Fatal("catalog requests must go through administrator authentication")
	}
	rec := request(path+"/non-chat-models", true)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || reads.Load() != 1 || !strings.Contains(body, "<td>BAAI/bge-m3</td><td>embedding</td>") ||
		!strings.Contains(body, "<td>cloudflare/clef</td><td>decision</td>") || strings.Contains(body, "legacy-chat") || strings.Contains(body, p.APIKey) {
		t.Fatalf("unexpected non-chat catalog response, status %d", rec.Code)
	}
}

func TestDashboardWithoutChangeFeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "monitor.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE events (provider TEXT, message TEXT, read BOOLEAN DEFAULT 0, created_at DATETIME DEFAULT CURRENT_TIMESTAMP);
		INSERT INTO events(provider,message) VALUES('relay','legacy-feed-entry')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "relay", BaseURL: "https://example.test/v1", APIKey: "test", AccessToken: "test", QuotaPerUSD: 100}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	quota := 500.0
	if err := st.ObserveBalance(id, &quota, ""); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	srv, err := New(cfg, st, nil, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.handler()
	request := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.SetBasicAuth("admin", cfg.AdminPassword)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range []string{"/", "/models"} {
		rec := request("GET", path)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "最近检测") {
			t.Fatalf("failed to render %s: %d", path, rec.Code)
		}
		for _, marker := range []string{"最近变更", "未读变更", "全部已读", "legacy-feed-entry", "/api/v1/events/read"} {
			if strings.Contains(body, marker) {
				t.Errorf("%s contains %q", path, marker)
			}
		}
		if path == "/" && !strings.Contains(body, `class="stat-value low-balance">$5.00`) {
			t.Error("missing low balance on the provider card")
		}
	}
	if rec := request("POST", "/api/v1/events/read"); rec.Code != http.StatusNotFound {
		t.Fatalf("retired route returned %d", rec.Code)
	}
}

func TestHandleProviderUsesStoredSnapshotWithoutCallingUpstream(t *testing.T) {
	var upstreamHits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&upstreamHits, 1)
		time.Sleep(2 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"live-model"}]}`))
	}))
	defer upstream.Close()

	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()
	providerID, err := st.UpsertProvider("slow-relay", upstream.URL+"/v1", "chat", "unknown")
	if err != nil {
		t.Fatalf("upsert provider: %v", err)
	}
	if err := st.ApplyProviderCheck("run-1", providerID, []store.CheckResultInput{{
		Model: "stored-model", Vendor: "GPT", Status: "ok", Correct: true, LatencyMs: 100,
	}}, true, true, "ok", 100, ""); err != nil {
		t.Fatalf("seed current result: %v", err)
	}

	srv, err := New(config.DefaultConfig(), st, &checker.Engine{Client: upstream.Client()}, []provider.Provider{{
		Name: "slow-relay", BaseURL: upstream.URL + "/v1", APIKey: "secret",
	}})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/provider/slow-relay", nil)
	req.SetPathValue("name", "slow-relay")
	rec := httptest.NewRecorder()

	started := time.Now()
	srv.handleProvider(rec, req)
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("provider page blocked for %v", elapsed)
	}
	if got := atomic.LoadInt32(&upstreamHits); got != 0 {
		t.Fatalf("provider page made %d upstream requests", got)
	}
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "stored-model") {
		t.Fatalf("unexpected response %d: %s", rec.Code, rec.Body.String())
	}
	before, results, found := strings.Cut(body, `id="provider-model-results"`)
	if !found || !strings.Contains(before, `id="provider-editor"`) || !strings.Contains(before, "显示非对话模型") ||
		!strings.Contains(results, "stored-model") || strings.Contains(results, "<section") {
		t.Fatal("model detection results should be the last section, after all provider settings")
	}
}

func TestModelsPageLoadsDetailsAndCredentialsOnDemand(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()
	providerID, err := st.UpsertProvider("relay-a", "https://relay.example/v1", "chat", "unknown")
	if err != nil {
		t.Fatalf("upsert provider: %v", err)
	}
	if err := st.ApplyProviderCheck("run-1", providerID, []store.CheckResultInput{{
		Model: "gpt-test", Vendor: "GPT", Status: "ok", Correct: true, LatencyMs: 100,
	}}, true, true, "ok", 100, ""); err != nil {
		t.Fatalf("seed current result: %v", err)
	}

	const secret = "key-must-not-be-in-models-page"
	srv, err := New(config.DefaultConfig(), st, nil, []provider.Provider{{
		Name: "relay-a", BaseURL: "https://relay.example/v1", APIKey: secret,
	}})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	pageRec := httptest.NewRecorder()
	srv.handleModels(pageRec, httptest.NewRequest(http.MethodGet, "/models", nil))
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "gpt-test") ||
		!strings.Contains(pageRec.Body.String(), "模型与站点") || !strings.Contains(pageRec.Body.String(), `id="model-search"`) ||
		!strings.Contains(pageRec.Body.String(), `id="models-empty"`) {
		t.Fatalf("unexpected models page %d: %s", pageRec.Code, pageRec.Body.String())
	}
	if strings.Contains(pageRec.Body.String(), secret) || strings.Contains(pageRec.Body.String(), "data-apikey") {
		t.Fatal("models page embedded provider credentials")
	}
	if strings.Contains(pageRec.Body.String(), `data-provider="relay-a"`) {
		t.Fatal("models page eagerly rendered provider detail rows")
	}

	detailRec := httptest.NewRecorder()
	srv.handleModelProviders(detailRec, httptest.NewRequest(http.MethodGet, "/models/providers?model=gpt-test", nil))
	if detailRec.Code != http.StatusOK || !strings.Contains(detailRec.Body.String(), "relay-a") {
		t.Fatalf("unexpected detail response %d: %s", detailRec.Code, detailRec.Body.String())
	}
	if strings.Contains(detailRec.Body.String(), secret) {
		t.Fatal("detail fragment embedded provider credentials")
	}

	configReq := httptest.NewRequest(http.MethodGet, "/api/v1/providers/relay-a/config", nil)
	configReq.SetPathValue("name", "relay-a")
	configRec := httptest.NewRecorder()
	srv.handleGetProviderConfig(configRec, configReq)
	if configRec.Code != http.StatusOK || strings.Contains(configRec.Body.String(), secret) || !strings.Contains(configRec.Body.String(), "https://relay.example/v1") {
		t.Fatalf("unexpected config response %d: %s", configRec.Code, configRec.Body.String())
	}
	if configRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("credential response is cacheable")
	}
}

func TestHeaderOverrideRejectsInjection(t *testing.T) {
	if !isValidHeaderOverride("codex_cli_rs/9.9.9") {
		t.Fatal("valid header override rejected")
	}
	if isValidHeaderOverride("ok\r\nX-Evil: injected") {
		t.Fatal("CRLF header injection accepted")
	}
}

func TestSelectCapabilityProbeTargetsPrioritizesResponsesHotModels(t *testing.T) {
	prov := provider.Provider{Name: "relay", APIFormat: "chat"}
	results := []checker.TestResult{
		{Model: "gpt-5.2-codex", Correct: true, LatencyMs: 1200},
		{Model: "gpt-5.3-codex", Correct: true, LatencyMs: 1100},
		{Model: "claude-3.7-sonnet", Correct: true, LatencyMs: 800},
		{Model: "gpt-5.4", Correct: true, LatencyMs: 1500},
	}

	targets := selectCapabilityProbeTargets(prov, results, nil, nil, 3)
	if len(targets) != 3 {
		t.Fatalf("expected 3 targets, got %d", len(targets))
	}
	if targets[0].Result.Model != "gpt-5.4" {
		t.Fatalf("expected gpt-5.4 to be first, got %s", targets[0].Result.Model)
	}
	for _, target := range targets {
		if target.Result.Model == "claude-3.7-sonnet" {
			t.Fatalf("chat-only model should not outrank missing responses targets: %+v", targets)
		}
	}
}

func TestSelectCapabilityProbeTargetsSkipsFreshCapabilities(t *testing.T) {
	now := time.Now()
	prov := provider.Provider{Name: "relay", APIFormat: "chat"}
	results := []checker.TestResult{
		{Model: "claude-3.7-sonnet", Correct: true, LatencyMs: 700},
		{Model: "o4-mini", Correct: true, LatencyMs: 900},
		{Model: "gpt-5.4", Correct: true, LatencyMs: 1000},
	}
	existing := []store.CapabilityRow{
		{
			Model:              "gpt-5.4",
			Streaming:          boolPtr(true),
			ToolUse:            boolPtr(true),
			ChatTestedAt:       sql.NullTime{Time: now, Valid: true},
			ResponsesBasic:     boolPtr(true),
			ResponsesStreaming: boolPtr(true),
			ResponsesToolUse:   boolPtr(true),
			ResponsesTestedAt:  sql.NullTime{Time: now, Valid: true},
		},
		{
			Model:        "o4-mini",
			Streaming:    boolPtr(true),
			ToolUse:      boolPtr(true),
			ChatTestedAt: sql.NullTime{Time: now, Valid: true},
		},
	}

	targets := selectCapabilityProbeTargets(prov, results, existing, nil, 1)
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if targets[0].Result.Model != "o4-mini" {
		t.Fatalf("expected o4-mini to be selected, got %s", targets[0].Result.Model)
	}
	if !targets[0].NeedResponses {
		t.Fatalf("expected o4-mini to require responses probe")
	}
}

func TestSelectCapabilityProbeTargetsResolvesCLIAutoPerModel(t *testing.T) {
	prov := provider.Provider{Name: "cli", ClientMode: provider.ClientModeAuto}
	targets := selectCapabilityProbeTargets(prov, []checker.TestResult{
		{Model: "gpt-5.6-sol", Correct: true},
		{Model: "sonnet5", Correct: true},
	}, nil, nil, 0)
	if len(targets) != 2 {
		t.Fatalf("targets = %#v", targets)
	}
	byModel := map[string]capabilityProbeTarget{}
	for _, target := range targets {
		byModel[target.Result.Model] = target
	}
	if !byModel["gpt-5.6-sol"].NeedResponses || byModel["gpt-5.6-sol"].NeedChat {
		t.Fatalf("unexpected Codex target: %#v", byModel["gpt-5.6-sol"])
	}
	if !byModel["sonnet5"].NeedChat || byModel["sonnet5"].NeedResponses {
		t.Fatalf("unexpected Claude target: %#v", byModel["sonnet5"])
	}
}

func TestSummarizeProviderResultsCountsOKSeparately(t *testing.T) {
	summary := summarizeProviderResults([]checker.TestResult{
		{Model: "m1", Status: "ok", Correct: true},
		{Model: "m2", Status: "ok", Correct: false},
		{Model: "m3", Status: "error", Correct: false},
	}, "")

	if summary.Models != 3 {
		t.Fatalf("models = %d, want 3", summary.Models)
	}
	if summary.OK != 2 {
		t.Fatalf("ok = %d, want 2", summary.OK)
	}
	if summary.Correct != 1 {
		t.Fatalf("correct = %d, want 1", summary.Correct)
	}
	if summary.Status != "down" {
		t.Fatalf("status = %s, want down", summary.Status)
	}
}

func TestAuthoritativeProviderStateRejectsPartialFullRun(t *testing.T) {
	replaceCurrent, updateProvider := authoritativeProviderState(checker.ModeFull, &checker.ProviderResult{
		Provider:      "relay",
		ModelsFound:   3,
		ModelsPlanned: 3,
		Results: []checker.TestResult{
			{Model: "m1", Status: "ok", Correct: true},
			{Model: "m2", Status: "ok", Correct: true},
		},
	})
	if replaceCurrent || updateProvider {
		t.Fatalf("partial full run should not mutate current state: replace=%v update=%v", replaceCurrent, updateProvider)
	}
}

// A per-provider cap makes ModelsPlanned smaller than ModelsFound. Such a run
// still covers everything it tracks, so it stays authoritative — otherwise
// capping would freeze the snapshot forever and every row would age out at 48h.
func TestAuthoritativeProviderStateAcceptsCappedRun(t *testing.T) {
	replaceCurrent, updateProvider := authoritativeProviderState(checker.ModeFull, &checker.ProviderResult{
		Provider:      "relay",
		ModelsFound:   276,
		ModelsPlanned: 2,
		Results: []checker.TestResult{
			{Model: "m1", Status: "ok", Correct: true},
			{Model: "m2", Status: "ok", Correct: true},
		},
	})
	if !replaceCurrent || !updateProvider {
		t.Fatalf("capped run should be authoritative: replace=%v update=%v", replaceCurrent, updateProvider)
	}
}

func TestAuthoritativeProviderStateTreatsProviderLevelFailureAsNonDestructive(t *testing.T) {
	replaceCurrent, updateProvider := authoritativeProviderState(checker.ModeFull, &checker.ProviderResult{
		Provider: "relay",
		Error:    "fetch models failed",
	})
	// Provider-level failures (DNS, connection, auth) should update the provider's status
	// but NOT clear current_results — transient failures shouldn't evict verified models.
	if replaceCurrent {
		t.Fatalf("provider-level failure should NOT clear current snapshot: replace=%v", replaceCurrent)
	}
	if !updateProvider {
		t.Fatalf("provider-level failure should update provider status: update=%v", updateProvider)
	}
}

// Dashboard reads of the in-memory provider list must not race with handlers
// that mutate provider fields in place. Run with -race: the detector is the
// assertion here.
func TestProviderListAccessIsRaceFree(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(t.TempDir(), "providers.json")
	srv, err := New(cfg, st, nil, []provider.Provider{
		{Name: "relay-a", BaseURL: "https://a.example/v1", APIKey: "k1", Note: "initial"},
		{Name: "relay-b", BaseURL: "https://b.example/v1", APIKey: "k2"},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv.handleDashboard(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		}()
		go func(i int) {
			defer wg.Done()
			form := url.Values{"note": {fmt.Sprintf("note-%d", i)}}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/providers/relay-a/note", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetPathValue("name", "relay-a")
			srv.handleUpdateNote(httptest.NewRecorder(), req)
		}(i)
	}
	wg.Wait()
}

// A manual single-provider check must not run concurrently with a full check:
// both write the same provider's current_results and rebuild the routing table.
func TestTriggerSingleCheckConflictsWithRunningCheck(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()

	srv, err := New(config.DefaultConfig(), st, &checker.Engine{Client: http.DefaultClient}, []provider.Provider{
		{Name: "relay-a", BaseURL: "https://a.example/v1", APIKey: "k1"},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.mu.Lock()
	srv.isChecking = true
	srv.mu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/check/trigger/relay-a", nil)
	req.SetPathValue("name", "relay-a")
	rec := httptest.NewRecorder()
	srv.handleTriggerSingleCheck(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 while a check is running", rec.Code)
	}
}

func TestDisabledProviderOmitsCheckAction(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "Embedding&Reranker", BaseURL: "https://example.test/v1", APIKey: "test", Disabled: true}
	if _, err := st.BindProvider(p.Name, p); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AdminPassword = "test-admin"
	srv, err := New(cfg, st, nil, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	path := url.PathEscape(p.Name)
	request := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.SetBasicAuth("admin", cfg.AdminPassword)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, req)
		return rec
	}
	page := request(http.MethodGet, "/provider/"+path)
	_, afterButtonID, found := strings.Cut(page.Body.String(), `id="btn-test-provider"`)
	attributes, _, _ := strings.Cut(afterButtonID, ">")
	if page.Code != http.StatusOK || !found || !strings.Contains(attributes, "disabled") || strings.Contains(attributes, "hx-post") ||
		!strings.Contains(page.Body.String(), "启用检测后可测试本站") {
		t.Fatal("disabled station must show an unavailable check button and explain how to enable it")
	}
	trigger := request(http.MethodPost, "/api/v1/check/trigger/"+path)
	if trigger.Code != http.StatusConflict || strings.TrimSpace(trigger.Body.String()) != "站点已禁用" {
		t.Fatalf("disabled station check returned %d %s", trigger.Code, trigger.Body.String())
	}
}

// The scheduler's check callback calls ProvidersSnapshot on every tick rather
// than closing over the slice passed to New. This test locks the half of that
// contract that lives here: mutations made through the handlers must be visible
// in the snapshot. Without it, scheduled checks ran against a boot-time copy —
// using revoked credentials and skipping stations added after startup, which
// then expired out of current_results 48h later and never came back.
func TestProvidersSnapshotReflectsLiveMutations(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(t.TempDir(), "providers.json")
	srv, err := New(cfg, st, nil, []provider.Provider{
		{Name: "relay-a", BaseURL: "https://a.example/v1", APIKey: "old-key"},
		{Name: "relay-b", BaseURL: "https://b.example/v1", APIKey: "k2"},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	// A rotated credential must reach the next scheduled check.
	form := url.Values{"api_key": {"rotated-key"}}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/providers/relay-a/edit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("name", "relay-a")
	editRec := httptest.NewRecorder()
	srv.handleEditProvider(editRec, req)
	if editRec.Code != http.StatusOK {
		t.Fatalf("edit provider failed: %d %s", editRec.Code, editRec.Body.String())
	}

	// A deleted station must stop being checked.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/providers/relay-b", nil)
	delReq.SetPathValue("name", "relay-b")
	srv.handleDeleteProvider(httptest.NewRecorder(), delReq)

	snapshot := srv.ProvidersSnapshot()
	if len(snapshot) != 1 {
		t.Fatalf("snapshot has %d providers, want 1 after delete: %+v", len(snapshot), snapshot)
	}
	if snapshot[0].Name != "relay-a" {
		t.Fatalf("snapshot kept the wrong provider: %s", snapshot[0].Name)
	}
	if snapshot[0].APIKey != "rotated-key" {
		t.Fatalf("APIKey = %q, want the rotated value visible to the scheduler", snapshot[0].APIKey)
	}
}

// Editing a provider with a partial form must not wipe fields the form
// didn't include — only submitted fields change.
func TestEditProviderPartialFormPreservesUnsubmittedFields(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(t.TempDir(), "providers.json")
	srv, err := New(cfg, st, nil, []provider.Provider{{
		Name: "relay-a", BaseURL: "https://a.example/v1", APIKey: "k1",
		AccessToken: "tok-keep", CodexUserAgent: "codex_cli_rs/1.0", CodexOriginator: "codex",
		Note: "keep-note", Priority: 1.5,
	}})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	form := url.Values{"note": {"new-note"}}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/providers/relay-a/edit", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("name", "relay-a")
	rec := httptest.NewRecorder()
	srv.handleEditProvider(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	got := srv.findProvider("relay-a")
	if got == nil {
		t.Fatal("provider disappeared")
	}
	if got.Note != "new-note" {
		t.Fatalf("Note = %q, want submitted value applied", got.Note)
	}
	if got.AccessToken != "tok-keep" {
		t.Fatalf("AccessToken = %q, want preserved", got.AccessToken)
	}
	if got.CodexUserAgent != "codex_cli_rs/1.0" {
		t.Fatalf("CodexUserAgent = %q, want preserved", got.CodexUserAgent)
	}
	if got.CodexOriginator != "codex" {
		t.Fatalf("CodexOriginator = %q, want preserved", got.CodexOriginator)
	}
	if got.Priority != 1.5 {
		t.Fatalf("Priority = %v, want preserved", got.Priority)
	}
}
