package server

// Check orchestration: running a check across providers, deciding whether a run
// is authoritative enough to replace the current snapshot, capability probing,
// and the endpoints that trigger checks and fingerprinting by hand.

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/store"
)

func shouldProbeResponsesCapability(model, providerFormat string) bool {
	if providerFormat == "responses" {
		return true
	}
	low := strings.ToLower(model)
	return strings.Contains(low, "gpt-5") ||
		strings.Contains(low, "gpt-4.1") ||
		strings.Contains(low, "codex") ||
		strings.HasPrefix(low, "o1") ||
		strings.HasPrefix(low, "o3") ||
		strings.HasPrefix(low, "o4")
}

// manualCheckTimeout bounds a manual single-station check now that it no longer
// dies with the client request. Generous enough for a large catalog at the
// configured request interval, bounded so a wedged upstream cannot hold the
// global check flag forever.
const manualCheckTimeout = 15 * time.Minute

const capabilityRefreshInterval = 24 * time.Hour
const capabilityProbeLimit = 6

type capabilityProbeTarget struct {
	Result        checker.TestResult
	NeedChat      bool
	NeedResponses bool
}

type providerRunSummary struct {
	Models   int
	OK       int
	Correct  int
	Status   string
	Health   float64
	ErrorMsg string
}

func chatCapabilityNeedsRefresh(row store.CapabilityRow) bool {
	if row.Streaming == nil || row.ToolUse == nil {
		return true
	}
	return !row.ChatTestedAt.Valid || time.Since(row.ChatTestedAt.Time) >= capabilityRefreshInterval
}

func responsesCapabilityNeedsRefresh(row store.CapabilityRow) bool {
	if row.ResponsesBasic == nil || row.ResponsesStreaming == nil || row.ResponsesToolUse == nil {
		return true
	}
	return !row.ResponsesTestedAt.Valid || time.Since(row.ResponsesTestedAt.Time) >= capabilityRefreshInterval
}

func summarizeProviderResults(results []checker.TestResult, providerErr string) providerRunSummary {
	summary := providerRunSummary{
		Models: len(results),
		Status: "down",
	}
	for _, r := range results {
		if r.Status == "ok" {
			summary.OK++
		}
		if r.Correct {
			summary.Correct++
		}
	}
	if summary.Models > 0 {
		ratio := float64(summary.Correct) / float64(summary.Models)
		switch {
		case ratio > 0.8:
			summary.Status = "ok"
		case ratio > 0.5:
			summary.Status = "degraded"
		}
		summary.Health = ratio * 100
	}
	if providerErr != "" && summary.Models == 0 {
		summary.Status = "error"
		summary.ErrorMsg = providerErr
	}
	return summary
}

func capabilityModelPriority(model string) int {
	low := strings.ToLower(model)
	switch {
	case low == "gpt-5.4" || strings.HasPrefix(low, "gpt-5.4-"):
		return 0
	case strings.HasPrefix(low, "gpt-5") && !strings.Contains(low, "codex"):
		return 1
	case strings.HasPrefix(low, "gpt-4.1"):
		return 2
	case strings.HasPrefix(low, "o4"):
		return 3
	case strings.HasPrefix(low, "o3"):
		return 4
	case strings.HasPrefix(low, "o1"):
		return 5
	case strings.Contains(low, "codex"):
		return 6
	case strings.HasPrefix(low, "gpt"):
		return 7
	default:
		return 8
	}
}

