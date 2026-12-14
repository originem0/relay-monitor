package server

// Rendered dashboard pages: the provider grid, the cross-provider model view,
// a single provider's detail page and the fingerprint report.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

// providerTier groups dashboard cards by current usability for sorting (lower =
// higher up). It separates a temporarily-down station that still has fresh usable
// models from stale zombies and never-worked dead stations, which a raw
// health-descending sort lumps together (health is zeroed on a failed check).
func providerTier(c ProviderCard) int {
	fresh := !c.CheckedAt.IsZero() && time.Since(c.CheckedAt) <= 48*time.Hour
	switch {
	case c.Health > 0:
		return 0 // online, some models usable
	case c.ModelsOK > 0 && fresh:
		return 1 // temporarily down, but has fresh usable models
	case c.ModelsOK > 0:
		return 2 // zombie: usable models exist but data is stale
	default:
		return 3 // fully unusable
	}
}

// The routing snapshot and latest observation can be from different runs.
// Never interpret a catalog-only quick check as a failed inference request.
func dashboardOutcome(card ProviderCard) (string, string) {
	c := card.LatestCheck
	switch {
	case card.Disabled:
		return "disabled", "已禁用"
	case c == nil:
		return "unknown", "暂无记录"
	case time.Since(c.CheckedAt) > 48*time.Hour:
		return "unknown", "记录已过期"
	case c.Status == "incomplete":
		return "unknown", "巡检中断"
	case c.CatalogError != "":
		msg := strings.ToLower(c.CatalogError)
		switch {
		case strings.HasSuffix(msg, "已停止本站本轮后续请求"):
			if c.CauseLabel != "" {
				return "error", c.CauseLabel + " · 已停止"
			}
			return "error", "巡检已停止"
		case strings.Contains(msg, "(403)") && strings.Contains(msg, "banned"):
			return "error", "403 · 账号被封"
		case strings.Contains(msg, "(503)") && strings.Contains(msg, "maintenance"):
			return "error", "503 · 维护中"
		case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timed out"):
			return "error", "目录超时"
		case strings.Contains(msg, "lookup ") || strings.Contains(msg, "no such host"):
			return "error", "DNS 解析失败"
		case strings.Contains(msg, "certificate"):
			return "error", "证书异常"
		case strings.Contains(msg, "models list empty"):
			return "error", "目录为空"
		}
		for _, part := range strings.Split(c.CatalogError, "; ") {
			part = strings.TrimPrefix(strings.TrimPrefix(part, "codex: "), "claude_code: ")
			if m := catalogStatus.FindStringSubmatch(part); len(m) > 1 {
				switch m[1] {
				case "401":
					return "error", "401 · 鉴权失败"
				case "402":
					return "error", "402 · 付费限制"
				case "403":
					return "error", "403 · 拒绝访问"
				case "429":
					return "error", "429 · 请求限流"
				default:
					return "error", "目录 HTTP " + m[1]
				}
			}
		}
		return "error", "目录异常"
	case c.Status == noChatModelsStatus:
		return "catalog", "无对话模型"
	case c.Models == 0:
		return "catalog", "仅查目录"
	case c.Correct == 0:
		return "failed", "模型未通过"
	case c.Correct < c.Models:
		return "passed", "部分通过"
	default:
		return "passed", "全部通过"
	}
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("总览")
	data.Counts = make(map[string]int)

	// Build provider cards from DB
	dbProviders, err := s.store.GetProviders()
	if err != nil {
		log.Printf("[dashboard] load providers failed: %v", err)
		http.Error(w, "读取站点失败", 500)
		return
	}
	latestResults, err := s.store.GetLatestResults()
	if err != nil {
		log.Printf("[dashboard] load results failed: %v", err)
		http.Error(w, "读取全量结果失败", 500)
		return
	}
	checks, err := s.store.LatestProviderChecks(0)
	if err != nil {
		log.Printf("[dashboard] load recent checks: %v", err)
		http.Error(w, "读取最近巡检失败", 500)
		return
	}

	// Group results by provider
	provResults := make(map[int64][]store.CheckResultRow)
	for _, cr := range latestResults {
		if provider.ShouldSkip(cr.Model) {
			continue
		}
		provResults[cr.ProviderID] = append(provResults[cr.ProviderID], cr)
	}

	// Build pinned/note lookup from in-memory providers
	provMeta := make(map[string]provider.Provider)
	for _, p := range s.ProvidersSnapshot() {
		provMeta[p.Name] = p
	}

	for _, dp := range dbProviders {
		if _, configured := provMeta[dp.Name]; !configured {
			continue
		}
		card := ProviderCard{
			Name:           dp.Name,
			Status:         dp.Status,
			Platform:       dp.Platform,
			URL:            dp.BaseURL,
			Health:         int(dp.Health),
			BalanceError:   dp.BalanceError,
			BalanceUpdated: dp.BalanceCheckedAt.Time,
			ErrorMsg:       dp.LastError,
			LatestCheck:    s.dashboardProviderCheck(checks[dp.ID], dp.ID),
		}
		if check := card.LatestCheck; check != nil && check.Status != "" {
			card.ErrorMsg = check.Cause
			if card.ErrorMsg == "" {
				card.ErrorMsg = check.CatalogError
			}
		}
		if meta, ok := provMeta[dp.Name]; ok {
			card.Client = provider.NormalizeClientMode(meta.ClientMode)
			switch card.Client {
			case provider.ClientModeAuto:
				card.Client = "自动"
			case provider.ClientModeClaudeCode:
				card.Client = "Claude Code"
			case provider.ClientModeCodex:
				card.Client = "Codex"
			default:
				card.Client = "通用 · Chat"
				if meta.APIFormat == "responses" {
					card.Client = "通用 · Responses"
				}
			}
			card.Egress = "直连"
			if meta.UseOutboundProxy {
				card.Egress = "代理"
			}
			card.Pinned = meta.Pinned
			card.Note = meta.Note
			card.HasAccessToken = meta.AccessToken != ""
			if dp.LastBalance != nil && card.HasAccessToken {
				usd := *dp.LastBalance / meta.QuotaUnit()
				card.Balance = &usd
				card.LowBalance = s.cfg.BalanceThreshold > 0 && usd <= s.cfg.BalanceThreshold
			}
			card.Disabled = meta.Disabled
			card.RoutePaused = meta.RoutePaused
		}
		if results, ok := provResults[dp.ID]; ok {
			card.ModelsTotal = len(results)
			var totalLatency int64
			latencyCount := 0
			for _, cr := range results {
				if cr.Correct {
					card.ModelsOK++
				}
				if cr.Status == "ok" && cr.LatencyMs > 0 {
					totalLatency += cr.LatencyMs
					latencyCount++
				}
				if cr.CheckedAt.After(card.CheckedAt) {
					card.CheckedAt = cr.CheckedAt
				}
			}
			if latencyCount > 0 {
				card.AvgSeconds = float64(totalLatency) / float64(latencyCount) / 1000.0
			}
		}
		card.Group, card.Outcome = dashboardOutcome(card)
		data.Counts[card.Group]++
		data.Providers = append(data.Providers, card)
	}

	// Pinning is a dashboard preference independent of whether checks are enabled.
	sort.Slice(data.Providers, func(i, j int) bool {
		a, b := data.Providers[i], data.Providers[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if a.Disabled != b.Disabled {
			return !a.Disabled
		}
		if ta, tb := providerTier(a), providerTier(b); ta != tb {
			return ta < tb
		}
		if a.Health != b.Health {
			return a.Health > b.Health
		}
		if a.ModelsOK != b.ModelsOK {
			return a.ModelsOK > b.ModelsOK
		}
		if a.CheckedAt.Equal(b.CheckedAt) {
			return a.Name < b.Name
		}
		return a.CheckedAt.After(b.CheckedAt)
	})

	s.render(w, "dashboard.html", data)
}

func (s *Server) providerMap() map[string]provider.Provider {
	ps := make(map[string]provider.Provider)
	for _, p := range s.ProvidersSnapshot() {
		ps[p.Name] = p
	}
	return ps
}
func ccCompatible(p provider.Provider, model string, c store.CapabilityRow) bool {
	return provider.ResolveClientMode(p.ClientMode, model) == provider.ClientModeClaudeCode && c.ChatTestedAt.Valid && time.Since(c.ChatTestedAt.Time) <= 48*time.Hour && c.ToolUse != nil && *c.ToolUse && c.Streaming != nil && *c.Streaming
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("模型与站点")
	configured := s.providerMap()

	latestResults, err := s.store.GetLatestResults()
	if err != nil {
		log.Printf("[models] load results failed: %v", err)
	}
	allCaps, _ := s.store.GetAllCapabilities()

	// Build fingerprint lookup: (providerName, model) → FingerprintRow
	fpRows, _ := s.store.GetLatestFingerprints()
	fpByKey := make(map[[2]string]store.FingerprintRow, len(fpRows))
	for _, f := range fpRows {
		fpByKey[[2]string{f.ProviderName, f.Model}] = f
	}

	// Group results by model
	type modelKey struct{ model, vendor string }
	type provResult struct {
		providerID   int64
		providerName string
		latencyMs    int64
		correct      bool
		checkedAt    time.Time
	}
	grouped := make(map[modelKey][]provResult)
	var order []modelKey

	for _, cr := range latestResults {
		if provider.ShouldSkip(cr.Model) {
			continue
		}
		if _, ok := configured[cr.ProviderName]; !ok {
			continue
		}
		k := modelKey{cr.Model, cr.Vendor}
		if _, exists := grouped[k]; !exists {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], provResult{
			providerID:   cr.ProviderID,
			providerName: cr.ProviderName,
			latencyMs:    cr.LatencyMs,
			correct:      cr.Correct,
			checkedAt:    cr.CheckedAt,
		})
	}

	vendorSet := make(map[string]bool)
	for _, k := range order {
		results := grouped[k]
		vendorSet[k.vendor] = true

		mg := ModelGroup{
			Model:      k.model,
			Vendor:     k.vendor,
			TotalCount: len(results),
		}

		var bestLatency int64
		anyCC := false
		for _, pr := range results {
			if !pr.correct {
				continue
			}
			// Skip stale rows (>48h without re-verification). Cleanup purges them
			// from the DB, but until it runs a zombie row must not win best-provider
			// or inflate the available count. Mirrors proxy.maxRoutableAge.
			if !pr.checkedAt.IsZero() && time.Since(pr.checkedAt) > 48*time.Hour {
				continue
			}
			mg.AvailableCount++
			if bestLatency == 0 || pr.latencyMs < bestLatency {
				bestLatency = pr.latencyMs
				mg.BestProvider = pr.providerName
				mg.BestLatencyMs = pr.latencyMs
			}
		}

		for _, pr := range results {
			// Only compute fields needed by the summary row. Provider details are
			// rendered on demand by handleModelProviders so this page stays small.
			if caps, ok := allCaps[pr.providerID]; ok {
				if cap, ok := caps[k.model]; ok {
					if pr.correct && ccCompatible(configured[pr.providerName], k.model, cap) {
						anyCC = true
					}
				}
			}
			if fp, ok := fpByKey[[2]string{pr.providerName, k.model}]; ok {
				mg.HasFingerprint = true
				if fp.Verdict == "GENUINE" {
					mg.MeetsBaseline = true
				}
				if fp.TotalScore > mg.BestFPScore {
					mg.BestFPScore = fp.TotalScore
				}
			}
		}
		mg.CCCompat = anyCC
		data.ModelSummary.AvailableRoutes += mg.AvailableCount
		if mg.HasFingerprint {
			data.ModelSummary.Fingerprinted++
		}
		if mg.MeetsBaseline {
			data.ModelSummary.MeetsBaseline++
		}

		data.ModelGroups = append(data.ModelGroups, mg)
	}

	// Sort by available count descending
	sort.Slice(data.ModelGroups, func(i, j int) bool {
		if data.ModelGroups[i].AvailableCount != data.ModelGroups[j].AvailableCount {
			return data.ModelGroups[i].AvailableCount > data.ModelGroups[j].AvailableCount
		}
		return data.ModelGroups[i].Model < data.ModelGroups[j].Model
	})

	// Vendors list
	for v := range vendorSet {
		data.Vendors = append(data.Vendors, v)
	}
	sort.Strings(data.Vendors)

	s.render(w, "models.html", data)
}

