// Package server hosts the dashboard: HTTP wiring, shared view models and the
// helpers every handler group builds on. Handlers themselves live alongside the
// concern they serve — check.go, pages.go, providers_api.go, proxy_api.go.
package server

import (
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/notifier"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/scheduler"
	"relay-monitor/internal/store"
	"relay-monitor/web"
)

func csrfHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete {
			check := r.Header.Get("Origin")
			if check == "" {
				check = r.Header.Get("Referer")
			}
			if check != "" {
				checkHost := check
				if i := strings.Index(check, "://"); i >= 0 {
					checkHost = check[i+3:]
				}
				if j := strings.Index(checkHost, "/"); j >= 0 {
					checkHost = checkHost[:j]
				}
				if checkHost != r.Host {
					http.Error(w, "CSRF check failed", http.StatusForbidden)
					return
				}
			}
		}
		h.ServeHTTP(w, r)
	})
}

// Server is the HTTP dashboard server.
type Server struct {
	cfg       *config.AppConfig
	store     *store.Store
	engine    *checker.Engine
	providers []provider.Provider
	tmpls     map[string]*template.Template
	httpSrv   *http.Server
	sseHub    *SSEHub
	sched     *scheduler.Scheduler
	notifier  *notifier.Notifier
	proxy     *proxy.Proxy

	mu             sync.Mutex
	proxyRebuildMu sync.Mutex
	isChecking     bool
	lastCheck      time.Time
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
	HasAccessToken bool
	Pinned         bool
	Note           string
	ErrorMsg       string
	Disabled       bool
	RoutePaused    bool
	CheckedAt      time.Time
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

// EventItem is the view model for an event in the list.
type EventItem struct {
	Type      string
	Provider  string
	Model     string
	Message   string
	CreatedAt string
	Read      bool
}

// ModelRow is the view model for a model in the provider detail table.
type ModelRow struct {
	Model     string
	Vendor    string
	Status    string
	Correct   bool
	LatencyMs int64
	Error     string
	CheckedAt time.Time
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

type pageData struct {
	Title         string
	UnreadEvents  int
	LastCheckTime string
	IsChecking    bool
	// Dashboard
	Providers []ProviderCard
	Events    []EventItem
	// Provider detail
	Provider *struct {
		Name             string
		Status           string
		Health           int
		URL              string
		Pinned           bool
		Note             string
		APIKey           string
		AccessToken      string
		APIFormat        string
		ClientMode       string
		CodexUA          string
		CodexOriginator  string
		ClaudeCodeUA     string
		AnthropicVersion string
		AnthropicBeta    string
		Priority         float64
		Disabled         bool
		RoutePaused      bool
	}
	Models []ModelRow
	// Models view
	ModelGroups []ModelGroup
	Vendors     []string
	// Fingerprint view
	Fingerprints []FingerprintViewRow
}

// FingerprintViewRow is the view model for the fingerprint results table.
type FingerprintViewRow struct {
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
		"deref": func(f *float64) float64 {
			if f == nil {
				return 0
			}
			return *f
		},
		"divf": func(a int64, b float64) float64 {
			return float64(a) / b
		},
		"quota2usd": func(q float64) float64 {
			return q / 500000.0
		},
		"relTime": relTime,
		"isStale": func(t time.Time) bool {
			return !t.IsZero() && time.Since(t) > 48*time.Hour
		},
	}

	tmplFS, err := fs.Sub(web.Assets, "templates")
	if err != nil {
		return nil, fmt.Errorf("template fs: %w", err)
	}

	// Parse each page template independently with layout to avoid define conflicts
	pages := []string{"dashboard.html", "provider.html", "models.html", "add_provider.html", "fingerprint.html", "proxy.html"}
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

	return &Server{
		cfg:       cfg,
		store:     st,
		engine:    eng,
		providers: providers,
		tmpls:     tmpls,
		sseHub:    NewSSEHub(),
	}, nil
}

func (s *Server) Start(ctx context.Context) error {
	mux := http.NewServeMux()

	// Static files
	staticFS, _ := fs.Sub(web.Assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Pages
	mux.HandleFunc("GET /{$}", s.handleDashboard)
	mux.HandleFunc("GET /models", s.handleModels)
	mux.HandleFunc("GET /models/providers", s.handleModelProviders)
	mux.HandleFunc("GET /fingerprint", s.handleFingerprint)
	mux.HandleFunc("GET /provider/add", s.handleAddProviderPage)
	mux.HandleFunc("GET /provider/{name}", s.handleProvider)

	// API
	mux.HandleFunc("POST /api/v1/check/trigger", s.handleTriggerCheck)
	mux.HandleFunc("POST /api/v1/check/trigger/{name}", s.handleTriggerSingleCheck)
	mux.HandleFunc("POST /api/v1/fingerprint/trigger", s.handleTriggerFingerprint)
	mux.HandleFunc("GET /api/v1/providers", s.handleGetProviders)
	mux.HandleFunc("GET /api/v1/providers/{name}/config", s.handleGetProviderConfig)
	mux.HandleFunc("POST /api/v1/providers", s.handleAddProvider)
	mux.HandleFunc("DELETE /api/v1/providers/{name}", s.handleDeleteProvider)
	mux.HandleFunc("POST /api/v1/providers/{name}/pin", s.handleTogglePin)
	mux.HandleFunc("POST /api/v1/providers/{name}/disable", s.handleToggleDisable)
	mux.HandleFunc("POST /api/v1/providers/{name}/pause", s.handleTogglePause)
	mux.HandleFunc("POST /api/v1/providers/{name}/note", s.handleUpdateNote)
	mux.HandleFunc("POST /api/v1/providers/{name}/edit", s.handleEditProvider)
	mux.HandleFunc("GET /api/v1/status", s.handleGetStatus)
	mux.HandleFunc("POST /api/v1/events/read", s.handleMarkEventsRead)
	mux.HandleFunc("GET /api/v1/sse", s.sseHub.HandleSSE)

	// Proxy routes (only when proxy is configured)
	if s.proxy != nil {
		mux.HandleFunc("/v1/chat/completions", s.proxy.HandleChatCompletions())
		mux.HandleFunc("/v1/responses", s.proxy.HandleResponses())
		mux.HandleFunc("/v1/models", s.proxy.HandleModels())
		mux.HandleFunc("GET /proxy", s.handleProxy)
		mux.HandleFunc("GET /api/v1/proxy/stats", s.handleProxyStats)
		mux.HandleFunc("GET /api/v1/proxy/traces", s.handleProxyTraces)
		mux.HandleFunc("GET /api/v1/proxy/traces/stats", s.handleProxyTraceStats)
		mux.HandleFunc("GET /api/v1/proxy/traces/{id}", s.handleProxyTraceDetail)
		mux.HandleFunc("POST /api/v1/routing/explain", s.handleRoutingExplain)
	}

	s.httpSrv = &http.Server{
		Addr:    s.cfg.Listen,
		Handler: csrfHandler(mux),
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.httpSrv.Shutdown(shutdownCtx)
	}()

	log.Printf("Dashboard: http://%s", s.cfg.Listen)
	if err := s.httpSrv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// SetScheduler wires the scheduler into the server.
func (s *Server) SetScheduler(sched *scheduler.Scheduler) {
	s.sched = sched
}

// SetNotifier wires the notifier into the server.
func (s *Server) SetNotifier(n *notifier.Notifier) {
	s.notifier = n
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
		lastCheckStr = lastCheck.Format("15:04:05")
	}

	unread, _ := s.store.GetUnreadEventCount()

	return pageData{
		Title:         title,
		UnreadEvents:  unread,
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