func selectCapabilityProbeTargets(prov provider.Provider, results []checker.TestResult, existing []store.CapabilityRow, limit int) []capabilityProbeTarget {
	capByModel := make(map[string]store.CapabilityRow, len(existing))
	for _, c := range existing {
		capByModel[c.Model] = c
	}

	targets := make([]capabilityProbeTarget, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		if !r.Correct || seen[r.Model] {
			continue
		}
		seen[r.Model] = true

		capRow, hasCap := capByModel[r.Model]
		resolvedMode := provider.ResolveClientMode(prov.ClientMode, r.Model)
		var needChat, needResponses bool
		switch resolvedMode {
		case provider.ClientModeClaudeCode:
			// Anthropic Messages capabilities are stored in the existing chat
			// columns because they represent the same downstream-facing features.
			needChat = !hasCap || chatCapabilityNeedsRefresh(capRow)
		case provider.ClientModeCodex:
			needResponses = !hasCap || responsesCapabilityNeedsRefresh(capRow)
		default:
			needChat = prov.APIFormat != "responses" && (!hasCap || chatCapabilityNeedsRefresh(capRow))
			needResponses = shouldProbeResponsesCapability(r.Model, prov.APIFormat) &&
				(!hasCap || responsesCapabilityNeedsRefresh(capRow))
		}
		if !needChat && !needResponses {
			continue
		}

		targets = append(targets, capabilityProbeTarget{
			Result:        r,
			NeedChat:      needChat,
			NeedResponses: needResponses,
		})
	}

	sort.SliceStable(targets, func(i, j int) bool {
		a := targets[i]
		b := targets[j]
		if a.NeedResponses != b.NeedResponses {
			return a.NeedResponses
		}
		if pa, pb := capabilityModelPriority(a.Result.Model), capabilityModelPriority(b.Result.Model); pa != pb {
			return pa < pb
		}
		if a.NeedChat != b.NeedChat {
			return a.NeedChat
		}
		if a.Result.LatencyMs != b.Result.LatencyMs {
			return a.Result.LatencyMs < b.Result.LatencyMs
		}
		return a.Result.Model < b.Result.Model
	})

	if limit > 0 && len(targets) > limit {
		targets = targets[:limit]
	}
	return targets
}

func (s *Server) refreshProviderMetadataAndCapabilities(ctx context.Context, prov provider.Provider, providerID int64, results []checker.TestResult) {
	if ctx.Err() != nil {
		return
	}

	dbProv, err := s.store.GetProviderByName(prov.Name)
	if err == nil && dbProv.Platform == "unknown" {
		if platform := checker.DetectPlatform(ctx, s.engine.Client, prov.BaseURL); platform != "unknown" {
			if err := s.store.UpdateProviderPlatform(providerID, platform); err != nil {
				log.Printf("[platform] %s: update error: %v", prov.Name, err)
			}
		}
	}

	if ctx.Err() != nil {
		return
	}

	if prov.AccessToken != "" {
		bi, berr := checker.QueryBalance(ctx, s.engine.Client, prov.BaseURL, prov.AccessToken)
		if berr != nil {
			log.Printf("[balance] %s: error: %v", prov.Name, berr)
		} else if bi != nil {
			log.Printf("[balance] %s: quota=%.0f", prov.Name, bi.Remaining)
			if err := s.store.UpdateProviderBalance(providerID, bi.Remaining); err != nil {
				log.Printf("[balance] %s: update error: %v", prov.Name, err)
			}
		} else {
			log.Printf("[balance] %s: no data (token may be invalid)", prov.Name)
		}
	}

	if ctx.Err() != nil {
		return
	}

	existingCaps, err := s.store.GetCapabilities(providerID)
	if err != nil {
		log.Printf("[capability] %s: load error: %v", prov.Name, err)
		return
	}
	targets := selectCapabilityProbeTargets(prov, results, existingCaps, capabilityProbeLimit)
	if len(targets) == 0 {
		return
	}

	var summaries []string
	for _, target := range targets {
		var formats []string
		if target.NeedResponses {
			formats = append(formats, "responses")
		}
		if target.NeedChat {
			formats = append(formats, "chat")
		}
		summaries = append(summaries, fmt.Sprintf("%s[%s]", target.Result.Model, strings.Join(formats, "+")))
	}
	log.Printf("[capability] %s: probing %s", prov.Name, strings.Join(summaries, ", "))

	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}

		if target.NeedResponses {
			caps := checker.ProbeResponsesCapabilities(ctx, s.engine.Client, prov.BaseURL, prov.APIKey, target.Result.Model, prov.ClientProfile())
			if caps.Basic != nil || caps.Streaming != nil || caps.ToolUse != nil {
				if err := s.store.UpsertCapability(providerID, target.Result.Model, "responses", caps.Basic, caps.Streaming, caps.ToolUse); err != nil {
					log.Printf("[capability] %s/%s responses update error: %v", prov.Name, target.Result.Model, err)
				}
			}
		}
		if target.NeedChat {
			caps := checker.ProbeCapabilities(ctx, s.engine.Client, prov.BaseURL, prov.APIKey, target.Result.Model, "chat", prov.ClientProfile())
			if caps.Streaming != nil || caps.ToolUse != nil {
				if err := s.store.UpsertCapability(providerID, target.Result.Model, "chat", nil, caps.Streaming, caps.ToolUse); err != nil {
					log.Printf("[capability] %s/%s chat update error: %v", prov.Name, target.Result.Model, err)
				}
			}
		}
	}
}