func (s *Server) dashboardProviderCheck(check store.ProviderCheckRow, providerID int64) *providerCheckView {
	view := describeProviderCheck(check)
	if view == nil || view.Models == 0 {
		return view
	}
	results, err := s.store.ProviderRunResults(view.RunID, providerID)
	if err != nil {
		log.Printf("[dashboard] load check models for provider %d: %v", providerID, err)
		return view
	}
	view.Models, view.Correct = 0, 0
	skipped := false
	for _, result := range results {
		if provider.ShouldSkip(result.Model) {
			skipped = true
			continue
		}
		if result.Status == "untested" {
			continue
		}
		view.Models++
		if result.Correct {
			view.Correct++
		}
	}
	if view.Models == 0 && skipped && view.CatalogError == "" {
		view.Status = noChatModelsStatus
	}
	enrichProviderCheckCause(view, results)
	return view
}

func (s *Server) handleModelProviders(w http.ResponseWriter, r *http.Request) {
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" || len(model) > 512 {
		http.Error(w, "invalid model", http.StatusBadRequest)
		return
	}

	latestResults, err := s.store.GetResultsByModel(model)
	if err != nil {
		http.Error(w, "failed to load model results", http.StatusInternalServerError)
		return
	}
	if provider.ShouldSkip(model) {
		latestResults = nil
	}
	allCaps, _ := s.store.GetAllCapabilities()
	fpRows, _ := s.store.GetLatestFingerprints()
	fpByProvider := make(map[string]store.FingerprintRow)
	fpCountByProvider := make(map[string]int)
	for _, fp := range fpRows {
		fpCountByProvider[fp.ProviderName]++
		if fp.Model == model {
			fpByProvider[fp.ProviderName] = fp
		}
	}

	configured := s.providerMap()
	latestResults = slices.DeleteFunc(latestResults, func(r store.CheckResultRow) bool {
		_, ok := configured[r.ProviderName]
		return !ok || provider.ShouldSkip(r.Model)
	})
	var bestProvider string
	var bestLatency int64
	for _, cr := range latestResults {
		if !cr.Correct {
			continue
		}
		if !cr.CheckedAt.IsZero() && time.Since(cr.CheckedAt) > 48*time.Hour {
			continue
		}
		if bestLatency == 0 || cr.LatencyMs < bestLatency {
			bestProvider = cr.ProviderName
			bestLatency = cr.LatencyMs
		}
	}

	boolStr := func(b *bool) string {
		if b == nil {
			return ""
		}
		if *b {
			return "true"
		}
		return "false"
	}

	var rows []ModelProviderRow
	for _, cr := range latestResults {
		row := ModelProviderRow{
			ProviderName: cr.ProviderName,
			Model:        cr.Model,
			LatencyMs:    cr.LatencyMs,
			Correct:      cr.Correct,
			IsBest:       cr.ProviderName == bestProvider,
			Status:       cr.Status,
			ErrorMsg:     cr.ErrorMsg,
			CheckedAt:    cr.CheckedAt,
		}
		if caps, ok := allCaps[cr.ProviderID]; ok {
			if cap, ok := caps[model]; ok {
				row.ToolUse = boolStr(cap.ToolUse)
				row.Streaming = boolStr(cap.Streaming)
				row.CCCompat = cr.Correct && ccCompatible(configured[cr.ProviderName], model, cap)
			}
		}
		if fp, ok := fpByProvider[cr.ProviderName]; ok {
			row.Verdict = fp.Verdict
			row.FPScore = fp.TotalScore
			row.FPState = "exact"
			switch {
			case fp.Verdict == "GENUINE":
				row.VerdictClass = "genuine"
			case fp.Verdict == "PLAUSIBLE":
				row.VerdictClass = "plausible"
			case strings.Contains(fp.Verdict, "SUSPECTED") || strings.Contains(fp.Verdict, "MISMATCH"):
				row.VerdictClass = "suspected"
			default:
				row.VerdictClass = "fake"
			}
		} else if fpCountByProvider[cr.ProviderName] > 0 {
			row.FPState = "sampled"
		} else {
			row.FPState = "none"
		}
		rows = append(rows, row)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.tmpls["fragments"].ExecuteTemplate(w, "model_provider_rows.html", rows); err != nil {
		log.Printf("template model_provider_rows.html: %v", err)
	}
}

