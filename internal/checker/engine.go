package checker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/provider"
)

// Engine orchestrates model testing across providers.
type Engine struct {
	Client          *http.Client
	MaxConcurrency  int
	RequestInterval time.Duration
	// MaxModelsPerProvider caps how many models are tested on a single provider
	// per run (0 = no cap). The cap is deterministic — the same models every
	// round, see provider.SelectTracked — so the snapshot stays complete for
	// what it tracks instead of decaying under the 48h staleness sweep.
	MaxModelsPerProvider int
	Demand               map[string]provider.ModelDemand
	ProviderContext      func(context.Context, provider.Provider) (context.Context, context.CancelFunc)
}

// CheckMode controls what gets tested.
type CheckMode int

const (
	// ModeQuick tests only flagship models (one per vendor per provider). For scheduled checks.
	ModeQuick CheckMode = iota
	// ModeFull tests all models on every provider. For manual deep checks.
	ModeFull
)

// CatalogError carries the authority of a failed discovery independently of its
// diagnostic text. Only a confirmed removal or denial can invalidate a snapshot.
type CatalogError struct {
	Reason string
	Clear  bool
}

func (e *CatalogError) Error() string { return e.Reason }

func clearsCatalog(err error) bool {
	var e *CatalogError
	return errors.As(err, &e) && e.Clear
}

// modelCatalog maps model IDs to their recognized non-chat kind, when supplied.
type modelCatalog map[string]string

func (c modelCatalog) add(id, kind string) {
	current := c[id]
	// Retain explicit metadata across client catalogs and resolve conflicting kinds consistently.
	if current == "" || (kind != "" && kind < current) {
		c[id] = kind
	}
}

func (c modelCatalog) isNonChat(id string) bool {
	return c[id] != "" || provider.ShouldSkip(id)
}

func (c modelCatalog) chatModels() []string {
	var models []string
	for id := range c {
		if !c.isNonChat(id) {
			models = append(models, id)
		}
	}
	sort.Strings(models)
	return models
}

// FetchModels lists all available model IDs via /v1/models.
func (e *Engine) FetchModels(ctx context.Context, baseURL, apiKey string, profile clientprofile.Config) ([]string, error) {
	catalog, err := e.fetchModelCatalog(ctx, baseURL, apiKey, profile)
	return slices.Sorted(maps.Keys(catalog)), err
}

type NonChatModel struct {
	ID   string
	Kind string
}

// FetchNonChatModels lists catalog entries excluded from chat checks.
func (e *Engine) FetchNonChatModels(ctx context.Context, p provider.Provider) ([]NonChatModel, error) {
	ctx = provider.WithOutboundProxy(ctx, p.UseOutboundProxy)
	catalog, err := e.fetchModelCatalog(ctx, p.BaseURL, p.APIKey, p.ClientProfile())
	var models []NonChatModel
	for _, id := range slices.Sorted(maps.Keys(catalog)) {
		if catalog.isNonChat(id) {
			models = append(models, NonChatModel{ID: id, Kind: catalog[id]})
		}
	}
	return models, err
}

func (e *Engine) fetchModelCatalog(ctx context.Context, baseURL, apiKey string, profile clientprofile.Config) (modelCatalog, error) {
	if clientprofile.NormalizeMode(profile.Mode) == clientprofile.ModeAuto {
		// Some CC/CX relays expose a different model catalog to each official
		// client. Fetch both identities or auto mode would silently lose one
		// family before per-model protocol selection even runs.
		merged := make(modelCatalog)
		var failures []string
		allPersistent := true
		type catalogResult struct {
			mode   string
			models modelCatalog
			err    error
		}
		results := make(chan catalogResult, 2)
		for _, mode := range []string{clientprofile.ModeCodex, clientprofile.ModeClaudeCode} {
			go func(mode string) {
				models, err := e.fetchModels(ctx, baseURL, apiKey, profile.WithMode(mode))
				results <- catalogResult{mode: mode, models: models, err: err}
			}(mode)
		}
		for range 2 {
			result := <-results
			if result.err != nil {
				failures = append(failures, result.mode+": "+result.err.Error())
				allPersistent = allPersistent && clearsCatalog(result.err)
				continue
			}
			for id, kind := range result.models {
				merged.add(id, kind)
			}
		}
		if len(failures) > 0 {
			sort.Strings(failures)
			return merged, &CatalogError{Reason: strings.Join(failures, "; "), Clear: len(failures) == 2 && allPersistent}
		}
		return merged, nil
	}
	return e.fetchModels(ctx, baseURL, apiKey, profile)
}

