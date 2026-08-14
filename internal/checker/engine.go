package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
}

// CheckMode controls what gets tested.
type CheckMode int

const (
	// ModeQuick tests only flagship models (one per vendor per provider). For scheduled checks.
	ModeQuick CheckMode = iota
	// ModeFull tests all models on every provider. For manual deep checks.
	ModeFull
)

// FetchModels discovers available models via /v1/models.
// Retries up to 3 times, but not for 401/403/404.
func (e *Engine) FetchModels(ctx context.Context, baseURL, apiKey string, profile clientprofile.Config) ([]string, error) {
	if clientprofile.NormalizeMode(profile.Mode) == clientprofile.ModeAuto {
		// Some CC/CX relays expose a different model catalog to each official
		// client. Fetch both identities or auto mode would silently lose one
		// family before per-model protocol selection even runs.
		seen := make(map[string]bool)
		var merged []string
		var errors []string
		type catalogResult struct {
			mode   string
			models []string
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
				errors = append(errors, result.mode+": "+result.err.Error())
				continue
			}
			for _, model := range result.models {
				if !seen[model] {
					seen[model] = true
					merged = append(merged, model)
				}
			}
		}
		if len(merged) > 0 {
			sort.Strings(merged)
			return merged, nil
		}
		return nil, fmt.Errorf("fetch models with CLI profiles failed: %s", strings.Join(errors, "; "))
	}
	return e.fetchModels(ctx, baseURL, apiKey, profile)
}

func (e *Engine) fetchModels(ctx context.Context, baseURL, apiKey string, profile clientprofile.Config) ([]string, error) {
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
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &data); err != nil {
				return nil, fmt.Errorf("parse models JSON: %w", err)
			}
			if len(data.Data) == 0 {
				return nil, fmt.Errorf("models list empty")
			}
			models := make([]string, len(data.Data))
			for i, m := range data.Data {
				models[i] = m.ID
			}
			sort.Strings(models)
			return models, nil
		}

		lastErr = DiagnoseError(resp.StatusCode, string(body), apiKey)
		if noRetry[resp.StatusCode] {
			break
		}
		if attempt < 2 {
			time.Sleep(2 * time.Second)
		}
	}
	return nil, fmt.Errorf("%s", lastErr)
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

	r, _ := Chat(ctx, e.Client, baseURL, apiKey, modelID, q.Prompt, ChatOptions{
		APIFormat: effectiveFormat,
		Profile:   profile.WithMode(resolvedMode),
		MaxTokens: 200,
	})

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
		if r2.OK {
			r = r2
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
	result := &ProviderResult{
		Provider: p.Name,
		BaseURL:  p.BaseURL,
	}

	allModels, err := e.FetchModels(ctx, p.BaseURL, p.APIKey, p.ClientProfile())
	if err != nil {
		result.Error = err.Error()
		logFn(fmt.Sprintf("%s: %s", p.Name, err))
		return result
	}

	// Filter non-chat models
	var filtered []string
	for _, m := range allModels {
		if !provider.ShouldSkip(m) {
			filtered = append(filtered, m)
		}
	}
	result.ModelsFound = len(filtered)

	// In quick mode, only test flagships
	models := filtered
	if mode == ModeQuick {
		flagships := provider.PickFlagships(filtered)
		models = make([]string, 0, len(flagships))
		for _, m := range flagships {
			models = append(models, m)
		}
		sort.Strings(models)
	}

	// Bound how hard a single station gets hit per run. One relay advertising
	// hundreds of models otherwise dominates the whole check — and it is usually
	// the low-quality catalogs that are longest.
	capped := false
	if e.MaxModelsPerProvider > 0 && len(models) > e.MaxModelsPerProvider {
		models = provider.SelectTracked(models, e.MaxModelsPerProvider)
		capped = true
	}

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
			time.Sleep(remaining)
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
func (e *Engine) RunCheck(ctx context.Context, providers []provider.Provider, mode CheckMode, logFn func(string), onResult func(*ProviderResult)) {
	sem := make(chan struct{}, e.MaxConcurrency)
	var wg sync.WaitGroup

	for _, p := range providers {
		wg.Add(1)
		go func(p provider.Provider) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			pr := e.TestProvider(ctx, p, mode, logFn)
			if onResult != nil {
				onResult(pr)
			}
		}(p)
	}

	wg.Wait()
}

// RunBasicCheck is a convenience wrapper that collects all results (for CLI mode).
func (e *Engine) RunBasicCheck(ctx context.Context, providers []provider.Provider, logFn func(string)) []*ProviderResult {
	var mu sync.Mutex
	var results []*ProviderResult
	e.RunCheck(ctx, providers, ModeFull, logFn, func(pr *ProviderResult) {
		mu.Lock()
		results = append(results, pr)
		mu.Unlock()
	})
	return results
}
