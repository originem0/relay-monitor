package server

// Provider CRUD: the endpoints backing add/edit/delete plus the pin, disable,
// pause and note toggles, and the input validation they share. Every mutation
// updates the in-memory list and providers.json together.

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
)

func isValidProviderName(name string) bool {
	if name == "" || len(name) > 100 {
		return false
	}
	for _, r := range name {
		switch r {
		case '<', '>', '"', '\'', '\\', '`':
			return false
		}
	}
	return true
}

func isValidHeaderOverride(value string) bool {
	return len(value) <= 256 && !strings.ContainsAny(value, "\r\n")
}

func (s *Server) handleGetProviders(w http.ResponseWriter, r *http.Request) {
	providers, err := s.store.GetProviders()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(providers)
}

func (s *Server) handleGetProviderConfig(w http.ResponseWriter, r *http.Request) {
	prov := s.findProvider(r.PathValue("name"))
	if prov == nil {
		http.Error(w, `{"error":"provider not found"}`, http.StatusNotFound)
		return
	}

	// This endpoint intentionally returns a credential for the selected provider
	// so the UI can build CLI snippets. Never cache it or embed every key in the
	// models page as the old implementation did.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	json.NewEncoder(w).Encode(struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}{
		BaseURL: prov.BaseURL,
		APIKey:  prov.APIKey,
	})
}

func (s *Server) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	status := map[string]any{
		"checking":   s.isChecking,
		"last_check": s.lastCheck.Format("15:04:05"),
		"providers":  len(s.providers),
	}
	s.mu.Unlock()
	if s.sched != nil {
		status["next_check"] = s.sched.NextRun().Format("15:04:05")
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (s *Server) handleMarkEventsRead(w http.ResponseWriter, r *http.Request) {
	s.store.MarkEventsRead()
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleAddProviderPage(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("添加站点")
	s.render(w, "add_provider.html", data)
}

func (s *Server) handleAddProvider(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	name := r.FormValue("name")
	baseURL := r.FormValue("base_url")
	apiKey := r.FormValue("api_key")
	accessToken := r.FormValue("access_token")
	apiFormat := r.FormValue("api_format")
	clientMode := r.FormValue("client_mode")
	codexUA := r.FormValue("codex_user_agent")
	codexOriginator := r.FormValue("codex_originator")
	claudeCodeUA := r.FormValue("claude_code_user_agent")
	anthropicVersion := r.FormValue("anthropic_version")
	anthropicBeta := r.FormValue("anthropic_beta")

	if name == "" || baseURL == "" || apiKey == "" {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<div class="result-error">站名、URL、API Key 不能为空</div>`)
		return
	}

	if !isValidProviderName(name) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<div class="result-error">站名包含非法字符</div>`)
		return
	}

	if u, err := url.Parse(baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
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

	// Duplicate name/hostname check. Fast pre-check on a snapshot so the caller
	// fails before the slow connectivity probe; the authoritative re-check runs
	// under the lock at append time, closing the TOCTOU window that FetchModels
	// opens between check and insert.
	dupError := func(list []provider.Provider) string {
		for _, p := range list {
			if p.Name == name {
				return fmt.Sprintf(`<div class="result-error">站名 "%s" 已存在</div>`, html.EscapeString(name))
			}
			if config.SameHost(p.BaseURL, baseURL) {
				return fmt.Sprintf(`<div class="result-error">与已有站点 "%s" 重复（相同域名）</div>`, html.EscapeString(p.Name))
			}
		}
		return ""
	}
	if msg := dupError(s.ProvidersSnapshot()); msg != "" {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, msg)
		return
	}

	// Validate connectivity
	profile := clientprofile.Config{
		Mode: clientMode, CodexUserAgent: codexUA, CodexOriginator: codexOriginator, ClaudeCodeUserAgent: claudeCodeUA,
		AnthropicVersion: anthropicVersion, AnthropicBeta: anthropicBeta,
	}
	_, err := s.engine.FetchModels(r.Context(), baseURL, apiKey, profile)

	// Add to providers.json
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
	s.providers = append(s.providers, newProv)
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()

	if saveErr := config.SaveProviders(s.cfg.ProvidersFile, provs); saveErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `<div class="result-error">保存失败: %s</div>`, html.EscapeString(saveErr.Error()))
		return
	}

	// Upsert to DB
	s.store.UpsertProvider(name, baseURL, apiFormat, "")

	msg := fmt.Sprintf("已添加 %s", name)
	if err != nil {
		msg += fmt.Sprintf(" (连接验证失败: %s, 但已保存)", err)
	}

	fmt.Fprintf(w, `<div class="result-success">%s <a href="/">返回总览</a></div>`, html.EscapeString(msg))

	// Trigger initial check in background
	go s.RunCheckAndStore(context.Background(), []provider.Provider{newProv}, "manual", checker.ModeFull)
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	// Hold lock across both DB and in-memory deletion
	s.mu.Lock()
	if dp, _ := s.store.GetProviderByName(name); dp != nil {
		s.store.DeleteProvider(dp.ID)
	}
	var remaining []provider.Provider
	for _, p := range s.providers {
		if p.Name != name {
			remaining = append(remaining, p)
		}
	}
	s.providers = remaining
	s.mu.Unlock()

	config.SaveProviders(s.cfg.ProvidersFile, remaining)

	// Rebuild proxy routing table to remove deleted provider
	s.rebuildProxyTable(remaining)

	// Redirect to dashboard
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleTogglePin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	for i, p := range s.providers {
		if p.Name == name {
			s.providers[i].Pinned = !s.providers[i].Pinned
			break
		}
	}
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()
	config.SaveProviders(s.cfg.ProvidersFile, provs)
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(name))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleToggleDisable(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	for i, p := range s.providers {
		if p.Name == name {
			s.providers[i].Disabled = !s.providers[i].Disabled
			break
		}
	}
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()
	config.SaveProviders(s.cfg.ProvidersFile, provs)
	s.rebuildProxyTable(provs)
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(name))
	w.WriteHeader(http.StatusOK)
}

