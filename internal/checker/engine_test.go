package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"relay-monitor/internal/clientprofile"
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
	if got := uniqueModels(*asked); got != 3 {
		t.Fatalf("upstream received probes for %d distinct models, want 3: %v", got, *asked)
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
	if got := uniqueModels(*asked); got != len(models) {
		t.Fatalf("upstream received probes for %d distinct models, want %d", got, len(models))
	}
}

func uniqueModels(models []string) int {
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		seen[model] = struct{}{}
	}
	return len(seen)
}

func TestWrongArithmeticSampleGetsIndependentConfirmation(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		answer := "0"
		if calls.Add(1) > 1 {
			for _, q := range TestPromptPool {
				if request.Messages[0].Content == q.Prompt {
					answer = fmt.Sprint(q.Expected)
				}
			}
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
	}))
	defer upstream.Close()
	result := (&Engine{Client: upstream.Client()}).TestModel(context.Background(), upstream.URL, "k", "m", "chat", clientprofile.Config{})
	parts := strings.Split(result.QuestionID, ",")
	if !result.Correct || result.Status != "ok" || len(parts) != 2 || parts[0] == parts[1] || calls.Load() != 2 || result.QuestionVersion != 1 {
		t.Fatalf("confirmation result=%+v calls=%d", result, calls.Load())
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

func TestModelFailuresDoNotStopProviderChecks(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		status            int
		body              string
		wantProbeRequests int
	}{
		{name: "invalid key", status: http.StatusUnauthorized, body: "Invalid API key", wantProbeRequests: 2},
		{name: "client identity denied", status: http.StatusUnauthorized, body: "unauthorized client detected", wantProbeRequests: 2},
		{name: "empty balance", status: http.StatusPaymentRequired, body: "Insufficient credits: account balance is empty", wantProbeRequests: 2},
		{name: "account banned", status: http.StatusForbidden, body: "User has been banned", wantProbeRequests: 2},
		{name: "model denied", status: http.StatusForbidden, body: "Model access is not allowed", wantProbeRequests: 2},
		{name: "account rate limit", status: http.StatusTooManyRequests, body: "Too many requests", wantProbeRequests: 3},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var probes atomic.Int32
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path == "/models" {
					fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
					return
				}
				probeNo := probes.Add(1)
				if scenario.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "0")
				}
				if probeNo == 1 || scenario.status != http.StatusForbidden {
					http.Error(w, scenario.body, scenario.status)
					return
				}
				var request struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				answer := "42"
				for _, question := range TestPromptPool {
					if len(request.Messages) > 0 && request.Messages[0].Content == question.Prompt {
						answer = fmt.Sprint(question.Expected)
					}
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
			}))
			defer srv.Close()

			p := provider.Provider{Name: "mock", BaseURL: srv.URL, APIKey: "k"}
			result := (&Engine{Client: srv.Client()}).TestProvider(context.Background(), p, ModeFull, func(string) {})
			if result.ModelsPlanned != 2 || len(result.Results) != 2 || probes.Load() != int32(scenario.wantProbeRequests) {
				t.Fatalf("result=%+v probes=%d requests=%d", result, probes.Load(), requests.Load())
			}
			if result.Error != "" || result.ClearSnapshot {
				t.Fatalf("model responses must remain per-model results: %+v", result)
			}
			if scenario.name == "model denied" && !result.Results[1].Correct {
				t.Fatalf("the model after a denial was not checked: %+v", result)
			}
			if scenario.status == http.StatusTooManyRequests && requests.Load() != 4 {
				// One catalog read, two model checks, and one bounded 429 retry.
				t.Fatalf("429 retry and remaining model checks were not both sent, requests=%d", requests.Load())
			}
		})
	}
}

func TestNonNumericNoticeIsNotRetested(t *testing.T) {
	for _, notice := range []string{"Access denied", "An account is required. See https://example.org/126"} {
		up, asked := modelCatalogServer(t, []string{"test"}, notice)
		res := (&Engine{Client: up.Client()}).TestModel(context.Background(), up.URL, "secret", "test", "chat", clientprofile.Config{})
		if len(*asked) != 1 || res.Correct || res.Status != "error" || !strings.Contains(res.Error, "未返回有效数值") {
			t.Fatalf("calls %d result %+v", len(*asked), res)
		}
	}
}