func (s *Server) handleNonChatModels(w http.ResponseWriter, r *http.Request) {
	p := s.findProvider(r.PathValue("name"))
	if p == nil {
		http.NotFound(w, r)
		return
	}
	if p.Disabled {
		http.Error(w, "站点已禁用", http.StatusConflict)
		return
	}
	models, err := s.engine.FetchNonChatModels(r.Context(), *p)
	data := struct {
		Models     []checker.NonChatModel
		Incomplete bool
	}{Models: models, Incomplete: err != nil}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpls["fragments"].ExecuteTemplate(w, "non_chat_models.html", data); err != nil {
		log.Printf("template non_chat_models.html: %v", err)
	}
}

var catalogStatus = regexp.MustCompile(`^(?:Auth failed \(|Permission denied \(|Endpoint not found \(|Rate limited \(|Server error \(|HTTP )([1-5][0-9]{2})(?:[):]|$)`)

func savedCatalogFailures(p provider.Provider, message string) []providerCatalogFailure {
	if message == "" {
		return nil
	}
	failure := func(mode, text string) providerCatalogFailure {
		row := providerCatalogFailure{Mode: mode, Message: text}
		if match := catalogStatus.FindStringSubmatch(text); len(match) != 0 {
			row.Status = match[1]
		} else if strings.HasPrefix(text, "parse models JSON: ") || text == "models list empty" || text == "catalog has no valid model IDs" {
			row.Status = "200"
		}
		for _, credential := range []string{p.APIKey, p.AccessToken} {
			if credential != "" {
				row.Message = strings.ReplaceAll(row.Message, credential, "[redacted]")
			}
		}
		return row
	}
	mode := provider.NormalizeClientMode(p.ClientMode)
	if mode == provider.ClientModeAuto {
		// Saved auto-mode errors list the failed branches in this order.
		if text, ok := strings.CutPrefix(message, "claude_code: "); ok {
			claude, codex, both := strings.Cut(text, "; codex: ")
			rows := []providerCatalogFailure{failure(provider.ClientModeClaudeCode, claude)}
			if both {
				rows = append(rows, failure(provider.ClientModeCodex, codex))
			}
			return rows
		}
		if text, ok := strings.CutPrefix(message, "codex: "); ok {
			return []providerCatalogFailure{failure(provider.ClientModeCodex, text)}
		}
	}
	return []providerCatalogFailure{failure(mode, message)}
}

