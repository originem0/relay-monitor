package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	db           *sql.DB
	legacyEvents bool // Old message rows still follow retention and provider deletion.
}

func New(dbPath string) (*Store, error) {
	// The database contains operational traffic and synthetic model outputs.
	// Keep configured data directories private and pre-create the database with
	// restrictive permissions so SQLite creates WAL sidecars from a private file.
	dir := filepath.Dir(dbPath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, fmt.Errorf("secure database directory: %w", err)
		}
	}
	file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("create private database: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		return nil, fmt.Errorf("secure database file: %w", err)
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if err := secureExistingFile(sidecar); err != nil {
			return nil, fmt.Errorf("secure database sidecar %s: %w", sidecar, err)
		}
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	// An existing snapshot table may legitimately be empty after a provider was
	// cleared. Only pre-snapshot databases are eligible for the history migration.
	s := &Store{db: db}
	var hadSnapshot bool
	if err := db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name='current_results'),
		EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name='events')`).Scan(&hadSnapshot, &s.legacyEvents); err != nil {
		db.Close()
		return nil, err
	}

	// Run schema migration
	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if err := secureExistingFile(sidecar); err != nil {
			db.Close()
			return nil, fmt.Errorf("secure database sidecar %s: %w", sidecar, err)
		}
	}

	// Idempotent column-add migrations. addColumn ignores the expected
	// "duplicate column" error (the column already exists) but surfaces anything
	// else — a real migration failure used to be swallowed here, silently leaving
	// the schema wrong until an INSERT failed with "no such column".
	migrations := []string{
		`ALTER TABLE check_results ADD COLUMN probe_format TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE current_results ADD COLUMN probe_format TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_results ADD COLUMN question_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE check_results ADD COLUMN question_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE current_results ADD COLUMN question_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE current_results ADD COLUMN question_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE capabilities ADD COLUMN responses_optional_tools BOOLEAN`,
		`ALTER TABLE capabilities ADD COLUMN responses_optional_tools_at DATETIME`,
		`ALTER TABLE providers ADD COLUMN balance_checked_at DATETIME`,
		`ALTER TABLE providers ADD COLUMN balance_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE capabilities ADD COLUMN responses_stream_tools BOOLEAN`,
		`ALTER TABLE capabilities ADD COLUMN responses_stream_tools_at DATETIME`,
		`ALTER TABLE providers ADD COLUMN evidence_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE fingerprint_results ADD COLUMN evidence_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE providers ADD COLUMN last_error TEXT DEFAULT ''`,
		`ALTER TABLE latest_provider_checks ADD COLUMN planned_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_check_history ADD COLUMN planned_count INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE capabilities ADD COLUMN chat_tested_at DATETIME`,
		`ALTER TABLE capabilities ADD COLUMN responses_basic BOOLEAN`,
		`ALTER TABLE capabilities ADD COLUMN responses_streaming BOOLEAN`,
		`ALTER TABLE capabilities ADD COLUMN responses_tool_use BOOLEAN`,
		`ALTER TABLE capabilities ADD COLUMN responses_tested_at DATETIME`,
		`ALTER TABLE fingerprint_results ADD COLUMN l1 INTEGER`,
		`ALTER TABLE fingerprint_results ADD COLUMN l2 INTEGER`,
		`ALTER TABLE fingerprint_results ADD COLUMN l3 INTEGER`,
		`ALTER TABLE fingerprint_results ADD COLUMN l4 INTEGER`,
		`ALTER TABLE fingerprint_results ADD COLUMN expected_tier TEXT`,
		`ALTER TABLE fingerprint_results ADD COLUMN expected_min INTEGER`,
		`ALTER TABLE fingerprint_results ADD COLUMN self_id_verdict TEXT`,
		`ALTER TABLE fingerprint_results ADD COLUMN self_id_detail TEXT`,
		`ALTER TABLE fingerprint_results ADD COLUMN answers_json TEXT`,
	}
	for _, stmt := range migrations {
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("migrate schema (%s): %w", stmt, err)
		}
	}

	// Backfill migrations (idempotent UPDATEs); a failure here is worth surfacing.
	backfills := []string{
		`UPDATE latest_provider_checks SET planned_count=models_count WHERE planned_count=0 AND status NOT IN ('error','incomplete')`,
		`UPDATE provider_check_history SET planned_count=models_count WHERE planned_count=0 AND status NOT IN ('error','incomplete')`,
		`UPDATE capabilities SET chat_tested_at = tested_at WHERE chat_tested_at IS NULL AND (streaming IS NOT NULL OR tool_use IS NOT NULL)`,
		`UPDATE capabilities SET responses_tested_at = tested_at WHERE responses_tested_at IS NULL AND (responses_basic IS NOT NULL OR responses_streaming IS NOT NULL OR responses_tool_use IS NOT NULL)`,
	}
	for _, stmt := range backfills {
		if _, err := db.Exec(stmt); err != nil {
			log.Printf("[store] backfill migration failed: %v", err)
		}
	}

	if err := s.AbortRunningCheckRuns("aborted during restart"); err != nil {
		db.Close()
		return nil, fmt.Errorf("abort stale runs: %w", err)
	}
	if !hadSnapshot {
		if err := s.seedCurrentResultsFromHistoryIfEmpty(); err != nil {
			db.Close()
			return nil, fmt.Errorf("seed current results: %w", err)
		}
	}

	return s, nil
}

func secureExistingFile(path string) error {
	if err := os.Chmod(path, 0600); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Cleanup(retentionDays int) error {
	// Keep full history within retention instead of collapsing history into one row.
	_, err := s.db.Exec(`DELETE FROM check_results WHERE checked_at < datetime('now', ? || ' days')`, -retentionDays)
	if err != nil {
		return err
	}
	// Expire current_results rows not refreshed within maxStaleAge. A snapshot is
	// "current" only if re-verified recently; without this, failed/disabled
	// providers' rows linger for months and pollute the dashboard, model page and
	// routing. New data from each check refreshes live providers' checked_at, so
	// only genuinely-stale rows are removed here.
	if _, err := s.db.Exec(
		`DELETE FROM current_results WHERE checked_at < datetime('now', ?)`,
		fmt.Sprintf("-%d hours", int(maxStaleAge.Hours())),
	); err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM fingerprint_results WHERE checked_at < datetime('now', ? || ' days')`, -retentionDays)
	if err != nil {
		return err
	}
	if s.legacyEvents {
		if _, err := s.db.Exec(`DELETE FROM events WHERE created_at < datetime('now', ? || ' days')`, -retentionDays); err != nil {
			return err
		}
	}
	// Clean old check runs
	_, err = s.db.Exec(`DELETE FROM check_runs WHERE started_at < datetime('now', ? || ' days')`, -retentionDays)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec("DELETE FROM response_owners WHERE expires_at<=datetime('now')"); err != nil {
		return err
	}
	// SQLite reuses freed pages. A full VACUUM here would block live writers.
	return nil
}

func (s *Store) seedCurrentResultsFromHistoryIfEmpty() error {
	count, err := s.CurrentResultsCount()
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	_, err = s.db.Exec(`
		WITH eligible AS (
			SELECT cr.*, MAX(cr.id) OVER (PARTITION BY cr.provider_id, cr.run_id) AS run_order
			FROM check_results cr JOIN check_runs r ON r.id = cr.run_id
			WHERE r.status = 'completed' AND r.trigger_type != 'warmup'
			  AND (r.mode = 'full' OR r.trigger_type = 'scheduled')
		), ranked AS (
			SELECT *, MAX(run_order) OVER (PARTITION BY provider_id) AS latest,
			       ROW_NUMBER() OVER (PARTITION BY provider_id, run_id, model ORDER BY id DESC) AS duplicate
			FROM eligible
		)
		INSERT INTO current_results(provider_id,run_id,model,vendor,status,correct,answer,latency_ms,error_msg,has_reasoning,probe_format,checked_at)
		SELECT provider_id,run_id,model,vendor,status,correct,answer,latency_ms,error_msg,has_reasoning,probe_format,checked_at
		FROM ranked WHERE run_order=latest AND duplicate=1 AND checked_at >= datetime('now','-48 hours')
	`)
	return err
}
