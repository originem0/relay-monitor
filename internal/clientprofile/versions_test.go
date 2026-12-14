package clientprofile

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRefreshLatestVersionsAndIgnoreRegistryDowngrades(t *testing.T) {
	previous := latestVersions.Load()
	t.Cleanup(func() { latestVersions.Store(previous) })
	latestVersions.Store(&Versions{Codex: fallbackCodexVersion, ClaudeCode: fallbackClaudeCodeVersion})

	codex := npmMetadataServer(t, "@openai/codex", "0.178.0", http.StatusOK)
	defer codex.Close()
	claude := npmMetadataServer(t, "@anthropic-ai/claude-code", "2.1.347", http.StatusOK)
	defer claude.Close()
	client := codex.Client()
	if err := refreshLatestVersions(context.Background(), client, codex.URL, claude.URL); err != nil {
		t.Fatal(err)
	}
	if got := CurrentVersions(); got != (Versions{Codex: "0.178.0", ClaudeCode: "2.1.347"}) {
		t.Fatalf("refreshed versions = %+v", got)
	}
	codexRequest, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	Config{Mode: ModeCodex}.ApplyHeaders(codexRequest, "gpt-5.4")
	claudeRequest, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	Config{Mode: ModeClaudeCode}.ApplyHeaders(claudeRequest, "claude-sonnet")
	if codexRequest.Header.Get("User-Agent") != "codex_cli_rs/0.178.0" ||
		claudeRequest.Header.Get("User-Agent") != "claude-code/2.1.347" {
		t.Fatalf("refreshed User-Agents = %q and %q", codexRequest.Header.Get("User-Agent"), claudeRequest.Header.Get("User-Agent"))
	}

	codexOld := npmMetadataServer(t, "@openai/codex", "0.149.9", http.StatusOK)
	defer codexOld.Close()
	claudeOld := npmMetadataServer(t, "@anthropic-ai/claude-code", "2.1.200", http.StatusOK)
	defer claudeOld.Close()
	if err := refreshLatestVersions(context.Background(), client, codexOld.URL, claudeOld.URL); err != nil {
		t.Fatal(err)
	}
	if got := CurrentVersions(); got != (Versions{Codex: "0.178.0", ClaudeCode: "2.1.347"}) {
		t.Fatalf("registry downgrade replaced newer versions: %+v", got)
	}
}

func TestRefreshLatestVersionsKeepsLastGoodValueOnOneSourceFailure(t *testing.T) {
	previous := latestVersions.Load()
	t.Cleanup(func() { latestVersions.Store(previous) })
	latestVersions.Store(&Versions{Codex: fallbackCodexVersion, ClaudeCode: fallbackClaudeCodeVersion})

	codex := npmMetadataServer(t, "@openai/codex", "0.180.0", http.StatusOK)
	defer codex.Close()
	claude := npmMetadataServer(t, "@anthropic-ai/claude-code", "", http.StatusServiceUnavailable)
	defer claude.Close()
	err := refreshLatestVersions(context.Background(), codex.Client(), codex.URL, claude.URL)
	if err == nil {
		t.Fatal("refresh succeeded despite the Claude Code registry failure")
	}
	if got := CurrentVersions(); got != (Versions{Codex: "0.180.0", ClaudeCode: fallbackClaudeCodeVersion}) {
		t.Fatalf("partial refresh = %+v", got)
	}
}

func TestFetchNPMVersionRejectsMismatchedPackageAndInvalidVersion(t *testing.T) {
	for _, test := range []struct {
		name, version, expected string
	}{
		{"@openai/codex", "not-a-version", "@openai/codex"},
		{"@openai/other", "0.180.0", "@openai/codex"},
	} {
		t.Run(test.version+"/"+test.name, func(t *testing.T) {
			server := npmMetadataServer(t, test.name, test.version, http.StatusOK)
			defer server.Close()
			if _, err := fetchNPMVersion(context.Background(), server.Client(), server.URL, test.expected); err == nil {
				t.Fatal("accepted mismatched registry metadata")
			}
		})
	}
}

func npmMetadataServer(t *testing.T, name, version string, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		fmt.Fprintf(w, `{"name":%q,"version":%q}`, name, version)
	}))
}
