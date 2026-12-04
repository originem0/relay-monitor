package server

// Proxy observability: the /proxy page and the stats, trace and routing-explain
// endpoints. Read-only views over the live routing table — no routing happens
// here, that is internal/proxy.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"relay-monitor/internal/proxy"
	"relay-monitor/internal/store"
)

func (s *Server) proxyEndpoint() string {
	if s.cfg.ExternalURL != "" {
		return strings.TrimRight(s.cfg.ExternalURL, "/") + "/v1"
	}
	host, port, err := net.SplitHostPort(s.cfg.Listen)
	if err == nil && (host == "" || net.ParseIP(host).IsUnspecified()) {
		return "http://" + net.JoinHostPort("127.0.0.1", port) + "/v1"
	}
	return "http://" + s.cfg.Listen + "/v1"
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	data := s.basePageData("Proxy")

	type ProxyPageData struct {
		pageData
		ProxyEnabled  bool
		ProxyEndpoint string
		ProxyWarming  bool
		ProxyModels   []proxyModelStat
		ProxyCoverage []proxyProviderStat
		ProxyTraffic  []proxyProviderStat
		ModelCatalog  []proxy.ModelInfo
		TotalRequests int64
		TotalErrors   int64
		AvgLatencyMs  int64
		ModelCount    int
	}

	pd := ProxyPageData{pageData: data}

	if s.proxy != nil {
		cfg := s.proxy.Config()
		pd.ProxyEnabled = cfg.Enabled
		pd.ProxyEndpoint = s.proxyEndpoint()
		pd.ProxyWarming = s.proxy.Warming()

		// Aggregate stats
		snap := s.proxy.Stats().Snapshot()
		modelStats := make(map[string]*proxyModelStat)
		providerStats := make(map[int64]*proxyProviderStat)
		var totalReqs, totalErrs, totalLatency int64

		// Get provider names
		dbProviders, _ := s.store.GetProviders()
		nameByID := make(map[int64]string)
		for _, p := range dbProviders {
			nameByID[p.ID] = p.Name
		}

		modelProviderCount := s.proxy.Table().ModelProviderCount()
		provModelCount := s.proxy.Table().ProviderModelCount()

		// Provider 路由表应该展示所有已入 routing table 的 provider，
		// 而不只是最近 10 分钟真正接到流量的那几个。
		for providerID, routedModels := range provModelCount {
			pname := nameByID[providerID]
			if pname == "" {
				pname = fmt.Sprintf("id:%d", providerID)
			}
			providerStats[providerID] = &proxyProviderStat{
				ProviderName:  pname,
				ProviderID:    providerID,
				RoutingModels: routedModels,
			}
		}

		for _, ss := range snap {
			totalReqs += ss.Requests
			totalErrs += ss.Errors
			totalLatency += ss.AvgLatencyMs * ss.Requests

			ms, ok := modelStats[ss.Model]
			if !ok {
				ms = &proxyModelStat{Model: ss.Model, Providers: modelProviderCount[ss.Model]}
				modelStats[ss.Model] = ms
			}
			ms.Requests += ss.Requests
			ms.Errors += ss.Errors

			pname := nameByID[ss.ProviderID]
			if pname == "" {
				pname = fmt.Sprintf("id:%d", ss.ProviderID)
			}
			ps, ok := providerStats[ss.ProviderID]
			if !ok {
				ps = &proxyProviderStat{ProviderName: pname, ProviderID: ss.ProviderID}
				providerStats[ss.ProviderID] = ps
			}
			ps.Requests += ss.Requests
			ps.Errors += ss.Errors
		}

		pd.TotalRequests = totalReqs
		pd.TotalErrors = totalErrs
		if totalReqs > 0 {
			pd.AvgLatencyMs = totalLatency / totalReqs
		}

		for _, ms := range modelStats {
			if ms.Requests > 0 {
				ms.ErrorRate = float64(ms.Errors) / float64(ms.Requests) * 100
			}
			pd.ProxyModels = append(pd.ProxyModels, *ms)
		}
		sort.Slice(pd.ProxyModels, func(i, j int) bool {
			return pd.ProxyModels[i].Requests > pd.ProxyModels[j].Requests
		})

		for _, ps := range providerStats {
			if ps.Requests > 0 {
				ps.ErrorRate = float64(ps.Errors) / float64(ps.Requests) * 100
				pd.ProxyTraffic = append(pd.ProxyTraffic, *ps)
			}
			pd.ProxyCoverage = append(pd.ProxyCoverage, *ps)
		}
		sort.Slice(pd.ProxyCoverage, func(i, j int) bool {
			if pd.ProxyCoverage[i].RoutingModels != pd.ProxyCoverage[j].RoutingModels {
				return pd.ProxyCoverage[i].RoutingModels > pd.ProxyCoverage[j].RoutingModels
			}
			if pd.ProxyCoverage[i].ProviderName != pd.ProxyCoverage[j].ProviderName {
				return pd.ProxyCoverage[i].ProviderName < pd.ProxyCoverage[j].ProviderName
			}
			return pd.ProxyCoverage[i].Requests > pd.ProxyCoverage[j].Requests
		})
		sort.Slice(pd.ProxyTraffic, func(i, j int) bool {
			if pd.ProxyTraffic[i].Requests != pd.ProxyTraffic[j].Requests {
				return pd.ProxyTraffic[i].Requests > pd.ProxyTraffic[j].Requests
			}
			if pd.ProxyTraffic[i].RoutingModels != pd.ProxyTraffic[j].RoutingModels {
				return pd.ProxyTraffic[i].RoutingModels > pd.ProxyTraffic[j].RoutingModels
			}
			return pd.ProxyTraffic[i].ProviderName < pd.ProxyTraffic[j].ProviderName
		})

		// Model catalog (always available, independent of request stats)
		pd.ModelCatalog = s.proxy.Table().ModelCatalog()
		pd.ModelCount = len(pd.ModelCatalog)
	}

	s.tmpls["proxy.html"].ExecuteTemplate(w, "layout.html", pd)
}