func (s *Server) rebuildProxyTable(memProviders []provider.Provider) {
	if s.proxy == nil {
		return
	}

	s.proxyRebuildMu.Lock()
	defer s.proxyRebuildMu.Unlock()

	// Disabled/route-paused exclusion now lives inside RebuildTable (router),
	// so every caller — including main.go's startup rebuild — gets it for free.
	results, err := s.store.GetLatestResults()
	if err != nil {
		log.Printf("[proxy] rebuild skipped: failed to load results: %v", err)
		return
	}
	dbProviders, err := s.store.GetProviders()
	if err != nil {
		log.Printf("[proxy] rebuild skipped: failed to load providers: %v", err)
		return
	}
	caps, err := s.store.GetAllCapabilities()
	if err != nil {
		log.Printf("[proxy] rebuild: capabilities load failed (proceeding without): %v", err)
	}
	s.proxy.RebuildTable(results, dbProviders, memProviders, s.buildFingerprintMap(), caps)
}

func checkRunModeLabel(mode checker.CheckMode) string {
	if mode == checker.ModeFull {
		return "full"
	}
	return "basic"
}

func authoritativeProviderState(mode checker.CheckMode, pr *checker.ProviderResult) (replaceCurrent bool, updateProvider bool) {
	if mode != checker.ModeFull || pr == nil {
		return false, false
	}
	if pr.Error != "" {
		// Provider-level failure (DNS, connection refused, auth error, models list empty).
		// Update the provider's status/error fields so the dashboard shows the problem,
		// but do NOT clear current_results. Transient network failures should not evict
		// previously-verified models from the routing table. The old check data stays
		// valid until a successful check replaces it.
		return false, true
	}
	if len(pr.Results) != pr.ModelsPlanned {
		// Fewer results than the run planned to produce — it was interrupted
		// mid-provider. A partial run must not replace the snapshot, since the
		// untested models would be silently deleted as "no longer offered".
		return false, false
	}
	return true, true
}

// persistProviderResult writes one provider's check outcome to the store with the
// correct snapshot policy, returning the run summary and whether the current
// snapshot was authoritatively replaced (used for change detection). checkedAt is
// the run-level timestamp stamped on every row, so all of this provider's models
// share one coherent checked_at instead of per-row now().
//
//   - success (full check, all models tested): replace the snapshot verbatim.
//   - persistent provider failure (empty model list / auth — not transient):
//     clear the snapshot so a dead station stops appearing as usable.
//   - transient provider failure: leave the snapshot intact (likely a blip).
func (s *Server) persistProviderResult(runID string, pid int64, pr *checker.ProviderResult, mode checker.CheckMode, checkedAt time.Time) (providerRunSummary, bool, error) {
	summary := summarizeProviderResults(pr.Results, pr.Error)
	replaceCurrent, updateProvider := authoritativeProviderState(mode, pr)
	clearCurrent := mode == checker.ModeFull && pr.Error != "" && !store.IsTransientError(pr.Error)
	isComplete := replaceCurrent && pr.Error == "" && len(pr.Results) == pr.ModelsPlanned

	// An incomplete run is discarded on purpose, but it used to leave no trace at
	// all: no snapshot change, no status change, no log. From the outside a check
	// that silently did nothing is indistinguishable from one that never ran.
	if mode == checker.ModeFull && pr.Error == "" && len(pr.Results) != pr.ModelsPlanned {
		log.Printf("[check] %s: run incomplete (%d/%d models tested), snapshot and status left untouched",
			pr.Provider, len(pr.Results), pr.ModelsPlanned)
	}

	err := s.store.ApplyProviderCheckEx(
		runID, pid, toStoreCheckResults(pr.Results), checkedAt,
		replaceCurrent, isComplete, clearCurrent, updateProvider,
		summary.Status, summary.Health, summary.ErrorMsg,
	)
	return summary, replaceCurrent, err
}

