package proxy

import (
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

// maxRoutableAge bounds how stale a check result may be and still feed the
// routing table. Beyond it the snapshot is a zombie — the station likely went
// dark or dropped the model — so it's excluded and the proxy never routes on
// weeks-old "available" data. The front-end flags such rows as stale, and the
// run-time breaker is a second line of defense. Mirrors store.maxStaleAge.
const maxRoutableAge = 48 * time.Hour

// ScoredProvider is a routing candidate with a computed score.
type ScoredProvider struct {
	ResponsesOptionalTools *bool
	ProviderID             int64
	ProviderName           string
	BaseURL                string
	EvidenceKey            string               `json:"-"`
	APIKey                 string               `json:"-"`
	APIFormat              string               // "chat" or "responses"
	ClientProfile          clientprofile.Config `json:"-"` // Claude Messages providers are not routable here
	UseOutboundProxy       bool                 `json:"-"`
	Vendor                 string
	Score                  float64
	LatencyMs              int64
	ChatStreaming          *bool
	ChatToolUse            *bool
	ResponsesBasic         *bool
	ResponsesStreaming     *bool
	ResponsesToolUse       *bool
	ResponsesStreamTools   *bool
	CheckedAt              time.Time
	Breakdown              ScoreBreakdown // populated during Rebuild
}

type RequestRequirements struct {
	NeedsStreaming bool
	NeedsTools     bool
	NeedsToolCall  bool
}

type rankedCandidate struct {
	ScoredProvider
	matchRank int
}

type DebugCandidate struct {
	ScoredProvider
	MatchRank    int
	BreakerState BreakerState
	Requests     int64
	Errors       int64
	ErrorRate    float64
}

// RoutingTable maps model names to scored provider lists, rebuilt after each check.
type RoutingTable struct {
	mu     sync.RWMutex
	models map[string][]ScoredProvider // model → providers sorted by score desc
}

func NewRoutingTable() *RoutingTable {
	return &RoutingTable{
		models: make(map[string][]ScoredProvider),
	}
}

// FingerprintScore holds a fingerprint score for a (provider, model) pair.
type FingerprintScore struct {
	TotalScore  int
	ExpectedMin int
	Verdict     string
}

// Rebuild reconstructs the routing table from the latest check results and provider list.
// fingerprints maps (providerName, model) to fingerprint scores for quality-based routing.
func (rt *RoutingTable) Rebuild(
	results []store.CheckResultRow,
	dbProviders []store.ProviderRow,
	memProviders []provider.Provider,
	fingerprints map[[2]string]FingerprintScore,
	capabilities map[int64]map[string]store.CapabilityRow,
) {
	configByName := make(map[string]provider.Provider, len(memProviders))
	for _, p := range memProviders {
		if !p.Disabled && !p.RoutePaused {
			configByName[p.Name] = p
		}
	}
	dbByID := make(map[int64]store.ProviderRow, len(dbProviders))
	for _, p := range dbProviders {
		dbByID[p.ID] = p
	}

	newModels := make(map[string][]ScoredProvider)

	for _, r := range results {
		if provider.ShouldSkip(r.Model) {
			continue
		}
		// A successful API response remains available even when one stochastic
		// arithmetic sample was wrong. Keep it behind passing candidates rather
		// than turning one answer into a hard availability gate.
		if r.Status != "ok" {
			continue
		}

		// Zombie filter: a result not successfully re-checked within maxRoutableAge
		// is stale (station went dark / dropped the model); don't route on it.
		if !r.CheckedAt.IsZero() && time.Since(r.CheckedAt) > maxRoutableAge {
			continue
		}

		p, ok := configByName[r.ProviderName]
		dp := dbByID[r.ProviderID]
		if !ok || p.APIKey == "" || p.BaseURL == "" || dp.Name != p.Name || strings.TrimRight(p.BaseURL, "/") != strings.TrimRight(dp.BaseURL, "/") {
			continue
		}
		profile := p.ClientProfile()
		resolvedClientMode := profile.ModeFor(r.Model)
		// The public proxy speaks OpenAI Chat/Responses. A Claude Code upstream
		// requires Anthropic Messages conversion, so admitting it here would make
		// a successful health check become a guaranteed runtime failure.
		if resolvedClientMode == provider.ClientModeClaudeCode {
			continue
		}

		// Fingerprints are inexpensive synthetic samples, so they may adjust
		// priority modestly but cannot establish model identity or truth.
		// Score: 0.45 × latency + 0.45 × health + 0.10 × fingerprint
		// Provider-level health feeds into the score as a continuous factor,
		// NOT as a hard gate. A provider with health=40% gets a lower score
		// but its individually-correct models still enter the routing table.
		latencyScore := 1.0 - clamp(float64(r.LatencyMs)/30000.0, 0, 1)
		healthScore := dp.Health / 100.0

		// Providers in error/down state get an additional penalty but are not excluded.
		// This keeps their correct models routable at reduced priority.
		pStatus := dp.Status
		providerPenalty := 1.0
		if pStatus == "error" {
			providerPenalty = 0.3
		} else if pStatus == "down" {
			providerPenalty = 0.5
		} else if pStatus == "degraded" {
			providerPenalty = 0.8
		}
		fpScore := 0.0
		fpVerdict := ""
		fpKey := [2]string{r.ProviderName, r.Model}
		if fp, ok := fingerprints[fpKey]; ok && !strings.HasPrefix(fp.Verdict, "NETWORK") {
			fpScore = clamp(float64(fp.TotalScore)/10.0, 0, 1)
			fpVerdict = fp.Verdict
			// Penalize suspected/fake heavily
			if fp.Verdict == "LIKELY FAKE" || fp.Verdict == "FAIL" {
				fpScore = 0
			} else if strings.Contains(fp.Verdict, "SUSPECTED") || strings.Contains(fp.Verdict, "MISMATCH") {
				fpScore *= 0.3
			}
		}
		baseScore := 0.45*latencyScore + 0.45*healthScore + 0.10*fpScore
		if fpVerdict == "" {
			baseScore = 0.45*latencyScore + 0.45*healthScore
		}
		score := baseScore

		// Manual priority boost (default 1.0, set >1 to prioritize)
		priMul := p.Priority
		if priMul <= 0 {
			priMul = 1.0
		}
		score *= priMul
		score *= providerPenalty
		if !r.Correct {
			score *= 0.15
		}

		effectiveFormat := dp.APIFormat
		if resolvedClientMode == provider.ClientModeCodex {
			effectiveFormat = "responses"
		}
		sp := ScoredProvider{
			ProviderID: r.ProviderID, EvidenceKey: p.EvidenceKey(),
			ProviderName: r.ProviderName,
			BaseURL:      p.BaseURL, CheckedAt: r.CheckedAt,
			APIKey:           p.APIKey,
			APIFormat:        effectiveFormat,
			ClientProfile:    profile.WithMode(resolvedClientMode),
			UseOutboundProxy: p.UseOutboundProxy,
			Vendor:           r.Vendor,
			Score:            score,
			LatencyMs:        r.LatencyMs,
			Breakdown: ScoreBreakdown{
				LatencyScore:       latencyScore,
				HealthScore:        healthScore,
				FingerprintScore:   fpScore,
				FingerprintVerdict: fpVerdict,
				BaseScore:          baseScore,
				PriorityMul:        priMul,
			},
		}
		if caps, ok := capabilities[r.ProviderID]; ok {
			if cap, ok := caps[r.Model]; ok {
				if cap.ChatTestedAt.Valid && time.Since(cap.ChatTestedAt.Time) <= maxRoutableAge {
					sp.ChatStreaming = cap.Streaming
					sp.ChatToolUse = cap.ToolUse
				}
				if cap.ResponsesTestedAt.Valid && time.Since(cap.ResponsesTestedAt.Time) <= maxRoutableAge {
					sp.ResponsesBasic = cap.ResponsesBasic
					sp.ResponsesStreaming = cap.ResponsesStreaming
					sp.ResponsesToolUse = cap.ResponsesToolUse
				}
				if cap.ResponsesOptionalToolsAt.Valid && time.Since(cap.ResponsesOptionalToolsAt.Time) <= maxRoutableAge {
					sp.ResponsesOptionalTools = cap.ResponsesOptionalTools
				}
				if cap.ResponsesStreamToolsAt.Valid && time.Since(cap.ResponsesStreamToolsAt.Time) <= maxRoutableAge {
					sp.ResponsesStreamTools = cap.ResponsesStreamTools
				}
			}
		}

		newModels[r.Model] = append(newModels[r.Model], sp)
	}

	// Sort each model's providers by score descending
	for model := range newModels {
		sort.Slice(newModels[model], func(i, j int) bool {
			return newModels[model][i].Score > newModels[model][j].Score
		})
	}

	rt.mu.Lock()
	rt.models = newModels
	rt.mu.Unlock()
}

// Select returns an ordered list of providers for the given model and API format.
// Breaker state and live error rates are applied dynamically at selection time.
func (rt *RoutingTable) Select(model, apiFormat string, req RequestRequirements, stats *Stats, breakers *Breakers) []ScoredProvider {
	candidates, _ := rt.rankedCandidates(model, apiFormat, req, stats, breakers, nil)
	if len(candidates) == 0 {
		return nil
	}

	return orderCandidates(candidates)
}

func (rt *RoutingTable) DebugSelection(model, apiFormat string, req RequestRequirements, stats *Stats, breakers *Breakers) []DebugCandidate {
	candidates, entries, _, _ := rt.SelectWithExplanation(model, apiFormat, req, stats, breakers)
	out := make([]DebugCandidate, len(candidates))
	for i, c := range candidates {
		debug := DebugCandidate{ScoredProvider: c, MatchRank: entries[i].MatchRank}
		key := routeKey{c.ProviderID, model, apiFormat}
		if breakers != nil {
			debug.BreakerState = breakers.GetState(key)
		}
		if stats != nil {
			if snap, ok := stats.snapshot(key); ok {
				debug.Requests = snap.Requests
				debug.Errors = snap.Errors
				debug.ErrorRate = float64(snap.Errors) / float64(snap.Requests)
			}
		}
		out[i] = debug
	}
	return out
}

func applyRequestRequirements(sp ScoredProvider, requestFormat string, req RequestRequirements) (ScoredProvider, int, bool) {
	toolUse, streaming, basic := capabilitiesForRequest(sp, requestFormat)
	matchRank := 0

	if requestFormat == "responses" {
		if req.NeedsStreaming && req.NeedsTools {
			joint := sp.ResponsesOptionalTools
			if req.NeedsToolCall {
				joint = sp.ResponsesStreamTools
			}
			if joint != nil {
				return sp, 0, *joint
			}
			// Non-stream tool use is a different wire shape. Keep a joint
			// candidate exploratory until that precise combination is measured.
			toolUse = nil
		}
		switch {
		case req.NeedsStreaming && streaming != nil && *streaming:
			// Some providers support only streamed Responses.

		case basic != nil && !*basic:
			return sp, 0, false
		case basic != nil && *basic:
			// Capability probes trump the provider's declared wire format.
			// If we already proved /responses works, don't force traffic onto
			// a lower-quality "native responses" provider just because its
			// metadata says APIFormat=responses.
		case sp.APIFormat == "responses":
			matchRank += 1
		default:
			matchRank += 2
		}
	}

	if req.NeedsTools {
		switch {
		case toolUse != nil && *toolUse:
		case toolUse != nil && !*toolUse:
			return sp, 0, false
		default:
			if req.NeedsToolCall {
				matchRank += 3
			} else {
				matchRank += 2
			}
		}
	}

	if req.NeedsStreaming {
		switch {
		case streaming != nil && !*streaming:
			return sp, 0, false
		case streaming == nil:
			matchRank += 1
		}
	}

	return sp, matchRank, true
}

func capabilitiesForRequest(sp ScoredProvider, requestFormat string) (toolUse, streaming, basic *bool) {
	if requestFormat == "responses" {
		return sp.ResponsesToolUse, sp.ResponsesStreaming, sp.ResponsesBasic
	}
	return sp.ChatToolUse, sp.ChatStreaming, nil
}

// applyErrorPenalty adjusts a provider's score based on live proxy error rate.
// Minimum 5 requests before penalty kicks in (avoid penalizing on noise).
func applyErrorPenalty(sp ScoredProvider, model, apiFormat string, stats *Stats) float64 {
	snap, ok := stats.snapshot(routeKey{sp.ProviderID, model, apiFormat})
	if !ok || snap.Requests < 5 {
		return sp.Score
	}
	errorRate := float64(snap.Errors) / float64(snap.Requests)
	// Linear penalty: 10% error rate → score × 0.9, 50% → score × 0.5
	return sp.Score * (1.0 - errorRate)
}

// selectionExplanation collects filtering reasons when non-nil.
type selectionExplanation struct {
	Filtered []FilteredEntry
}

func (sp ScoredProvider) expired() bool {
	return !sp.CheckedAt.IsZero() && time.Since(sp.CheckedAt) > maxRoutableAge
}

func (rt *RoutingTable) rankedCandidates(model, apiFormat string, req RequestRequirements, stats *Stats, breakers *Breakers, explain *selectionExplanation) ([]rankedCandidate, *rankedCandidate) {
	rt.mu.RLock()
	all := rt.models[model]
	rt.mu.RUnlock()

	if len(all) == 0 {
		return nil, nil
	}

	var candidates []rankedCandidate
	var bestOpen *rankedCandidate // highest-scoring open-breaker candidate, kept as a forced-probe fallback
	for _, sp := range all {
		if sp.expired() {
			continue
		}
		if !matchFormat(sp.APIFormat, apiFormat) {
			if explain != nil {
				explain.Filtered = append(explain.Filtered, FilteredEntry{
					ProviderID: sp.ProviderID, ProviderName: sp.ProviderName,
					ReasonCode: "format_mismatch",
					Detail:     fmt.Sprintf("chat request to %s-format provider", sp.APIFormat),
				})
			}
			continue
		}
		adjusted, rank, ok := applyRequestRequirements(sp, apiFormat, req)
		if !ok {
			if explain != nil {
				explain.Filtered = append(explain.Filtered, FilteredEntry{
					ProviderID: sp.ProviderID, ProviderName: sp.ProviderName,
					ReasonCode: "capability_unsupported",
					Detail:     filterReasonFromRequirements(sp, apiFormat, req),
				})
			}
			continue
		}
		if breakers != nil {
			state := breakers.GetState(routeKey{sp.ProviderID, model, apiFormat})
			switch state {
			case BreakerOpen:
				if explain != nil {
					explain.Filtered = append(explain.Filtered, FilteredEntry{
						ProviderID: sp.ProviderID, ProviderName: sp.ProviderName,
						ReasonCode: "breaker_open",
						Detail:     "circuit breaker open",
					})
				}
				// This candidate passed format + capability and is excluded only by
				// its open breaker. Remember the best such one so SelectWithExplanation
				// can fall back to a single forced probe if nothing else can route.
				cand := rankedCandidate{ScoredProvider: adjusted, matchRank: rank}
				if bestOpen == nil || cand.matchRank < bestOpen.matchRank ||
					(cand.matchRank == bestOpen.matchRank && cand.Score > bestOpen.Score) {
					bestOpen = &cand
				}
				continue
			case BreakerHalfOpen:
				adjusted.Score *= 0.3
			case BreakerSuspect:
				adjusted.Score *= 0.5
			}
		}
		if stats != nil {
			adjusted.Score = applyErrorPenalty(adjusted, model, apiFormat, stats)
		}
		candidates = append(candidates, rankedCandidate{
			ScoredProvider: adjusted,
			matchRank:      rank,
		})
	}
	if len(candidates) == 0 {
		return nil, bestOpen
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].matchRank != candidates[j].matchRank {
			return candidates[i].matchRank < candidates[j].matchRank
		}
		return candidates[i].Score > candidates[j].Score
	})
	return candidates, bestOpen
}

