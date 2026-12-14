package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// slowRelay serves a model catalog and answers chat requests, invoking hangup
// once the Nth chat request arrives so a test can simulate the client giving up
// mid-check.
func slowRelay(t *testing.T, models []string, hangupAfter int, hangup func()) *httptest.Server {
	t.Helper()
	var chats atomic.Int32
	var once sync.Once
	seenModels := make(map[string]bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			data := make([]map[string]string, len(models))
			for i, m := range models {
				data[i] = map[string]string{"id": m}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !seenModels[body.Model] {
			seenModels[body.Model] = true
			if int(chats.Add(1)) >= hangupAfter && hangup != nil {
				once.Do(hangup)
			}
		}
		answer := "42"
		if len(body.Messages) > 0 {
			for _, q := range checker.TestPromptPool {
				if body.Messages[len(body.Messages)-1].Content == q.Prompt {
					answer = fmt.Sprint(q.Expected)
					break
				}
			}
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func currentResultCount(t *testing.T, st *store.Store, providerName string) int {
	t.Helper()
	rows, err := st.GetLatestResults()
	if err != nil {
		t.Fatalf("get latest results: %v", err)
	}
	n := 0
	for _, r := range rows {
		if r.ProviderName == providerName {
			n++
		}
	}
	return n
}

// waitForCheckIdle blocks until the server's check flag clears, so a test can
// assert on what an asynchronous check persisted.
func waitForCheckIdle(t *testing.T, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		running := srv.isChecking
		srv.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("check never finished")
}

// A manual single-provider check must survive the client hanging up.
//
// The dashboard sits behind Cloudflare, which kills an HTTP request at 100s.
// A station with a few dozen models takes minutes — one real relay needed 430s
// for 36 models — so the browser was always cut off first. The handler passed
// r.Context() into the engine, so that cancellation aborted the model loop
// partway; the resulting partial run was then (correctly) refused as
// non-authoritative, leaving current_results and the provider's status
// untouched. Nothing was written, nothing was reported, and the click looked
// like it did nothing at all.
func TestTriggerSingleCheckSurvivesClientDisconnect(t *testing.T) {
	models := []string{"relay-m1", "relay-m2", "relay-m3", "relay-m4", "relay-m5", "relay-m6"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Hang up as soon as the third model is being tested — exactly what a
	// client-side timeout does midway through a long check.
	upstream := slowRelay(t, models, 3, cancel)

	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.ProvidersFile = filepath.Join(t.TempDir(), "providers.json")
	srv, err := New(cfg, st, &checker.Engine{Client: upstream.Client()}, []provider.Provider{{
		Name: "slow-relay", BaseURL: upstream.URL + "/v1", APIKey: "k",
	}})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/check/trigger/slow-relay", nil).WithContext(ctx)
	req.SetPathValue("name", "slow-relay")
	rec := httptest.NewRecorder()
	srv.handleTriggerSingleCheck(rec, req)

	// The reply must land immediately — holding the request open for the whole
	// run could never survive a 100s edge timeout.
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 accepted", rec.Code)
	}

	waitForCheckIdle(t, srv)

	if got := currentResultCount(t, st, "slow-relay"); got != len(models) {
		t.Fatalf("current_results has %d rows, want %d — the check was lost when the client disconnected",
			got, len(models))
	}

	dp, err := st.GetProviderByName("slow-relay")
	if err != nil || dp == nil {
		t.Fatalf("provider row missing: %v", err)
	}
	// Schema default is 'unknown'; anything else means the run was adopted and
	// wrote the station's state. (Health stays 0 here — the stub upstream answers
	// the probe wrongly on purpose, which is a truthful "down".)
	if dp.Status == "unknown" {
		t.Fatalf("provider state never updated: status=%q health=%v", dp.Status, dp.Health)
	}
}

func TestFullCheckWithOnlyNonChatModelsReplacesSnapshot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"BAAI/bge-m3","kind":"embedding"},{"id":"cloudflare/clef","kind":"decision"}]}`)
			return
		}
		if r.Method == http.MethodPost {
			t.Errorf("unexpected inference request to %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()
	st, err := store.New(filepath.Join(t.TempDir(), "relay-monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "relay", BaseURL: upstream.URL + "/v1", APIKey: "k"}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckRun("previous", "full", "manual"); err != nil {
		t.Fatal(err)
	}
	old := []store.CheckResultInput{{Model: "BAAI/bge-m3", Vendor: "Other", Status: "error", ErrorMsg: "HTTP 404"}}
	if err := st.ApplyProviderCheckEx("previous", id, old, time.Now(), true, true, false, true, "down", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.EndCheckRun("previous", "completed", 1, 1, 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	srv, err := New(config.DefaultConfig(), st, &checker.Engine{Client: upstream.Client()}, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	srv.RunCheckAndStore(context.Background(), []provider.Provider{p}, "manual", checker.ModeFull)
	state, err := st.GetProviderByName(p.Name)
	if err != nil || state.Status != noChatModelsStatus || state.LastError != "" || currentResultCount(t, st, p.Name) != 0 {
		t.Fatalf("non-chat directory should replace the old snapshot: %+v, %v", state, err)
	}
	run, _, err := st.CheckRun("latest")
	if err != nil || run.Status != "completed" || !strings.Contains(run.Summary, "无可巡检的对话模型") {
		t.Fatalf("unexpected run result: %+v, %v", run, err)
	}
}

// When a run really is partial, the summary must say so instead of rendering the
// usual success line — the old handler reported "N/M correct" for a run whose
// results it had just thrown away.
func TestSingleCheckSummaryFlagsDiscardedRun(t *testing.T) {
	pr := &checker.ProviderResult{
		Provider: "relay", ModelsFound: 36, ModelsPlanned: 36,
		Results: []checker.TestResult{{Model: "m1", Status: "ok", Correct: true}},
	}
	summary := summarizeProviderResults(pr.Results, pr.Error)

	discarded := singleCheckSummaryText("relay", pr, summary, false)
	if !strings.Contains(discarded, "未采纳") {
		t.Fatalf("discarded run not flagged: %s", discarded)
	}
	if !strings.Contains(discarded, "36") || !strings.Contains(discarded, "1/") {
		t.Fatalf("discarded run should report how far it got: %s", discarded)
	}

	adopted := singleCheckSummaryText("relay", pr, summary, true)
	if strings.Contains(adopted, "未采纳") || !strings.Contains(adopted, "正确") {
		t.Fatalf("adopted run should render the normal success line: %s", adopted)
	}
}

// An expired snapshot is not the same as a station that was never checked. The
// 48h sweep empties current_results, zeroing CheckedAt, and the card used to
// render that as "未检测" — indistinguishable from a station the scheduler had
// genuinely skipped.
func TestProviderCardDistinguishesExpiredFromNeverChecked(t *testing.T) {
	never := ProviderCard{Status: "unknown"}
	if got := never.CheckedLabel(); got != "未检测" {
		t.Fatalf("never-checked label = %q, want 未检测", got)
	}
	if never.CheckedWarn() {
		t.Fatal("never-checked card should not be flagged as stale")
	}

	expired := ProviderCard{Status: "down"}
	if got := expired.CheckedLabel(); got != "数据已过期" {
		t.Fatalf("expired label = %q, want 数据已过期", got)
	}
	if !expired.CheckedWarn() {
		t.Fatal("expired snapshot should be flagged")
	}

	fresh := ProviderCard{Status: "ok", CheckedAt: time.Now().Add(-2 * time.Hour)}
	if got := fresh.CheckedLabel(); got != "2小时前" {
		t.Fatalf("fresh label = %q, want 2小时前", got)
	}
	if fresh.CheckedWarn() {
		t.Fatal("fresh snapshot should not be flagged")
	}
}

func TestSingleQuickRunRetainsEarlierCatalogFailure(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "unauthorized", 401)
		case 2:
			fmt.Fprint(w, `{"data":[{"id":"wanted"},{"id":"unused"}]}`)
		case 3:
			http.Error(w, "denied", 403)
		default:
			t.Error("unexpected retry")
		}
	}))
	defer up.Close()
	cfg := config.DefaultConfig()
	cfg.WatchModels = []string{"wanted"}
	p := provider.Provider{Name: "relay", BaseURL: up.URL, APIKey: "mock-key"}
	st, err := store.New(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := New(cfg, st, &checker.Engine{Client: up.Client()}, []provider.Provider{p})
	if err != nil {
		t.Fatal(err)
	}
	defer s.StopJobs()
	request := func(method, path string, code int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "localhost"
		r.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, r)
		if rec.Code != code {
			t.Fatalf("unexpected %s code %d", path, rec.Code)
		}
		return rec
	}
	path := "/api/v1/check/trigger/relay?mode="
	request("POST", path+"typo", 400)
	first := request("POST", path+"full", 202).Header().Get("Location")
	waitForCheckIdle(t, s)
	second := request("POST", path+"quick", 202).Header().Get("Location")
	waitForCheckIdle(t, s)
	if calls.Load() != 3 {
		t.Fatalf("requests %d", calls.Load())
	}
	for link, parts := range map[string][]string{
		first:  {"部分完成", "模型目录读取失败", "401", "本轮没有模型实测记录", second, "</html>"},
		second: {"快速巡检", "403", "wanted", "<td>Chat</td>", first, "</html>"},
	} {
		page := request("GET", link, 200).Body.String()
		for _, part := range parts {
			if !strings.Contains(page, part) {
				t.Errorf("%s missing %q", link, part)
			}
		}
	}
	run, rows, err := st.CheckRun("latest")
	if err != nil || run.Mode != "quick" || len(rows) != 1 || rows[0].ProbeFormat != "chat" || rows[0].Status != "error" {
		t.Fatalf("unexpected quick results %+v, %+v, %v", run, rows, err)
	}
	if n := currentResultCount(t, st, p.Name); n != 0 {
		t.Fatalf("quick check wrote %d full results", n)
	}
}
