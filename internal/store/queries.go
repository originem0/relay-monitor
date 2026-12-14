package store

import (
	"database/sql"
	"fmt"
	"relay-monitor/internal/provider"
	"strings"
	"time"
)

// ProviderRow represents a provider record from the DB.
type ProviderRow struct {
	ID               int64
	Name             string
	BaseURL          string
	APIFormat        string
	Platform         string
	Status           string
	Health           float64
	LastBalance      *float64 // nil = not supported
	BalanceCheckedAt sql.NullTime
	BalanceError     string
	LastError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CheckResultRow represents a check result from the DB.
type CheckResultRow struct {
	ProbeFormat     string
	ID              int64
	QuestionID      string
	QuestionVersion int
	RunID           string
	ProviderID      int64
	ProviderName    string // joined from providers
	Model           string
	Vendor          string
	Status          string
	Correct         bool
	Answer          string
	LatencyMs       int64
	ErrorMsg        string
	HasReasoning    bool
	CheckedAt       time.Time
}

// CheckResultInput is the write model for storing a provider test result.
type CheckResultInput struct {
	ProbeFormat     string
	QuestionID      string
	QuestionVersion int
	Model           string
	Vendor          string
	Status          string
	Correct         bool
	Answer          string
	LatencyMs       int64
	ErrorMsg        string
	HasReasoning    bool
}

func (s *Store) UpsertProvider(name, baseURL, apiFormat, platform string) (int64, error) {
	if apiFormat == "" {
		apiFormat = "chat"
	}
	if platform == "" {
		platform = "unknown"
	}

	_, err := s.db.Exec(`
		INSERT INTO providers (name, base_url, api_format, platform, updated_at)
		VALUES (?, ?, ?, ?, datetime('now'))
		ON CONFLICT(name) DO UPDATE SET
			base_url = excluded.base_url,
			api_format = excluded.api_format,
			platform = CASE WHEN excluded.platform != 'unknown' THEN excluded.platform ELSE providers.platform END,
			updated_at = datetime('now')
	`, name, baseURL, apiFormat, platform)
	if err != nil {
		return 0, fmt.Errorf("upsert provider: %w", err)
	}

	// Get the ID (either inserted or existing)
	var id int64
	err = s.db.QueryRow(`SELECT id FROM providers WHERE name = ?`, name).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// BindProvider keeps the DB projection tied to the active configuration. A
// credential or endpoint change invalidates current evidence while retaining history.
func (s *Store) BindProvider(oldName string, p provider.Provider) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	format := p.APIFormat
	if format == "" {
		format = "chat"
	}
	key := p.EvidenceKey()
	var id int64
	var previousURL, previousFormat, previousKey string
	err = tx.QueryRow("SELECT id,base_url,api_format,evidence_key FROM providers WHERE name=?", oldName).Scan(&id, &previousURL, &previousFormat, &previousKey)
	switch err {
	case sql.ErrNoRows:
		err = tx.QueryRow("INSERT INTO providers(name,base_url,api_format,platform,evidence_key) VALUES(?,?,?,COALESCE(NULLIF(?,''),'unknown'),?) RETURNING id", p.Name, p.BaseURL, format, p.Platform, key).Scan(&id)
		if err != nil {
			return 0, err
		}
	case nil:
		changed := strings.TrimRight(previousURL, "/") != strings.TrimRight(p.BaseURL, "/") || previousFormat != format || (previousKey != "" && previousKey != key)
		if changed {
			for _, stmt := range []string{"DELETE FROM current_results WHERE provider_id=?", "DELETE FROM latest_provider_checks WHERE provider_id=?", "DELETE FROM capabilities WHERE provider_id=?", "UPDATE providers SET status='unknown',health=0,last_error='',last_balance=NULL,balance_checked_at=NULL,balance_error='',platform='unknown' WHERE id=?"} {
				if _, err = tx.Exec(stmt, id); err != nil {
					return 0, err
				}
			}
		} else if previousKey == "" {
			if _, err = tx.Exec("UPDATE fingerprint_results SET evidence_key=? WHERE provider_id=? AND evidence_key=''", key, id); err != nil {
				return 0, err
			}
		}
		if s.legacyEvents && oldName != p.Name {
			if _, err = tx.Exec("UPDATE events SET provider=? WHERE provider=?", p.Name, oldName); err != nil {
				return 0, err
			}
		}
		if _, err = tx.Exec("UPDATE providers SET name=?,base_url=?,api_format=?,evidence_key=? WHERE id=?", p.Name, p.BaseURL, format, key, id); err != nil {
			return 0, err
		}
	default:
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Store) GetProviders() ([]ProviderRow, error) {
	rows, err := s.db.Query(`SELECT id, name, base_url, api_format, platform, status, health, last_balance, COALESCE(last_error,''),balance_checked_at,balance_error, created_at, updated_at FROM providers ORDER BY health DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ProviderRow
	for rows.Next() {
		var r ProviderRow
		var balance sql.NullFloat64
		err := rows.Scan(&r.ID, &r.Name, &r.BaseURL, &r.APIFormat, &r.Platform, &r.Status, &r.Health, &balance, &r.LastError, &r.BalanceCheckedAt, &r.BalanceError, &r.CreatedAt, &r.UpdatedAt)
		if err != nil {
			return nil, err
		}
		if balance.Valid {
			r.LastBalance = &balance.Float64
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) GetProviderByName(name string) (*ProviderRow, error) {
	var r ProviderRow
	var balance sql.NullFloat64
	err := s.db.QueryRow(`SELECT id, name, base_url, api_format, platform, status, health, last_balance, COALESCE(last_error,''),balance_checked_at,balance_error, created_at, updated_at FROM providers WHERE name = ?`, name).
		Scan(&r.ID, &r.Name, &r.BaseURL, &r.APIFormat, &r.Platform, &r.Status, &r.Health, &balance, &r.LastError, &r.BalanceCheckedAt, &r.BalanceError, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if balance.Valid {
		r.LastBalance = &balance.Float64
	}
	return &r, nil
}

func (s *Store) ProviderEvidenceKey(name string) (string, error) {
	var key string
	err := s.db.QueryRow("SELECT evidence_key FROM providers WHERE name=?", name).Scan(&key)
	return key, err
}

func (s *Store) InsertCheckRun(id, mode, triggerType string) error {
	_, err := s.db.Exec(`INSERT INTO check_runs (id, mode, status, trigger_type, started_at) VALUES (?, ?, 'running', ?, datetime('now'))`,
		id, mode, triggerType)
	return err
}

func (s *Store) FinishCheckRun(id string, providersCount, modelsCount, okCount, correctCount int, summary string) error {
	return s.EndCheckRun(id, "completed", providersCount, modelsCount, okCount, correctCount, summary)
}

func (s *Store) EndCheckRun(id, status string, providersCount, modelsCount, okCount, correctCount int, summary string) error {
	_, err := s.db.Exec(`UPDATE check_runs SET status=?,ended_at=datetime('now'), providers_count=?, models_count=?, ok_count=?, correct_count=?,summary=? WHERE id=?`, status, providersCount, modelsCount, okCount, correctCount, summary, id)
	return err
}

func (s *Store) AbortCheckRun(id, summary string) error {
	_, err := s.db.Exec(`UPDATE check_runs SET status = 'aborted', ended_at = datetime('now'), summary = ? WHERE id = ? AND status = 'running'`,
		summary, id)
	return err
}

func (s *Store) AbortRunningCheckRuns(summary string) error {
	_, err := s.db.Exec(`UPDATE check_runs SET status = 'aborted', ended_at = datetime('now'), summary = ? WHERE status = 'running'`,
		summary)
	return err
}

func (s *Store) InsertCheckResult(runID string, providerID int64, model, vendor, status string, correct bool, answer string, latencyMs int64, errorMsg string, hasReasoning bool) error {
	_, err := s.db.Exec(`INSERT INTO check_results (run_id, provider_id, model, vendor, status, correct, answer, latency_ms, error_msg, has_reasoning) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, providerID, model, vendor, status, correct, answer, latencyMs, errorMsg, hasReasoning)
	return err
}

// ApplyProviderCheck appends historical results and optionally replaces the provider's
// current snapshot and provider state atomically. checked_at is stamped with the
// current time; for a run-consistent timestamp across a provider's models use
// ApplyProviderCheckEx directly.
func (s *Store) ApplyProviderCheck(runID string, providerID int64, results []CheckResultInput, replaceCurrent bool, updateProviderState bool, providerStatus string, health float64, lastError string) error {
	return s.ApplyProviderCheckEx(runID, providerID, results, time.Now(), replaceCurrent, true, false, updateProviderState, providerStatus, health, lastError)
}

// maxStaleAge bounds how old a current_results row may be before it's treated as
// expired. A snapshot is "current" only if re-verified within this window; beyond
// it the row is purged by Cleanup. Mirrors proxy.maxRoutableAge.
const maxStaleAge = 48 * time.Hour

// sqliteTime formats a time the same way SQLite's datetime('now') does
// ("YYYY-MM-DD HH:MM:SS", UTC). Binding a Go time.Time directly would store a
// different (RFC3339-ish) layout and break string comparison/ordering against
// existing datetime('now') rows.
func sqliteTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

// ApplyProviderCheckEx appends history and updates the provider's current snapshot
// + state atomically.
//
//   - checkedAt: run-level timestamp stamped on every row written this call, so a
//     provider's models share one coherent checked_at (instead of per-row now()).
//   - replaceCurrent: replace current_results with this run's results verbatim.
//     There is no cross-run preservation — a model that fails this round is recorded
//     as failed (the snapshot strictly reflects the latest check).
//   - isComplete: results cover ALL of the provider's models, so models absent from
//     results may be removed. When false, absent models are kept.
//   - clearCurrent: wipe the provider's current_results entirely (used on a
//     persistent provider-level failure — e.g. empty model list — so a dead station
//     stops masquerading as usable). Takes precedence over replaceCurrent.
func (s *Store) ApplyProviderCheckEx(runID string, providerID int64, results []CheckResultInput, checkedAt time.Time, replaceCurrent bool, isComplete bool, clearCurrent bool, updateProviderState bool, providerStatus string, health float64, lastError string) error {
	return s.ApplyProviderCheckExWithPlan(runID, providerID, results, checkedAt, len(results), replaceCurrent, isComplete, clearCurrent, updateProviderState, providerStatus, health, lastError)
}

// ApplyProviderCheckExWithPlan stores how many models the run intended to test,
// separately from how many produced a result before the station stopped.
func (s *Store) ApplyProviderCheckExWithPlan(runID string, providerID int64, results []CheckResultInput, checkedAt time.Time, plannedCount int, replaceCurrent bool, isComplete bool, clearCurrent bool, updateProviderState bool, providerStatus string, health float64, lastError string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if plannedCount < len(results) {
		plannedCount = len(results)
	}
	defer tx.Rollback()

	ts := sqliteTime(checkedAt)

	correct := 0
	tested := 0
	for _, r := range results {
		if r.Status != "untested" {
			tested++
		}
		if r.Correct {
			correct++
		}
		if _, err := tx.Exec(
			`INSERT INTO check_results (run_id, provider_id, model, vendor, status, correct, answer, latency_ms, error_msg, has_reasoning, question_id, question_version, probe_format, checked_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, providerID, r.Model, r.Vendor, r.Status, r.Correct, r.Answer, r.LatencyMs, r.ErrorMsg, r.HasReasoning, r.QuestionID, r.QuestionVersion, r.ProbeFormat, ts,
		); err != nil {
			return fmt.Errorf("insert historical result %d/%s: %w", providerID, r.Model, err)
		}
	}

	switch {
	case clearCurrent:
		// Persistent provider-level failure: the station has no usable models right
		// now. Drop the whole snapshot so it disappears from model page / routing.
		if _, err := tx.Exec(`DELETE FROM current_results WHERE provider_id = ?`, providerID); err != nil {
			return fmt.Errorf("clear current results %d: %w", providerID, err)
		}

	case replaceCurrent:
		if isComplete {
			if _, err := tx.Exec("DELETE FROM current_results WHERE provider_id = ?", providerID); err != nil {
				return err
			}
		}
		for _, r := range results {
			if _, err := tx.Exec(`INSERT OR REPLACE INTO current_results
				(provider_id,run_id,model,vendor,status,correct,answer,latency_ms,error_msg,has_reasoning,question_id,question_version,probe_format,checked_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				providerID, runID, r.Model, r.Vendor, r.Status, r.Correct, r.Answer, r.LatencyMs, r.ErrorMsg, r.HasReasoning, r.QuestionID, r.QuestionVersion, r.ProbeFormat, ts); err != nil {
				return err
			}
		}
	}

	if updateProviderState {
		if _, err := tx.Exec(
			`UPDATE providers SET status = ?, health = ?, last_error = ?, updated_at = datetime('now') WHERE id = ?`,
			providerStatus, health, lastError, providerID,
		); err != nil {
			return fmt.Errorf("update provider %d status: %w", providerID, err)
		}
	}

	// A station can finish its check even when the catalog fails or the quick run
	// selects no models. Save that observation in the same transaction as its model rows.
	if _, err := tx.Exec(`INSERT INTO provider_check_history
		(run_id,provider_id,checked_at,status,catalog_error,models_count,planned_count,correct_count)
		SELECT id,?,?,?,?,?,?,? FROM check_runs WHERE id=? AND mode IN ('full','quick')
		ON CONFLICT(run_id,provider_id) DO UPDATE SET checked_at=excluded.checked_at,
			status=excluded.status,catalog_error=excluded.catalog_error,
			models_count=excluded.models_count,planned_count=excluded.planned_count,correct_count=excluded.correct_count`,
		providerID, ts, providerStatus, lastError, tested, plannedCount, correct, runID); err != nil {
		return fmt.Errorf("save station history %d: %w", providerID, err)
	}
	if _, err := tx.Exec(`INSERT INTO latest_provider_checks(provider_id,run_id,checked_at,status,catalog_error,models_count,planned_count,correct_count)
		SELECT provider_id,run_id,checked_at,status,catalog_error,models_count,planned_count,correct_count
		FROM provider_check_history WHERE provider_id=? AND run_id=?
		ON CONFLICT(provider_id) DO UPDATE SET run_id=excluded.run_id,checked_at=excluded.checked_at,status=excluded.status,
		catalog_error=excluded.catalog_error,models_count=excluded.models_count,planned_count=excluded.planned_count,correct_count=excluded.correct_count
		WHERE excluded.checked_at>=latest_provider_checks.checked_at`,
		providerID, runID); err != nil {
		return fmt.Errorf("save latest provider check %d: %w", providerID, err)
	}

	return tx.Commit()
}

// GetLatestResults returns the most recent check result for each provider+model combination.
func (s *Store) GetLatestResults() ([]CheckResultRow, error) {
	rows, err := s.db.Query(`
		SELECT 0 AS id, cr.question_id,cr.question_version,cr.probe_format,cr.run_id, cr.provider_id, p.name, cr.model, cr.vendor, cr.status, cr.correct,
		       COALESCE(cr.answer, ''), cr.latency_ms, COALESCE(cr.error_msg, ''), cr.has_reasoning, cr.checked_at
		FROM current_results cr
		JOIN providers p ON p.id = cr.provider_id
		ORDER BY p.name, cr.model
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCheckResults(rows)
}

// GetResultsByModel returns the current check result for one model across all
// providers. Narrower than GetLatestResults so per-model views (the on-demand
// provider-rows fragment) don't scan every provider's full snapshot.
func (s *Store) GetResultsByModel(model string) ([]CheckResultRow, error) {
	rows, err := s.db.Query(`
		SELECT 0 AS id, cr.question_id,cr.question_version,cr.probe_format,cr.run_id, cr.provider_id, p.name, cr.model, cr.vendor, cr.status, cr.correct,
		       COALESCE(cr.answer, ''), cr.latency_ms, COALESCE(cr.error_msg, ''), cr.has_reasoning, cr.checked_at
		FROM current_results cr
		JOIN providers p ON p.id = cr.provider_id
		WHERE cr.model = ?
		ORDER BY p.name
	`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCheckResults(rows)
}

// GetProviderResults returns the most recent results for a specific provider.
func (s *Store) GetProviderResults(providerID int64) ([]CheckResultRow, error) {
	rows, err := s.db.Query(`
		SELECT 0 AS id, cr.question_id,cr.question_version,cr.probe_format,cr.run_id, cr.provider_id, p.name, cr.model, cr.vendor, cr.status, cr.correct,
		       COALESCE(cr.answer, ''), cr.latency_ms, COALESCE(cr.error_msg, ''), cr.has_reasoning, cr.checked_at
		FROM current_results cr
		JOIN providers p ON p.id = cr.provider_id
		WHERE cr.provider_id = ?
		ORDER BY cr.model
	`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCheckResults(rows)
}

func (s *Store) CurrentResultsCount() (int, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM current_results`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func scanCheckResults(rows *sql.Rows) ([]CheckResultRow, error) {
	var result []CheckResultRow
	for rows.Next() {
		var r CheckResultRow
		err := rows.Scan(&r.ID, &r.QuestionID, &r.QuestionVersion, &r.ProbeFormat, &r.RunID, &r.ProviderID, &r.ProviderName, &r.Model, &r.Vendor,
			&r.Status, &r.Correct, &r.Answer, &r.LatencyMs, &r.ErrorMsg, &r.HasReasoning, &r.CheckedAt)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) UpdateProviderBalance(id int64, balance float64) error {
	_, err := s.db.Exec(`UPDATE providers SET last_balance = ?, updated_at = datetime('now') WHERE id = ?`, balance, id)
	return err
}

// ObserveBalance records freshness separately from the last successful value.
func (s *Store) ObserveBalance(id int64, remaining *float64, reason string) error {
	if remaining == nil {
		_, err := s.db.Exec("UPDATE providers SET balance_error=? WHERE id=?", reason, id)
		return err
	}
	return s.db.QueryRow(`UPDATE providers SET last_balance=?, balance_checked_at=datetime('now'), balance_error='' WHERE id=? RETURNING id`, *remaining, id).Scan(&id)
}

func (s *Store) LastScheduledCheck() (time.Time, error) {
	var t time.Time
	err := s.db.QueryRow(`SELECT ended_at FROM check_runs WHERE trigger_type IN ('scheduled','warmup') AND status IN ('completed','partial') ORDER BY ended_at DESC LIMIT 1`).Scan(&t)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	return t, err
}

// DeleteProvider removes a provider and all its associated data.
func (s *Store) DeleteProvider(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmts := []string{
		`DELETE FROM check_results WHERE provider_id = ?`,
		`DELETE FROM current_results WHERE provider_id = ?`,
		`DELETE FROM fingerprint_results WHERE provider_id = ?`,
		`DELETE FROM capabilities WHERE provider_id = ?`,
	}
	if s.legacyEvents {
		stmts = append(stmts, `DELETE FROM events WHERE provider = (SELECT name FROM providers WHERE id = ?)`)
	}
	stmts = append(stmts, `DELETE FROM providers WHERE id = ?`)
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt, id); err != nil {
			return fmt.Errorf("delete provider %d: %w", id, err)
		}
	}
	return tx.Commit()
}

// DeleteProvidersExcept removes database projections and history for providers
// absent from the authoritative configuration file.
func (s *Store) DeleteProvidersExcept(names []string) error {
	keep := make(map[string]struct{}, len(names))
	for _, name := range names {
		keep[name] = struct{}{}
	}
	rows, err := s.db.Query("SELECT id,name FROM providers")
	if err != nil {
		return err
	}
	var removed []int64
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		if _, ok := keep[name]; !ok {
			removed = append(removed, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range removed {
		if err := s.DeleteProvider(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) UpdateProviderPlatform(id int64, platform string) error {
	_, err := s.db.Exec(`UPDATE providers SET platform = ?, updated_at = datetime('now') WHERE id = ?`, platform, id)
	return err
}

func (s *Store) UpsertCapability(providerID int64, model, apiFormat string, basic, streaming, toolUse *bool) error {
	if apiFormat == "responses" {
		_, err := s.db.Exec(`
			INSERT INTO capabilities (
				provider_id, model, responses_basic, responses_streaming, responses_tool_use, responses_tested_at, tested_at
			)
			VALUES (?, ?, ?, ?, ?, datetime('now'), datetime('now'))
			ON CONFLICT(provider_id, model) DO UPDATE SET
				responses_basic = COALESCE(excluded.responses_basic, capabilities.responses_basic),
				responses_streaming = CASE WHEN excluded.responses_basic=0 THEN excluded.responses_streaming ELSE COALESCE(excluded.responses_streaming,capabilities.responses_streaming) END,
				responses_tool_use = CASE WHEN excluded.responses_basic=0 THEN excluded.responses_tool_use ELSE COALESCE(excluded.responses_tool_use,capabilities.responses_tool_use) END,
				responses_tested_at = CASE WHEN excluded.responses_basic=0 OR (excluded.responses_basic IS NOT NULL AND excluded.responses_streaming IS NOT NULL AND excluded.responses_tool_use IS NOT NULL)
				THEN datetime('now') ELSE COALESCE(capabilities.responses_tested_at, datetime('now')) END,
				tested_at = datetime('now')
		`, providerID, model, basic, streaming, toolUse)
		return err
	}

	_, err := s.db.Exec(`
		INSERT INTO capabilities (provider_id, model, streaming, tool_use, chat_tested_at, tested_at)
		VALUES (?, ?, ?, ?, datetime('now'), datetime('now'))
		ON CONFLICT(provider_id, model) DO UPDATE SET
			streaming = COALESCE(excluded.streaming, capabilities.streaming),
			tool_use = COALESCE(excluded.tool_use, capabilities.tool_use),
			chat_tested_at = CASE WHEN excluded.streaming IS NOT NULL AND excluded.tool_use IS NOT NULL THEN datetime('now') ELSE COALESCE(capabilities.chat_tested_at,datetime('now')) END,
			tested_at = datetime('now')
	`, providerID, model, streaming, toolUse)
	return err
}

func (s *Store) UpsertStreamTools(providerID int64, model string, required, supported bool) error {
	column := "responses_optional_tools"
	if required {
		column = "responses_stream_tools"
	}
	tested := column + "_at"
	_, err := s.db.Exec("INSERT INTO capabilities(provider_id,model,"+column+","+tested+",tested_at) VALUES(?,?,?,datetime('now'),datetime('now')) ON CONFLICT(provider_id,model) DO UPDATE SET "+column+"=excluded."+column+","+tested+"=excluded."+tested, providerID, model, supported)
	return err
}

func (s *Store) NeedsFullCheck() (bool, error) {
	var due bool
	err := s.db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM check_runs
	WHERE mode='full' AND trigger_type IN ('scheduled','warmup') AND status IN ('completed','partial') AND providers_count>0 AND ended_at>=datetime('now','-24 hours'))`).Scan(&due)
	return due, err
}

// CapabilityRow holds capability data for a model on a provider.
type CapabilityRow struct {
	ResponsesOptionalTools   *bool
	ResponsesOptionalToolsAt sql.NullTime
	ProviderID               int64
	Model                    string
	Streaming                *bool
	ToolUse                  *bool
	ChatTestedAt             sql.NullTime
	ResponsesBasic           *bool
	ResponsesStreaming       *bool
	ResponsesToolUse         *bool
	ResponsesTestedAt        sql.NullTime
	ResponsesStreamTools     *bool
	ResponsesStreamToolsAt   sql.NullTime
}

func (s *Store) GetCapabilities(providerID int64) ([]CapabilityRow, error) {
	rows, err := s.db.Query(`
		SELECT provider_id, model, streaming, tool_use, chat_tested_at, responses_basic, responses_streaming, responses_tool_use, responses_tested_at,responses_stream_tools,responses_stream_tools_at,responses_optional_tools,responses_optional_tools_at
		FROM capabilities
		WHERE provider_id = ?
	`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []CapabilityRow
	for rows.Next() {
		var r CapabilityRow
		if err := rows.Scan(
			&r.ProviderID,
			&r.Model,
			&r.Streaming,
			&r.ToolUse,
			&r.ChatTestedAt,
			&r.ResponsesBasic,
			&r.ResponsesStreaming,
			&r.ResponsesToolUse,
			&r.ResponsesTestedAt, &r.ResponsesStreamTools, &r.ResponsesStreamToolsAt, &r.ResponsesOptionalTools, &r.ResponsesOptionalToolsAt,
		); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) GetAllCapabilities() (map[int64]map[string]CapabilityRow, error) {
	rows, err := s.db.Query(`
		SELECT provider_id, model, streaming, tool_use, chat_tested_at, responses_basic, responses_streaming, responses_tool_use, responses_tested_at,responses_stream_tools,responses_stream_tools_at,responses_optional_tools,responses_optional_tools_at
		FROM capabilities
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[int64]map[string]CapabilityRow)
	for rows.Next() {
		var r CapabilityRow
		if err := rows.Scan(
			&r.ProviderID,
			&r.Model,
			&r.Streaming,
			&r.ToolUse,
			&r.ChatTestedAt,
			&r.ResponsesBasic,
			&r.ResponsesStreaming,
			&r.ResponsesToolUse,
			&r.ResponsesTestedAt, &r.ResponsesStreamTools, &r.ResponsesStreamToolsAt, &r.ResponsesOptionalTools, &r.ResponsesOptionalToolsAt,
		); err != nil {
			return nil, err
		}
		if result[r.ProviderID] == nil {
			result[r.ProviderID] = make(map[string]CapabilityRow)
		}
		result[r.ProviderID][r.Model] = r
	}
	return result, rows.Err()
}

// FingerprintRow represents a fingerprint result joined with provider info.
type FingerprintRow struct {
	AnswersJSON    string
	ID             int64
	ProviderID     int64
	ProviderName   string
	Model          string
	Vendor         string
	TotalScore     int
	L1, L2, L3, L4 int
	ExpectedTier   string
	ExpectedMin    int
	Verdict        string
	SelfIDVerdict  string
	SelfIDDetail   string
	CheckedAt      time.Time
}

func (s *Store) InsertFingerprintResult(providerID int64, model, vendor string, totalScore, l1, l2, l3, l4 int, expectedTier string, expectedMin int, verdict, selfIDVerdict, selfIDDetail, answersJSON string) error {
	_, err := s.db.Exec(`
		INSERT INTO fingerprint_results (provider_id, model, vendor, total_score, l1, l2, l3, l4, expected_tier, expected_min, verdict, self_id_verdict, self_id_detail, answers_json, evidence_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT evidence_key FROM providers WHERE id=?))`,
		providerID, model, vendor, totalScore, l1, l2, l3, l4, expectedTier, expectedMin, verdict, selfIDVerdict, selfIDDetail, answersJSON, providerID)
	return err
}

// GetLatestFingerprints returns the most recent fingerprint result per provider+model.
func (s *Store) GetLatestFingerprints() ([]FingerprintRow, error) {
	return s.latestFingerprints(false, false)
}

func (s *Store) RoutingFingerprints() ([]FingerprintRow, error) {
	return s.latestFingerprints(true, false)
}
func (s *Store) FingerprintReport() ([]FingerprintRow, error) {
	return s.latestFingerprints(false, true)
}

func (s *Store) latestFingerprints(usableOnly, withAnswers bool) ([]FingerprintRow, error) {
	rows, err := s.db.Query(`
		SELECT fr.id, fr.provider_id, p.name, fr.model, fr.vendor,
		       fr.total_score, COALESCE(fr.l1,0), COALESCE(fr.l2,0), COALESCE(fr.l3,0), COALESCE(fr.l4,0),
		       COALESCE(fr.expected_tier,'?'), COALESCE(fr.expected_min,0), fr.verdict,
		       COALESCE(fr.self_id_verdict,''), COALESCE(fr.self_id_detail,''), fr.checked_at,CASE WHEN ? THEN COALESCE(fr.answers_json,'') ELSE '' END
		FROM fingerprint_results fr
		JOIN providers p ON p.id = fr.provider_id
		WHERE fr.evidence_key=p.evidence_key AND fr.id IN (
			SELECT MAX(f.id) FROM fingerprint_results f JOIN providers p2 ON p2.id=f.provider_id
			WHERE f.evidence_key=p2.evidence_key
			  AND (NOT ? OR (f.verdict NOT LIKE 'NETWORK%' AND f.checked_at>=datetime('now','-48 hours')))
			GROUP BY f.provider_id, f.model
		)
		ORDER BY p.name, fr.model
	`, withAnswers, usableOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []FingerprintRow
	for rows.Next() {
		var r FingerprintRow
		err := rows.Scan(&r.ID, &r.ProviderID, &r.ProviderName, &r.Model, &r.Vendor,
			&r.TotalScore, &r.L1, &r.L2, &r.L3, &r.L4,
			&r.ExpectedTier, &r.ExpectedMin, &r.Verdict,
			&r.SelfIDVerdict, &r.SelfIDDetail, &r.CheckedAt, &r.AnswersJSON)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

type CheckRun struct {
	ID, Mode, Status, Trigger, Summary string
	StartedAt                          time.Time
	EndedAt                            sql.NullTime
	Providers, Models, OK, Correct     int
}

// FindProviderFailureRun links a saved catalog failure to a matching single-station run.
func (s *Store) FindProviderFailureRun(name, message string, stateUpdatedAt time.Time) (string, time.Time, error) {
	var id string
	var endedAt time.Time
	err := s.db.QueryRow(`SELECT id, ended_at FROM check_runs
		WHERE mode='full' AND providers_count=1 AND summary=? AND ended_at>=?
		ORDER BY ended_at DESC, rowid DESC LIMIT 1`, name+": "+message, sqliteTime(stateUpdatedAt)).Scan(&id, &endedAt)
	return id, endedAt, err
}

func (s *Store) CheckRun(id string) (CheckRun, []CheckResultRow, error) {
	var run CheckRun
	query := `SELECT id,mode,status,trigger_type,COALESCE(summary,''),started_at,ended_at,providers_count,models_count,ok_count,correct_count FROM check_runs`
	var row *sql.Row
	if id == "latest" {
		row = s.db.QueryRow(query + " ORDER BY started_at DESC,rowid DESC LIMIT 1")
	} else {
		row = s.db.QueryRow(query+" WHERE id=?", id)
	}
	if err := row.Scan(&run.ID, &run.Mode, &run.Status, &run.Trigger, &run.Summary, &run.StartedAt, &run.EndedAt, &run.Providers, &run.Models, &run.OK, &run.Correct); err != nil {
		return run, nil, err
	}
	results, err := s.ProviderRunResults(run.ID, 0)
	return run, results, err
}

// ProviderRunResults returns the model results for one station in a run, or all stations if providerID is zero.
func (s *Store) ProviderRunResults(runID string, providerID int64) ([]CheckResultRow, error) {
	rows, err := s.db.Query(`SELECT cr.id,cr.question_id,cr.question_version,cr.probe_format,cr.run_id,cr.provider_id,p.name,cr.model,cr.vendor,cr.status,cr.correct,COALESCE(cr.answer,''),cr.latency_ms,COALESCE(cr.error_msg,''),cr.has_reasoning,cr.checked_at
	FROM check_results cr JOIN providers p ON cr.provider_id=p.id WHERE cr.run_id=? AND (?=0 OR cr.provider_id=?) ORDER BY p.name,cr.model`, runID, providerID, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCheckResults(rows)
}
