package server

// Rendered dashboard pages: the provider grid, the cross-provider model view,
// a single provider's detail page and the fingerprint report.

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

// isClaudeModel returns true if the model name is an Anthropic Claude model.
func isClaudeModel(model string) bool {
	return clientprofile.IsClaudeModel(model)
}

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
		card := ProviderCard{
			Name:     dp.Name,
			Status:   dp.Status,
			Platform: dp.Platform,
			URL:      dp.BaseURL,
			Health:   int(dp.Health),
			Balance:  dp.LastBalance,
			ErrorMsg: dp.LastError,
		}
		if meta, ok := provMeta[dp.Name]; ok {
			card.Pinned = meta.Pinned
			card.Note = meta.Note
			card.HasAccessToken = meta.AccessToken != ""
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

	// Events
	events, _ := s.store.GetRecentEvents(20)
	for _, e := range events {
		data.Events = append(data.Events, EventItem{
			Type:      e.Type,
			Provider:  e.Provider,
			Model:     e.Model,
			Message:   e.Message,
			CreatedAt: e.CreatedAt.Format("15:04"),
			Read:      e.Read,
		})
	}

	s.render(w, "dashboard.html", data)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("模型视图")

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
					if cap.ToolUse != nil && *cap.ToolUse && cap.Streaming != nil && *cap.Streaming && isClaudeModel(k.model) {
						anyCC = true
					}
				}
			}
			if fp, ok := fpByKey[[2]string{pr.providerName, k.model}]; ok {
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
				row.CCCompat = cap.ToolUse != nil && *cap.ToolUse && cap.Streaming != nil && *cap.Streaming && isClaudeModel(model)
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

func (s *Server) handleProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	dp, err := s.store.GetProviderByName(name)
	if err != nil {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	data := s.basePageData(dp.Name)
	provMeta := s.findProvider(dp.Name)
	data.Provider = &struct {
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
	}{
		Name:   dp.Name,
		Status: dp.Status,
		Health: int(dp.Health),
		URL:    dp.BaseURL,
	}
	if provMeta != nil {
		data.Provider.Pinned = provMeta.Pinned
		data.Provider.Note = provMeta.Note
		data.Provider.APIKey = provMeta.APIKey
		data.Provider.AccessToken = provMeta.AccessToken
		data.Provider.APIFormat = provMeta.APIFormat
		data.Provider.ClientMode = provider.NormalizeClientMode(provMeta.ClientMode)
		data.Provider.CodexUA = provMeta.CodexUserAgent
		data.Provider.CodexOriginator = provMeta.CodexOriginator
		data.Provider.ClaudeCodeUA = provMeta.ClaudeCodeUserAgent
		data.Provider.AnthropicVersion = provMeta.AnthropicVersion
		data.Provider.AnthropicBeta = provMeta.AnthropicBeta
		data.Provider.Priority = provMeta.Priority
		data.Provider.Disabled = provMeta.Disabled
		data.Provider.RoutePaused = provMeta.RoutePaused
	}

	// Get stored test results for this provider
	storedResults, _ := s.store.GetProviderResults(dp.ID)
	resultMap := make(map[string]store.CheckResultRow)
	for _, cr := range storedResults {
		resultMap[cr.Model] = cr
	}

	// Page loads must never depend on an external relay. The explicit check
	// button refreshes this snapshot; until then, show the last stored result.
	allModels := make([]string, 0, len(storedResults))
	for _, cr := range storedResults {
		allModels = append(allModels, cr.Model)
	}

	// Build model rows from the current stored snapshot.
	seen := make(map[string]bool)
	for _, m := range allModels {
		if seen[m] {
			continue
		}
		seen[m] = true
		row := ModelRow{
			Model:  m,
			Vendor: provider.IdentifyVendor(m),
			Status: "untested",
		}
		if cr, ok := resultMap[m]; ok {
			row.Status = cr.Status
			row.Correct = cr.Correct
			row.LatencyMs = cr.LatencyMs
			row.Error = cr.ErrorMsg
			row.CheckedAt = cr.CheckedAt
		}
		data.Models = append(data.Models, row)
	}

	// Sort: correct first (by latency asc), then wrong, then untested, then error
	sort.Slice(data.Models, func(i, j int) bool {
		a, b := data.Models[i], data.Models[j]
		aRank := modelSortRank(a)
		bRank := modelSortRank(b)
		if aRank != bRank {
			return aRank < bRank
		}
		return a.LatencyMs < b.LatencyMs
	})

	s.render(w, "provider.html", data)
}

func (s *Server) handleFingerprint(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("指纹鉴别")

	rows, _ := s.store.GetLatestFingerprints()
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
		// Format L1-L4 as "correct/total" using question counts per level
		levelTotals := map[int]int{}
		for _, q := range checker.FingerprintQuestions {
			levelTotals[q.Level]++
		}
		vr.L1 = fmt.Sprintf("%d/%d", row.L1, levelTotals[1])
		vr.L2 = fmt.Sprintf("%d/%d", row.L2, levelTotals[2])
		vr.L3 = fmt.Sprintf("%d/%d", row.L3, levelTotals[3])
		vr.L4 = fmt.Sprintf("%d/%d", row.L4, levelTotals[4])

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
