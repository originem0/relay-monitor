package server

// Provider CRUD: the endpoints backing add/edit/delete plus the pin, disable,
// pause and note toggles, and the input validation they share. Every mutation
// updates the in-memory list and providers.json together.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

func isValidHeaderOverride(value string) bool {
	return len(value) <= 256 && !strings.ContainsAny(value, "\r\n")
}

type providerMutation struct {
	Kind     string            `json:"kind"`
	OldName  string            `json:"old_name,omitempty"`
	Provider provider.Provider `json:"provider,omitempty"`
}

type pendingProviderCommit struct {
	Providers []provider.Provider `json:"providers"`
	Mutation  providerMutation    `json:"mutation"`
}

func pendingProviderPath(path string) string { return path + ".pending" }

func applyProviderMutation(st *store.Store, mutation providerMutation) error {
	switch mutation.Kind {
	case "none":
		return nil
	case "bind":
		_, err := st.BindProvider(mutation.OldName, mutation.Provider)
		if err == nil {
			return nil
		}
		// A name-changing bind may have committed just before a crash, leaving
		// the old name absent and the new row already durable.
		key, lookupErr := st.ProviderEvidenceKey(mutation.Provider.Name)
		if lookupErr == nil && key == mutation.Provider.EvidenceKey() {
			return nil
		}
		return errors.Join(err, lookupErr)
	case "delete":
		p, err := st.GetProviderByName(mutation.OldName)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return st.DeleteProvider(p.ID)
	default:
		return fmt.Errorf("unknown provider mutation %q", mutation.Kind)
	}
}

// RecoverProviderCommit finishes a mutation interrupted between the JSON file
// and SQLite. Replaying the database mutation is safe, including after a crash
// that happened just after its transaction committed.
func RecoverProviderCommit(st *store.Store, path string) error {
	pending := pendingProviderPath(path)
	data, err := os.ReadFile(pending)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var commit pendingProviderCommit
	if err := json.Unmarshal(data, &commit); err != nil {
		return fmt.Errorf("parse pending provider commit: %w", err)
	}
	if err := config.SaveProviders(path, commit.Providers); err != nil {
		return fmt.Errorf("recover providers file: %w", err)
	}
	if err := applyProviderMutation(st, commit.Mutation); err != nil {
		return fmt.Errorf("recover provider database: %w", err)
	}
	return removePendingProviderCommit(pending)
}

func removePendingProviderCommit(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return config.SyncDirectory(filepath.Dir(path))
}

func (s *Server) handleGetProviders(w http.ResponseWriter, r *http.Request) {
	providers, err := s.store.GetProviders()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	active := s.providerMap()
	providers = slices.DeleteFunc(providers, func(p store.ProviderRow) bool { _, ok := active[p.Name]; return !ok })
	json.NewEncoder(w).Encode(providers)
}