func (s *Server) handleProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	provMeta := s.findProvider(name)
	if provMeta == nil {
		http.NotFound(w, r)
		return
	}
	dp, err := s.store.GetProviderByName(name)
	if err != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	data := s.basePageData(dp.Name)
	checks, err := s.store.LatestProviderChecks(dp.ID)
	if err != nil {
		log.Printf("[provider] load recent check for %s: %v", name, err)
	}
	latestCheck := describeProviderCheck(checks[dp.ID])
	redactCredential := func(value string) string {
		for _, credential := range []string{provMeta.APIKey, provMeta.AccessToken} {
			if credential != "" {
				value = strings.ReplaceAll(value, credential, "[redacted]")
			}
		}
		return value
	}
	catalogError := dp.LastError
	if latestCheck != nil && latestCheck.Status != "" {
		catalogError = latestCheck.CatalogError
		if strings.HasSuffix(catalogError, "已停止本站本轮后续请求") {
			catalogError = ""
		}
	}
	data.Provider = &providerDetail{
		Name:                   dp.Name,
		Status:                 dp.Status,
		Health:                 int(dp.Health),
		URL:                    dp.BaseURL,
		Pinned:                 provMeta.Pinned,
		Note:                   provMeta.Note,
		HasAPIKey:              provMeta.APIKey != "",
		HasAccessToken:         provMeta.AccessToken != "",
		BalanceError:           dp.BalanceError,
		APIFormat:              provMeta.APIFormat,
		ClientMode:             provider.NormalizeClientMode(provMeta.ClientMode),
		CodexUA:                provMeta.CodexUserAgent,
		CodexOriginator:        provMeta.CodexOriginator,
		ClaudeCodeUA:           provMeta.ClaudeCodeUserAgent,
		AnthropicVersion:       provMeta.AnthropicVersion,
		AnthropicBeta:          provMeta.AnthropicBeta,
		Priority:               provMeta.Priority,
		Disabled:               provMeta.Disabled,
		RoutePaused:            provMeta.RoutePaused,
		UseOutboundProxy:       provMeta.UseOutboundProxy,
		OutboundProxyAvailable: s.cfg.OutboundProxyURL != "",
		CatalogEndpoint:        strings.TrimRight(dp.BaseURL, "/") + "/models",
		CatalogFailures:        savedCatalogFailures(*provMeta, catalogError),
		StateUpdatedAt:         dp.UpdatedAt,
		LatestCheck:            latestCheck,
	}
	if catalogError != "" {
		if latestCheck != nil && latestCheck.Status != "" {
			data.Provider.CatalogRunID = latestCheck.RunID
			data.Provider.CatalogRunAt = latestCheck.CheckedAt
		} else if runID, endedAt, err := s.store.FindProviderFailureRun(name, catalogError, dp.UpdatedAt); err == nil {
			data.Provider.CatalogRunID, data.Provider.CatalogRunAt = runID, endedAt
		}
	}
	if comparison := provMeta.ClientComparison; comparison.Result != "" && comparison.EvidenceKey == provMeta.EvidenceKey() {
		data.Provider.ClientComparison = comparison
	}
	if data.Provider.HasAccessToken && dp.LastBalance != nil {
		data.Provider.Balance = fmt.Sprintf("$%.2f", *dp.LastBalance/provMeta.QuotaUnit())
	}

	// The complete snapshot anchors the display. Newer quick or incomplete-run
	// observations replace only the matching rows so the table reflects the latest
	// evidence without making a partial run authoritative for routing.
	storedResults, _ := s.store.GetProviderResults(dp.ID)
	var latestCheckResults []store.CheckResultRow
	if latestCheck != nil && latestCheck.Planned == 0 && latestCheck.Models > 0 && len(storedResults) > latestCheck.Models {
		latestCheck.Planned = len(storedResults)
		latestCheck.PlanEstimated = true
		latestCheck.Coverage = fmt.Sprintf("本轮记录 %d 个模型结果；旧完整快照含 %d 个模型，历史记录没有保存本轮计划数", latestCheck.Models, len(storedResults))
		latestCheck.Summary = latestCheck.Coverage + " · " + latestCheck.CauseLabel
	}
	resultMap := make(map[string]ModelRow, len(storedResults))
	addRow := func(cr store.CheckResultRow, quick bool) {
		if provider.ShouldSkip(cr.Model) {
			return
		}
		isLatestCheck := latestCheck != nil && cr.RunID == latestCheck.RunID
		if current, ok := resultMap[cr.Model]; ok && current.CheckedAt.After(cr.CheckedAt) && !isLatestCheck {
			return
		}
		resultMap[cr.Model] = ModelRow{
			Model: cr.Model, Vendor: provider.IdentifyVendor(cr.Model), Status: cr.Status,
			Correct: cr.Correct, LatencyMs: cr.LatencyMs, Error: redactCredential(cr.ErrorMsg),
			CheckedAt: cr.CheckedAt, QuickCheck: quick, LatestCheck: isLatestCheck, ProbeFormat: cr.ProbeFormat,
		}
	}
	for _, cr := range storedResults {
		addRow(cr, false)
		if cr.CheckedAt.After(data.Provider.ResultsAt) {
			data.Provider.ResultsAt = cr.CheckedAt
			data.Provider.ResultsRunID = cr.RunID
		}
	}
	if latestCheck != nil && latestCheck.RunID == data.Provider.ResultsRunID {
		latestCheckResults = storedResults
	}
	latestInTable := false
	if snapshot := data.Provider.ResultsRunID; snapshot != "" {
		quickResults, err := s.store.ProviderQuickResultsAfter(dp.ID, snapshot, data.Provider.ResultsAt)
		if err != nil {
			log.Printf("[provider] load quick model results for %s: %v", name, err)
		}
		for _, cr := range quickResults {
			addRow(cr, true)
			latestInTable = latestInTable || (latestCheck != nil && cr.RunID == latestCheck.RunID)
			if latestCheck != nil && cr.RunID == latestCheck.RunID {
				latestCheckResults = append(latestCheckResults, cr)
			}
		}
	}
	if latestCheck != nil && latestCheck.Models > 0 && latestCheck.RunID != data.Provider.ResultsRunID && !latestInTable {
		recentResults, err := s.store.ProviderRunResults(latestCheck.RunID, dp.ID)
		if err != nil {
			log.Printf("[provider] load recent models for %s: %v", name, err)
		} else {
			latestCheckResults = recentResults
			for _, result := range recentResults {
				addRow(result, latestCheck.ModeLabel == "快检")
			}
		}
	}
	enrichProviderCheckCause(latestCheck, latestCheckResults)
	if latestCheck != nil {
		latestCheck.CatalogError = redactCredential(latestCheck.CatalogError)
		latestCheck.Cause = redactCredential(latestCheck.Cause)
		latestCheck.Summary = redactCredential(latestCheck.Summary)
		latestCheck.Coverage = redactCredential(latestCheck.Coverage)
		latestCheck.CauseLabel = redactCredential(latestCheck.CauseLabel)
	}

	for _, row := range resultMap {
		data.Models = append(data.Models, row)
	}

	// Put the latest observations first, then rank by result and latency.
	sort.Slice(data.Models, func(i, j int) bool {
		a, b := data.Models[i], data.Models[j]
		if a.LatestCheck != b.LatestCheck {
			return a.LatestCheck
		}
		if a.QuickCheck != b.QuickCheck {
			return a.QuickCheck
		}
		aRank := modelSortRank(a)
		bRank := modelSortRank(b)
		if aRank != bRank {
			return aRank < bRank
		}
		if a.LatencyMs != b.LatencyMs {
			return a.LatencyMs < b.LatencyMs
		}
		return a.Model < b.Model
	})

	s.render(w, "provider.html", data)
}