type proxyModelStat struct {
	Model     string
	Requests  int64
	Errors    int64
	ErrorRate float64
	Providers int
}

type proxyProviderStat struct {
	ProviderName  string
	ProviderID    int64
	Requests      int64
	Errors        int64
	ErrorRate     float64
	RoutingModels int
}

func parseOptionalBool(raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	return strconv.ParseBool(raw)
}

func (s *Server) handleProxyStats(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		return
	}

	// ?debug=model_name returns detailed routing scores
	if debugModel := r.URL.Query().Get("debug"); debugModel != "" {
		scores := s.proxy.Table().DebugScores(debugModel)
		type entry struct {
			Provider               string  `json:"provider"`
			Score                  float64 `json:"score"`
			LatencyMs              int64   `json:"latency_ms"`
			Format                 string  `json:"format"`
			MatchRank              int     `json:"match_rank,omitempty"`
			BreakerState           string  `json:"breaker_state,omitempty"`
			Requests               int64   `json:"requests,omitempty"`
			Errors                 int64   `json:"errors,omitempty"`
			ErrorRate              float64 `json:"error_rate,omitempty"`
			ChatStreaming          *bool   `json:"chat_streaming,omitempty"`
			ChatToolUse            *bool   `json:"chat_tool_use,omitempty"`
			ResponsesBasic         *bool   `json:"responses_basic,omitempty"`
			ResponsesStreaming     *bool   `json:"responses_streaming,omitempty"`
			ResponsesToolUse       *bool   `json:"responses_tool_use,omitempty"`
			ResponsesOptionalTools *bool   `json:"responses_optional_tools,omitempty"`
			ResponsesRequiredTools *bool   `json:"responses_required_tools,omitempty"`
		}
		staticOut := make([]entry, len(scores))
		for i, sp := range scores {
			staticOut[i] = entry{
				Provider:           sp.ProviderName,
				Score:              sp.Score,
				LatencyMs:          sp.LatencyMs,
				Format:             sp.APIFormat,
				ChatStreaming:      sp.ChatStreaming,
				ChatToolUse:        sp.ChatToolUse,
				ResponsesBasic:     sp.ResponsesBasic,
				ResponsesStreaming: sp.ResponsesStreaming,
				ResponsesToolUse:   sp.ResponsesToolUse, ResponsesOptionalTools: sp.ResponsesOptionalTools, ResponsesRequiredTools: sp.ResponsesStreamTools,
			}
		}

		requestFormat := strings.TrimSpace(r.URL.Query().Get("format"))
		if requestFormat == "" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"model":         debugModel,
				"mode":          "static_only",
				"note":          "static_scores ignore request shape; pass format=chat|responses and optional stream/tools/tool_call to inspect actual routing",
				"static_scores": staticOut,
			})
			return
		}
		if requestFormat != "chat" && requestFormat != "responses" {
			http.Error(w, `{"error":"invalid format"}`, http.StatusBadRequest)
			return
		}
		streaming, err := parseOptionalBool(r.URL.Query().Get("stream"))
		if err != nil {
			http.Error(w, `{"error":"invalid stream flag"}`, http.StatusBadRequest)
			return
		}
		tools, err := parseOptionalBool(r.URL.Query().Get("tools"))
		if err != nil {
			http.Error(w, `{"error":"invalid tools flag"}`, http.StatusBadRequest)
			return
		}
		toolCall, err := parseOptionalBool(r.URL.Query().Get("tool_call"))
		if err != nil {
			http.Error(w, `{"error":"invalid tool_call flag"}`, http.StatusBadRequest)
			return
		}

		req := proxy.RequestRequirements{
			NeedsStreaming: streaming,
			NeedsTools:     tools,
			NeedsToolCall:  tools && toolCall,
		}
		requestCandidates := s.proxy.Table().DebugSelection(debugModel, requestFormat, req, s.proxy.Stats(), s.proxy.Breakers())
		requestOut := make([]entry, len(requestCandidates))
		for i, candidate := range requestCandidates {
			requestOut[i] = entry{
				Provider:           candidate.ProviderName,
				Score:              candidate.Score,
				LatencyMs:          candidate.LatencyMs,
				Format:             candidate.APIFormat,
				MatchRank:          candidate.MatchRank,
				BreakerState:       candidate.BreakerState.String(),
				Requests:           candidate.Requests,
				Errors:             candidate.Errors,
				ErrorRate:          candidate.ErrorRate,
				ChatStreaming:      candidate.ChatStreaming,
				ChatToolUse:        candidate.ChatToolUse,
				ResponsesBasic:     candidate.ResponsesBasic,
				ResponsesStreaming: candidate.ResponsesStreaming,
				ResponsesToolUse:   candidate.ResponsesToolUse, ResponsesOptionalTools: candidate.ResponsesOptionalTools, ResponsesRequiredTools: candidate.ResponsesStreamTools,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"model":              debugModel,
			"mode":               "request_aware",
			"request_format":     requestFormat,
			"requirements":       req,
			"request_candidates": requestOut,
			"static_scores":      staticOut,
		})
		return
	}

	snap := s.proxy.Stats().Snapshot()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"enabled": s.proxy.Config().Enabled,
		"ready":   s.proxy.Table().Ready(),
		"models":  s.proxy.Table().Models(),
		"stats":   snap,
	})
}

