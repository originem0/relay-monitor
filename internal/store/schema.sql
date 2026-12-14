CREATE TABLE IF NOT EXISTS providers (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    name        TEXT NOT NULL UNIQUE,
    base_url    TEXT NOT NULL,
    api_format  TEXT NOT NULL DEFAULT 'chat',
    platform    TEXT DEFAULT 'unknown',
    status      TEXT DEFAULT 'unknown',
    health      REAL DEFAULT 0,
    last_balance REAL,
    last_error  TEXT DEFAULT '',
    created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS check_runs (
    id              TEXT PRIMARY KEY,
    mode            TEXT NOT NULL,
    status          TEXT NOT NULL,
    trigger_type    TEXT NOT NULL DEFAULT 'manual',
    started_at      DATETIME NOT NULL,
    ended_at        DATETIME,
    providers_count INTEGER DEFAULT 0,
    models_count    INTEGER DEFAULT 0,
    ok_count        INTEGER DEFAULT 0,
    correct_count   INTEGER DEFAULT 0,
    summary         TEXT
);

CREATE TABLE IF NOT EXISTS check_results (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id        TEXT NOT NULL,
    provider_id   INTEGER NOT NULL REFERENCES providers(id),
    model         TEXT NOT NULL,
    vendor        TEXT NOT NULL,
    status        TEXT NOT NULL,
    correct       BOOLEAN DEFAULT 0,
    answer        TEXT,
    latency_ms    INTEGER NOT NULL,
    error_msg     TEXT,
    has_reasoning BOOLEAN DEFAULT 0,
    probe_format TEXT NOT NULL DEFAULT '',
    question_id TEXT NOT NULL DEFAULT '',
    question_version INTEGER NOT NULL DEFAULT 0,
    checked_at    DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_cr_prov_model ON check_results(provider_id, model, checked_at);
CREATE INDEX IF NOT EXISTS idx_cr_run ON check_results(run_id);

CREATE TABLE IF NOT EXISTS latest_provider_checks (
    provider_id   INTEGER PRIMARY KEY REFERENCES providers(id) ON DELETE CASCADE,
    run_id        TEXT NOT NULL REFERENCES check_runs(id) ON DELETE CASCADE,
    checked_at    DATETIME NOT NULL,
    status        TEXT NOT NULL,
    catalog_error TEXT NOT NULL,
    models_count  INTEGER NOT NULL,
    planned_count INTEGER NOT NULL DEFAULT 0,
    correct_count INTEGER NOT NULL
);

-- A catalog failure or an empty quick sample produces no check_results rows.
-- Keep the run's own observation after the next check replaces the latest one.
CREATE TABLE IF NOT EXISTS provider_check_history (
    run_id        TEXT NOT NULL REFERENCES check_runs(id) ON DELETE CASCADE,
    provider_id   INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    checked_at    DATETIME NOT NULL,
    status        TEXT NOT NULL,
    catalog_error TEXT NOT NULL,
    models_count  INTEGER NOT NULL,
    planned_count INTEGER NOT NULL DEFAULT 0,
    correct_count INTEGER NOT NULL,
    PRIMARY KEY (run_id, provider_id)
);
INSERT OR IGNORE INTO provider_check_history
    (run_id,provider_id,checked_at,status,catalog_error,models_count,correct_count)
SELECT run_id,provider_id,checked_at,status,catalog_error,models_count,correct_count
FROM latest_provider_checks;

CREATE TABLE IF NOT EXISTS current_results (
    provider_id   INTEGER NOT NULL REFERENCES providers(id),
    run_id        TEXT NOT NULL,
    model         TEXT NOT NULL,
    vendor        TEXT NOT NULL,
    status        TEXT NOT NULL,
    correct       BOOLEAN DEFAULT 0,
    answer        TEXT,
    latency_ms    INTEGER NOT NULL,
    error_msg     TEXT,
    has_reasoning BOOLEAN DEFAULT 0,
    question_id TEXT NOT NULL DEFAULT '',
    question_version INTEGER NOT NULL DEFAULT 0,
    probe_format TEXT NOT NULL DEFAULT '',
    checked_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (provider_id, model)
);
CREATE INDEX IF NOT EXISTS idx_cur_run ON current_results(run_id);
CREATE INDEX IF NOT EXISTS idx_cur_model ON current_results(model);

CREATE TABLE IF NOT EXISTS fingerprint_results (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id     INTEGER NOT NULL REFERENCES providers(id),
    model           TEXT NOT NULL,
    vendor          TEXT NOT NULL,
    total_score     INTEGER NOT NULL,
    l1 INTEGER, l2 INTEGER, l3 INTEGER, l4 INTEGER,
    expected_tier   TEXT,
    expected_min    INTEGER,
    verdict         TEXT NOT NULL,
    self_id_verdict TEXT,
    self_id_detail  TEXT,
    answers_json    TEXT,
    checked_at      DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS capabilities (
    provider_id INTEGER NOT NULL REFERENCES providers(id),
    model       TEXT NOT NULL,
    streaming   BOOLEAN,
    tool_use    BOOLEAN,
    chat_tested_at      DATETIME,
    responses_basic     BOOLEAN,
    responses_streaming BOOLEAN,
    responses_tool_use  BOOLEAN,
    responses_tested_at DATETIME,
    tested_at   DATETIME,
    PRIMARY KEY (provider_id, model)
);

CREATE INDEX IF NOT EXISTS idx_fp_prov_model ON fingerprint_results(provider_id, model, checked_at);

CREATE TABLE IF NOT EXISTS proxy_traces (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    trace_id        TEXT NOT NULL UNIQUE,
    received_at     DATETIME NOT NULL,
    model           TEXT NOT NULL,
    endpoint        TEXT NOT NULL,
    stream          BOOLEAN NOT NULL DEFAULT 0,
    has_tools       BOOLEAN NOT NULL DEFAULT 0,
    attempts        INTEGER NOT NULL,
    final_provider  TEXT,
    final_status    TEXT NOT NULL,
    latency_ms      INTEGER NOT NULL,
    detail_json     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pt_time ON proxy_traces(received_at);
CREATE INDEX IF NOT EXISTS idx_pt_model ON proxy_traces(model, received_at);
CREATE INDEX IF NOT EXISTS idx_pt_status ON proxy_traces(final_status, received_at);

-- Only the opaque response ID hash and owner are needed to continue a session.
CREATE TABLE IF NOT EXISTS response_owners (
    id_hash TEXT PRIMARY KEY,
    provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    evidence_key TEXT NOT NULL,
    ambiguous BOOLEAN NOT NULL DEFAULT 0,
    expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_response_owner_expiry ON response_owners(expires_at);