// handleTogglePause toggles RoutePaused: the provider stays in the check
// rotation (so its recovery is still monitored) but is excluded from proxy
// routing. This is the "stop using this site" control, distinct from
// handleToggleDisable which stops both checks AND routing.
func (s *Server) handleTogglePause(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	for i, p := range s.providers {
		if p.Name == name {
			s.providers[i].RoutePaused = !s.providers[i].RoutePaused
			break
		}
	}
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()
	config.SaveProviders(s.cfg.ProvidersFile, provs)
	s.rebuildProxyTable(provs)
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(name))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleUpdateNote(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	r.ParseForm()
	note := r.FormValue("note")
	s.mu.Lock()
	for i, p := range s.providers {
		if p.Name == name {
			s.providers[i].Note = note
			break
		}
	}
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()
	config.SaveProviders(s.cfg.ProvidersFile, provs)
	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(name))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleEditProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	r.ParseForm()
	newName := r.FormValue("name")
	baseURL := r.FormValue("base_url")
	apiKey := r.FormValue("api_key")
	accessToken := r.FormValue("access_token")
	_, accessTokenProvided := r.Form["access_token"]
	apiFormat := r.FormValue("api_format")
	clientMode := r.FormValue("client_mode")
	_, clientModeProvided := r.Form["client_mode"]
	codexUA := r.FormValue("codex_user_agent")
	_, codexUAProvided := r.Form["codex_user_agent"]
	codexOriginator := r.FormValue("codex_originator")
	_, codexOriginatorProvided := r.Form["codex_originator"]
	claudeCodeUA := r.FormValue("claude_code_user_agent")
	_, claudeCodeUAProvided := r.Form["claude_code_user_agent"]
	anthropicVersion := r.FormValue("anthropic_version")
	_, anthropicVersionProvided := r.Form["anthropic_version"]
	anthropicBeta := r.FormValue("anthropic_beta")
	_, anthropicBetaProvided := r.Form["anthropic_beta"]
	note := r.FormValue("note")
	_, noteProvided := r.Form["note"]
	priorityStr := r.FormValue("priority")
	_, priorityProvided := r.Form["priority"]

	var priority float64
	if priorityStr != "" {
		fmt.Sscanf(priorityStr, "%f", &priority)
	}

	if newName != "" && !isValidProviderName(newName) {
		http.Error(w, "invalid name", http.StatusBadRequest)
		return
	}
	if baseURL != "" {
		if u, err := url.Parse(baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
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
	for _, value := range []string{codexUA, codexOriginator, claudeCodeUA, anthropicVersion, anthropicBeta} {
		if !isValidHeaderOverride(value) {
			http.Error(w, "invalid client profile header override", http.StatusBadRequest)
			return
		}
	}

	// Hold lock across both DB and in-memory updates to avoid TOCTOU
	s.mu.Lock()
	effectiveName := name
	if dp, err := s.store.GetProviderByName(name); err == nil && dp != nil {
		if newName != "" && newName != name {
			s.store.RenameProvider(dp.ID, newName)
			effectiveName = newName
		}
		if baseURL != "" || apiFormat != "" {
			effectiveURL := dp.BaseURL
			if baseURL != "" {
				effectiveURL = baseURL
			}
			effectiveFormat := dp.APIFormat
			if apiFormat != "" {
				effectiveFormat = apiFormat
			}
			s.store.UpsertProvider(effectiveName, effectiveURL, effectiveFormat, dp.Platform)
		}
	}
	for i, p := range s.providers {
		if p.Name == name {
			if newName != "" {
				s.providers[i].Name = newName
			}
			if baseURL != "" {
				s.providers[i].BaseURL = baseURL
			}
			if apiKey != "" {
				s.providers[i].APIKey = apiKey
			}
			if apiFormat != "" {
				s.providers[i].APIFormat = apiFormat
			}
			if clientModeProvided {
				s.providers[i].ClientMode = clientMode
			}
			// Presence-gated fields: a partial form (missing input) must not wipe
			// existing values. Submitting the field with an empty value still
			// clears it intentionally.
			if codexUAProvided {
				s.providers[i].CodexUserAgent = codexUA
			}
			if codexOriginatorProvided {
				s.providers[i].CodexOriginator = codexOriginator
			}
			if claudeCodeUAProvided {
				s.providers[i].ClaudeCodeUserAgent = claudeCodeUA
			}
			if anthropicVersionProvided {
				s.providers[i].AnthropicVersion = anthropicVersion
			}
			if anthropicBetaProvided {
				s.providers[i].AnthropicBeta = anthropicBeta
			}
			if accessTokenProvided {
				s.providers[i].AccessToken = accessToken
			}
			if noteProvided {
				s.providers[i].Note = note
			}
			if priorityProvided {
				s.providers[i].Priority = priority
			}
			break
		}
	}
	provs := make([]provider.Provider, len(s.providers))
	copy(provs, s.providers)
	s.mu.Unlock()
	config.SaveProviders(s.cfg.ProvidersFile, provs)

	// Rebuild proxy routing table immediately so priority changes take effect
	s.rebuildProxyTable(provs)

	w.Header().Set("HX-Redirect", "/provider/"+url.PathEscape(effectiveName))
	w.WriteHeader(http.StatusOK)
}