func enrichProviderCheckCause(view *providerCheckView, results []store.CheckResultRow) {
	if view == nil || view.CatalogError == "" {
		return
	}
	wanted := catalogStatus.FindStringSubmatch(view.CatalogError)
	for _, result := range results {
		if result.Status != "error" {
			continue
		}
		found := catalogStatus.FindStringSubmatch(result.ErrorMsg)
		if len(found) < 2 || len(wanted) > 1 && found[1] != wanted[1] {
			continue
		}
		view.CauseModel = result.Model
		view.Cause = result.ErrorMsg
		view.CauseLabel = providerFailureLabel(result.ErrorMsg)
		view.Summary = view.Coverage + " · " + view.CauseLabel
		return
	}
}

func (s *Server) handleFingerprint(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("能力回归")

	plan, err := s.store.FingerprintPlan(s.ProvidersSnapshot())
	if err != nil {
		log.Printf("fingerprint plan: %v", err)
		http.Error(w, "读取抽样计划失败", 500)
		return
	}
	data.Plan = plan
	data.MaxRequests = plan.Models * (len(checker.FingerprintQuestions) + 1)
	rows, err := s.store.FingerprintReport()
	if err != nil {
		http.Error(w, "读取能力样本失败", 500)
		return
	}
	for _, row := range rows {
		vr := FingerprintViewRow{
			CheckedAt:     row.CheckedAt,
			ProviderName:  row.ProviderName,
			Model:         row.Model,
			TotalScore:    row.TotalScore,
			ExpectedTier:  row.ExpectedTier,
			ExpectedMin:   row.ExpectedMin,
			Verdict:       row.Verdict,
			SelfIDVerdict: row.SelfIDVerdict,
			SelfIDDetail:  row.SelfIDDetail,
		}
		var answers map[string]checker.FingerprintAnswer
		levelTotals := make(map[int]int)
		if json.Unmarshal([]byte(row.AnswersJSON), &answers) == nil {
			for _, q := range checker.FingerprintQuestions {
				if ans, ok := answers[q.ID]; ok {
					if !ans.NetworkError {
						levelTotals[q.Level]++
						vr.Valid++
					}
					result := "答错"
					if ans.NetworkError {
						result = "请求失败"
					} else if ans.Correct {
						result = "答对"
					}
					vr.Answers = append(vr.Answers, fmt.Sprintf("L%d · %s · %s · 期望 %s · 返回 %s", q.Level, q.ID, result, ans.Expected, checker.TruncateRunes(ans.Raw, 500)))
				}
			}
		}
		vr.L1 = fmt.Sprintf("%d/%d", row.L1, levelTotals[1])
		vr.L2 = fmt.Sprintf("%d/%d", row.L2, levelTotals[2])
		vr.L3 = fmt.Sprintf("%d/%d", row.L3, levelTotals[3])
		vr.L4 = fmt.Sprintf("%d/%d", row.L4, levelTotals[4])

		if len(answers) == 0 {
			vr.L1, vr.L2, vr.L3, vr.L4 = fmt.Sprint(row.L1), fmt.Sprint(row.L2), fmt.Sprint(row.L3), fmt.Sprint(row.L4)
		}
		switch {
		case strings.HasPrefix(row.Verdict, "NETWORK"):
			vr.VerdictClass = "verdict-untested"
		case row.Verdict == "GENUINE":
			vr.VerdictClass = "verdict-good"
		case row.Verdict == "PLAUSIBLE":
			vr.VerdictClass = "verdict-info"
		case strings.Contains(row.Verdict, "SUSPECTED") || strings.Contains(row.Verdict, "MISMATCH"):
			vr.VerdictClass = "verdict-warn"
		default:
			vr.VerdictClass = "verdict-bad"
		}
		data.Fingerprints = append(data.Fingerprints, vr)
	}

	sort.SliceStable(data.Fingerprints, func(i, j int) bool { return data.Fingerprints[i].CheckedAt.After(data.Fingerprints[j].CheckedAt) })
	s.render(w, "fingerprint.html", data)
}

