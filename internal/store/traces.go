package store

import (
	"database/sql"
	"encoding/json"
	"time"

	"relay-monitor/internal/provider"
)

// TraceRow is the flat representation of a proxy trace for SQLite persistence.
type TraceRow struct {
	TraceID       string
	ReceivedAt    time.Time
	Model         string
	Endpoint      string
	Stream        bool
	HasTools      bool
	Attempts      int
	FinalProvider string
	FinalStatus   string
	LatencyMs     int64
	DetailJSON    []byte // full Trace serialized as JSON
}

// TraceSummaryRow is the list-view projection of a stored trace.
type TraceSummaryRow struct {
	TraceID       string    `json:"id"`
	ReceivedAt    time.Time `json:"received_at"`
	Model         string    `json:"model"`
	Endpoint      string    `json:"endpoint"`
	Stream        bool      `json:"stream"`
	Attempts      int       `json:"attempts"`
	FinalProvider string    `json:"final_provider"`
	FinalStatus   string    `json:"final_status"`
	LatencyMs     int64     `json:"latency_ms"`
}

// TraceQuery controls trace list filtering.
type TraceQuery struct {
	Model  string
	Status string // "ok"|"failed"|""
	Limit  int
	Offset int
}

// InsertTraces batch-inserts trace rows.
func (s *Store) InsertTraces(rows []TraceRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO proxy_traces
		(trace_id, received_at, model, endpoint, stream, has_tools, attempts, final_provider, final_status, latency_ms, detail_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, r := range rows {
		_, err := stmt.Exec(
			r.TraceID, r.ReceivedAt.UTC(), r.Model, r.Endpoint,
			r.Stream, r.HasTools, r.Attempts, r.FinalProvider,
			r.FinalStatus, r.LatencyMs, string(r.DetailJSON),
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TrimTraces keeps only the most recent `keep` traces (ring buffer semantics).
func (s *Store) TrimTraces(keep int) error {
	_, err := s.db.Exec(`DELETE FROM proxy_traces WHERE id <= (SELECT MAX(id) - ? FROM proxy_traces)`, keep)
	return err
}

// QueryTraces returns trace summaries matching the filter.
func (s *Store) QueryTraces(q TraceQuery) ([]TraceSummaryRow, int, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}

	// Build WHERE clause
	where := "1=1"
	var args []any
	if q.Model != "" {
		where += " AND model = ?"
		args = append(args, q.Model)
	}
	if q.Status != "" {
		where += " AND final_status = ?"
		args = append(args, q.Status)
	}

	// Count
	var total int
	countArgs := make([]any, len(args))
	copy(countArgs, args)
	err := s.db.QueryRow("SELECT COUNT(*) FROM proxy_traces WHERE "+where, countArgs...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// Fetch
	query := "SELECT trace_id, received_at, model, endpoint, stream, attempts, final_provider, final_status, latency_ms FROM proxy_traces WHERE " +
		where + " ORDER BY id DESC LIMIT ? OFFSET ?"
	args = append(args, q.Limit, q.Offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []TraceSummaryRow
	for rows.Next() {
		var r TraceSummaryRow
		if err := rows.Scan(&r.TraceID, &r.ReceivedAt, &r.Model, &r.Endpoint, &r.Stream, &r.Attempts, &r.FinalProvider, &r.FinalStatus, &r.LatencyMs); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// GetTraceDetail returns the full detail JSON for a specific trace.
func (s *Store) GetTraceDetail(traceID string) (json.RawMessage, error) {
	var detail sql.NullString
	err := s.db.QueryRow("SELECT detail_json FROM proxy_traces WHERE trace_id = ?", traceID).Scan(&detail)
	if err != nil {
		return nil, err
	}
	if !detail.Valid {
		return nil, nil
	}
	return json.RawMessage(detail.String), nil
}

// ModelDemand counts downstream requests, including unsuccessful requests for
// models that a newly onboarded provider could serve. No prompt data is read.
func (s *Store) ModelDemand() (map[string]provider.ModelDemand, error) {
	rows, err := s.db.Query(`SELECT model, COUNT(*), SUM(endpoint='responses'),SUM(endpoint='responses' AND stream),
		SUM(endpoint='responses' AND stream AND has_tools),
		SUM(CASE WHEN endpoint='responses' AND stream AND has_tools AND json_valid(detail_json)
		    THEN COALESCE(json_extract(detail_json,'$.tool_required'),0)=1 ELSE 0 END)
		FROM proxy_traces WHERE received_at >= datetime('now','-7 days') AND length(model) BETWEEN 1 AND 512
		GROUP BY model ORDER BY COUNT(*) DESC,model LIMIT 256`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]provider.ModelDemand)
	for rows.Next() {
		var model string
		var d provider.ModelDemand
		if err := rows.Scan(&model, &d.Requests, &d.Responses, &d.Streaming, &d.StreamTools, &d.RequiredStreamTools); err != nil {
			return nil, err
		}
		result[model] = d
	}
	return result, rows.Err()
}

// TypicalResponsesWorkload selects an actually observed pair of counts. An old
// trace without shape metadata contributes no evidence for either count.
func (s *Store) TypicalResponsesWorkload(model string, required bool) (provider.ResponsesWorkload, int, error) {
	var shape provider.ResponsesWorkload
	var matches int
	err := s.db.QueryRow(`
		WITH recent AS (
			SELECT CASE WHEN json_valid(detail_json) THEN detail_json END AS detail
			FROM proxy_traces
			WHERE model=? AND endpoint='responses' AND stream AND has_tools
			  AND received_at>=datetime('now','-7 days')
		), shapes AS (
			SELECT json_extract(detail,'$.responses_workload.user_turns') AS turns,
			       json_extract(detail,'$.responses_workload.function_tools') AS tools
			FROM recent WHERE json_extract(detail,'$.tool_required')=?
		)
		SELECT turns, tools, COUNT(*) AS matches FROM shapes
		WHERE typeof(turns)='integer' AND turns BETWEEN 1 AND ?
		  AND typeof(tools)='integer' AND tools BETWEEN 1 AND ?
		GROUP BY turns, tools ORDER BY matches DESC, turns, tools LIMIT 1`,
		model, required, provider.MaxProbeUserTurns, provider.MaxProbeFunctions,
	).Scan(&shape.UserTurns, &shape.FunctionTools, &matches)
	if err == sql.ErrNoRows {
		return provider.ResponsesWorkload{UserTurns: 2, FunctionTools: 2}, 0, nil
	}
	return shape, matches, err
}