func (s *Server) handleGetProviderConfig(w http.ResponseWriter, r *http.Request) {
	prov := s.findProvider(r.PathValue("name"))
	if prov == nil {
		http.Error(w, `{"error":"provider not found"}`, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	baseURL := prov.BaseURL
	if s.proxy != nil {
		baseURL = s.proxyEndpoint()
	}
	json.NewEncoder(w).Encode(map[string]string{"base_url": baseURL, "provider_url": prov.BaseURL})

}

func (s *Server) handleProviderCredential(w http.ResponseWriter, r *http.Request) {
	prov := s.findProvider(r.PathValue("name"))
	if prov == nil {
		http.NotFound(w, r)
		return
	}
	var value string
	switch r.PathValue("field") {
	case "api_key":
		value = prov.APIKey
	case "access_token":
		value = prov.AccessToken
	}
	if value == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, value)
}

func (s *Server) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	lastCheck := s.lastCheck
	if !lastCheck.IsZero() {
		lastCheck = lastCheck.Local()
	}
	status := map[string]any{
		"checking": s.isChecking, "run_id": s.runID,
		"last_check": lastCheck.Format("15:04:05"),
		"providers":  len(s.providers),
	}
	s.mu.Unlock()
	if s.sched != nil {
		status["next_check"] = s.sched.NextRun().Format("15:04:05")
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (s *Server) handleAddProviderPage(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("添加站点")
	s.render(w, "add_provider.html", data)
}

// ReloadProviders also picks up offline file edits before the next scheduled check.
func (s *Server) ReloadProviders() error {
	s.mu.Lock()
	if _, err := os.Stat(s.cfg.ProvidersFile); os.IsNotExist(err) && !s.filePresent {
		s.mu.Unlock()
		return nil
	} else if err != nil {
		s.mu.Unlock()
		return err
	}
	next, err := config.LoadProviders(s.cfg.ProvidersFile)
	if err != nil || slices.Equal(next, s.providers) {
		s.mu.Unlock()
		return err
	}
	for _, p := range next {
		if _, err = s.store.BindProvider(p.Name, p); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	names := make([]string, len(next))
	for i, p := range next {
		names[i] = p.Name
	}
	if err = s.store.DeleteProvidersExcept(names); err != nil {
		s.mu.Unlock()
		return err
	}
	s.publishProvidersLocked(next)
	s.filePresent = true
	s.mu.Unlock()
	s.rebuildProxyTable()
	return nil
}

// Called with s.mu held. Disk is authoritative on restart. Keep its previous
// generation if the DB projection fails; never publish an uncommitted slice.
func (s *Server) commitProviders(next []provider.Provider, mutation providerMutation) error {
	if s.filePresent {
		if _, err := os.Stat(s.cfg.ProvidersFile); err != nil {
			return err
		}
		current, err := config.LoadProviders(s.cfg.ProvidersFile)
		if err != nil {
			return err
		}
		if !slices.Equal(current, s.providers) {
			return fmt.Errorf("providers file was edited outside the service")
		}
	}
	journal, err := json.Marshal(pendingProviderCommit{Providers: next, Mutation: mutation})
	if err != nil {
		return err
	}
	pending := pendingProviderPath(s.cfg.ProvidersFile)
	if err := config.AtomicWrite(pending, append(journal, '\n'), 0600); err != nil {
		return err
	}
	if err := config.SaveProviders(s.cfg.ProvidersFile, next); err != nil {
		rollbackErr := config.SaveProviders(s.cfg.ProvidersFile, s.providers)
		if rollbackErr == nil {
			rollbackErr = removePendingProviderCommit(pending)
		}
		return errors.Join(err, rollbackErr)
	}
	if err := applyProviderMutation(s.store, mutation); err != nil {
		rollbackErr := config.SaveProviders(s.cfg.ProvidersFile, s.providers)
		if rollbackErr == nil {
			rollbackErr = removePendingProviderCommit(pending)
		}
		return errors.Join(err, rollbackErr)
	}
	if err := removePendingProviderCommit(pending); err != nil {
		// The committed mutation is replay-safe. Keep serving the new generation
		// and let startup recovery remove the journal if directory sync failed.
		log.Printf("[providers] committed configuration but could not remove journal: %v", err)
	}
	s.publishProvidersLocked(next)
	s.filePresent = true
	return nil
}

func (s *Server) providerIndex(name string) int {
	return slices.IndexFunc(s.providers, func(p provider.Provider) bool { return p.Name == name })
}

func (s *Server) handleAddProvider(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", 400)
		return
	}
	name := r.PostForm.Get("name")
	baseURL := r.PostForm.Get("base_url")
	apiKey := r.PostForm.Get("api_key")
	accessToken := r.PostForm.Get("access_token")
	apiFormat := r.PostForm.Get("api_format")
	clientMode := r.PostForm.Get("client_mode")
	codexUA := r.PostForm.Get("codex_user_agent")
	codexOriginator := r.PostForm.Get("codex_originator")
	claudeCodeUA := r.PostForm.Get("claude_code_user_agent")
	anthropicVersion := r.PostForm.Get("anthropic_version")
	anthropicBeta := r.PostForm.Get("anthropic_beta")

	if name == "" || baseURL == "" || apiKey == "" {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<div class="result-error">站名、URL、API Key 不能为空</div>`)
		return
	}

	if !provider.ValidName(name) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<div class="result-error">站名包含非法字符</div>`)
		return
	}

	if !config.ValidBaseURL(baseURL) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<div class="result-error">URL 格式无效，需以 http:// 或 https:// 开头</div>`)
		return
	}
	if apiFormat != "" && apiFormat != "chat" && apiFormat != "responses" {
		http.Error(w, "invalid api_format", http.StatusBadRequest)
		return
	}
	if !provider.ValidClientMode(clientMode) {
		http.Error(w, "invalid client_mode", http.StatusBadRequest)
		return
	}
	clientMode = provider.NormalizeClientMode(clientMode)
	for _, value := range []string{codexUA, codexOriginator, claudeCodeUA, anthropicVersion, anthropicBeta} {
		if !isValidHeaderOverride(value) {
			http.Error(w, "invalid client profile header override", http.StatusBadRequest)
			return
		}
	}

	dupError := func(list []provider.Provider) string {
		for _, p := range list {
			if strings.EqualFold(p.Name, name) {
				return fmt.Sprintf(`<div class="result-error">站名 "%s" 已存在</div>`, html.EscapeString(name))
			}
			if config.SameHost(p.BaseURL, baseURL) {
				return fmt.Sprintf(`<div class="result-error">与已有站点 "%s" 重复（相同域名）</div>`, html.EscapeString(p.Name))
			}
		}
		return ""
	}
	// The onboarding check performs discovery once, under the same request
	// budget as the remaining probes. Saving must never preflight it twice.
	newProv := provider.Provider{
		Name: name, BaseURL: baseURL, APIKey: apiKey,
		AccessToken: accessToken, APIFormat: apiFormat, ClientMode: clientMode,
		CodexUserAgent: codexUA, CodexOriginator: codexOriginator, ClaudeCodeUserAgent: claudeCodeUA,
		AnthropicVersion: anthropicVersion, AnthropicBeta: anthropicBeta,
	}

	s.mu.Lock()
	if msg := dupError(s.providers); msg != "" {
		s.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, msg)
		return
	}
	next := append(slices.Clone(s.providers), newProv)
	saveErr := s.commitProviders(next, providerMutation{Kind: "bind", OldName: name, Provider: newProv})
	s.mu.Unlock()
	if saveErr != nil {
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(w, `<div class="result-success">已添加 %s，等待首次巡检。<a href="/">返回总览</a></div>`, html.EscapeString(name))

	// Trigger initial check in background
	s.jobs.Go(func() { s.RunCheckAndStore(s.workCtx, []provider.Provider{newProv}, "onboarding", checker.ModeFull) })
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	s.mu.Lock()
	idx := s.providerIndex(name)
	if idx < 0 {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	next := slices.Delete(slices.Clone(s.providers), idx, idx+1)
	err := s.commitProviders(next, providerMutation{Kind: "delete", OldName: name})
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "删除未保存", 500)
		return
	}
	s.rebuildProxyTable()
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) changeProvider(w http.ResponseWriter, r *http.Request, rebuild bool, mutate func(*provider.Provider)) {
	name := r.PathValue("name")
	s.mu.Lock()
	idx := s.providerIndex(name)
	if idx < 0 {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	next := slices.Clone(s.providers)
	mutate(&next[idx])
	err := s.commitProviders(next, providerMutation{Kind: "none"})
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "修改未保存", 500)
		return
	}
	if rebuild {
		s.rebuildProxyTable()
	}
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(name))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleTogglePin(w http.ResponseWriter, r *http.Request) {
	s.changeProvider(w, r, false, func(p *provider.Provider) { p.Pinned = !p.Pinned })
}
func (s *Server) handleToggleDisable(w http.ResponseWriter, r *http.Request) {
	s.changeProvider(w, r, true, func(p *provider.Provider) { p.Disabled = !p.Disabled })
}
func (s *Server) handleTogglePause(w http.ResponseWriter, r *http.Request) {
	s.changeProvider(w, r, true, func(p *provider.Provider) { p.RoutePaused = !p.RoutePaused })
}
func (s *Server) handleUpdateNote(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", 400)
		return
	}
	s.changeProvider(w, r, false, func(p *provider.Provider) { p.Note = r.PostForm.Get("note") })
}

