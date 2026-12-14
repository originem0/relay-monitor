package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/responsefmt"
	"relay-monitor/internal/store"
)

// Proxy handles reverse-proxy routing of /v1/* requests to the best provider.
type Proxy struct {
	cfg                 atomic.Pointer[config.ProxyConfig]
	client              *http.Client
	table               *RoutingTable
	breakers            *Breakers
	stats               *Stats
	owners              responseOwners
	traces              *TraceCollector
	warming             atomic.Bool // true while initial check is running
	requests            chan struct{}
	rateMu              sync.Mutex
	rateNow             time.Time
	rateLeft            float64
	generationMu        sync.RWMutex
	providerGenerations map[int64]string
	providerMu          sync.RWMutex
	providersByID       map[int64]provider.Provider
}

const (
	defaultMaxRequestBodyBytes   int64 = 8 * 1024 * 1024
	defaultMaxResponsesBodyBytes int64 = 2 * 1024 * 1024
	// maxResponsesRespBytes caps how much of a non-streaming /responses upstream
	// reply the proxy buffers for validation. Generous enough for any real
	// completion, but bounded so a malicious or broken upstream can't OOM the
	// proxy by streaming an unbounded body into io.ReadAll.
	maxResponsesRespBytes int64 = 32 * 1024 * 1024
	// maxStreamBlockBytes caps how many bytes a single SSE event block may
	// accumulate in pipeResponsesStream before the block boundary (blank line)
	// arrives. Same OOM guard as above, for the streaming path.
	maxStreamBlockBytes = 4 * 1024 * 1024
)

// New creates a Proxy with the given config. The routing table starts empty.
// traceStore may be nil to disable trace persistence.
func New(cfg *config.ProxyConfig, client *http.Client, traceStore *store.Store) *Proxy {
	proxyCfg := normalizeProxyConfig(cfg)
	p := &Proxy{
		client: client, owners: responseOwners{store: traceStore},
		table:    NewRoutingTable(),
		breakers: NewBreakers(),
		stats:    NewStats(),
		traces:   NewTraceCollector(traceStore, defaultRecentSize, defaultMaxKeep),
		requests: make(chan struct{}, proxyCfg.MaxConcurrentRequests),
		rateNow:  time.Now(),
		rateLeft: float64(proxyCfg.MaxRequestsPerMinute),
	}
	p.cfg.Store(proxyCfg)
	if !p.table.Ready() {
		p.warming.Store(true)
	}
	p.traces.Start()
	return p
}

func (p *Proxy) Warming() bool               { return p.warming.Load() }
func (p *Proxy) Config() *config.ProxyConfig { return p.cfg.Load() }
func (p *Proxy) Table() *RoutingTable        { return p.table }
func (p *Proxy) Breakers() *Breakers         { return p.breakers }
func (p *Proxy) Stats() *Stats               { return p.stats }
func (p *Proxy) Traces() *TraceCollector     { return p.traces }

// RebuildTable rebuilds the routing table from fresh check data.
func (p *Proxy) RebuildTable(results []store.CheckResultRow, dbProviders []store.ProviderRow, memProviders []provider.Provider, fingerprints map[[2]string]FingerprintScore, capabilities map[int64]map[string]store.CapabilityRow) {
	byName := make(map[string]provider.Provider, len(memProviders))
	for _, prov := range memProviders {
		byName[prov.Name] = prov
	}
	nextGenerations := make(map[int64]string, len(memProviders))
	nextProviders := make(map[int64]provider.Provider, len(memProviders))
	for _, dbProvider := range dbProviders {
		if prov, ok := byName[dbProvider.Name]; ok {
			nextGenerations[dbProvider.ID] = prov.EvidenceKey()
			nextProviders[dbProvider.ID] = prov
		}
	}
	p.generationMu.Lock()
	for id, oldGeneration := range p.providerGenerations {
		if nextGenerations[id] != oldGeneration {
			p.breakers.ResetProvider(id)
			p.stats.ResetProvider(id)
		}
	}
	p.providerGenerations = nextGenerations
	p.generationMu.Unlock()
	p.providerMu.Lock()
	p.providersByID = nextProviders
	p.providerMu.Unlock()
	p.table.Rebuild(results, dbProviders, memProviders, fingerprints, capabilities)
	p.warming.Store(false)
}

func (p *Proxy) providerByID(id int64) (provider.Provider, bool) {
	p.providerMu.RLock()
	defer p.providerMu.RUnlock()
	prov, ok := p.providersByID[id]
	return prov, ok
}

