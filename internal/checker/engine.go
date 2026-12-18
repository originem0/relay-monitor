package checker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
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
	// ModeQuick samples models according to recent demand.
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

const (
	maxCatalogModels = 10000
	maxModelIDBytes  = 512
)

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
	e = e.ForStation()
	if clientprofile.NormalizeMode(profile.Mode) == clientprofile.ModeAuto {
		// The two catalogs can differ. Try both client profiles sequentially so
		// one profile's refusal cannot hide models exposed by the other.
		merged := make(modelCatalog)
		var failures []string
		allPersistent := true
		for _, mode := range []string{clientprofile.ModeCodex, clientprofile.ModeClaudeCode} {
			models, err := e.fetchModels(ctx, baseURL, apiKey, profile.WithMode(mode))
			if err != nil {
				failures = append(failures, mode+": "+err.Error())
				allPersistent = allPersistent && clearsCatalog(err)
				if ctx.Err() != nil {
					break
				}
				continue
			}
			for id, kind := range models {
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

	// A failed catalog will be retried at the next check, never in a burst.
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
		if len(data.Data) > maxCatalogModels {
			return nil, &CatalogError{Reason: fmt.Sprintf("catalog exceeds %d model entries", maxCatalogModels)}
		}
		if len(data.Data) == 0 {
			return nil, &CatalogError{Reason: "models list empty", Clear: true}
		}
		models := make(modelCatalog, len(data.Data))
		invalidIDs := 0
		for _, m := range data.Data {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			if len(id) > maxModelIDBytes {
				invalidIDs++
				continue
			}
			// Optional or non-string metadata must not invalidate a usable model ID.
			var kind string
			_ = json.Unmarshal(m.Kind, &kind)
			kind = strings.ToLower(strings.TrimSpace(kind))
			switch kind {
			case "embedding", "embeddings", "rerank", "reranker", "decision", "image", "image-generation", "video", "audio", "moderation", "classification":
			default:
				kind = ""
			}
			models.add(id, kind)
		}
		if len(models) == 0 {
			return nil, &CatalogError{Reason: "catalog has no valid model IDs"}
		}
		if invalidIDs > 0 {
			return models, &CatalogError{Reason: fmt.Sprintf("catalog contains %d model IDs longer than %d bytes", invalidIDs, maxModelIDBytes)}
		}
		return models, nil
	}

	reason := diagnoseResponse(resp, string(body), apiKey)
	_, clear := classifyModelFailure(resp.StatusCode, reason)
	return nil, &CatalogError{
		Reason: reason,
		Clear:  clear || resp.StatusCode == 404,
	}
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

const streamFormat = "responses-stream"

func preferredFormat(model, configured string, profile clientprofile.Config) string {
	if profile.ModeFor(model) == provider.ClientModeGeneric {
		low := strings.ToLower(model)
		if strings.Contains(low, "gpt-5") || strings.Contains(low, "codex") {
			return "responses"
		}
	}
	return (ChatOptions{APIFormat: configured, Profile: profile}).format(model)
}

// Reuse the successful protocol for confirmation, regression and self-ID.
// Each invocation makes a single attempt, including on stream-only relays.
func (e *Engine) ask(ctx context.Context, baseURL, key, model, prompt, format string, profile clientprofile.Config) *ChatResponse {
	if format == streamFormat {
		start := time.Now()
		sample, ok := responsesSample(ctx, e.Client, baseURL, key, model, prompt, profile, withoutTools)
		reply := &ChatResponse{Elapsed: time.Since(start), Error: sample.reason}
		if ok != nil && *ok && strings.TrimSpace(sample.text.String()) != "" {
			reply.OK, reply.Content, reply.Code = true, sample.text.String(), http.StatusOK
		} else if reply.Error == "" {
			reply.Error = "流式响应缺少文本"
		}
		return reply
	}
	reply, err := Chat(ctx, e.Client, baseURL, key, model, prompt, ChatOptions{APIFormat: format, Profile: profile, MaxTokens: 200})
	if err != nil {
		return &ChatResponse{Error: err.Error()}
	}
	if reply.OK && strings.TrimSpace(reply.Content) == "" {
		reply.OK = false
		reply.Error = "响应缺少最终回答"
	}
	return reply
}

// TestModel confirms an incorrect first answer using a different question.
func (e *Engine) TestModel(ctx context.Context, baseURL, apiKey, modelID, apiFormat string, profile clientprofile.Config) *TestResult {
	e = e.ForStation()
	// Rotate through a versioned fixed pool. A model is tested on two independent
	// questions before its answer accuracy affects routing, while avoiding one
	// highly repeated prompt across an entire catalog run.
	pool := TestPromptPool
	if len(pool) == 0 {
		pool = []TestQuestion{{Prompt: TestPrompt, Expected: CorrectNum}}
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(modelID + "\x00" + strings.TrimRight(baseURL, "/")))
	_, _ = hash.Write([]byte(fmt.Sprintf("\x00%d", time.Now().Unix()/30)))
	poolIndex := int(hash.Sum32() % uint32(len(pool)))
	q := pool[poolIndex]

	resolvedMode := profile.ModeFor(modelID)
	profile = profile.WithMode(resolvedMode)
	effectiveFormat := preferredFormat(modelID, apiFormat, profile)
	verifiedFormat := effectiveFormat
	if effectiveFormat == "responses" && e.stationResponsesStreamOnly() {
		verifiedFormat = streamFormat
	}
	r := e.ask(ctx, baseURL, apiKey, modelID, q.Prompt, verifiedFormat, profile)

	// If failed, try the other format. 404 is included so a model that's gone on
	// the preferred wire format (e.g. responses) still gets checked on the other
	// (chat) before being declared dead — capability probing records which format
	// actually works so routing can stay format-aware.
	if resolvedMode == provider.ClientModeGeneric && verifiedFormat != streamFormat && !r.OK && (r.Code == 400 || r.Code == 404) {
		altFormat := "responses"
		if effectiveFormat == "responses" {
			altFormat = "chat"
		}
		r2 := e.ask(ctx, baseURL, apiKey, modelID, q.Prompt, altFormat, profile)
		r = r2
		verifiedFormat = altFormat
	}

	// Some providers support only streaming Responses (returning 400/404/422, or
	// 403 with an explicit stream-only policy message). Verify the same question
	// through streaming Responses before excluding a requested model.
	streamOnly := isStreamOnlyRejection(r.Code, r.Error)
	if !r.OK && verifiedFormat != streamFormat && resolvedMode != provider.ClientModeClaudeCode &&
		((r.Code == 400 || r.Code == 404 || r.Code == 422) &&
			(e.Demand[modelID].Responses > 0 || effectiveFormat == "responses" || verifiedFormat == "responses" && strings.Contains(strings.ToLower(r.Error), "stream")) ||
			streamOnly && (e.Demand[modelID].Responses > 0 || effectiveFormat == "responses" || verifiedFormat == "responses")) {
		if streamOnly && verifiedFormat == "responses" {
			e.markStationResponsesStreamOnly()
		}
		verifiedFormat = streamFormat
		r = e.ask(ctx, baseURL, apiKey, modelID, q.Prompt, verifiedFormat, profile)
	}

	questionIDs := []string{fmt.Sprintf("arithmetic_v1_%02d", poolIndex+1)}
	// The probe asks for a number. Refusals, links and other non-answers
	// provide no arithmetic evidence and must not trigger a second question.
	validateNumber := func(reply *ChatResponse) {
		if reply.OK && !hasNumericAnswer(reply.Content) {
			reply.OK = false
			content := reply.Content
			if apiKey != "" {
				content = strings.ReplaceAll(content, apiKey, "[redacted]")
			}
			reply.Error = "未返回有效数值 · " + TruncateRunes(content, 120)
		}
	}
	validateNumber(r)
	correct := r.OK && CheckNum(r.Content, q.Expected, 0.01)
	if r.OK && !correct && ctx.Err() == nil && len(pool) > 1 {
		// A single wrong answer is weak evidence. Ask a different question before
		// lowering routing priority, and require both answers to be wrong.
		second := pool[(poolIndex+1)%len(pool)]
		secondID := fmt.Sprintf("arithmetic_v1_%02d", (poolIndex+1)%len(pool)+1)
		questionIDs = append(questionIDs, secondID)
		secondResponse := e.ask(ctx, baseURL, apiKey, modelID, second.Prompt, verifiedFormat, profile)
		validateNumber(secondResponse)
		if !secondResponse.OK {
			r.OK = false
			r.Error = "首题答错，复核未完成 · " + secondResponse.Error
		} else {
			correct = CheckNum(secondResponse.Content, second.Expected, 0.01)
			answerForResult := fmt.Sprintf("首题：%s\n复核：%s", r.Content, secondResponse.Content)
			r.Content = answerForResult
		}
		r.Elapsed += secondResponse.Elapsed
	}

	result := &TestResult{
		ProbeFormat: verifiedFormat,
		Model:       modelID,
		Vendor:      provider.IdentifyVendor(modelID),
		LatencyMs:   r.Elapsed.Milliseconds(),
		QuestionID:  strings.Join(questionIDs, ","), QuestionVersion: 1,
	}

	if r.OK {
		result.Status = "ok"
		result.Answer = TruncateRunes(r.Content, 300)
		result.Correct = correct
		result.HasReasoning = r.Reasoning != ""
	} else {
		result.Status = "error"
		result.Error = r.Error
	}
	return result
}

// TestProvider tests models on a single provider sequentially.
// Quick checks use flagships only when there is no global demand.
func (e *Engine) TestProvider(ctx context.Context, p provider.Provider, mode CheckMode, logFn func(string)) *ProviderResult {
	e = e.ForStation()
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
		logFn(fmt.Sprintf("%s: %d models found, testing %d quick samples", p.Name, len(filtered), len(models)))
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
func (e *Engine) RunCheck(ctx context.Context, providers []provider.Provider, mode CheckMode, logFn func(string), onResult func(context.Context, *ProviderResult, *Engine)) {
	sem := make(chan struct{}, max(1, e.MaxConcurrency))
	var wg sync.WaitGroup

	for _, p := range providers {
		if p.Disabled {
			continue
		}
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
			station := e.ForStation()
			pr := station.TestProvider(providerCtx, p, mode, logFn)
			if onResult != nil {
				onResult(providerCtx, pr, station)
			}
		}(p)
	}

	wg.Wait()
}

// RunBasicCheck is a convenience wrapper that collects all results (for CLI mode).
func (e *Engine) RunBasicCheck(ctx context.Context, providers []provider.Provider, logFn func(string)) []*ProviderResult {
	var mu sync.Mutex
	var results []*ProviderResult
	e.RunCheck(ctx, providers, ModeFull, logFn, func(_ context.Context, pr *ProviderResult, _ *Engine) {
		mu.Lock()
		results = append(results, pr)
		mu.Unlock()
	})
	return results
}
