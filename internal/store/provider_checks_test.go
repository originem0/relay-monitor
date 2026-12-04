package store

import (
	"path/filepath"
	"testing"
	"time"

	"relay-monitor/internal/provider"
)

func TestLatestProviderChecksLoadsLegacyModelsAndRecordsCatalogFailures(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := provider.Provider{Name: "relay", BaseURL: "https://relay.example/v1", APIKey: "test"}
	id, err := st.BindProvider(p.Name, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE providers SET status='ok',updated_at=datetime('now','-1 hour') WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckRun("legacy", "quick", "scheduled"); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCheckResult("legacy", id, "model", "Other", "ok", true, "", 1, "", false); err != nil {
		t.Fatal(err)
	}
	checks, err := st.LatestProviderChecks(0)
	if got := checks[id]; err != nil || got.RunID != "legacy" || got.Mode != "quick" || got.Models != 1 || got.Correct != 1 || got.CheckedAt.IsZero() {
		t.Fatalf("legacy quick check missing: %+v, %v", got, err)
	}
	if err := st.InsertCheckRun("new", "quick", "scheduled"); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyProviderCheckEx("new", id, nil, time.Now(), false, false, false, false, "error", 0, "catalog failure"); err != nil {
		t.Fatal(err)
	}
	checks, err = st.LatestProviderChecks(id)
	if got := checks[id]; err != nil || got.RunID != "new" || got.Models != 0 || got.CatalogError != "catalog failure" {
		t.Fatalf("catalog-only outcome missing: %+v, %v", got, err)
	}
	p.APIKey = "replacement"
	if _, err := st.BindProvider(p.Name, p); err != nil {
		t.Fatal(err)
	}
	checks, err = st.LatestProviderChecks(id)
	if err != nil || len(checks) != 0 {
		t.Fatalf("old result resurfaced after changing credentials: %+v, %v", checks, err)
	}
}
