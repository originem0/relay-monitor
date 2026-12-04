package store

import "time"

// ProviderCheckRow is the latest recorded check for one station, independent of its routing snapshot.
type ProviderCheckRow struct {
	RunID        string
	Mode         string
	Status       string
	CatalogError string
	CheckedAt    time.Time
	Models       int
	Correct      int
}

// LatestProviderChecks returns checks keyed by provider ID. Zero selects all stations.
func (s *Store) LatestProviderChecks(providerID int64) (map[int64]ProviderCheckRow, error) {
	// Older databases have model rows but no per-station catalog outcomes.
	// Reuse those rows only when they can be associated with the present station state.
	rows, err := s.db.Query(`WITH legacy AS (
		SELECT cr.provider_id, cr.run_id, r.mode, MAX(datetime(cr.checked_at)) AS checked_at,
			COUNT(*) AS models, SUM(CASE WHEN cr.correct THEN 1 ELSE 0 END) AS correct,
			ROW_NUMBER() OVER (PARTITION BY cr.provider_id ORDER BY MAX(datetime(cr.checked_at)) DESC, MAX(cr.id) DESC) AS latest
		FROM check_results cr JOIN check_runs r ON r.id=cr.run_id JOIN providers p ON p.id=cr.provider_id
		WHERE (?1=0 OR cr.provider_id=?1) AND r.mode IN ('full','quick') AND p.status<>'unknown'
			AND NOT EXISTS (SELECT 1 FROM latest_provider_checks pc WHERE pc.provider_id=cr.provider_id)
			AND datetime(cr.checked_at) IS NOT NULL
			AND (datetime(cr.checked_at)>=datetime(p.updated_at) OR EXISTS (
				SELECT 1 FROM current_results curr WHERE curr.provider_id=cr.provider_id AND curr.run_id=cr.run_id))
			AND (COALESCE(p.last_error,'')='' OR datetime(cr.checked_at)>datetime(p.updated_at))
		GROUP BY cr.provider_id, cr.run_id, r.mode
	)
	SELECT pc.provider_id, pc.run_id, r.mode, pc.status, pc.catalog_error, CAST(pc.checked_at AS TEXT), pc.models_count, pc.correct_count
	FROM latest_provider_checks pc JOIN check_runs r ON r.id=pc.run_id WHERE (?1=0 OR pc.provider_id=?1)
	UNION ALL
	SELECT provider_id, run_id, mode, '', '', checked_at, models, correct FROM legacy WHERE latest=1`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	checks := make(map[int64]ProviderCheckRow)
	for rows.Next() {
		var id int64
		var stamp string
		var check ProviderCheckRow
		if err := rows.Scan(&id, &check.RunID, &check.Mode, &check.Status, &check.CatalogError, &stamp, &check.Models, &check.Correct); err != nil {
			return nil, err
		}
		check.CheckedAt, err = time.Parse("2006-01-02 15:04:05", stamp)
		if err != nil {
			return nil, err
		}
		checks[id] = check
	}
	return checks, rows.Err()
}

// ProviderQuickResultsAfter returns the newest quick result per model since the
// current full snapshot. The snapshot anchors the query to the current configuration.
func (s *Store) ProviderQuickResultsAfter(providerID int64, snapshotRun string, snapshotAt time.Time) ([]CheckResultRow, error) {
	stamp := sqliteTime(snapshotAt)
	rows, err := s.db.Query(`WITH ranked AS (
		SELECT cr.id, ROW_NUMBER() OVER (PARTITION BY cr.model ORDER BY datetime(cr.checked_at) DESC, cr.id DESC) AS latest
		FROM check_results cr JOIN check_runs r ON r.id=cr.run_id
		WHERE cr.provider_id=? AND r.mode='quick' AND (datetime(cr.checked_at)>? OR
			(datetime(cr.checked_at)=? AND r.rowid>(SELECT rowid FROM check_runs WHERE id=?)))
	)
	SELECT cr.id,cr.run_id,cr.provider_id,p.name,cr.model,cr.vendor,cr.status,cr.correct,
		COALESCE(cr.answer,''),cr.latency_ms,COALESCE(cr.error_msg,''),cr.has_reasoning,cr.checked_at
	FROM ranked JOIN check_results cr ON cr.id=ranked.id JOIN providers p ON p.id=cr.provider_id
	WHERE ranked.latest=1 ORDER BY cr.model`, providerID, stamp, stamp, snapshotRun)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCheckResults(rows)
}