func toStoreCheckResults(results []checker.TestResult) []store.CheckResultInput {
	out := make([]store.CheckResultInput, 0, len(results))
	for _, r := range results {
		out = append(out, store.CheckResultInput{
			Model:        r.Model,
			Vendor:       r.Vendor,
			Status:       r.Status,
			Correct:      r.Correct,
			Answer:       r.Answer,
			LatencyMs:    r.LatencyMs,
			ErrorMsg:     r.Error,
			HasReasoning: r.HasReasoning,
		})
	}
	return out
}

// RunCheckAndStore runs a check, persists results per-provider as they complete.
func (s *Server) RunCheckAndStore(ctx context.Context, provs []provider.Provider, triggerType string, mode checker.CheckMode) {
	// Filter out disabled providers
	var active []provider.Provider
	for _, p := range provs {
		if !p.Disabled {
			active = append(active, p)
		}
	}
	provs = active

	s.mu.Lock()
	if s.isChecking {
		s.mu.Unlock()
		log.Printf("[check] %s check skipped: another check is already running", triggerType)
		return
	}
	s.isChecking = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.isChecking = false
		s.lastCheck = time.Now()
		s.mu.Unlock()
	}()

	runID := fmt.Sprintf("%d", time.Now().UnixNano())
	if err := s.store.InsertCheckRun(runID, checkRunModeLabel(mode), triggerType); err != nil {
		log.Printf("insert check run %s: %v", runID, err)
		return
	}
	runFinished := false
	defer func() {
		if runFinished {
			return
		}
		summary := "check aborted"
		if ctx.Err() != nil {
			summary = ctx.Err().Error()
		}
		if err := s.store.AbortCheckRun(runID, summary); err != nil {
			log.Printf("abort check run %s: %v", runID, err)
		}
		s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: summary})
	}()

	// Sync providers to DB
	provIDs := make(map[string]int64)
	for _, p := range provs {
		id, err := s.store.UpsertProvider(p.Name, p.BaseURL, p.APIFormat, p.Platform)
		if err != nil {
			log.Printf("upsert provider %s: %v", p.Name, err)
			continue
		}
		provIDs[p.Name] = id
		// Seed balance from providers.json if DB has none
		if p.LastKnownQuota > 0 {
			dp, _ := s.store.GetProviderByName(p.Name)
			if dp != nil && dp.LastBalance == nil {
				s.store.UpdateProviderBalance(id, p.LastKnownQuota)
			}
		}
	}

	// Snapshot previous results for change detection
	prevResults, _ := s.store.GetLatestResults()
	prevByProvider := make(map[int64]map[string]checker.PreviousModel)
	for _, cr := range prevResults {
		if prevByProvider[cr.ProviderID] == nil {
			prevByProvider[cr.ProviderID] = make(map[string]checker.PreviousModel)
		}
		prevByProvider[cr.ProviderID][cr.Model] = checker.PreviousModel{
			Status:  cr.Status,
			Correct: cr.Correct,
		}
	}

	var (
		totalMu                                            sync.Mutex
		totalProviders, totalModels, totalOK, totalCorrect int
	)

	logFn := func(msg string) {
		ts := time.Now().Format("15:04:05")
		log.Printf("[%s] %s", ts, msg)
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: msg})
	}

	s.sseHub.Publish(SSEEvent{Type: "check_started", Data: fmt.Sprintf("%d 个站点", len(provs))})

	// Each provider's results are written immediately when it finishes
	s.engine.RunCheck(ctx, provs, mode, logFn, func(pr *checker.ProviderResult) {
		pid, ok := provIDs[pr.Provider]
		if !ok {
			return
		}

		// Each provider's results share one run-level timestamp captured when the
		// provider finishes, so its models get a coherent checked_at.
		checkedAt := time.Now()
		runSummary, replaceCurrent, err := s.persistProviderResult(runID, pid, pr, mode, checkedAt)
		if err != nil {
			log.Printf("[store] %s: apply provider check failed: %v", pr.Provider, err)
			return
		}

		totalMu.Lock()
		totalProviders++
		totalModels += runSummary.Models
		totalOK += runSummary.OK
		totalCorrect += runSummary.Correct
		totalMu.Unlock()

		// Change detection
		if replaceCurrent {
			if prev := prevByProvider[pid]; prev != nil {
				for _, de := range checker.Diff(pr.Provider, pr.Results, prev) {
					s.store.InsertEvent(de.Type, de.Provider, de.Model, de.OldValue, de.NewValue, de.Message)
					s.sseHub.Publish(SSEEvent{Type: "event_created", Data: de.Message})
					if s.notifier != nil {
						s.notifier.HandleEvent(de.Type, de.Provider, de.Model, de.OldValue, de.NewValue, de.Message)
					}
				}
			}
		}

		// Routing table is rebuilt once at the end of the check (after
		// FinishCheckRun), not per finished provider. Rebuilding per provider
		// meant up to N full rebuilds per check — each reloading all current
		// results, capabilities and fingerprints, serialized under
		// proxyRebuildMu. Routing keeps serving the previous snapshot until the
		// check finishes, which is acceptable at an 8h cadence and the runtime
		// breaker still reacts to live failures in the meantime.

		// Push per-provider SSE update so dashboard refreshes incrementally
		s.sseHub.Publish(SSEEvent{Type: "provider_done", Data: pr.Provider})

		// Platform detection + balance + capability (lightweight, per provider)
		prov := s.findProvider(pr.Provider)
		if prov == nil {
			return
		}
		s.refreshProviderMetadataAndCapabilities(ctx, *prov, pid, pr.Results)
	})

	totalMu.Lock()
	summary := fmt.Sprintf("%d providers, %d models, %d ok, %d correct",
		totalProviders, totalModels, totalOK, totalCorrect)
	totalMu.Unlock()
	if err := s.store.FinishCheckRun(runID, totalProviders, totalModels, totalOK, totalCorrect, summary); err != nil {
		log.Printf("finish check run %s: %v", runID, err)
		return
	}
	runFinished = true
	s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: summary})

	// Rebuild proxy routing table with fresh check data
	if s.proxy != nil {
		s.rebuildProxyTable(s.ProvidersSnapshot())
		log.Printf("[proxy] routing table rebuilt: %d models", len(s.proxy.Table().Models()))
	}
}

