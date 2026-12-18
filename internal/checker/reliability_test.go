package checker

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/provider"
)

func TestCatalogAuthorityUsesActualErrors(t *testing.T) {
	subset := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("anthropic-version") != "" {
			http.Error(w, "Invalid token", http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"data":[{"id":"m"},{"id":"m"},{"id":""}]}`)
	}))
	defer subset.Close()
	e := Engine{Client: subset.Client()}
	models, err := e.FetchModels(context.Background(), subset.URL, "test", clientprofile.Config{Mode: provider.ClientModeAuto})
	if err == nil || clearsCatalog(err) || len(models) != 1 || models[0] != "m" {
		t.Fatalf("partial catalog %v, error %v", models, err)
	}
	p := provider.Provider{Name: "site", BaseURL: subset.URL, APIKey: "test", ClientMode: provider.ClientModeClaudeCode}
	r := e.TestProvider(context.Background(), p, ModeFull, func(string) {})
	if !r.ClearSnapshot {
		t.Fatalf("explicit denial lost authority: %s", r.Error)
	}
	subset.Close()
	r = e.TestProvider(context.Background(), p, ModeFull, func(string) {})
	if r.ClearSnapshot || r.Error == "" {
		t.Fatalf("transport error acquired authority: %s", r.Error)
	}
}

func TestCatalogRejectsOverlongModelIDsWithoutAdoptingPartialList(t *testing.T) {
	longID := strings.Repeat("x", maxModelIDBytes+1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":"valid-model"},{"id":%q}]}`, longID)
	}))
	defer upstream.Close()
	e := Engine{Client: upstream.Client()}
	models, err := e.FetchModels(context.Background(), upstream.URL, "test", clientprofile.Config{})
	var catalogErr *CatalogError
	if !errors.As(err, &catalogErr) || catalogErr.Clear {
		t.Fatalf("catalog error=%v, want non-clearing invalid-catalog error", err)
	}
	if len(models) != 1 || models[0] != "valid-model" {
		t.Fatalf("models=%v, want only valid model for diagnostics", models)
	}
}

func TestCappedCheckAcceptsStreamingOnlyResponses(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream bool
			Input  json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream {
			http.Error(w, "stream required", 400)
			return
		}
		var prompt string
		json.Unmarshal(body.Input, &prompt)
		for _, q := range TestPromptPool {
			if q.Prompt == prompt {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"response.completed\"}\n\n", fmt.Sprint(q.Expected))
				return
			}
		}
	}))
	defer relay.Close()
	e := &Engine{Client: relay.Client(), Demand: map[string]provider.ModelDemand{"grok-4.6": {Requests: 10, Responses: 10, Streaming: 10}}}
	r := e.TestModel(context.Background(), relay.URL, "test", "grok-4.6", "chat", clientprofile.Config{})
	if !r.Correct || r.Status != "ok" {
		t.Fatalf("stream-only verification: %+v", r)
	}
}

func TestStreamOnly403PolicyFallsBackToResponsesStreamAndReusesInProviderCheck(t *testing.T) {
	var nonStreamCalls, streamCalls int
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":[{"id":"gpt-6.3-astra"},{"id":"gpt-6.1-sol"}]}`)
			return
		}
		var body struct {
			Stream bool
			Input  json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream {
			nonStreamCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":"batch_processing_not_allowed","message":"本站仅支持流式交互编程（stream=true），不支持非流式同步调用与批处理脚本","type":"permission_error"}}`)
			return
		}
		streamCalls++
		var prompt string
		json.Unmarshal(body.Input, &prompt)
		answer := "hello"
		for _, q := range TestPromptPool {
			if q.Prompt == prompt {
				answer = fmt.Sprint(q.Expected)
				break
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"response.completed\"}\n\n", answer)
	}))
	defer relay.Close()

	eng := &Engine{Client: relay.Client()}
	p := provider.Provider{Name: "keyruo", BaseURL: relay.URL + "/v1", APIKey: "sk-test", APIFormat: "responses", ClientMode: provider.ClientModeAuto}
	pr := eng.TestProvider(context.Background(), p, ModeFull, func(string) {})
	if len(pr.Results) != 2 {
		t.Fatalf("results=%d, want 2: %+v", len(pr.Results), pr)
	}
	for _, r := range pr.Results {
		if r.Status != "ok" || !r.Correct || r.ProbeFormat != streamFormat {
			t.Fatalf("unexpected model result: %+v", r)
		}
	}
	if nonStreamCalls != 1 || streamCalls != 2 {
		t.Fatalf("nonStreamCalls=%d streamCalls=%d, want 1 and 2 (second model should skip non-stream 403)", nonStreamCalls, streamCalls)
	}

	caps := ProbeResponsesCapabilities(context.Background(), relay.Client(), relay.URL+"/v1", "sk-test", "gpt-6.3-astra", p.ClientProfile(), false)
	if caps.Basic == nil || *caps.Basic {
		t.Fatalf("ResponsesBasic=%v, want false when non-stream is rejected by stream-only 403", caps.Basic)
	}
	if caps.Streaming == nil || !*caps.Streaming {
		t.Fatalf("ResponsesStreaming=%v, want true for stream-only relay", caps.Streaming)
	}
}

func TestNonStreamOnly403DoesNotTriggerStreamingFallback(t *testing.T) {
	var calls int
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"message":"User has been banned"}}`)
	}))
	defer relay.Close()

	eng := &Engine{Client: relay.Client()}
	r := eng.TestModel(context.Background(), relay.URL+"/v1", "sk-test", "gpt-5.4", "responses", clientprofile.Config{Mode: clientprofile.ModeCodex})
	if r.Status != "error" || calls != 1 {
		t.Fatalf("banned 403 must not retry as stream: calls=%d result=%+v", calls, r)
	}
}

func TestFirstEventAloneIsNotStreamingCapability(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
	}))
	defer relay.Close()
	result := ProbeStreaming(context.Background(), relay.Client(), relay.URL, "test", "m", "responses", clientprofile.Config{})
	if result != nil && *result {
		t.Fatal("incomplete stream reported as supported")
	}
}

func TestPrivateCAIsScopedToUpstreamAuthority(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	first := httptest.NewTLSServer(handler)
	second := httptest.NewTLSServer(handler)
	defer first.Close()
	defer second.Close()
	path := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: first.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(first.URL)
	client, err := NewClient(map[string]string{u.Host: path}, "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(first.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp, err = client.Get(second.URL); err == nil {
		resp.Body.Close()
		t.Fatal("private root trusted for unconfigured port")
	}
}