func (p *Proxy) generationCurrent(candidate ScoredProvider) bool {
	p.generationMu.RLock()
	defer p.generationMu.RUnlock()
	if len(p.providerGenerations) == 0 {
		return true // supports an explicitly constructed in-memory routing table
	}
	return p.providerGenerations[candidate.ProviderID] == candidate.EvidenceKey
}

// authMiddleware checks the Bearer token against the configured proxy API key.
func (p *Proxy) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := p.cfg.Load()
		if cfg.APIKey == "" {
			writeError(w, 503, "proxy_key_unavailable", "Proxy key is unavailable")
			return
		}

		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			writeError(w, 401, "missing_api_key", "Authorization header required")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		if subtle.ConstantTimeCompare([]byte(token), []byte(cfg.APIKey)) != 1 {
			writeError(w, 401, "invalid_api_key", "Invalid API key")
			return
		}
		select {
		case p.requests <- struct{}{}:
			defer func() { <-p.requests }()
		default:
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "proxy_overloaded", "Proxy request concurrency limit reached")
			return
		}
		if !p.allowRequest(cfg.MaxRequestsPerMinute, time.Now()) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate_limit", "Proxy request rate limit exceeded")
			return
		}
		next(w, r)
	}
}

func (p *Proxy) allowRequest(perMinute int, now time.Time) bool {
	p.rateMu.Lock()
	defer p.rateMu.Unlock()
	if p.rateNow.IsZero() {
		p.rateNow = now
		p.rateLeft = float64(perMinute)
	}
	if now.Before(p.rateNow) {
		now = p.rateNow
	}
	p.rateLeft += now.Sub(p.rateNow).Seconds() * float64(perMinute) / 60
	if p.rateLeft > float64(perMinute) {
		p.rateLeft = float64(perMinute)
	}
	p.rateNow = now
	if p.rateLeft < 1 {
		return false
	}
	p.rateLeft--
	return true
}

// HandleChatCompletions proxies POST /v1/chat/completions.
func (p *Proxy) HandleChatCompletions() http.HandlerFunc {
	return p.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method_not_allowed", "POST required")
			return
		}
		p.proxyRequest(w, r, "chat", "/chat/completions")
	})
}

// HandleResponses proxies POST /v1/responses.
func (p *Proxy) HandleResponses() http.HandlerFunc {
	return p.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method_not_allowed", "POST required")
			return
		}
		p.proxyRequest(w, r, "responses", "/responses")
	})
}

// HandleResponseByID proxies stateful Responses operations to the provider that
// created the response. The operation suffix is empty for GET/DELETE and
// "/input_items" for the corresponding retrieval endpoint.
func (p *Proxy) HandleResponseByID(operation string) http.HandlerFunc {
	return p.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if (operation == "/input_items" && r.Method != http.MethodGet) ||
			(operation == "" && r.Method != http.MethodGet && r.Method != http.MethodDelete) {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not supported for this response operation")
			return
		}
		id := r.PathValue("id")
		owner, found, err := p.owners.lookup(id)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "response_owner_unavailable", "Unable to retrieve the response owner")
			return
		}
		if !found {
			writeError(w, http.StatusConflict, "response_owner_unknown", "Response owner is unknown or expired")
			return
		}
		prov, ok := p.providerByID(owner.ProviderID)
		if !ok || prov.EvidenceKey() != owner.EvidenceKey {
			writeError(w, http.StatusConflict, "response_owner_changed", "The original provider configuration has changed")
			return
		}
		upstreamURL := strings.TrimRight(prov.BaseURL, "/") + "/responses/" + url.PathEscape(id) + operation
		if r.URL.RawQuery != "" {
			upstreamURL += "?" + r.URL.RawQuery
		}
		method := r.Method
		ctx := provider.WithOutboundProxy(r.Context(), prov.UseOutboundProxy)
		upstream, err := http.NewRequestWithContext(ctx, method, upstreamURL, nil)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_response_id", "Invalid response identifier")
			return
		}
		upstream.Header.Set("Authorization", "Bearer "+prov.APIKey)
		prov.ClientProfile().ApplyHeaders(upstream, "")
		resp, err := p.client.Do(upstream)
		if err != nil {
			writeError(w, http.StatusBadGateway, "upstream_error", "Unable to reach the response owner")
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponsesRespBytes+1))
		if err != nil || int64(len(body)) > maxResponsesRespBytes {
			writeError(w, http.StatusBadGateway, "upstream_response_too_large", "Response operation exceeded the proxy response limit")
			return
		}
		if method == http.MethodDelete && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_ = p.owners.forget(id)
		}
		_ = writeResponseBytes(w, resp, body)
	})
}