// buildFingerprintMap builds a lookup map from (providerName, model) → FingerprintScore.
func (s *Server) buildFingerprintMap() map[[2]string]proxy.FingerprintScore {
	fps, err := s.store.GetLatestFingerprints()
	if err != nil || len(fps) == 0 {
		return nil
	}
	m := make(map[[2]string]proxy.FingerprintScore, len(fps))
	for _, f := range fps {
		m[[2]string{f.ProviderName, f.Model}] = proxy.FingerprintScore{
			TotalScore:  f.TotalScore,
			ExpectedMin: f.ExpectedMin,
			Verdict:     f.Verdict,
		}
	}
	return m
}

func (s *Server) handleTriggerCheck(w http.ResponseWriter, r *http.Request) {
	mode := checker.ModeFull
	if r.URL.Query().Get("mode") == "quick" {
		mode = checker.ModeQuick
	}

	s.mu.Lock()
	checking := s.isChecking
	s.mu.Unlock()
	if checking {
		http.Error(w, `{"error":"check already running"}`, http.StatusConflict)
		return
	}

	go s.RunCheckAndStore(context.Background(), s.ProvidersSnapshot(), "manual", mode)

	w.WriteHeader(http.StatusAccepted)
	label := "全量"
	if mode == checker.ModeQuick {
		label = "快速"
	}
	w.Write([]byte(fmt.Sprintf(`{"status":"started","mode":"%s"}`, label)))
}