// handleProxyTraces returns a list of recent proxy request traces.
func (s *Server) handleProxyTraces(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		writeJSON(w, 404, map[string]string{"error": "proxy not enabled"})
		return
	}

	tc := s.proxy.Traces()
	st := tc.Store()

	// If we have a store, query from SQLite for richer filtering
	if st != nil {
		limit := 50
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
				limit = n
			}
		}
		offset := 0
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		q := store.TraceQuery{
			Model:  r.URL.Query().Get("model"),
			Status: r.URL.Query().Get("status"),
			Limit:  limit,
			Offset: offset,
		}
		rows, total, err := st.QueryTraces(q)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"traces": rows, "total": total})
		return
	}

	// Fallback: in-memory recent traces
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	recent := tc.Recent(limit)
	writeJSON(w, 200, map[string]any{"traces": recent, "total": len(recent)})
}

// handleProxyTraceDetail returns the full detail of a single trace.
func (s *Server) handleProxyTraceDetail(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		writeJSON(w, 404, map[string]string{"error": "proxy not enabled"})
		return
	}

	traceID := r.PathValue("id")
	if traceID == "" {
		writeJSON(w, 400, map[string]string{"error": "trace ID required"})
		return
	}

	// Try in-memory first (fast path for recent traces)
	tc := s.proxy.Traces()
	if trace, ok := tc.Get(traceID); ok {
		writeJSON(w, 200, trace)
		return
	}

	// Fall back to SQLite
	st := tc.Store()
	if st != nil {
		detail, err := st.GetTraceDetail(traceID)
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "trace not found"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write(detail)
		return
	}

	writeJSON(w, 404, map[string]string{"error": "trace not found"})
}

// handleProxyTraceStats returns aggregated trace statistics.
func (s *Server) handleProxyTraceStats(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		writeJSON(w, 404, map[string]string{"error": "proxy not enabled"})
		return
	}
	writeJSON(w, 200, s.proxy.Traces().Stats())
}

// handleRoutingExplain returns a detailed explanation of the routing decision.
func (s *Server) handleRoutingExplain(w http.ResponseWriter, r *http.Request) {
	if s.proxy == nil {
		writeJSON(w, 404, map[string]string{"error": "proxy not enabled"})
		return
	}

	var req struct {
		Model    string `json:"model"`
		Endpoint string `json:"endpoint"`
		Stream   bool   `json:"stream"`
		Tools    bool   `json:"tools"`
		Required bool   `json:"tool_required"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.Model == "" {
		writeJSON(w, 400, map[string]string{"error": "model is required"})
		return
	}
	if req.Endpoint == "" {
		req.Endpoint = "chat"
	}

	if req.Endpoint != "responses" && req.Endpoint != "chat" {
		writeJSON(w, 400, map[string]string{"error": "invalid endpoint"})
		return
	}
	reqs := proxy.RequestRequirements{
		NeedsStreaming: req.Stream,
		NeedsTools:     req.Tools,
		NeedsToolCall:  req.Tools && req.Required,
	}

	explanation := s.proxy.Table().Explain(req.Model, req.Endpoint, reqs, s.proxy.Stats(), s.proxy.Breakers())
	writeJSON(w, 200, explanation)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