// HandleModels returns the aggregated model list.
func (p *Proxy) HandleModels() http.HandlerFunc {
	return p.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method_not_allowed", "GET required")
			return
		}

		if p.warming.Load() {
			writeError(w, 503, "proxy_warming_up", "Proxy is warming up, please retry in ~30s")
			return
		}

		models := p.table.Models()
		data := make([]map[string]any, len(models))
		for i, m := range models {
			data[i] = map[string]any{
				"id":       m,
				"object":   "model",
				"owned_by": "relay-monitor",
			}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   data,
		})
	})
}

func (p *Proxy) proxyRequest(w http.ResponseWriter, r *http.Request, apiFormat, pathSuffix string) {
	if p.warming.Load() {
		writeError(w, 503, "proxy_warming_up", "Proxy is warming up, please retry in ~30s")
		return
	}

	cfg := p.cfg.Load()

	// Read and buffer the request body once so retries can replay it verbatim.
	limit, scope, key := cfg.MaxRequestBodyBytes, "request body", "max_request_body_bytes"
	if apiFormat == "responses" && cfg.MaxResponsesBodyBytes < limit && (r.ContentLength < 0 || r.ContentLength <= limit) {
		limit, scope, key = cfg.MaxResponsesBodyBytes, "/v1/responses request body", "max_responses_body_bytes"
	}
	body, err := readRequestBody(r, limit)
	if err != nil {
		if tooLarge, ok := err.(requestTooLargeError); ok {
			writeRequestTooLarge(w, tooLarge.limit, scope, key)
			return
		}
		writeError(w, 400, "invalid_request", "Failed to read request body")
		return
	}

	// Parse model and stream flag
	var req proxyRequestMeta
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" || len(req.Model) > 512 {
		writeError(w, 400, "invalid_request", "Request must include a 'model' field")
		return
	}

	tools := hasTools(req.Tools)
	required := tools && requiresToolCall(req.ToolChoice)
	hosted, workload := req.toolProfile(apiFormat, required)
	trace := Trace{
		ID:           newTraceID(),
		ReceivedAt:   time.Now(),
		Model:        req.Model,
		Endpoint:     apiFormat,
		Stream:       req.Stream,
		HasTools:     tools,
		ToolRequired: required,
		Workload:     workload,
	}
	w.Header().Set("X-Request-Id", trace.ID)
	defer func() {
		trace.LatencyMs = time.Since(trace.ReceivedAt).Milliseconds()
		p.traces.Emit(trace)
	}()

	// Get routing candidates with explanation data for tracing
	candidates, candidateEntries, filtered, forcedProbe := p.table.SelectWithExplanation(req.Model, apiFormat, req.requirements(), p.stats, p.breakers)
	if apiFormat == "responses" && req.PreviousResponseID != "" {
		owner, found, err := p.owners.lookup(req.PreviousResponseID)
		trace.FinalStatus = "failed"
		if err != nil {
			writeError(w, 503, "response_owner_unavailable", "Unable to retrieve the previous response owner")
			return
		}
		if !found {
			writeError(w, 409, "response_owner_unknown", "Previous response owner is unknown or expired; send the conversation history")
			return
		}
		var owned []ScoredProvider
		for _, candidate := range candidates {
			if candidate.ProviderID == owner.ProviderID && candidate.EvidenceKey == owner.EvidenceKey {
				owned = append(owned, candidate)
			} else {
				filtered = append(filtered, FilteredEntry{ProviderID: candidate.ProviderID, ProviderName: candidate.ProviderName, ReasonCode: "different_response_owner"})
			}
		}
		candidates = owned
		if len(candidates) == 0 {
			trace.Filtered = filtered
			writeError(w, 503, "response_owner_unavailable", "The original provider is unavailable for this continuation")
			return
		}
		candidateEntries = slices.DeleteFunc(candidateEntries, func(c CandidateEntry) bool { return c.ProviderID != owner.ProviderID })
	}
	trace.Candidates = candidateEntries
	trace.Filtered = filtered

	if len(candidates) == 0 {
		trace.FinalStatus = "failed"
		if len(filtered) == 0 {
			// Model isn't in the routing table at all — a genuinely unknown model.
			writeError(w, 404, "model_not_found",
				fmt.Sprintf("Model '%s' is not available on any provider", req.Model))
		} else {
			// Model exists but every candidate was filtered out (capability/format
			// mismatch). Surface that as a 503, not a misleading "model not found".
			w.Header().Set("Retry-After", "30")
			writeError(w, 503, "no_available_provider",
				fmt.Sprintf("Model '%s' exists but no provider can currently serve this request shape (%d filtered)", req.Model, len(filtered)))
		}
		return
	}

	maxAttempts := len(candidates)
	if cfg.MaxRetries < maxAttempts {
		maxAttempts = cfg.MaxRetries + 1
	}

	attempt := 0
	all429, all413 := true, true
	retryAfter := ""
	// Map provider → capability match rank so each attempt records why it ranked
	// where it did (rank is computed per-request in SelectWithExplanation and is
	// not carried on the flat candidate list).
	rankByProvider := make(map[int64]int, len(candidateEntries))
	for _, ce := range candidateEntries {
		rankByProvider[ce.ProviderID] = ce.MatchRank
	}

	for _, candidate := range candidates {
		if !p.generationCurrent(candidate) {
			continue
		}
		if r.Context().Err() != nil {
			trace.FinalStatus = "cancelled"
			return
		}
		if attempt >= maxAttempts {
			break
		}

		key := routeKey{candidate.ProviderID, req.Model, apiFormat}
		permit, allowed := p.breakers.Admit(key, forcedProbe)
		if !allowed {
			if forcedProbe {
				trace.FinalStatus = "failed"
				w.Header().Set("Retry-After", "5")
				writeError(w, 503, "providers_circuit_broken", "A recovery probe is unavailable")
				return
			}
			continue
		}

		tryIndex := attempt
		attempt++
		start := time.Now()

		// Shrink timeout on retries: full → ÷2 → ÷4
		retryCfg := cfg
		if tryIndex > 0 {
			divisor := time.Duration(2 * tryIndex) // retry 1→÷2, retry 2→÷4
			shorter := *cfg
			shorter.RequestTimeout.Duration = cfg.RequestTimeout.Duration / divisor
			shorter.StreamFirstByteTimeout.Duration = cfg.StreamFirstByteTimeout.Duration / divisor
			if shorter.RequestTimeout.Duration < 5*time.Second {
				shorter.RequestTimeout.Duration = 5 * time.Second
			}
			if shorter.StreamFirstByteTimeout.Duration < 5*time.Second {
				shorter.StreamFirstByteTimeout.Duration = 5 * time.Second
			}
			retryCfg = &shorter
		}

		upstreamURL := strings.TrimRight(candidate.BaseURL, "/") + pathSuffix
		if apiFormat == "responses" && (req.Store == nil || *req.Store) {
			req.remember = func(id string) {
				if err := p.owners.remember(id, store.ResponseOwner{ProviderID: candidate.ProviderID, EvidenceKey: candidate.EvidenceKey}); err != nil {
					log.Printf("[proxy] persist response owner: %v", err)
				}
			}
		}
		upstreamCtx := provider.WithOutboundProxy(r.Context(), candidate.UseOutboundProxy)
		outcome := p.forwardOne(upstreamCtx, retryCfg, upstreamURL, candidate.APIKey, candidate.ClientProfile, body, req, apiFormat, w, r)
		elapsed := time.Since(start).Milliseconds()
		all429 = all429 && outcome.httpStatus == 429
		all413 = all413 && outcome.httpStatus == 413
		if outcome.retryAfter != "" {
			retryAfter = outcome.retryAfter
		}

		attemptEntry := Attempt{
			Index:        tryIndex,
			ProviderID:   candidate.ProviderID,
			ProviderName: candidate.ProviderName,
			Score:        candidate.Score,
			MatchRank:    rankByProvider[candidate.ProviderID],
			BreakerState: permit.state.String(),
			HTTPStatus:   outcome.httpStatus,
			Failure:      outcome.failure,
			LatencyMs:    elapsed,
			WroteBody:    outcome.wrote,
		}
		if !p.generationCurrent(candidate) {
			permit.release()
			trace.Attempts = append(trace.Attempts, attemptEntry)
			if outcome.wrote {
				trace.FinalStatus = "partial"
				return
			}
			if outcome.result == forwardOK {
				trace.FinalStatus = "ok"
				return
			}
			continue
		}

		if r.Context().Err() != nil || outcome.failure == FailureDownstream {
			permit.release()
			attemptEntry.Failure = FailureDownstream
			trace.Attempts = append(trace.Attempts, attemptEntry)
			trace.FinalStatus = "cancelled"
			return
		}
		if outcome.failure == FailureClientError || outcome.failure == FailureIncomplete {
			permit.release()
			trace.Attempts = append(trace.Attempts, attemptEntry)
			trace.FinalStatus = "failed"
			if outcome.failure == FailureIncomplete {
				trace.FinalStatus = "partial"
			}
			return
		}
		if outcome.result == forwardOK {
			permit.success()
			p.stats.Record(key, elapsed, outcome.partial)
			trace.Attempts = append(trace.Attempts, attemptEntry)
			trace.FinalStatus = "ok"
			if outcome.partial {
				trace.FinalStatus = "partial"
			}
			return
		}

		trace.Attempts = append(trace.Attempts, attemptEntry)

		// Record stats error for all failure types
		p.stats.Record(key, elapsed, outcome.failure != FailureBodyTooLarge)

		if outcome.failure == FailureBodyTooLarge {
			permit.release()
		} else if outcome.result == forwardRetry || persistentFailure(outcome.failure) || permit.probe {
			permit.failure()
		}

		if outcome.wrote {
			// Response already started (streaming), can't retry
			trace.FinalStatus = "partial"
			return
		}

		if hosted && (outcome.httpStatus == 0 || outcome.httpStatus == 200 || outcome.httpStatus >= 500) {
			trace.FinalStatus = "failed"
			writeError(w, 502, "execution_uncertain", "Upstream execution of hosted tools could not be confirmed")
			return
		}
		if !cfg.RetryUncertain && uncertainExecution(outcome.failure) {
			trace.FinalStatus = "failed"
			writeError(w, http.StatusBadGateway, "execution_uncertain", "Upstream execution could not be confirmed, so the request was not replayed")
			return
		}
		log.Printf("[proxy] %s failed on %s (attempt %d/%d), trying next",
			req.Model, candidate.ProviderName, tryIndex+1, maxAttempts)
	}

	// All attempts exhausted
	trace.FinalStatus = "failed"
	if forcedProbe {
		// The forced recovery probe itself failed without writing a response.
		w.Header().Set("Retry-After", "5")
		writeError(w, 503, "providers_circuit_broken",
			fmt.Sprintf("All providers for '%s' are circuit-broken; recovery probe failed, retry shortly", req.Model))
		return
	}
	if attempt > 0 && all429 {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		writeError(w, 429, "rate_limit", "All candidates are rate limited")
		return
	}
	if attempt > 0 && all413 {
		writeError(w, 413, "request_too_large", "Request is too large for all candidates")
		return
	}
	if attempt == 0 {
		w.Header().Set("Retry-After", "5")
		writeError(w, 503, "providers_circuit_broken", "No candidate available for a probe")
		return
	}
	writeError(w, 502, "all_providers_failed", "All providers failed for this request")
}

