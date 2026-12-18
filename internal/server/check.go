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

const capabilityRefreshInterval = 24 * time.Hour
const capabilityProbeLimit = 6

type capabilityProbeTarget struct {
	Result            checker.TestResult
	NeedChat          bool
	NeedResponses     bool
	NeedStreamTools   bool
	NeedOptionalTools bool
	Demand            provider.ModelDemand
}

const noChatModelsStatus = "no-chat-models"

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
	if !row.ResponsesTestedAt.Valid || time.Since(row.ResponsesTestedAt.Time) >= capabilityRefreshInterval || row.ResponsesBasic == nil {
		return true
	}
	if !*row.ResponsesBasic {
		return false
	}
	return row.ResponsesStreaming == nil || row.ResponsesToolUse == nil
}

func summarizeProviderResults(results []checker.TestResult, providerErr string) providerRunSummary {
	summary := providerRunSummary{
		Status: "down",
	}
	for _, r := range results {
		if r.Status == "untested" {
			continue
		}
		summary.Models++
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
	if providerErr != "" {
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

func selectCapabilityProbeTargets(prov provider.Provider, results []checker.TestResult, existing []store.CapabilityRow, demand map[string]provider.ModelDemand, limit int) []capabilityProbeTarget {
	capByModel := make(map[string]store.CapabilityRow, len(existing))
	for _, c := range existing {
		capByModel[c.Model] = c
	}

	targets := make([]capabilityProbeTarget, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		d := demand[r.Model]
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
			needResponses = (d.Responses > 0 || shouldProbeResponsesCapability(r.Model, prov.APIFormat)) &&
				(!hasCap || responsesCapabilityNeedsRefresh(capRow))
		}
		needJoint := resolvedMode != provider.ClientModeClaudeCode && d.RequiredStreamTools > 0 && (capRow.ResponsesStreamTools == nil || !capRow.ResponsesStreamToolsAt.Valid || time.Since(capRow.ResponsesStreamToolsAt.Time) >= capabilityRefreshInterval)
		needOptional := resolvedMode != provider.ClientModeClaudeCode && d.StreamTools > d.RequiredStreamTools && (capRow.ResponsesOptionalTools == nil || !capRow.ResponsesOptionalToolsAt.Valid || time.Since(capRow.ResponsesOptionalToolsAt.Time) >= capabilityRefreshInterval)
		if !needChat && !needResponses && !needJoint && !needOptional {
			continue
		}

		targets = append(targets, capabilityProbeTarget{
			Result:        r,
			NeedChat:      needChat,
			NeedResponses: needResponses, NeedStreamTools: needJoint, NeedOptionalTools: needOptional, Demand: d,
		})
	}

	sort.SliceStable(targets, func(i, j int) bool {
		a := targets[i]
		b := targets[j]
		aJoint, bJoint := a.NeedStreamTools || a.NeedOptionalTools, b.NeedStreamTools || b.NeedOptionalTools
		if aJoint != bJoint {
			return aJoint
		}
		if a.Demand.Watched != b.Demand.Watched {
			return a.Demand.Watched
		}
		if a.Demand.Requests != b.Demand.Requests {
			return a.Demand.Requests > b.Demand.Requests
		}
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

func (s *Server) refreshProviderMetadataAndCapabilities(ctx context.Context, station *checker.Engine, prov provider.Provider, providerID int64, results []checker.TestResult, demand map[string]provider.ModelDemand) {
	client := station.Client
	if ctx.Err() != nil {
		return
	}

	dbProv, err := s.store.GetProviderByName(prov.Name)
	if err == nil && dbProv.Platform == "unknown" {
		if platform := checker.DetectPlatform(ctx, client, prov.BaseURL); platform != "unknown" {
			if err := s.withCurrentProvider(prov, func() error { return s.store.UpdateProviderPlatform(providerID, platform) }); err != nil {
				log.Printf("[platform] %s: update error: %v", prov.Name, err)
			}
		}
	}

	if ctx.Err() != nil {
		return
	}

	if prov.AccessToken != "" {
		bi, berr := checker.QueryBalance(ctx, client, prov.BaseURL, prov.AccessToken)
		var value *float64
		reason := ""
		switch {
		case berr != nil:
			reason = "余额查询失败"
		case bi == nil:
			reason = "令牌或余额数据不可用"
		default:
			value = &bi.Remaining
		}
		if err := s.withCurrentProvider(prov, func() error {
			return s.store.ObserveBalance(providerID, value, reason)
		}); err != nil {
			log.Printf("[balance] %s: %v", prov.Name, err)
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
	targets := selectCapabilityProbeTargets(prov, results, existingCaps, demand, capabilityProbeLimit)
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

		for _, required := range []bool{false, true} {
			if (required && !target.NeedStreamTools) || (!required && !target.NeedOptionalTools) {
				continue
			}
			var ok *bool
			if required {
				// Required tools are a multi-request client workflow. Probe the
				// round trip using a bounded shape observed in recent traffic before
				// recording this as routable evidence.
				shape, _, shapeErr := s.store.TypicalResponsesWorkload(target.Result.Model, true)
				if shapeErr != nil {
					log.Printf("[capability] %s/%s: load required-tool workload: %v", prov.Name, target.Result.Model, shapeErr)
					continue
				}
				report := checker.ProbeToolRoundTrip(ctx, client, prov, target.Result.Model, true, shape)
				ok = report.Passed
			} else {
				ok, _ = checker.ProbeResponsesStreamTools(ctx, client, prov.BaseURL, prov.APIKey, target.Result.Model, prov.ClientProfile(), false)
			}
			if ok != nil {
				err := s.withCurrentProvider(prov, func() error { return s.store.UpsertStreamTools(providerID, target.Result.Model, required, *ok) })
				if err != nil {
					log.Printf("[capability] %s/%s: %v", prov.Name, target.Result.Model, err)
				}
			}
		}
		if target.NeedResponses {
			streamDemand := target.Demand.Streaming > 0 || target.Result.ProbeFormat == "responses-stream"
			caps := checker.ProbeResponsesCapabilities(ctx, client, prov.BaseURL, prov.APIKey, target.Result.Model, prov.ClientProfile(), streamDemand)
			if caps.Basic != nil || caps.Streaming != nil || caps.ToolUse != nil {
				if err := s.withCurrentProvider(prov, func() error {
					return s.store.UpsertCapability(providerID, target.Result.Model, "responses", caps.Basic, caps.Streaming, caps.ToolUse)
				}); err != nil {
					log.Printf("[capability] %s/%s responses update error: %v", prov.Name, target.Result.Model, err)
				}
			}
		}
		if target.NeedChat {
			caps := checker.ProbeCapabilities(ctx, client, prov.BaseURL, prov.APIKey, target.Result.Model, "chat", prov.ClientProfile())
			if caps.Streaming != nil || caps.ToolUse != nil {
				if err := s.withCurrentProvider(prov, func() error {
					return s.store.UpsertCapability(providerID, target.Result.Model, "chat", nil, caps.Streaming, caps.ToolUse)
				}); err != nil {
					log.Printf("[capability] %s/%s chat update error: %v", prov.Name, target.Result.Model, err)
				}
			}
		}
	}
}

func (s *Server) beginProvider(parent context.Context, p provider.Provider) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(provider.WithOutboundProxy(parent, p.UseOutboundProxy))
	s.mu.Lock()
	i := s.providerIndex(p.Name)
	if i < 0 || s.providers[i].Disabled || s.providers[i].EvidenceKey() != p.EvidenceKey() {
		s.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	s.activeProviders[p.Name] = providerCheck{p.EvidenceKey(), cancel}
	s.mu.Unlock()
	return ctx, func() { s.mu.Lock(); delete(s.activeProviders, p.Name); s.mu.Unlock(); cancel() }
}

// Mutations and probes use the same lock, so disabling a station interrupts its
// in-flight checks and blocks all subsequent writes from the old configuration.
func (s *Server) publishProvidersLocked(next []provider.Provider) {
	s.providers = next
	for name, check := range s.activeProviders {
		i := s.providerIndex(name)
		if i < 0 || s.providers[i].Disabled || s.providers[i].EvidenceKey() != check.key {
			check.cancel()
		}
	}
}

func (s *Server) withCurrentProvider(p provider.Provider, write func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.providerIndex(p.Name)
	if idx < 0 || s.providers[idx].Disabled || s.providers[idx].EvidenceKey() != p.EvidenceKey() {
		return fmt.Errorf("provider configuration changed")
	}
	return write()
}

func (s *Server) checkEngine() *checker.Engine {
	engine := *s.engine
	engine.ProviderContext = s.beginProvider
	demand, err := s.store.ModelDemand()
	if err != nil {
		log.Printf("[check] load recent model demand: %v", err)
		demand = make(map[string]provider.ModelDemand)
	}
	for _, m := range s.cfg.WatchModels {
		d := demand[m]
		d.Watched = true
		demand[m] = d
	}
	engine.Demand = demand
	return &engine
}

func (s *Server) LoadRoutingTable() { s.rebuildProxyTable() }

func (s *Server) rebuildProxyTable() {
	if s.proxy == nil {
		return
	}

	// Keep configuration, evidence and publication in the same generation as CRUD.
	s.mu.Lock()
	defer s.mu.Unlock()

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
	s.proxy.RebuildTable(results, dbProviders, s.providers, s.buildFingerprintMap(), caps)
}

func checkRunModeLabel(mode checker.CheckMode) string {
	if mode == checker.ModeFull {
		return "full"
	}
	return "quick"
}

func authoritativeProviderState(mode checker.CheckMode, pr *checker.ProviderResult) (replaceCurrent bool, updateProvider bool) {
	if mode != checker.ModeFull || pr == nil {
		return false, false
	}
	if pr.ModelsPlanned > 0 && len(pr.Results) == pr.ModelsPlanned {
		// Every model in the plan has a row. Rows skipped after a client-profile
		// refusal are stored as untested, so replacing the snapshot stays honest.
		return true, true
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
// snapshot was authoritatively replaced. checkedAt is
// the run-level timestamp stamped on every row, so all of this provider's models
// share one coherent checked_at instead of per-row now().
//
//   - success (full check, all models tested): replace the snapshot verbatim.
//   - persistent provider failure (empty model list / auth — not transient):
//     clear the snapshot so a dead station stops appearing as usable.
//   - transient provider failure: leave the snapshot intact (likely a blip).
func (s *Server) persistProviderResult(runID string, pid int64, pr *checker.ProviderResult, mode checker.CheckMode, checkedAt time.Time) (providerRunSummary, bool, error) {
	summary := summarizeProviderResults(pr.Results, pr.Error)
	if pr.Error == "" && len(pr.Results) != pr.ModelsPlanned {
		summary.Status = "incomplete"
	}
	if pr.NoChatModels {
		summary.Status = noChatModelsStatus
	} else if mode == checker.ModeQuick && pr.Error == "" && pr.ModelsPlanned == 0 {
		summary.Status = "catalog-only"
	}
	replaceCurrent, updateProvider := authoritativeProviderState(mode, pr)
	clearCurrent := mode == checker.ModeFull && pr.ClearSnapshot
	isComplete := replaceCurrent && (pr.NoChatModels || (pr.ModelsPlanned > 0 && len(pr.Results) == pr.ModelsPlanned))

	// An incomplete run is discarded on purpose, but it used to leave no trace at
	// all: no snapshot change, no status change, no log. From the outside a check
	// that silently did nothing is indistinguishable from one that never ran.
	if mode == checker.ModeFull && pr.Error == "" && len(pr.Results) != pr.ModelsPlanned {
		log.Printf("[check] %s: run incomplete (%d/%d models tested), snapshot and status left untouched",
			pr.Provider, len(pr.Results), pr.ModelsPlanned)
	}

	err := s.store.ApplyProviderCheckExWithPlan(
		runID, pid, toStoreCheckResults(pr.Results), checkedAt, pr.ModelsPlanned,
		replaceCurrent, isComplete, clearCurrent, updateProvider,
		summary.Status, summary.Health, summary.ErrorMsg,
	)
	return summary, replaceCurrent, err
}

func toStoreCheckResults(results []checker.TestResult) []store.CheckResultInput {
	out := make([]store.CheckResultInput, 0, len(results))
	for _, r := range results {
		out = append(out, store.CheckResultInput{
			ProbeFormat:     r.ProbeFormat,
			QuestionID:      r.QuestionID,
			QuestionVersion: r.QuestionVersion,
			Model:           r.Model,
			Vendor:          r.Vendor,
			Status:          r.Status,
			Correct:         r.Correct,
			Answer:          r.Answer,
			LatencyMs:       r.LatencyMs,
			ErrorMsg:        r.Error,
			HasReasoning:    r.HasReasoning,
		})
	}
	return out
}

// Manual requests must claim the slot before replying. Scheduled/onboarding
// work waits for the current job instead of losing an entire check interval.
func (s *Server) claimJob(ctx context.Context, wait bool) bool {
	for ctx.Err() == nil {
		s.mu.Lock()
		if !s.isChecking {
			s.isChecking = true
			s.jobDone = make(chan struct{})
			s.mu.Unlock()
			return true
		}
		done := s.jobDone
		s.mu.Unlock()
		if !wait {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-done:
		}
	}
	return false
}

func (s *Server) jobContext(parent context.Context, id string) context.Context {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.runID = id
	s.cancelRun = cancel
	s.mu.Unlock()
	return ctx
}
func (s *Server) releaseJob() {
	s.mu.Lock()
	if s.cancelRun != nil {
		s.cancelRun()
		s.cancelRun = nil
		s.runID = ""
		s.lastCheck = time.Now()
	}
	s.isChecking = false
	close(s.jobDone)
	s.mu.Unlock()
}
func (s *Server) handleCancelCheck(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runID != r.PathValue("id") || s.cancelRun == nil {
		http.Error(w, "任务已结束", 409)
		return
	}
	s.cancelRun()
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) createRun(mode, trigger string) (string, error) {
	id := fmt.Sprint(time.Now().UnixNano())
	return id, s.store.InsertCheckRun(id, mode, trigger)
}

// RunCheckAndStore runs a check, persists results per-provider as they complete.
func (s *Server) RunCheckAndStore(ctx context.Context, provs []provider.Provider, triggerType string, mode checker.CheckMode) {
	if !s.claimJob(ctx, true) {
		return
	}
	defer s.releaseJob()
	runID, err := s.createRun(checkRunModeLabel(mode), triggerType)
	if err != nil {
		log.Printf("create check: %v", err)
		return
	}
	s.runCheck(s.jobContext(ctx, runID), provs, mode, runID)
}

func (s *Server) runCheck(ctx context.Context, provs []provider.Provider, mode checker.CheckMode, runID string) {
	var active []provider.Provider
	for _, p := range provs {
		if !p.Disabled {
			active = append(active, p)
		}
	}
	provs = active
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
		var id int64
		err := s.withCurrentProvider(p, func() error { var e error; id, e = s.store.BindProvider(p.Name, p); return e })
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

	var (
		totalMu                                                                       sync.Mutex
		totalProviders, totalModels, totalOK, totalCorrect, partial, tested, problems int
		singleSummary                                                                 string
	)

	logFn := func(msg string) {
		ts := time.Now().Format("15:04:05")
		log.Printf("[%s] %s", ts, msg)
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: msg})
	}

	s.sseHub.Publish(SSEEvent{Type: "check_started", Data: fmt.Sprintf("%d 个站点", len(provs))})

	// Each provider's results are written immediately when it finishes
	engine := s.checkEngine()
	configByName := make(map[string]provider.Provider, len(provs))
	for _, p := range provs {
		configByName[p.Name] = p
	}
	engine.RunCheck(ctx, provs, mode, logFn, func(providerCtx context.Context, pr *checker.ProviderResult, station *checker.Engine) {
		pid, ok := provIDs[pr.Provider]
		if !ok {
			return
		}

		// Each provider's results share one run-level timestamp captured when the
		// provider finishes, so its models get a coherent checked_at.
		checkedAt := time.Now()
		var runSummary providerRunSummary
		var replaceCurrent bool
		prov := configByName[pr.Provider]
		err := s.withCurrentProvider(prov, func() error {
			var err error
			runSummary, replaceCurrent, err = s.persistProviderResult(runID, pid, pr, mode, checkedAt)
			return err
		})
		if err != nil {
			log.Printf("[store] %s: apply provider check failed: %v", pr.Provider, err)
			return
		}

		totalMu.Lock()
		totalProviders++
		if runSummary.Models > 0 {
			tested++
		}
		if pr.Error != "" {
			problems++
		}
		totalModels += runSummary.Models
		totalOK += runSummary.OK
		totalCorrect += runSummary.Correct
		if len(pr.Results) != pr.ModelsPlanned || pr.Error != "" {
			partial++
		}
		if len(provs) == 1 {
			singleSummary = singleCheckSummaryText(pr.Provider, pr, runSummary, replaceCurrent)
		}
		totalMu.Unlock()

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
		if replaceCurrent && runSummary.Correct > 0 && pr.Error == "" {
			s.refreshProviderMetadataAndCapabilities(providerCtx, station, prov, pid, pr.Results, engine.Demand)
		}
	})

	totalMu.Lock()
	summary := fmt.Sprintf("记录 %d 站 · %d 站实测模型 · %d 站巡检异常 · %d 个模型中 %d 个响应，%d 个答对",
		totalProviders, tested, problems, totalModels, totalOK, totalCorrect)
	totalMu.Unlock()
	status := "completed"
	if totalProviders != len(provs) || partial > 0 {
		status = "partial"
	}
	if ctx.Err() != nil {
		status = "cancelled"
	}
	if len(provs) == 1 && singleSummary != "" && mode == checker.ModeFull {
		summary = singleSummary
	}
	if err := s.store.EndCheckRun(runID, status, totalProviders, totalModels, totalOK, totalCorrect, summary); err != nil {
		log.Printf("finish check: %v", err)
		return
	}
	runFinished = true
	s.rebuildProxyTable()
	s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: status + " · " + summary})
}

// buildFingerprintMap builds a lookup map from (providerName, model) → FingerprintScore.
func (s *Server) buildFingerprintMap() map[[2]string]proxy.FingerprintScore {
	fps, err := s.store.RoutingFingerprints()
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

	s.launchManualCheck(w, r, s.ProvidersSnapshot(), mode)
}

func (s *Server) handleTriggerSingleCheck(w http.ResponseWriter, r *http.Request) {
	p := s.findProvider(r.PathValue("name"))
	if p == nil {
		http.NotFound(w, r)
		return
	}
	if p.Disabled {
		http.Error(w, "站点已禁用", http.StatusConflict)
		return
	}
	mode := checker.ModeFull
	switch r.URL.Query().Get("mode") {
	case "quick":
		mode = checker.ModeQuick
	case "", "full":
	default:
		http.Error(w, "未知巡检模式", http.StatusBadRequest)
		return
	}
	s.launchManualCheck(w, r, []provider.Provider{*p}, mode)
}

func (s *Server) launchManualCheck(w http.ResponseWriter, r *http.Request, provs []provider.Provider, mode checker.CheckMode) {
	id := s.startManualJob(w, checkRunModeLabel(mode), func(ctx context.Context, id string) { s.runCheck(ctx, provs, mode, id) })
	if id == "" {
		return
	}
	w.Header().Set("Location", "/checks/"+id)
	w.WriteHeader(http.StatusAccepted)
	if r.PathValue("name") != "" {
		fmt.Fprintf(w, `<a href="/checks/%s">查看本次检测</a>`, html.EscapeString(id))
		return
	}
	fmt.Fprintf(w, `{"status":"started","run_id":%q}`, id)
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
	case summary.Status == noChatModelsStatus:
		return fmt.Sprintf("%s: 模型目录可访问，无可巡检的对话模型", name)
	case len(pr.Results) == 0:
		return fmt.Sprintf("%s: 无可用模型", name)
	case !adopted:
		return fmt.Sprintf("%s: 检查未完成（%d/%d 个模型），结果未采纳，请重试",
			name, len(pr.Results), pr.ModelsPlanned)
	default:
		return fmt.Sprintf("%s: %d/%d 正确", name, summary.Correct, len(pr.Results))
	}
}

func (s *Server) startManualJob(w http.ResponseWriter, mode string, run func(context.Context, string)) string {
	if !s.claimJob(s.workCtx, false) {
		http.Error(w, "已有检测任务", http.StatusConflict)
		return ""
	}
	id, err := s.createRun(mode, "manual")
	if err != nil {
		s.releaseJob()
		http.Error(w, "任务创建失败", 500)
		return ""
	}
	ctx := s.jobContext(s.workCtx, id)
	s.jobs.Go(func() { defer s.releaseJob(); run(ctx, id) })
	return id
}

func (s *Server) handleTriggerFingerprint(w http.ResponseWriter, r *http.Request) {
	provs := s.ProvidersSnapshot()
	id := s.startManualJob(w, "fingerprint", func(ctx context.Context, id string) { s.runFingerprint(ctx, provs, id) })
	if id == "" {
		return
	}
	w.Header().Set("Location", "/checks/"+id)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started", "run_id": id})
}

func (s *Server) runFingerprint(ctx context.Context, provs []provider.Provider, runID string) {
	stations, models := 0, 0
	status := "completed"
	logFn := func(msg string) {
		log.Printf("[fingerprint] %s", msg)
		s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: msg})
	}
	plan, err := s.store.FingerprintPlan(provs)
	if err != nil {
		log.Printf("[fingerprint] plan: %v", err)
		if err := s.store.AbortCheckRun(runID, "读取巡检记录失败，未发送请求"); err != nil {
			log.Printf("[fingerprint] abort: %v", err)
		}
		s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: "读取巡检记录失败，未发送请求"})
		return
	}
	s.sseHub.Publish(SSEEvent{Type: "check_started", Data: fmt.Sprintf("能力回归 · %d 站 · %d 个模型", plan.Selected, plan.Models)})
	for i, site := range plan.Stations {
		if ctx.Err() != nil {
			break
		}
		if site.Skip != "" {
			continue
		}
		p := provs[i]
		pctx, release := s.beginProvider(ctx, p)
		results := s.engine.RunFingerprintModels(pctx, p, site.Targets, logFn)
		release()
		if len(results) > 0 {
			stations++
		}
		stored := 0
		for _, fr := range results {
			answersJSON, _ := json.Marshal(fr.Answers)
			l1 := fr.Scores["L1"]
			l2 := fr.Scores["L2"]
			l3 := fr.Scores["L3"]
			l4 := fr.Scores["L4"]
			if err := s.withCurrentProvider(p, func() error {
				return s.store.InsertFingerprintResult(site.ID, fr.Model, fr.Vendor,
					fr.TotalScore, l1[0], l2[0], l3[0], l4[0],
					fr.ExpectedTier, fr.ExpectedMin, fr.Verdict,
					fr.SelfID.Verdict, fr.SelfID.Detail, string(answersJSON))
			}); err != nil {
				log.Printf("[fingerprint] store %s/%s failed: %v", p.Name, fr.Model, err)
				continue
			}
			stored++
			if fr.NetworkErrors > 0 {
				status = "partial"
			}
		}
		models += stored
		if stored != len(site.Targets) {
			status = "partial"
		}
		s.sseHub.Publish(SSEEvent{Type: "provider_done", Data: fmt.Sprintf("%s 指纹完成 (%d/%d 模型已存)", p.Name, stored, len(site.Targets))})
	}

	if ctx.Err() != nil {
		status = "cancelled"
	}
	summary := fmt.Sprintf("入选 %d 站 · 跳过 %d 站 · 已保存 %d/%d 个样本", plan.Selected, len(provs)-plan.Selected, models, plan.Models)
	if err := s.store.EndCheckRun(runID, status, stations, models, 0, 0, summary); err != nil {
		log.Printf("[fingerprint] finish: %v", err)
	}
	s.rebuildProxyTable()
	s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: "能力回归 · " + status + " · " + summary})
}