// filterReasonFromRequirements returns a human-readable explanation of why
// capability requirements weren't met.
func filterReasonFromRequirements(sp ScoredProvider, requestFormat string, req RequestRequirements) string {
	toolUse, streaming, basic := capabilitiesForRequest(sp, requestFormat)
	if requestFormat == "responses" && basic != nil && !*basic {
		return "responses API unsupported"
	}
	if req.NeedsTools && toolUse != nil && !*toolUse {
		return requestFormat + " tool_use unsupported"
	}
	if req.NeedsStreaming && streaming != nil && !*streaming {
		return requestFormat + " streaming unsupported"
	}
	return "capability mismatch"
}

// Models returns a deduplicated list of all model names in the routing table.
func (rt *RoutingTable) Models() []string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	models := make([]string, 0, len(rt.models))
	for m, candidates := range rt.models {
		if slices.ContainsFunc(candidates, func(sp ScoredProvider) bool { return !sp.expired() }) {
			models = append(models, m)
		}
	}
	sort.Strings(models)
	return models
}

// Ready returns true if the routing table has at least one model.
func (rt *RoutingTable) Ready() bool {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return len(rt.models) > 0
}

// ModelProviderCount returns the number of providers serving each model.
func (rt *RoutingTable) ModelProviderCount() map[string]int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	counts := make(map[string]int, len(rt.models))
	for m, providers := range rt.models {
		for _, sp := range providers {
			if !sp.expired() {
				counts[m]++
			}
		}
	}
	return counts
}