func (s *Server) handleCheckRun(w http.ResponseWriter, r *http.Request) {
	run, results, err := s.store.CheckRun(r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "尚无检测记录", 404)
		return
	}
	if err != nil {
		http.Error(w, "读取检测记录失败", 500)
		return
	}
	data := s.basePageData("巡检结果")
	data.RecentRuns, err = s.store.RecentCheckRuns()
	if err != nil {
		http.Error(w, "读取历史记录失败", 500)
		return
	}
	configured := s.providerMap()
	resultsByProvider := make(map[string][]store.CheckResultRow)
	redact := func(name, msg string) string {
		p := configured[name]
		for _, key := range []string{p.APIKey, p.AccessToken} {
			if key != "" {
				msg = strings.ReplaceAll(msg, key, "[redacted]")
			}
		}
		return msg
	}
	if run.Mode == "quick" || run.Mode == "full" {
		checks, err := s.store.RunProviderChecks(run.ID)
		if err != nil {
			http.Error(w, "读取站点记录失败", 500)
			return
		}
		for _, c := range checks {
			c.CatalogError = redact(c.Name, c.CatalogError)
			data.RunStations = append(data.RunStations, stationRunView{Name: c.Name, Check: describeProviderCheck(c.ProviderCheckRow)})
		}
		data.MissingStations = max(0, run.Providers-len(checks))
	}
	for name := range configured {
		if strings.HasPrefix(run.Summary, name+": ") {
			run.Summary = redact(name, run.Summary)
		}
	}
	for i, r := range results {
		results[i].ErrorMsg = redact(r.ProviderName, r.ErrorMsg)
		resultsByProvider[r.ProviderName] = append(resultsByProvider[r.ProviderName], results[i])
	}
	for i := range data.RunStations {
		view := data.RunStations[i].Check
		if view == nil {
			continue
		}
		view.Cause = redact(data.RunStations[i].Name, view.Cause)
		enrichProviderCheckCause(view, resultsByProvider[data.RunStations[i].Name])
		view.Cause = redact(data.RunStations[i].Name, view.Cause)
	}
	data.Run = &run
	data.RunResults = results
	s.render(w, "run.html", data)
}