func (s *Server) handleTriggerSingleCheck(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	var target *provider.Provider
	s.mu.Lock()
	for i := range s.providers {
		if strings.EqualFold(s.providers[i].Name, name) {
			p := s.providers[i]
			target = &p
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		http.Error(w, `{"error":"provider not found"}`, http.StatusNotFound)
		return
	}

	// Claim the check flag so a manual single-provider check can't run
	// concurrently with a full/scheduled check — both write this provider's
	// current_results and rebuild the routing table.
	s.mu.Lock()
	if s.isChecking {
		s.mu.Unlock()
		http.Error(w, `{"error":"check already running"}`, http.StatusConflict)
		return
	}
	s.isChecking = true
	s.mu.Unlock()

	// The check must outlive the client. A station with a few dozen models takes
	// minutes — one real relay needed 430s for 36 models — while the browser
	// request dies long before that, since Cloudflare cuts an HTTP request at
	// 100s. Binding the engine to r.Context() turned every slow station's manual
	// check into a partial run, which is then correctly refused as
	// non-authoritative, so the click silently accomplished nothing. WithoutCancel
	// keeps request-scoped values but drops the client's deadline; the timeout
	// bounds it so a wedged upstream can't pin the check flag.
	checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(r.Context()), manualCheckTimeout)

	// Answer immediately and report progress over SSE, the same contract the
	// full-check button already uses. Holding the request open for the whole run
	// could never work through a 100s edge timeout, and it was the reason the
	// result message never reached the browser even when the check did finish.
	go func() {
		defer cancelCheck()
		defer func() {
			s.mu.Lock()
			s.isChecking = false
			s.lastCheck = time.Now()
			s.mu.Unlock()
		}()
		s.runSingleProviderCheck(checkCtx, *target)
	}()

	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintf(w, `<span style="color:var(--accent)">%s: 检查已开始，进度见下方面板</span>`, html.EscapeString(name))
}

// runSingleProviderCheck performs a manual single-station check and publishes
// its progress on the SSE hub so the dashboard's task panel and auto-reload
// behave exactly as they do for a full check.
func (s *Server) runSingleProviderCheck(ctx context.Context, target provider.Provider) {
	s.sseHub.Publish(SSEEvent{Type: "check_started", Data: target.Name})

	logFn := func(msg string) {
		log.Printf("[manual] [%s] %s", time.Now().Format("15:04:05"), msg)
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: msg})
	}
	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		log.Printf("[manual] %s: %s", target.Name, msg)
		s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: target.Name + ": " + msg})
	}

	pid, err := s.store.UpsertProvider(target.Name, target.BaseURL, target.APIFormat, target.Platform)
	if err != nil {
		fail("upsert provider: %v", err)
		return
	}
	pr := s.engine.TestProvider(ctx, target, checker.ModeFull, logFn)

	runID := fmt.Sprintf("manual-%d", time.Now().UnixNano())
	if err := s.store.InsertCheckRun(runID, "full", "manual"); err != nil {
		fail("insert check run: %v", err)
		return
	}

	runFinished := false
	defer func() {
		if runFinished {
			return
		}
		if err := s.store.AbortCheckRun(runID, "manual check aborted"); err != nil {
			log.Printf("abort manual check %s: %v", runID, err)
		}
	}()

	runSummary, adopted, err := s.persistProviderResult(runID, pid, pr, checker.ModeFull, time.Now())
	if err != nil {
		fail("apply provider check: %v", err)
		return
	}
	if err := s.store.FinishCheckRun(runID, 1, runSummary.Models, runSummary.OK, runSummary.Correct,
		fmt.Sprintf("%s: %d models, %d correct", target.Name, runSummary.Models, runSummary.Correct)); err != nil {
		fail("finish check run: %v", err)
		return
	}
	runFinished = true

	s.refreshProviderMetadataAndCapabilities(ctx, target, pid, pr.Results)
	if s.proxy != nil {
		s.rebuildProxyTable(s.ProvidersSnapshot())
		log.Printf("[proxy] routing table rebuilt after manual check: %d models", len(s.proxy.Table().Models()))
	}

	s.sseHub.Publish(SSEEvent{
		Type: "check_completed",
		Data: singleCheckSummaryText(target.Name, pr, runSummary, adopted),
	})
}