func uncertainExecution(failure FailureClass) bool {
	switch failure {
	case FailureTimeout, FailureUpstream5xx, FailureProtocolError, FailureStreamIdle, FailureStreamBroken:
		return true
	default:
		return false
	}
}

type proxyRequestMeta struct {
	Input              inputTurns `json:"input"`
	Model              string     `json:"model"`
	PreviousResponseID string     `json:"previous_response_id"`
	Store              *bool      `json:"store"`
	remember           func(string)
	Stream             bool            `json:"stream"`
	Tools              json.RawMessage `json:"tools"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
}

func (r proxyRequestMeta) requirements() RequestRequirements {
	tools := hasTools(r.Tools)
	return RequestRequirements{
		NeedsStreaming: r.Stream,
		NeedsTools:     tools,
		NeedsToolCall:  tools && requiresToolCall(r.ToolChoice),
	}
}

func hasTools(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("[]"))
}

func requiresToolCall(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}

	var decoded any
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return false
	}
	switch v := decoded.(type) {
	case string:
		return v == "required"
	case map[string]any:
		typ, _ := v["type"].(string)
		return typ == "function"
	default:
		return false
	}
}

type forwardResult int

const (
	forwardOK        forwardResult = iota
	forwardRetry                   // failed, can retry, counts as breaker failure
	forwardRetryMild               // failed, can retry, but NOT a breaker failure (e.g. 403 quota)
	forwardDone                    // failed, but response already started (streaming)
)

// forwardOutcome is the full result of one upstream attempt. It carries the
// HTTP status and failure class so the caller can populate a trace Attempt
// without re-deriving them — the status is known here and nowhere else.
type forwardOutcome struct {
	retryAfter string
	result     forwardResult
	wrote      bool         // true once bytes were written to the client (can't retry)
	partial    bool         // valid asynchronous or incomplete response, not a finished answer
	httpStatus int          // upstream HTTP status; 0 if no response was received
	failure    FailureClass // FailureNone on success
}

func (p *Proxy) forwardOne(ctx context.Context, cfg *config.ProxyConfig, url, apiKey string, profile clientprofile.Config, body []byte, reqMeta proxyRequestMeta, apiFormat string, w http.ResponseWriter, origReq *http.Request) forwardOutcome {
	// Streaming: the first-byte timeout bounds time-to-response-headers only.
	// A deadline on the request context would also govern the body read and cut
	// off any stream running longer than the timeout, so use a plain cancelable
	// context armed by a timer that is disarmed once headers arrive; mid-stream
	// health is the idle timeout's job. Non-streaming keeps the full-request
	// deadline, which is the intended meaning of request_timeout.
	var reqCtx context.Context
	var cancel context.CancelFunc
	var fbTimer *time.Timer
	var firstByteTimedOut atomic.Bool
	var requestWritten atomic.Bool
	if reqMeta.Stream {
		reqCtx, cancel = context.WithCancel(ctx)
		fbTimer = time.AfterFunc(cfg.StreamFirstByteTimeout.Duration, func() {
			firstByteTimedOut.Store(true)
			cancel()
		})
		defer fbTimer.Stop()
	} else {
		reqCtx, cancel = context.WithTimeout(ctx, cfg.RequestTimeout.Duration)
	}
	defer cancel()
	reqCtx = httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { requestWritten.Store(true) },
	})

	upstream, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return forwardOutcome{result: forwardRetry, failure: FailureUpstream5xx}
	}

	// Copy relevant headers from original request
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Authorization", "Bearer "+apiKey)
	// Use the same provider identity as the checker. Otherwise a CLI-restricted
	// relay can pass health checks and still reject every routed request.
	profile.ApplyHeaders(upstream, reqMeta.Model)
	if id := origReq.Header.Get("Idempotency-Key"); id != "" {
		upstream.Header.Set("Idempotency-Key", id)
	}
	if accept := origReq.Header.Get("Accept"); accept != "" {
		upstream.Header.Set("Accept", accept)
	}

	resp, err := p.client.Do(upstream)
	if fbTimer != nil {
		fbTimer.Stop() // headers arrived; the stream now lives under the idle timeout
	}
	if err != nil {
		// Surface a timeout distinctly from other transport failures so the
		// trace shows the real reason instead of a generic upstream error.
		fc := FailureConnect
		if errors.Is(err, context.DeadlineExceeded) || firstByteTimedOut.Load() {
			if requestWritten.Load() {
				fc = FailureTimeout
			}
		} else if requestWritten.Load() {
			fc = FailureUpstream5xx
		}
		log.Printf("[proxy] upstream connect error: %s: %v", url, err)
		return forwardOutcome{result: forwardRetry, failure: fc}
	}

	// 5xx / 429 / 401 / 403 / 404 / 413: discard the body and retry the next
	// provider. classifyUpstreamFailure decides retry severity (forwardRetry
	// trips the breaker, forwardRetryMild does not) and the precise failure class.
	switch {
	case resp.StatusCode >= 500, resp.StatusCode == 429,
		resp.StatusCode == 401, resp.StatusCode == 403,
		resp.StatusCode == 404 && reqMeta.PreviousResponseID == "", resp.StatusCode == 413:
		resp.Body.Close()
		result, fc := classifyUpstreamFailure(resp.StatusCode)
		log.Printf("[proxy] upstream %d from %s, will retry next provider", resp.StatusCode, url)
		return forwardOutcome{result: result, httpStatus: resp.StatusCode, failure: fc, retryAfter: resp.Header.Get("Retry-After")}
	}

	if resp.StatusCode >= 400 {
		// A stream request has no body deadline after headers. Client-error
		// payloads nevertheless need a finite read and memory budget.
		errTimer := time.AfterFunc(cfg.RequestTimeout.Duration, cancel)
		defer errTimer.Stop()
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return forwardOutcome{result: forwardRetry, httpStatus: resp.StatusCode, failure: FailureStreamBroken}
		}
		writeResponseBytes(w, resp, payload)
		return forwardOutcome{result: forwardDone, wrote: true, httpStatus: resp.StatusCode, failure: FailureClientError}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return forwardOutcome{result: forwardRetry, httpStatus: resp.StatusCode, failure: FailureProtocolError}
	}
	if reqMeta.Stream {
		required := requiresToolCall(reqMeta.ToolChoice)
		result, wrote, fc := p.pipeEvents(w, resp, cfg, apiFormat, required, reqMeta.remember)
		return forwardOutcome{result: result, wrote: wrote, httpStatus: 200, failure: fc}
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponsesRespBytes+1))
	if err != nil || int64(len(payload)) > maxResponsesRespBytes {
		return forwardOutcome{result: forwardRetry, httpStatus: 200, failure: FailureProtocolError}
	}
	partial := false
	if apiFormat == "responses" {
		err = validateResponsesPayload(payload, requiresToolCall(reqMeta.ToolChoice))
		if err == nil {
			var status struct{ Status string }
			if json.Unmarshal(payload, &status) == nil {
				switch status.Status {
				case "incomplete", "queued", "in_progress":
					partial = true
				}
			}
		}
	} else {
		var result struct {
			Choices []struct {
				Message *struct {
					Content      json.RawMessage   `json:"content"`
					ToolCalls    []json.RawMessage `json:"tool_calls"`
					FunctionCall json.RawMessage   `json:"function_call"`
					Refusal      json.RawMessage   `json:"refusal"`
					Audio        json.RawMessage   `json:"audio"`
					Reasoning    json.RawMessage   `json:"reasoning_content"`
				} `json:"message"`
			}
		}
		if err = json.Unmarshal(payload, &result); err == nil && (len(result.Choices) == 0 || result.Choices[0].Message == nil) {
			err = errors.New("missing chat completion message")
		}
		if err == nil {
			message := result.Choices[0].Message
			hasContent := len(message.Content) > 0 && string(message.Content) != "null"
			hasFunction := len(message.ToolCalls) > 0 || len(message.FunctionCall) > 0 && string(message.FunctionCall) != "null"
			hasOther := len(message.Refusal) > 0 && string(message.Refusal) != "null" ||
				len(message.Audio) > 0 && string(message.Audio) != "null" ||
				len(message.Reasoning) > 0 && string(message.Reasoning) != "null"
			if !hasContent && !hasFunction && !hasOther {
				err = errors.New("chat completion message has no output")
			}
		}
	}
	if err != nil {
		return forwardOutcome{result: forwardRetry, httpStatus: 200, failure: FailureProtocolError}
	}
	if reqMeta.remember != nil {
		var result struct{ ID string }
		if json.Unmarshal(payload, &result) == nil {
			reqMeta.remember(result.ID)
		}
	}
	err = writeResponseBytes(w, resp, payload)
	if err != nil {
		return forwardOutcome{result: forwardDone, wrote: true, httpStatus: 200, failure: FailureDownstream}
	}
	return forwardOutcome{result: forwardOK, wrote: true, partial: partial, httpStatus: 200}
}

func (p *Proxy) pipeResponsesStream(w http.ResponseWriter, resp *http.Response, cfg *config.ProxyConfig, required bool) (forwardResult, bool, FailureClass) {
	return p.pipeEvents(w, resp, cfg, "responses", required, nil)
}

// Only this goroutine writes downstream. The watchdog interrupts blocked
// upstream reads; per-write deadlines separately bound downstream backpressure.
func (p *Proxy) pipeEvents(w http.ResponseWriter, resp *http.Response, cfg *config.ProxyConfig, format string, required bool, remember func(string)) (forwardResult, bool, FailureClass) {
	defer resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		return forwardRetry, false, FailureProtocolError
	}
	timeout := cfg.StreamIdleTimeout.Duration
	var activity atomic.Int64
	activity.Store(time.Now().UnixNano())
	var timedOut atomic.Bool
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(idlePollInterval(timeout))
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, activity.Load())) > timeout {
					timedOut.Store(true)
					resp.Body.Close()
					return
				}
			}
		}
	}()
	state := responsefmt.StreamState{Format: format, RequireTool: required}
	started := false
	controller := http.NewResponseController(w)
	defer controller.SetWriteDeadline(time.Time{})
	var downstreamErr error
	writeBlock := func(block string) error {
		controller.SetWriteDeadline(time.Now().Add(timeout))
		if !started {
			copyHeaders(w, resp)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			started = true
		}
		if _, err := io.WriteString(w, block+"\n"); err != nil {
			return err
		}
		return controller.Flush()
	}
	err := responsefmt.ReadEvents(&activityReader{Reader: resp.Body, activity: &activity}, func(block, data string) (bool, error) {
		if data == "" && !started {
			return false, nil
		}
		done, err := state.Observe(data)
		if err == nil && remember != nil && state.ResponseID != "" {
			remember(state.ResponseID)
			remember = nil
		}
		if err != nil && !errors.Is(err, responsefmt.ErrIncomplete) {
			return false, err
		}
		downstreamErr = writeBlock(block)
		if downstreamErr != nil {
			return false, downstreamErr
		}
		return done, err
	})
	if err == nil {
		return forwardOK, started, FailureNone
	}
	if downstreamErr != nil {
		return forwardDone, started, FailureDownstream
	}
	if errors.Is(err, responsefmt.ErrIncomplete) {
		return forwardDone, started, FailureIncomplete
	}
	failure := FailureProtocolError
	msg := "malformed upstream stream"
	switch {
	case timedOut.Load():
		failure = FailureStreamIdle
		msg = "upstream timeout"
	case errors.Is(err, responsefmt.ErrToolMissing):
		failure = FailureToolMissing
		msg = responsefmt.ErrToolMissing.Error()
	case errors.Is(err, io.ErrUnexpectedEOF):
		failure = FailureStreamBroken
		msg = "upstream stream ended before completion"
	}
	if !started {
		return forwardRetry, false, failure
	}
	if format == "responses" {
		writeBlock(fmt.Sprintf("event: error\ndata: {\"type\":\"error\",\"code\":\"stream_error\",\"message\":%q}\n", msg))
	} else {
		writeBlock(fmt.Sprintf("data: {\"error\":{\"message\":%q}}\n", msg))
	}
	return forwardDone, true, failure
}

type activityReader struct {
	io.Reader
	activity *atomic.Int64
}

func (r *activityReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 {
		r.activity.Store(time.Now().UnixNano())
	}
	return n, err
}

// idlePollInterval picks how often the idle monitor samples lastActivity:
// a quarter of the idle timeout, clamped to [10ms, 1s].
func idlePollInterval(idleTimeout time.Duration) time.Duration {
	interval := idleTimeout / 4
	if interval > time.Second {
		interval = time.Second
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	return interval
}

func copyHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, key := range []string{"Content-Type", "Retry-After", "OpenAI-Processing-Ms", "X-Ratelimit-Limit-Requests", "X-Ratelimit-Remaining-Requests", "X-Ratelimit-Reset-Requests"} {
		for _, v := range resp.Header.Values(key) {
			w.Header().Add(key, v)
		}
	}
}

func writeResponseBytes(w http.ResponseWriter, resp *http.Response, body []byte) error {
	copyHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	_, err := w.Write(body)
	return err
}

func validateResponsesPayload(body []byte, requireToolCall bool) error {
	return responsefmt.ValidatePayload(body, requireToolCall)
}

type requestTooLargeError struct {
	limit int64
}

func (e requestTooLargeError) Error() string {
	return fmt.Sprintf("request body exceeds limit %d bytes", e.limit)
}

func normalizeProxyConfig(cfg *config.ProxyConfig) *config.ProxyConfig {
	if cfg == nil {
		cfg = &config.ProxyConfig{}
	}
	clone := *cfg
	if clone.MaxRequestBodyBytes <= 0 {
		clone.MaxRequestBodyBytes = defaultMaxRequestBodyBytes
	}
	if clone.MaxResponsesBodyBytes <= 0 {
		clone.MaxResponsesBodyBytes = defaultMaxResponsesBodyBytes
	}
	if clone.MaxConcurrentRequests <= 0 {
		clone.MaxConcurrentRequests = 16
	}
	if clone.MaxRequestsPerMinute <= 0 {
		clone.MaxRequestsPerMinute = 120
	}
	return &clone
}

func readRequestBody(r *http.Request, limit int64) ([]byte, error) {
	if limit > 0 && r.ContentLength > limit {
		return nil, requestTooLargeError{limit: limit}
	}
	if limit <= 0 {
		return io.ReadAll(r.Body)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, requestTooLargeError{limit: limit}
	}
	return body, nil
}

func writeRequestTooLarge(w http.ResponseWriter, limit int64, scope, configKey string) {
	writeError(
		w,
		http.StatusRequestEntityTooLarge,
		"request_too_large",
		fmt.Sprintf(
			"%s exceeds relay budget (%s via proxy.%s). Start a fresh session, compact the conversation, or raise the limit.",
			scope,
			formatBytes(limit),
			configKey,
		),
	)
}

func formatBytes(n int64) string {
	const (
		kib = int64(1024)
		mib = 1024 * kib
	)
	switch {
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func writeError(w http.ResponseWriter, code int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
		},
	})
}