// ProviderModelCount returns how many models each provider is routing.
func (rt *RoutingTable) ProviderModelCount() map[int64]int {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	counts := make(map[int64]int)
	for _, providers := range rt.models {
		seen := make(map[int64]bool)
		for _, sp := range providers {
			if !sp.expired() && !seen[sp.ProviderID] {
				counts[sp.ProviderID]++
				seen[sp.ProviderID] = true
			}
		}
	}
	return counts
}

// ModelInfo describes a model available in the routing table.
type ModelInfo struct {
	Model        string
	Vendor       string
	Providers    int
	BestProvider string
	BestLatency  int64
}

// ModelCatalog returns detailed info for every model in the routing table.
func (rt *RoutingTable) ModelCatalog() []ModelInfo {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	catalog := make([]ModelInfo, 0, len(rt.models))
	for model, providers := range rt.models {
		providers = slices.DeleteFunc(slices.Clone(providers), func(sp ScoredProvider) bool { return sp.expired() })
		if len(providers) == 0 {
			continue
		}
		best := providers[0]
		catalog = append(catalog, ModelInfo{
			Model:        model,
			Vendor:       best.Vendor,
			Providers:    len(providers),
			BestProvider: best.ProviderName,
			BestLatency:  best.LatencyMs,
		})
	}
	sort.Slice(catalog, func(i, j int) bool {
		if catalog[i].Vendor != catalog[j].Vendor {
			return catalog[i].Vendor < catalog[j].Vendor
		}
		return catalog[i].Model < catalog[j].Model
	})
	return catalog
}