// singleCheckSummaryText describes the outcome of a manual single-station check
// for the SSE completion event. adopted reports whether the run was
// authoritative enough to replace the station's snapshot; a discarded run must
// not be dressed up as a success — the counts it would show were computed from
// results that were then thrown away.
func singleCheckSummaryText(name string, pr *checker.ProviderResult, summary providerRunSummary, adopted bool) string {
	switch {
	case summary.ErrorMsg != "":
		return fmt.Sprintf("%s: %s", name, summary.ErrorMsg)
	case len(pr.Results) == 0:
		return fmt.Sprintf("%s: 无可用模型", name)
	case !adopted:
		return fmt.Sprintf("%s: 检查未完成（%d/%d 个模型），结果未采纳，请重试",
			name, len(pr.Results), pr.ModelsPlanned)
	default:
		return fmt.Sprintf("%s: %d/%d 正确", name, summary.Correct, len(pr.Results))
	}
}

func (s *Server) handleTriggerFingerprint(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	checking := s.isChecking
	s.mu.Unlock()
	if checking {
		http.Error(w, `{"error":"check already running"}`, http.StatusConflict)
		return
	}

	go s.RunFingerprintAndStore(context.Background(), s.ProvidersSnapshot())

	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte(`{"status":"fingerprint started"}`))
}

// RunFingerprintAndStore runs fingerprint checks on all providers and stores results.
func (s *Server) RunFingerprintAndStore(ctx context.Context, provs []provider.Provider) {
	s.mu.Lock()
	if s.isChecking {
		s.mu.Unlock()
		log.Printf("[fingerprint] run skipped: another check is already running")
		return
	}
	s.isChecking = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.isChecking = false
		s.mu.Unlock()
		s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: "fingerprint done"})
	}()

	// Sync providers to DB
	provIDs := make(map[string]int64)
	for _, p := range provs {
		id, err := s.store.UpsertProvider(p.Name, p.BaseURL, p.APIFormat, p.Platform)
		if err != nil {
			log.Printf("upsert provider %s: %v", p.Name, err)
			continue
		}
		provIDs[p.Name] = id
	}

	logFn := func(msg string) {
		ts := time.Now().Format("15:04:05")
		log.Printf("[%s] %s", ts, msg)
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: msg})
	}

	s.sseHub.Publish(SSEEvent{Type: "check_started", Data: fmt.Sprintf("指纹检测 %d 个站点", len(provs))})

	for i, p := range provs {
		if ctx.Err() != nil {
			break
		}
		// Skip disabled providers — fingerprinting follows the same "enabled checks"
		// gate as RunCheckAndStore. Route-paused providers ARE still fingerprinted so
		// their recovery stays monitored.
		if p.Disabled {
			s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: fmt.Sprintf("[%d/%d] %s 已禁用，跳过", i+1, len(provs), p.Name)})
			continue
		}
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: fmt.Sprintf("[%d/%d] %s 指纹检测中...", i+1, len(provs), p.Name)})
		results := s.engine.RunFingerprintAll(ctx, s.engine.Client, p, logFn)
		pid, ok := provIDs[p.Name]
		if !ok {
			log.Printf("[fingerprint] %s: no DB id (upsert failed earlier?), skipping store of %d results", p.Name, len(results))
			continue
		}
		stored := 0
		for _, fr := range results {
			answersJSON, _ := json.Marshal(fr.Answers)
			l1 := fr.Scores["L1"]
			l2 := fr.Scores["L2"]
			l3 := fr.Scores["L3"]
			l4 := fr.Scores["L4"]
			if err := s.store.InsertFingerprintResult(pid, fr.Model, fr.Vendor,
				fr.TotalScore, l1[0], l2[0], l3[0], l4[0],
				fr.ExpectedTier, fr.ExpectedMin, fr.Verdict,
				fr.SelfID.Verdict, fr.SelfID.Detail, string(answersJSON)); err != nil {
				log.Printf("[fingerprint] store %s/%s failed: %v", p.Name, fr.Model, err)
				continue
			}
			stored++
		}
		s.sseHub.Publish(SSEEvent{Type: "provider_done", Data: fmt.Sprintf("%s 指纹完成 (%d/%d 模型已存)", p.Name, stored, len(results))})
	}

	// Rebuild proxy routing table with updated fingerprint scores
	if s.proxy != nil {
		s.rebuildProxyTable(s.ProvidersSnapshot())
		log.Printf("[proxy] routing table rebuilt with fingerprint data: %d models", len(s.proxy.Table().Models()))
	}
}
