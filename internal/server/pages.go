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

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("总览")

	// Build provider cards from DB
	dbProviders, err := s.store.GetProviders()
	if err != nil {
		log.Printf("[dashboard] load providers failed: %v", err)
	}
	latestResults, err := s.store.GetLatestResults()
	if err != nil {
		log.Printf("[dashboard] load results failed: %v", err)
	}
	checks, err := s.store.LatestProviderChecks(0)
	if err != nil {
		log.Printf("[dashboard] load recent checks: %v", err)
	}

	// Group results by provider
	provResults := make(map[int64][]store.CheckResultRow)
	for _, cr := range latestResults {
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
			Name:         dp.Name,
			Status:       dp.Status,
			Platform:     dp.Platform,
			URL:          dp.BaseURL,
			Health:       int(dp.Health),
			BalanceError: dp.BalanceError, BalanceUpdated: dp.BalanceCheckedAt.Time,
			ErrorMsg:    dp.LastError,
			LatestCheck: describeProviderCheck(checks[dp.ID]),
		}
		if check := card.LatestCheck; check != nil && check.Status != "" {
			card.ErrorMsg = check.CatalogError
		}
		if meta, ok := provMeta[dp.Name]; ok {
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
				if cr.LatencyMs > 0 {
					totalLatency += cr.LatencyMs
					latencyCount++
				}
				if cr.CheckedAt.After(card.CheckedAt) {
					card.CheckedAt = cr.CheckedAt
				}
			}
			if latencyCount > 0 {
				card.AvgLatencyMs = float64(totalLatency) / float64(latencyCount) / 1000.0
			}
		}
		data.Providers = append(data.Providers, card)
	}

	// Sort into availability tiers, then within each tier. The provider-level
	// health field gets zeroed on a failed check (e.g. a models-list timeout),
	// which would otherwise dump a station that still has fresh usable models
	// (a transient provider failure keeps the snapshot — see persistProviderResult)
	// into the same bucket as never-worked dead stations and stale zombies, sorted
	// by name. Tiering on "fresh usable models" instead keeps a temporarily-down
	// station visible above the truly dead ones. Pinned always floats to the top.
	sort.Slice(data.Providers, func(i, j int) bool {
		a, b := data.Providers[i], data.Providers[j]
		if a.Pinned != b.Pinned {
			return a.Pinned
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
	data := s.basePageData("模型视图")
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
	latestResults = slices.DeleteFunc(latestResults, func(r store.CheckResultRow) bool { _, ok := configured[r.ProviderName]; return !ok })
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
	catalogError := dp.LastError
	if latestCheck != nil && latestCheck.Status != "" {
		catalogError = latestCheck.CatalogError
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

	// The full snapshot anchors the display to the active configuration. Recent
	// quick results replace individual displayed rows without affecting routing.
	storedResults, _ := s.store.GetProviderResults(dp.ID)
	resultMap := make(map[string]ModelRow, len(storedResults))
	addRow := func(cr store.CheckResultRow, quick bool) {
		resultMap[cr.Model] = ModelRow{
			Model: cr.Model, Vendor: provider.IdentifyVendor(cr.Model), Status: cr.Status,
			Correct: cr.Correct, LatencyMs: cr.LatencyMs, Error: cr.ErrorMsg,
			CheckedAt: cr.CheckedAt, QuickCheck: quick,
		}
	}
	for _, cr := range storedResults {
		addRow(cr, false)
		if cr.CheckedAt.After(data.Provider.ResultsAt) {
			data.Provider.ResultsAt = cr.CheckedAt
			data.Provider.ResultsRunID = cr.RunID
		}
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
		}
	}
	if latestCheck != nil && latestCheck.Models > 0 && latestCheck.RunID != data.Provider.ResultsRunID && !latestInTable {
		data.Provider.RecentModels, err = s.store.ProviderRunResults(latestCheck.RunID, dp.ID)
		if err != nil {
			log.Printf("[provider] load recent models for %s: %v", name, err)
		}
	}

	for _, row := range resultMap {
		data.Models = append(data.Models, row)
	}

	// Put quick-checked models first, then rank by result and latency.
	sort.Slice(data.Models, func(i, j int) bool {
		a, b := data.Models[i], data.Models[j]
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

func (s *Server) handleFingerprint(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("能力回归")

	rows, _ := s.store.FingerprintReport()
	for _, row := range rows {
		vr := FingerprintViewRow{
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
					}
					vr.Answers = append(vr.Answers, fmt.Sprintf("%s · %s", q.ID, checker.TruncateRunes(ans.Raw, 500)))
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
	data.Run = &run
	data.RunResults = results
	s.render(w, "run.html", data)
}