func matchFormat(providerFormat, requestFormat string) bool {
	if providerFormat == "" {
		providerFormat = "chat"
	}
	// Only reject: chat request to a responses-only provider (no /chat/completions endpoint).
	// All other combos are allowed — most providers support both formats,
	// and failover handles the rare 404 from providers that don't.
	if requestFormat == "chat" && providerFormat == "responses" {
		return false
	}
	return true
}

func weightedSelect(candidates []ScoredProvider) ScoredProvider {
	if len(candidates) == 1 {
		return candidates[0]
	}

	// 90% pick the best; 10% probe an alternative for health awareness. But only
	// explore among alternatives within 50% of the best score — otherwise a lone
	// weak straggler (e.g. a flaky or fingerprint-penalized provider scoring an
	// order of magnitude lower) would soak up 10% of live traffic for no reason.
	best := candidates[0].Score // already sorted by score desc
	floor := best * 0.5
	var eligible []ScoredProvider
	for _, c := range candidates[1:] {
		if c.Score >= floor {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 || rand.Float64() < 0.9 {
		return candidates[0]
	}
	return eligible[rand.Intn(len(eligible))]
}

func clamp(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// DebugScores returns the raw scored providers for a given model, sorted by score desc.
func (rt *RoutingTable) DebugScores(model string) []ScoredProvider {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	src := rt.models[model]
	out := make([]ScoredProvider, len(src))
	copy(out, src)
	return out
}

// SelectWithExplanation is like Select but also returns filtering reasons for tracing.
// The final bool is forcedProbe: true when every real candidate was filtered and the
// returned single candidate is a best-effort forced probe of an open-breaker provider.
func (rt *RoutingTable) SelectWithExplanation(model, apiFormat string, req RequestRequirements, stats *Stats, breakers *Breakers) ([]ScoredProvider, []CandidateEntry, []FilteredEntry, bool) {
	var explain selectionExplanation
	candidates, bestOpen := rt.rankedCandidates(model, apiFormat, req, stats, breakers, &explain)

	// Build candidate entries for trace
	var candidateEntries []CandidateEntry
	for _, c := range candidates {
		state := BreakerHealthy
		if breakers != nil {
			state = breakers.GetState(routeKey{c.ProviderID, model, apiFormat})
		}
		candidateEntries = append(candidateEntries, CandidateEntry{
			ProviderID:   c.ProviderID,
			ProviderName: c.ProviderName,
			Score:        c.Score,
			MatchRank:    c.matchRank,
			BreakerState: state.String(),
			Breakdown:    c.Breakdown,
		})
	}

	if len(candidates) == 0 {
		// Every real candidate was filtered. If the only blocker is open breakers,
		// fall back to the best open provider as a single forced-probe candidate, so
		// a fully-blacked-out model still gets a recovery attempt instead of a hard 404.
		if bestOpen != nil {
			state := BreakerOpen
			if breakers != nil {
				state = breakers.GetState(routeKey{bestOpen.ProviderID, model, apiFormat})
			}
			entry := CandidateEntry{
				ProviderID:   bestOpen.ProviderID,
				ProviderName: bestOpen.ProviderName,
				Score:        bestOpen.Score,
				MatchRank:    bestOpen.matchRank,
				BreakerState: state.String(),
				Breakdown:    bestOpen.Breakdown,
			}
			return []ScoredProvider{bestOpen.ScoredProvider}, []CandidateEntry{entry}, explain.Filtered, true
		}
		return nil, candidateEntries, explain.Filtered, false
	}

	ordered := orderCandidates(candidates)
	sort.SliceStable(candidateEntries, func(i, j int) bool {
		return candidateEntries[i].ProviderID == ordered[0].ProviderID && candidateEntries[j].ProviderID != ordered[0].ProviderID
	})
	return ordered, candidateEntries, explain.Filtered, false
}

func orderCandidates(candidates []rankedCandidate) []ScoredProvider {
	bestRank := candidates[0].matchRank
	var top []ScoredProvider
	for _, candidate := range candidates {
		if candidate.matchRank != bestRank {
			break
		}
		top = append(top, candidate.ScoredProvider)
		if len(top) == 3 {
			break
		}
	}

	primary := weightedSelect(top)
	result := []ScoredProvider{primary}
	for _, candidate := range candidates {
		if candidate.ProviderID != primary.ProviderID {
			result = append(result, candidate.ScoredProvider)
		}
	}
	return result
}

// RoutingExplanation is the full explanation for a routing decision.
type RoutingExplanation struct {
	ForcedProbe bool             `json:"forced_probe"`
	Model       string           `json:"model"`
	Endpoint    string           `json:"endpoint"`
	Stream      bool             `json:"stream"`
	Tools       bool             `json:"tools"`
	Candidates  []CandidateEntry `json:"candidates"`
	Filtered    []FilteredEntry  `json:"filtered"`
}

// Explain returns a detailed explanation of the routing decision for a model+shape.
func (rt *RoutingTable) Explain(model, apiFormat string, req RequestRequirements, stats *Stats, breakers *Breakers) *RoutingExplanation {
	_, candidates, filtered, forced := rt.SelectWithExplanation(model, apiFormat, req, stats, breakers)
	return &RoutingExplanation{ForcedProbe: forced,
		Model:      model,
		Endpoint:   apiFormat,
		Stream:     req.NeedsStreaming,
		Tools:      req.NeedsTools,
		Candidates: candidates,
		Filtered:   filtered,
	}
}