func (s *Server) handleClientComparison(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !r.PostForm.Has("result") {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	result := r.PostForm.Get("result")
	if result != "" && result != "available" && result != "auth_error" && result != "other_error" {
		http.Error(w, "invalid client result", http.StatusBadRequest)
		return
	}
	client := r.PostForm.Get("client")
	model := strings.TrimSpace(r.PostForm.Get("model"))
	if result != "" && ((client != "" && client != provider.ClientModeCodex && client != provider.ClientModeClaudeCode) || len(model) > 512) {
		http.Error(w, "本地客户端或模型 ID 无效", http.StatusBadRequest)
		return
	}
	s.changeProvider(w, r, false, func(p *provider.Provider) {
		if result == "" {
			p.ClientComparison = provider.ClientComparison{}
			return
		}
		p.ClientComparison = provider.ClientComparison{
			Client: client, Model: model, Result: result,
			RecordedAt: time.Now().UTC(), EvidenceKey: p.EvidenceKey(),
		}
	})
}

func (s *Server) handleEditProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", 400)
		return
	}
	newName := r.PostForm.Get("name")
	baseURL := r.PostForm.Get("base_url")
	apiKey := r.PostForm.Get("api_key")
	accessToken := r.PostForm.Get("access_token")
	clearToken := r.PostForm.Get("clear_access_token") == "1"
	apiFormat := r.PostForm.Get("api_format")
	clientMode := r.PostForm.Get("client_mode")
	_, clientModeProvided := r.PostForm["client_mode"]
	useOutboundProxy := r.PostForm.Get("use_outbound_proxy")
	_, outboundProxyProvided := r.PostForm["use_outbound_proxy"]
	codexUA := r.PostForm.Get("codex_user_agent")
	_, codexUAProvided := r.PostForm["codex_user_agent"]
	codexOriginator := r.PostForm.Get("codex_originator")
	_, codexOriginatorProvided := r.PostForm["codex_originator"]
	claudeCodeUA := r.PostForm.Get("claude_code_user_agent")
	_, claudeCodeUAProvided := r.PostForm["claude_code_user_agent"]
	anthropicVersion := r.PostForm.Get("anthropic_version")
	_, anthropicVersionProvided := r.PostForm["anthropic_version"]
	anthropicBeta := r.PostForm.Get("anthropic_beta")
	_, anthropicBetaProvided := r.PostForm["anthropic_beta"]
	note := r.PostForm.Get("note")
	_, noteProvided := r.PostForm["note"]
	priorityStr := r.PostForm.Get("priority")
	_, priorityProvided := r.PostForm["priority"]

	var priority float64
	if priorityStr != "" {
		var err error
		priority, err = strconv.ParseFloat(priorityStr, 64)
		if err != nil || math.IsNaN(priority) || math.IsInf(priority, 0) || priority < 0 {
			http.Error(w, "invalid priority", 400)
			return
		}
	}

	if newName != "" && !provider.ValidName(newName) {
		http.Error(w, "invalid name", http.StatusBadRequest)
		return
	}
	if baseURL != "" {
		if !config.ValidBaseURL(baseURL) {
			http.Error(w, "invalid base_url", http.StatusBadRequest)
			return
		}
	}
	if apiFormat != "" && apiFormat != "chat" && apiFormat != "responses" {
		http.Error(w, "invalid api_format", http.StatusBadRequest)
		return
	}
	if clientModeProvided && !provider.ValidClientMode(clientMode) {
		http.Error(w, "invalid client_mode", http.StatusBadRequest)
		return
	}
	if clientModeProvided {
		clientMode = provider.NormalizeClientMode(clientMode)
	}
	if outboundProxyProvided && useOutboundProxy != "0" && useOutboundProxy != "1" {
		http.Error(w, "invalid use_outbound_proxy", http.StatusBadRequest)
		return
	}
	for _, value := range []string{codexUA, codexOriginator, claudeCodeUA, anthropicVersion, anthropicBeta} {
		if !isValidHeaderOverride(value) {
			http.Error(w, "invalid client profile header override", http.StatusBadRequest)
			return
		}
	}

	s.mu.Lock()
	idx := s.providerIndex(name)
	if idx < 0 {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	next := slices.Clone(s.providers)
	p := &next[idx]
	if outboundProxyProvided {
		if useOutboundProxy == "1" && !p.UseOutboundProxy && s.cfg.OutboundProxyURL == "" {
			s.mu.Unlock()
			http.Error(w, "服务端尚未配置出站代理", http.StatusBadRequest)
			return
		}
		p.UseOutboundProxy = useOutboundProxy == "1"
	}
	if newName != "" {
		p.Name = newName
	}
	if baseURL != "" {
		p.BaseURL = baseURL
	}
	if apiKey != "" {
		p.APIKey = apiKey
	}
	if apiFormat != "" {
		p.APIFormat = apiFormat
	}
	if clientModeProvided {
		p.ClientMode = clientMode
	}
	if codexUAProvided {
		p.CodexUserAgent = codexUA
	}
	if codexOriginatorProvided {
		p.CodexOriginator = codexOriginator
	}
	if claudeCodeUAProvided {
		p.ClaudeCodeUserAgent = claudeCodeUA
	}
	if anthropicVersionProvided {
		p.AnthropicVersion = anthropicVersion
	}
	if anthropicBetaProvided {
		p.AnthropicBeta = anthropicBeta
	}
	oldOrigin, _ := url.Parse(s.providers[idx].BaseURL)
	newOrigin, _ := url.Parse(p.BaseURL)
	destinationChanged := baseURL != "" && (oldOrigin == nil || oldOrigin.Scheme != newOrigin.Scheme || !strings.EqualFold(oldOrigin.Host, newOrigin.Host))
	if destinationChanged && apiKey == "" {
		s.mu.Unlock()
		http.Error(w, "更换上游地址需提供目标站点的 API Key", 400)
		return
	}
	if clearToken || destinationChanged {
		p.AccessToken = ""
	}
	if accessToken != "" && !clearToken {
		p.AccessToken = accessToken
	}
	if noteProvided {
		p.Note = note
	}
	if priorityProvided {
		p.Priority = priority
	}
	for j, other := range next {
		if j != idx && (strings.EqualFold(other.Name, p.Name) || config.SameHost(other.BaseURL, p.BaseURL)) {
			s.mu.Unlock()
			http.Error(w, "站名或域名重复", http.StatusConflict)
			return
		}
	}
	needsCheck := p.EvidenceKey() != s.providers[idx].EvidenceKey() && !p.Disabled
	err := s.commitProviders(next, providerMutation{Kind: "bind", OldName: name, Provider: *p})
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "修改未保存", 500)
		return
	}
	if needsCheck && s.engine != nil && r.PostForm.Get("defer_check") != "1" {
		s.jobs.Go(func() { s.RunCheckAndStore(s.workCtx, []provider.Provider{*p}, "config_change", checker.ModeFull) })
	}
	s.rebuildProxyTable()
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(p.Name))
	w.WriteHeader(http.StatusOK)
}
