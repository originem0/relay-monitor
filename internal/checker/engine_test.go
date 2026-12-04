package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"relay-monitor/internal/provider"
)

// modelCatalogServer serves a /models catalog and answers every chat request
// with the given content, recording which models were actually asked for.
func modelCatalogServer(t *testing.T, models []string, answer string) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			data := make([]map[string]string, len(models))
			for i, m := range models {
				data[i] = map[string]string{"id": m}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body.Model)
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

// A capped run must report ModelsPlanned equal to the number of models it
// actually tested. Snapshot authority is judged against that field: if it kept
// reporting the full advertised count, every capped check would look partial
// and current_results would never be replaced again.
func TestTestProviderCapReportsPlannedCount(t *testing.T) {
	models := []string{
		"gpt-5.4", "gpt-5.3", "gpt-5.2", "gpt-4o",
		"claude-sonnet-4.6", "claude-haiku-4.5",
		"gemini-2.5-pro", "deepseek-v3.2",
	}
	upstream, asked := modelCatalogServer(t, models, "42")

	eng := &Engine{Client: upstream.Client(), MaxModelsPerProvider: 3}
	result := eng.TestProvider(context.Background(), provider.Provider{
		Name: "relay", BaseURL: upstream.URL + "/v1", APIKey: "k",
	}, ModeFull, func(string) {})

	if result.Error != "" {
		t.Fatalf("unexpected provider error: %s", result.Error)
	}
	if result.ModelsFound != len(models) {
		t.Fatalf("ModelsFound = %d, want %d advertised", result.ModelsFound, len(models))
	}
	if result.ModelsPlanned != 3 {
		t.Fatalf("ModelsPlanned = %d, want 3 (the cap)", result.ModelsPlanned)
	}
	if len(result.Results) != result.ModelsPlanned {
		t.Fatalf("tested %d models but planned %d — run would be judged partial",
			len(result.Results), result.ModelsPlanned)
	}
	if len(*asked) != 3 {
		t.Fatalf("upstream received %d chat requests, want 3: %v", len(*asked), *asked)
	}
}

// Without a cap, planned must equal found, so an uncapped full check keeps
// behaving exactly as before.
func TestTestProviderWithoutCapPlansEveryModel(t *testing.T) {
	models := []string{"gpt-5.4", "claude-sonnet-4.6"}
	upstream, asked := modelCatalogServer(t, models, "42")

	eng := &Engine{Client: upstream.Client()}
	result := eng.TestProvider(context.Background(), provider.Provider{
		Name: "relay", BaseURL: upstream.URL + "/v1", APIKey: "k",
	}, ModeFull, func(string) {})

	if result.ModelsPlanned != result.ModelsFound || result.ModelsPlanned != len(models) {
		t.Fatalf("planned = %d, found = %d, want both %d",
			result.ModelsPlanned, result.ModelsFound, len(models))
	}
	if len(*asked) != len(models) {
		t.Fatalf("upstream received %d chat requests, want %d", len(*asked), len(models))
	}
}

func TestTestProviderSkipsNonChatCatalogKinds(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if r.Header.Get("anthropic-version") != "" {
				fmt.Fprint(w, `{"data":[{"id":"cloudflare/clef","kind":"decision"},{"id":"BAAI/bge-m3"}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":"cloudflare/clef"},{"id":"BAAI/bge-m3","kind":" Embedding "},{"id":"legacy-embedding"},{"id":"legacy-chat","kind":123}]}`)
			return
		}
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "legacy-chat" || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected chat probe for %q at %s: %v", body.Model, r.URL.Path, err)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"42"}]}]}`)
	}))
	defer upstream.Close()
	eng := &Engine{Client: upstream.Client()}
	p := provider.Provider{Name: "relay", BaseURL: upstream.URL + "/v1", APIKey: "k", ClientMode: provider.ClientModeAuto}
	models, err := eng.FetchModels(context.Background(), p.BaseURL, p.APIKey, p.ClientProfile())
	if err != nil || len(models) != 4 {
		t.Fatalf("catalogue listing lost IDs: %v, %v", models, err)
	}
	nonChat, err := eng.FetchNonChatModels(context.Background(), p)
	want := []NonChatModel{{ID: "BAAI/bge-m3", Kind: "embedding"}, {ID: "cloudflare/clef", Kind: "decision"}, {ID: "legacy-embedding"}}
	if err != nil || !slices.Equal(nonChat, want) {
		t.Fatalf("non-chat catalogue got %v, want %v: %v", nonChat, want, err)
	}
	result := eng.TestProvider(context.Background(), p, ModeFull, func(string) {})
	if result.Error != "" || result.ModelsFound != 1 || len(result.Results) != 1 || result.Results[0].Model != "legacy-chat" {
		t.Fatalf("unexpected tested models: %+v", result)
	}
}
