package store

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"sort"
	"time"

	"relay-monitor/internal/provider"
)

type FingerprintStation struct {
	Name      string
	ID        int64
	CheckedAt time.Time
	Skip      string
	Targets   []provider.FingerprintTarget
}

type FingerprintPlan struct {
	Stations         []FingerprintStation
	Selected, Models int
}

// ReadFingerprintPlan keeps CLI diagnostics independent of server startup.
// Opening the writable store would migrate the database and abort live jobs.
func ReadFingerprintPlan(path string, provs []provider.Provider) (FingerprintPlan, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return FingerprintPlan{}, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return FingerprintPlan{}, err
	}
	defer db.Close()
	return (&Store{db: db}).FingerprintPlan(provs)
}

// Use the last *attempt* at each station, including empty quick checks and
// catalog failures. current_results can intentionally retain an older success.
func (s *Store) FingerprintPlan(provs []provider.Provider) (FingerprintPlan, error) {
	var plan FingerprintPlan
	var hasFormat bool
	// The CLI can read a database whose dashboard hasn't been upgraded yet.
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('check_results') WHERE name='probe_format')").Scan(&hasFormat); err != nil {
		return plan, err
	}
	format := "''"
	if hasFormat {
		format = "cr.probe_format"
	}
	rows, err := s.db.Query(`SELECT p.name,p.id,p.evidence_key,pc.checked_at,COALESCE(r.status,''),COALESCE(pc.catalog_error,''),
		COALESCE(pc.status,''),COALESCE(pc.models_count,0),COALESCE(cr.model,''),COALESCE(` + format + `,'')
		FROM providers p
		LEFT JOIN latest_provider_checks pc ON pc.provider_id=p.id
		LEFT JOIN check_runs r ON r.id=pc.run_id AND r.mode IN ('full','quick')
		LEFT JOIN check_results cr ON cr.provider_id=p.id AND cr.run_id=pc.run_id
			AND cr.status='ok' AND cr.correct=1 AND cr.checked_at=pc.checked_at
		ORDER BY p.id,cr.id`)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	type observation struct {
		id                          int64
		key, status, problem, state string
		at                          sql.NullTime
		count                       int
		formats                     map[string]string
	}
	latest := make(map[string]*observation)
	for rows.Next() {
		var name, model, wire string
		var o observation
		if err := rows.Scan(&name, &o.id, &o.key, &o.at, &o.status, &o.problem, &o.state, &o.count, &model, &wire); err != nil {
			return plan, err
		}
		if latest[name] == nil {
			o.formats = make(map[string]string)
			latest[name] = &o
		}
		if model != "" && !provider.ShouldSkip(model) {
			latest[name].formats[model] = wire
		}
	}
	if err := rows.Err(); err != nil {
		return plan, err
	}
	now := time.Now()
	for _, p := range provs {
		site := FingerprintStation{Name: p.Name}
		o := latest[p.Name]
		switch {
		case p.Disabled:
			site.Skip = "已禁用"
		case o == nil || !o.at.Valid:
			site.Skip = "尚无巡检记录"
		case o.key != p.EvidenceKey():
			site.Skip = "连接配置已变更"
		case o.at.Time.After(now) || now.Sub(o.at.Time) > maxStaleAge:
			site.Skip = "巡检时间异常或超过 48 小时"
		case o.problem != "" || o.state == "error":
			site.Skip = "上次巡检异常"
		case o.state == "incomplete" || (o.status != "completed" && o.status != "partial"):
			site.Skip = "上次任务未完整结束"
		case o.count == 0:
			site.Skip = "上次未测对话模型"
		case len(o.formats) == 0:
			site.Skip = "上次无通过模型"
		default:
			site.ID, site.CheckedAt = o.id, o.at.Time
			models := make([]string, 0, len(o.formats))
			for m := range o.formats {
				models = append(models, m)
			}
			// Bound total cost even when a station carries dozens of vendors.
			sort.Strings(models)
			for _, m := range provider.SelectTracked(models, 3) {
				site.Targets = append(site.Targets, provider.FingerprintTarget{Model: m, Format: o.formats[m]})
			}
			plan.Selected++
			plan.Models += len(site.Targets)
		}
		plan.Stations = append(plan.Stations, site)
	}
	return plan, nil
}
