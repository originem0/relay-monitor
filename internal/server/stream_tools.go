package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/store"
)

// Probe only current, enabled candidates for the selected model. This gives the
// operator an end-to-end check without running discovery or an entire catalog.
func (s *Server) handleStreamToolsCheck(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", 400)
		return
	}
	model := strings.TrimSpace(r.PostForm.Get("model"))
	if model == "" || len(model) > 512 {
		http.Error(w, "invalid model", 400)
		return
	}
	choice := r.PostForm.Get("tool_choice")
	if choice == "" {
		choice = "required"
	}
	if choice != "auto" && choice != "required" {
		http.Error(w, "tool_choice must be auto or required", 400)
		return
	}
	required := choice == "required"
	scenario := r.PostForm.Get("scenario")
	if scenario != "" && scenario != "single" && scenario != "roundtrip" {
		http.Error(w, "scenario must be single or roundtrip", http.StatusBadRequest)
		return
	}
	roundTrip := scenario == "roundtrip"
	rows, err := s.store.GetResultsByModel(model)
	if err != nil {
		http.Error(w, "读取站点失败", 500)
		return
	}
	configured := s.providerMap()
	type target struct {
		p  provider.Provider
		id int64
	}
	var targets []target
	for _, row := range rows {
		p, ok := configured[row.ProviderName]
		if ok && !p.Disabled && !p.RoutePaused && row.Status == "ok" && row.Correct && time.Since(row.CheckedAt) <= 48*time.Hour && provider.ResolveClientMode(p.ClientMode, model) != provider.ClientModeClaudeCode {
			targets = append(targets, target{p, row.ProviderID})
		}
	}
	if len(targets) == 0 {
		http.Error(w, "没有可检查的当前候选", 404)
		return
	}
	mode := "responses_stream_tools_" + choice
	var shape provider.ResponsesWorkload
	var shapeSamples int
	if roundTrip {
		mode = "responses_tool_roundtrip_" + choice
		shape, shapeSamples, err = s.store.TypicalResponsesWorkload(model, required)
		if err != nil {
			http.Error(w, "读取场景样本失败", http.StatusInternalServerError)
			return
		}
	}
	id := s.startManualJob(w, mode, func(ctx context.Context, id string) {
		s.sseHub.Publish(SSEEvent{Type: "check_started", Data: model})
		processed, passed, turns := 0, 0, 0
		status := "completed"
		for _, t := range targets {
			if ctx.Err() != nil {
				break
			}
			pctx, release := s.beginProvider(ctx, t.p)
			if pctx.Err() != nil {
				release()
				status = "partial"
				continue
			}
			client := s.engine.ForStation().Client
			start := time.Now()
			var result *bool
			var reason, timing string
			if roundTrip {
				report := checker.ProbeToolRoundTrip(pctx, client, t.p, model, required, shape)
				result, reason = report.Passed, report.Reason
				turns += len(report.Turns)
				timing = formatProbeTimings(report.Turns)
			} else {
				result, reason = checker.ProbeResponsesStreamTools(pctx, client, t.p.BaseURL, t.p.APIKey, model, t.p.ClientProfile(), required)
			}
			release()
			r := store.CheckResultInput{Model: model, Vendor: provider.IdentifyVendor(model), LatencyMs: time.Since(start).Milliseconds(), Status: "error"}
			switch {
			case result == nil:
				r.Status = "unknown"
				r.ErrorMsg = reason
				status = "partial"
			case !*result:
				r.ErrorMsg = reason
			default:
				r.Status = "ok"
				r.Correct = true
			}
			err := s.withCurrentProvider(t.p, func() error {
				// Passing or failing a two-turn workflow is separate evidence from
				// support for an individual streaming request.
				if !roundTrip && result != nil {
					if err := s.store.UpsertStreamTools(t.id, model, required, *result); err != nil {
						return err
					}
				}
				return s.store.InsertCheckResult(id, t.id, model, r.Vendor, r.Status, r.Correct, timing, r.LatencyMs, r.ErrorMsg, false)
			})
			if err != nil {
				status = "partial"
				continue
			}
			processed++
			if r.Correct {
				passed++
			}
			s.sseHub.Publish(SSEEvent{Type: "check_progress", Data: fmt.Sprintf("%s / %s · %s %s", t.p.Name, model, r.Status, r.ErrorMsg)})
		}
		if ctx.Err() != nil {
			status = "cancelled"
		}
		summary := fmt.Sprintf("%s · tool_choice=%s · %d/%d 个候选通过", model, choice, passed, len(targets))
		if roundTrip {
			source := "默认样例"
			if shapeSamples > 0 {
				source = fmt.Sprintf("近七天 %d 条同档轨迹", shapeSamples)
			}
			summary += fmt.Sprintf(" · 工具往返共 %d 轮请求 · 首轮 %d 条用户消息、%d 个函数（%s）", turns, shape.UserTurns, shape.FunctionTools, source)
		}
		if err := s.store.EndCheckRun(id, status, processed, processed, passed, passed, summary); err != nil {
			summary = "保存检查结果失败"
		}
		if !roundTrip {
			s.rebuildProxyTable()
		}
		s.sseHub.Publish(SSEEvent{Type: "check_completed", Data: summary})
	})
	if id != "" {
		w.Header().Set("Location", "/checks/"+id)
		w.Header().Set("HX-Redirect", "/checks/"+id)
		writeJSON(w, 202, map[string]any{"run_id": id, "providers": len(targets)})
	}
}

func formatProbeTimings(turns []checker.ProbeTurnTiming) string {
	var details []string
	for i, turn := range turns {
		first := "未收到有效输出"
		if turn.FirstOutput > 0 {
			first = fmt.Sprintf("首个文本或工具数据 %d ms", turn.FirstOutput.Milliseconds())
		}
		details = append(details, fmt.Sprintf("第 %d 轮 %s，%d 个增量事件，耗时 %d ms", i+1, first, turn.Deltas, turn.Elapsed.Milliseconds()))
	}
	return strings.Join(details, " / ")
}