func (e *Engine) fetchModels(ctx context.Context, baseURL, apiKey string, profile clientprofile.Config) (modelCatalog, error) {
	url := strings.TrimRight(baseURL, "/") + "/models"

	// Bound model-list discovery so a dead station (DNS/SSL/refused/no response)
	// can't stall a whole provider's check for minutes.
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	noRetry := map[int]bool{401: true, 403: true, 404: true}
	var lastErr string

	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, fmt.Errorf("new request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		profile.ApplyHeaders(req, "")

		resp, err := e.Client.Do(req)
		if err != nil {
			// Connection-level failures (DNS, SSL, refused, ctx timeout) are almost
			// always persistent for a dead station — fail fast instead of burning
			// 3x the timeout retrying.
			return nil, fmt.Errorf("%s", DiagnoseError(0, err.Error(), apiKey))
		}

		body, tooLarge, readErr := readLimited(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("%s", DiagnoseError(0, readErr.Error(), apiKey))
		}
		if tooLarge {
			return nil, errBodyTooLarge
		}

		if resp.StatusCode == http.StatusOK {
			var data struct {
				Data []struct {
					ID   string          `json:"id"`
					Kind json.RawMessage `json:"kind"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &data); err != nil {
				return nil, fmt.Errorf("parse models JSON: %w", err)
			}
			if len(data.Data) == 0 {
				return nil, &CatalogError{Reason: "models list empty", Clear: true}
			}
			models := make(modelCatalog, len(data.Data))
			for _, m := range data.Data {
				id := strings.TrimSpace(m.ID)
				if id == "" {
					continue
				}
				// Optional or non-string metadata must not invalidate a usable model ID.
				var kind string
				_ = json.Unmarshal(m.Kind, &kind)
				kind = strings.ToLower(strings.TrimSpace(kind))
				switch kind {
				case "embedding", "embeddings", "rerank", "reranker", "decision":
				default:
					kind = ""
				}
				models.add(id, kind)
			}
			if len(models) == 0 {
				return nil, &CatalogError{Reason: "catalog has no valid model IDs"}
			}
			return models, nil
		}

		lastErr = DiagnoseError(resp.StatusCode, string(body), apiKey)
		if noRetry[resp.StatusCode] {
			return nil, &CatalogError{Reason: lastErr, Clear: true}
		}
		if attempt < 2 {
			if !waitInterval(ctx, 2*time.Second) {
				return nil, ctx.Err()
			}
		}
	}
	return nil, fmt.Errorf("%s", lastErr)
}

func waitInterval(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// TestModel runs the basic test on a single model.
// For GPT-5+ models, tries responses API first (OpenAI's default).
// If any format returns 400, falls back to the other format.
func (e *Engine) TestModel(ctx context.Context, baseURL, apiKey, modelID, apiFormat string, profile clientprofile.Config) *TestResult {
	// Pick a random question to avoid sending the same prompt to every model
	q := RandomTestQuestion()

	// GPT-5+ and codex models prefer responses API
	resolvedMode := profile.ModeFor(modelID)
	effectiveFormat := apiFormat
	if resolvedMode == provider.ClientModeCodex {
		effectiveFormat = "responses"
	} else if resolvedMode == provider.ClientModeClaudeCode {
		effectiveFormat = "anthropic"
	} else if effectiveFormat == "" || effectiveFormat == "chat" {
		low := strings.ToLower(modelID)
		if strings.Contains(low, "gpt-5") || strings.Contains(low, "codex") {
			effectiveFormat = "responses"
		}
	}

	r, chatErr := Chat(ctx, e.Client, baseURL, apiKey, modelID, q.Prompt, ChatOptions{
		APIFormat: effectiveFormat,
		Profile:   profile.WithMode(resolvedMode),
		MaxTokens: 200,
	})

	if chatErr != nil {
		return &TestResult{Model: modelID, Vendor: provider.IdentifyVendor(modelID), Status: "error", Error: chatErr.Error()}
	}

	// If failed, try the other format. 404 is included so a model that's gone on
	// the preferred wire format (e.g. responses) still gets checked on the other
	// (chat) before being declared dead — capability probing records which format
	// actually works so routing can stay format-aware.
	if resolvedMode == provider.ClientModeGeneric && !r.OK && (r.Code == 400 || r.Code == 404 || r.Code == 500) {
		altFormat := "responses"
		if effectiveFormat == "responses" {
			altFormat = "chat"
		}
		r2, _ := Chat(ctx, e.Client, baseURL, apiKey, modelID, q.Prompt, ChatOptions{
			APIFormat: altFormat,
			Profile:   profile.WithMode(resolvedMode),
			MaxTokens: 200,
		})
		if r2 != nil && r2.OK {
			r = r2
		}
	}

	// Some providers support only streaming Responses. Verify the same question
	// through that wire format before excluding a requested model.
	if !r.OK && (r.Code == 400 || r.Code == 404 || r.Code == 422) && resolvedMode != provider.ClientModeClaudeCode &&
		(e.Demand[modelID].Responses > 0 || effectiveFormat == "responses") {
		start := time.Now()
		sample, ok := responsesSample(ctx, e.Client, baseURL, apiKey, modelID, q.Prompt, profile, withoutTools)
		if ok != nil && *ok && sample != nil && sample.text.Len() > 0 {
			r = &ChatResponse{OK: true, Content: sample.text.String(), Elapsed: time.Since(start), Code: 200}
		}
	}

	result := &TestResult{
		Model:     modelID,
		Vendor:    provider.IdentifyVendor(modelID),
		LatencyMs: r.Elapsed.Milliseconds(),
	}

	if r.OK {
		result.Status = "ok"
		result.Answer = TruncateRunes(r.Content, 300)
		result.Correct = CheckNum(r.Content, q.Expected, 0.01)
		result.HasReasoning = r.Reasoning != ""
	} else {
		result.Status = "error"
		result.Error = r.Error
	}

	return result
}

// TestProvider tests models on a single provider sequentially.
// In ModeQuick, only tests flagship models (one per vendor).
func (e *Engine) TestProvider(ctx context.Context, p provider.Provider, mode CheckMode, logFn func(string)) *ProviderResult {
	ctx = provider.WithOutboundProxy(ctx, p.UseOutboundProxy)
	result := &ProviderResult{
		Provider: p.Name,
		BaseURL:  p.BaseURL,
	}

	catalog, err := e.fetchModelCatalog(ctx, p.BaseURL, p.APIKey, p.ClientProfile())
	if err != nil {
		result.Error = err.Error()
		result.ClearSnapshot = clearsCatalog(err)
		logFn(fmt.Sprintf("%s: %s", p.Name, err))
		if len(catalog) == 0 {
			return result
		}
	}

	filtered := catalog.chatModels()
	result.ModelsFound = len(filtered)
	if err == nil && len(filtered) == 0 {
		result.NoChatModels = true
		logFn(fmt.Sprintf("%s: model catalogue is reachable, no chat models to check", p.Name))
		return result
	}

	// Preserve active models under the cap, then distribute the remaining budget
	// across vendors. With no traffic or watch list, quick checks use flagships.
	var active, cold []string
	for _, model := range filtered {
		d := e.Demand[model]
		if d.Requests > 0 || d.Watched {
			active = append(active, model)
		} else {
			cold = append(cold, model)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		a, b := e.Demand[active[i]], e.Demand[active[j]]
		if a.Watched != b.Watched {
			return a.Watched
		}
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		return active[i] < active[j]
	})
	models := active
	if mode == ModeFull {
		if e.MaxModelsPerProvider == 0 || len(active)+len(cold) <= e.MaxModelsPerProvider {
			models = append(models, cold...)
		} else if len(active) < e.MaxModelsPerProvider {
			models = append(models, provider.SelectTracked(cold, e.MaxModelsPerProvider-len(active))...)
		}
	} else if len(e.Demand) == 0 {
		for _, m := range provider.PickFlagships(cold) {
			models = append(models, m)
		}
		sort.Strings(models)
	}
	if e.MaxModelsPerProvider > 0 && len(models) > e.MaxModelsPerProvider {
		models = models[:e.MaxModelsPerProvider]
	}
	capped := mode == ModeFull && len(models) < len(filtered)

	// ModelsPlanned, not ModelsFound, is what snapshot authority is judged
	// against: a capped run still covers everything it claims to track, whereas
	// an interrupted run returns fewer results than it planned and must not be
	// allowed to replace the snapshot.
	result.ModelsPlanned = len(models)

	switch {
	case capped:
		logFn(fmt.Sprintf("%s: %d models found, tracking top %d", p.Name, len(filtered), len(models)))
	case mode == ModeQuick:
		logFn(fmt.Sprintf("%s: %d models found, testing %d flagships", p.Name, len(filtered), len(models)))
	default:
		logFn(fmt.Sprintf("%s: %d models, full test", p.Name, len(models)))
	}

	for i, mid := range models {
		if ctx.Err() != nil {
			break
		}

		tr := e.TestModel(ctx, p.BaseURL, p.APIKey, mid, p.APIFormat, p.ClientProfile())
		if ctx.Err() != nil {
			break
		}
		result.Results = append(result.Results, *tr)

		if tr.Status == "ok" {
			tag := "WRONG"
			if tr.Correct {
				tag = "OK"
			}
			ans := TruncateRunes(tr.Answer, 50)
			ans = strings.ReplaceAll(ans, "\n", " ")
			extra := ""
			if tr.HasReasoning {
				extra = " [reasoning]"
			}
			logFn(fmt.Sprintf("  %s [%d/%d] %s ... %s  %s  (%.2fs)%s",
				p.Name, i+1, len(models), mid, tag, ans,
				float64(tr.LatencyMs)/1000, extra))
		} else {
			errMsg := TruncateRunes(tr.Error, 80)
			logFn(fmt.Sprintf("  %s [%d/%d] %s ... FAIL  %s",
				p.Name, i+1, len(models), mid, errMsg))
		}

		// Smart sleep: deduct elapsed time from interval
		if i < len(models)-1 {
			elapsed := time.Duration(tr.LatencyMs) * time.Millisecond
			remaining := e.RequestInterval - elapsed
			if remaining < 500*time.Millisecond {
				remaining = 500 * time.Millisecond
			}
			if !waitInterval(ctx, remaining) {
				break
			}
		}
	}

	ok := 0
	correct := 0
	for _, r := range result.Results {
		if r.Status == "ok" {
			ok++
		}
		if r.Correct {
			correct++
		}
	}
	logFn(fmt.Sprintf("  --- %s: %d/%d available, %d/%d correct ---",
		p.Name, ok, len(models), correct, len(models)))

	return result
}

// RunCheck runs the test on all providers concurrently.
// onResult is called as each provider finishes (from the provider's goroutine).
func (e *Engine) RunCheck(ctx context.Context, providers []provider.Provider, mode CheckMode, logFn func(string), onResult func(context.Context, *ProviderResult)) {
	sem := make(chan struct{}, max(1, e.MaxConcurrency))
	var wg sync.WaitGroup

	for _, p := range providers {
		wg.Add(1)
		go func(p provider.Provider) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			providerCtx := ctx
			if e.ProviderContext != nil {
				var release context.CancelFunc
				providerCtx, release = e.ProviderContext(ctx, p)
				defer release()
			}
			if providerCtx.Err() != nil {
				return
			}
			pr := e.TestProvider(providerCtx, p, mode, logFn)
			if onResult != nil {
				onResult(providerCtx, pr)
			}
		}(p)
	}

	wg.Wait()
}

// RunBasicCheck is a convenience wrapper that collects all results (for CLI mode).
func (e *Engine) RunBasicCheck(ctx context.Context, providers []provider.Provider, logFn func(string)) []*ProviderResult {
	var mu sync.Mutex
	var results []*ProviderResult
	e.RunCheck(ctx, providers, ModeFull, logFn, func(_ context.Context, pr *ProviderResult) {
		mu.Lock()
		results = append(results, pr)
		mu.Unlock()
	})
	return results
}
