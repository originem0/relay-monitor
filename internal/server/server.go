// Package server hosts the dashboard: HTTP wiring, shared view models and the
// helpers every handler group builds on. Handlers themselves live alongside the
// concern they serve — check.go, pages.go, providers_api.go, proxy_api.go.
package server

import (
	"context"
	"crypto/subtle"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/scheduler"
	"relay-monitor/internal/store"
	"relay-monitor/web"
)

func adminHandler(cfg *config.AppConfig, mux http.Handler) http.Handler {
	protected := http.NewCrossOriginProtection().Handler(mux)
	external, _ := url.Parse(cfg.ExternalURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.AdminPassword != "" {
			user, password, ok := r.BasicAuth()
			if !ok || user != "admin" || subtle.ConstantTimeCompare([]byte(password), []byte(cfg.AdminPassword)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="Relay Monitor", charset="UTF-8"`)
				http.Error(w, "administrator authentication required", http.StatusUnauthorized)
				return
			}
		} else {
			// A loopback reverse proxy supplies its own authentication. Check both
			// peer and Host so browsers cannot reach the local UI via arbitrary DNS names.
			peer, _, err := net.SplitHostPort(r.RemoteAddr)
			host := (&url.URL{Host: r.Host}).Hostname()
			localHost := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
			configuredHost := external != nil && external.Host != "" && strings.EqualFold(r.Host, external.Host)
			if err != nil || !net.ParseIP(peer).IsLoopback() || (!localHost && !configuredHost) {
				http.Error(w, "administrator access denied", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		r.Body = http.MaxBytesReader(w, r.Body, 1024*1024)
		if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("Origin") == "" && r.Referer() != "" {
			ref, err := url.Parse(r.Referer())
			if err != nil || !strings.EqualFold(ref.Host, r.Host) {
				http.Error(w, "cross-origin request", 403)
				return
			}
		}
		protected.ServeHTTP(w, r)
	})
}

// Server is the HTTP dashboard server.
type providerCheck struct {
	key    string
	cancel context.CancelFunc
}

type Server struct {
	activeProviders map[string]providerCheck
	cfg             *config.AppConfig
	store           *store.Store
	engine          *checker.Engine
	providers       []provider.Provider
	tmpls           map[string]*template.Template
	httpSrv         *http.Server
	sseHub          *SSEHub
	sched           *scheduler.Scheduler
	proxy           *proxy.Proxy

	mu          sync.Mutex
	isChecking  bool
	lastCheck   time.Time
	runID       string
	cancelRun   context.CancelFunc
	jobDone     chan struct{}
	workCtx     context.Context
	cancelWork  context.CancelFunc
	jobs        sync.WaitGroup
	filePresent bool
}

// ProviderCard is the view model for a dashboard card.
type ProviderCard struct {
	Name           string
	Status         string
	Platform       string
	URL            string
	ModelsOK       int
	ModelsTotal    int
	AvgLatencyMs   float64
	Health         int
	Balance        *float64
	LowBalance     bool
	HasAccessToken bool
	BalanceError   string
	BalanceUpdated time.Time
	Pinned         bool
	Note           string
	ErrorMsg       string
	Disabled       bool
	RoutePaused    bool
	CheckedAt      time.Time
	LatestCheck    *providerCheckView
}

type providerCheckView struct {
	store.ProviderCheckRow
	ModeLabel string
	Summary   string
}

func describeProviderCheck(check store.ProviderCheckRow) *providerCheckView {
	if check.RunID == "" {
		return nil
	}
	view := &providerCheckView{ProviderCheckRow: check, ModeLabel: "全量"}
	if check.Mode == "quick" {
		view.ModeLabel = "快检"
	}
	switch {
	case check.CatalogError != "" && check.Models == 0:
		view.Summary = "模型目录读取失败"
	case check.CatalogError != "":
		view.Summary = fmt.Sprintf("目录读取异常，%d/%d 正确", check.Correct, check.Models)
	case check.Status == noChatModelsStatus:
		view.Summary = "无可巡检的对话模型"
	case check.Models == 0:
		view.Summary = "已读取目录，本轮未测模型"
	default:
		view.Summary = fmt.Sprintf("%d/%d 正确", check.Correct, check.Models)
	}
	return view
}

func relTime(t time.Time) string {
	if t.IsZero() {
		return "未检测"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d小时前", int(d.Hours()))
	default:
		return fmt.Sprintf("%d天前", int(d.Hours()/24))
	}
}

// CheckedLabel describes the freshness of the card's snapshot.
//
// CheckedAt is sourced solely from current_results, and Cleanup deletes rows not
// refreshed within 48h. A station that has been checked but has since gone stale
// therefore arrives here with a zero CheckedAt, and rendering that as "未检测"
// claimed the scheduler had never touched it — which sent at least one
// investigation chasing the disable toggle instead of the expired snapshot.
func (c ProviderCard) CheckedLabel() string {
	if !c.CheckedAt.IsZero() {
		return relTime(c.CheckedAt)
	}
	if c.Status == "" || c.Status == "unknown" {
		return "未检测"
	}
	return "数据已过期"
}

// CheckedWarn reports whether the freshness label should be flagged: either the
// snapshot is older than the routable window, or it expired out of it entirely.
func (c ProviderCard) CheckedWarn() bool {
	if c.CheckedAt.IsZero() {
		return c.Status != "" && c.Status != "unknown"
	}
	return time.Since(c.CheckedAt) > 48*time.Hour
}

// ModelRow is the view model for a model in the provider detail table.
type ModelRow struct {
	Model      string
	Vendor     string
	Status     string
	Correct    bool
	LatencyMs  int64
	Error      string
	CheckedAt  time.Time
	QuickCheck bool
}

// ModelGroup is the view model for a model row in the models page.
type ModelGroup struct {
	Model          string
	Vendor         string
	AvailableCount int
	TotalCount     int
	BestProvider   string
	BestLatencyMs  int64
	BestFPScore    int
	CCCompat       bool
	HasFingerprint bool
	MeetsBaseline  bool
}

// ModelProviderRow is one provider's data for a specific model.
type ModelProviderRow struct {
	ProviderName string
	Model        string
	LatencyMs    int64
	Correct      bool
	Verdict      string
	VerdictClass string
	FPScore      int    // fingerprint total score (0 = no data)
	FPState      string // "exact", "sampled", "none"
	ToolUse      string // "true", "false", ""
	Streaming    string
	IsBest       bool
	CCCompat     bool // Claude Code compatible: claude model + tool_use + streaming
	Status       string
	ErrorMsg     string
	CheckedAt    time.Time
}

type providerCatalogFailure struct {
	Mode    string
	Status  string
	Message string
}

type providerDetail struct {
	Name                   string
	Status                 string
	Health                 int
	URL                    string
	Pinned                 bool
	Note                   string
	HasAPIKey              bool
	HasAccessToken         bool
	Balance                string
	BalanceError           string
	APIFormat              string
	ClientMode             string
	CodexUA                string
	CodexOriginator        string
	ClaudeCodeUA           string
	AnthropicVersion       string
	AnthropicBeta          string
	Priority               float64
	Disabled               bool
	RoutePaused            bool
	UseOutboundProxy       bool
	OutboundProxyAvailable bool
	ResultsRunID           string
	ResultsAt              time.Time
	CatalogEndpoint        string
	CatalogFailures        []providerCatalogFailure
	StateUpdatedAt         time.Time
	CatalogRunID           string
	CatalogRunAt           time.Time
	ClientComparison       provider.ClientComparison
	LatestCheck            *providerCheckView
	RecentModels           []store.CheckResultRow
}

type pageData struct {
	Run           *store.CheckRun
	RunResults    []store.CheckResultRow
	Title         string
	LastCheckTime string
	IsChecking    bool
	// Dashboard
	Providers []ProviderCard
	// Provider detail
	Provider *providerDetail
	Models   []ModelRow
	// Models view
	ModelGroups []ModelGroup
	Vendors     []string
	// Fingerprint view
	Fingerprints []FingerprintViewRow
}

// FingerprintViewRow is the view model for the fingerprint results table.
type FingerprintViewRow struct {
	Answers        []string
	ProviderName   string
	Model          string
	L1, L2, L3, L4 string // "1/1", "2/3" format
	TotalScore     int
	ExpectedTier   string
	ExpectedMin    int
	Verdict        string
	VerdictClass   string
	SelfIDVerdict  string
	SelfIDDetail   string
}

func New(cfg *config.AppConfig, st *store.Store, eng *checker.Engine, providers []provider.Provider) (*Server, error) {
	funcMap := template.FuncMap{
		"pathSegment": url.PathEscape,
		"deref": func(f *float64) float64 {
			if f == nil {
				return 0
			}
			return *f
		},
		"divf": func(a int64, b float64) float64 {
			return float64(a) / b
		},

		"relTime":    relTime,
		"assessment": provider.AssessmentLabel,
		"isStale": func(t time.Time) bool {
			return !t.IsZero() && time.Since(t) > 48*time.Hour
		},
	}

	tmplFS, err := fs.Sub(web.Assets, "templates")
	if err != nil {
		return nil, fmt.Errorf("template fs: %w", err)
	}

	// Parse each page template independently with layout to avoid define conflicts
	pages := []string{"dashboard.html", "provider.html", "models.html", "add_provider.html", "fingerprint.html", "proxy.html", "run.html"}
	tmpls := make(map[string]*template.Template)
	for _, page := range pages {
		t, err := template.New("").Funcs(funcMap).ParseFS(tmplFS, "layout.html", page)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", page, err)
		}
		tmpls[page] = t
	}
	// Fragments parsed separately
	fragTmpl, err := template.New("").Funcs(funcMap).ParseFS(tmplFS, "fragments/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse fragments: %w", err)
	}
	tmpls["fragments"] = fragTmpl

	var lastCheck time.Time
	if st != nil {
		lastCheck, _ = st.LastScheduledCheck()
	}
	_, fileErr := os.Stat(cfg.ProvidersFile)
	workCtx, cancelWork := context.WithCancel(context.Background())
	return &Server{lastCheck: lastCheck, activeProviders: make(map[string]providerCheck), filePresent: fileErr == nil, workCtx: workCtx, cancelWork: cancelWork,
		cfg:       cfg,
		store:     st,
		engine:    eng,
		providers: providers,
		tmpls:     tmpls,
		sseHub:    NewSSEHub(),
	}, nil
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()

	// Static files
	staticFS, _ := fs.Sub(web.Assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Pages
	mux.HandleFunc("GET /{$}", s.handleDashboard)
	mux.HandleFunc("GET /checks/{id}", s.handleCheckRun)
	mux.HandleFunc("GET /models", s.handleModels)
	mux.HandleFunc("GET /models/providers", s.handleModelProviders)
	mux.HandleFunc("GET /fingerprint", s.handleFingerprint)
	mux.HandleFunc("GET /proxy", s.handleProxy)
	mux.HandleFunc("GET /provider/add", s.handleAddProviderPage)
	mux.HandleFunc("GET /provider/{name}", s.handleProvider)
	mux.HandleFunc("GET /provider/{name}/non-chat-models", s.handleNonChatModels)

	// API
	mux.HandleFunc("POST /api/v1/check/stream-tools", s.handleStreamToolsCheck)
	mux.HandleFunc("DELETE /api/v1/check/runs/{id}", s.handleCancelCheck)
	mux.HandleFunc("POST /api/v1/check/trigger", s.handleTriggerCheck)
	mux.HandleFunc("POST /api/v1/check/trigger/{name}", s.handleTriggerSingleCheck)
	mux.HandleFunc("POST /api/v1/fingerprint/trigger", s.handleTriggerFingerprint)
	mux.HandleFunc("GET /api/v1/providers", s.handleGetProviders)
	mux.HandleFunc("GET /api/v1/providers/{name}/config", s.handleGetProviderConfig)
	mux.HandleFunc("POST /api/v1/providers/{name}/credentials/{field}", s.handleProviderCredential)
	mux.HandleFunc("POST /api/v1/providers", s.handleAddProvider)
	mux.HandleFunc("DELETE /api/v1/providers/{name}", s.handleDeleteProvider)
	mux.HandleFunc("POST /api/v1/providers/{name}/pin", s.handleTogglePin)
	mux.HandleFunc("POST /api/v1/providers/{name}/disable", s.handleToggleDisable)
	mux.HandleFunc("POST /api/v1/providers/{name}/pause", s.handleTogglePause)
	mux.HandleFunc("POST /api/v1/providers/{name}/note", s.handleUpdateNote)
	mux.HandleFunc("POST /api/v1/providers/{name}/client-comparison", s.handleClientComparison)
	mux.HandleFunc("POST /api/v1/providers/{name}/edit", s.handleEditProvider)
	mux.HandleFunc("GET /api/v1/status", s.handleGetStatus)
	mux.HandleFunc("GET /api/v1/sse", s.sseHub.HandleSSE)

	root := http.NewServeMux()
	root.Handle("/", adminHandler(s.cfg, mux))

	// Keep public inference routes independent of management credentials.
	if s.proxy != nil {
		root.HandleFunc("/v1/chat/completions", s.proxy.HandleChatCompletions())
		root.HandleFunc("/v1/responses", s.proxy.HandleResponses())
		root.HandleFunc("/v1/models", s.proxy.HandleModels())

		mux.HandleFunc("GET /api/v1/proxy/stats", s.handleProxyStats)
		mux.HandleFunc("GET /api/v1/proxy/traces", s.handleProxyTraces)
		mux.HandleFunc("GET /api/v1/proxy/traces/stats", s.handleProxyTraceStats)
		mux.HandleFunc("GET /api/v1/proxy/traces/{id}", s.handleProxyTraceDetail)
		mux.HandleFunc("POST /api/v1/routing/explain", s.handleRoutingExplain)
	}

	return root
}

func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	stop := context.AfterFunc(ctx, s.cancelWork)
	defer stop()
	s.httpSrv = &http.Server{
		Addr: s.cfg.Listen, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 90 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx },
	}
	result := make(chan error, 1)
	go func() { result <- s.httpSrv.Serve(listener) }()
	log.Printf("Dashboard: http://%s", s.cfg.Listen)
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.httpSrv.Shutdown(shutdownCtx); err != nil {
			s.httpSrv.Close()
			return err
		}
		if err := <-result; err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}

// SetScheduler wires the scheduler into the server.
func (s *Server) SetScheduler(sched *scheduler.Scheduler) {
	s.sched = sched
}

func (s *Server) StopJobs() {
	s.cancelWork()
	s.jobs.Wait()
}

// SetProxy wires the reverse proxy into the server.
func (s *Server) SetProxy(p *proxy.Proxy) {
	s.proxy = p
}

func (s *Server) basePageData(title string) pageData {
	s.mu.Lock()
	checking := s.isChecking
	lastCheck := s.lastCheck
	s.mu.Unlock()

	var lastCheckStr string
	if !lastCheck.IsZero() {
		lastCheckStr = lastCheck.Local().Format("15:04:05")
	}

	return pageData{
		Title:         title,
		LastCheckTime: lastCheckStr,
		IsChecking:    checking,
	}
}

// modelSortRank returns a sort priority: 0=correct, 1=wrong answer, 2=untested, 3=error
func modelSortRank(m ModelRow) int {
	if m.Status == "ok" && m.Correct {
		return 0
	}
	if m.Status == "ok" && !m.Correct {
		return 1
	}
	if m.Status == "untested" {
		return 2
	}
	return 3
}

func (s *Server) findProvider(name string) *provider.Provider {
	// Returns a copy under lock. Callers must not assume the returned pointer
	// aliases the live slice element — mutating providers goes through the
	// handlers, which hold s.mu.
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.providers {
		if s.providers[i].Name == name {
			p := s.providers[i]
			return &p
		}
	}
	return nil
}

// ProvidersSnapshot returns a copy of the in-memory provider list under lock,
// so read paths (dashboard, checks handed to background goroutines) never race
// with the mutating handlers.
//
// Exported because the scheduler lives outside this package: its check callback
// MUST call this on every tick rather than close over a slice captured at
// startup. Capturing meant providers added/edited/disabled through the UI never
// reached scheduled checks — and since Cleanup expires any snapshot row not
// refreshed within 48h, a newly added station silently vanished from the model
// page and routing two days after its one-off add-time check.
func (s *Server) ProvidersSnapshot() []provider.Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]provider.Provider, len(s.providers))
	copy(out, s.providers)
	return out
}

func (s *Server) render(w http.ResponseWriter, name string, data pageData) {
	t, ok := s.tmpls[name]
	if !ok {
		log.Printf("template %s not found", name)
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout.html", data); err != nil {
		log.Printf("template %s: %v", name, err)
	}
}
