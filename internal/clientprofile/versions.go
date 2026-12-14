package clientprofile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	fallbackCodexVersion      = "0.177.4"
	fallbackClaudeCodeVersion = "2.1.346"
	minimumCodexVersion       = "0.150.0"
	versionRefreshInterval    = 6 * time.Hour
	maxNPMMetadataBytes       = 64 << 10
	codexPackageURL           = "https://registry.npmjs.org/@openai%2fcodex/latest"
	claudeCodePackageURL      = "https://registry.npmjs.org/@anthropic-ai%2fclaude-code/latest"
)

// Versions contains the package versions represented by the CLI User-Agent
// headers. The service refreshes these from the official npm package tags.
type Versions struct {
	Codex      string
	ClaudeCode string
}

var latestVersions atomic.Pointer[Versions]

func init() {
	latestVersions.Store(&Versions{Codex: fallbackCodexVersion, ClaudeCode: fallbackClaudeCodeVersion})
}

func CurrentVersions() Versions {
	return *latestVersions.Load()
}

func CodexUserAgent() string {
	return "codex_cli_rs/" + CurrentVersions().Codex
}

func ClaudeCodeUserAgent() string {
	return "claude-code/" + CurrentVersions().ClaudeCode
}

// RefreshLatestVersions fetches current stable CLI releases from their official
// npm packages. A failed lookup leaves that CLI's last valid version in place.
func RefreshLatestVersions(ctx context.Context) error {
	client := &http.Client{Timeout: 8 * time.Second}
	return refreshLatestVersions(ctx, client, codexPackageURL, claudeCodePackageURL)
}

func RunVersionUpdater(ctx context.Context) {
	refresh := func() {
		before := CurrentVersions()
		err := RefreshLatestVersions(ctx)
		after := CurrentVersions()
		if before != after {
			log.Printf("[clientprofile] CLI versions updated: Codex %s, Claude Code %s", after.Codex, after.ClaudeCode)
		}
		if err != nil {
			log.Printf("[clientprofile] latest CLI version refresh failed: %v", err)
		}
	}
	refresh()
	ticker := time.NewTicker(versionRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

func refreshLatestVersions(ctx context.Context, client *http.Client, codexURL, claudeCodeURL string) error {
	type outcome struct {
		packageName string
		version     string
		err         error
	}
	results := make(chan outcome, 2)
	for _, item := range []struct{ name, url string }{
		{"@openai/codex", codexURL},
		{"@anthropic-ai/claude-code", claudeCodeURL},
	} {
		item := item
		go func() {
			version, err := fetchNPMVersion(ctx, client, item.url, item.name)
			results <- outcome{packageName: item.name, version: version, err: err}
		}()
	}

	var failures []error
	for range 2 {
		result := <-results
		if result.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", result.packageName, result.err))
			continue
		}
		if err := installNewerVersion(result.packageName, result.version); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", result.packageName, err))
		}
	}
	return errors.Join(failures...)
}

func fetchNPMVersion(ctx context.Context, client *http.Client, endpoint, expectedName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.npm.install-v1+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxNPMMetadataBytes+1))
	if err != nil {
		return "", fmt.Errorf("read registry response: %w", err)
	}
	if len(body) > maxNPMMetadataBytes {
		return "", errors.New("registry response exceeds size limit")
	}
	var metadata struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		return "", fmt.Errorf("parse registry response: %w", err)
	}
	if metadata.Name != expectedName {
		return "", fmt.Errorf("registry package name mismatch")
	}
	if _, ok := parseVersion(metadata.Version); !ok {
		return "", errors.New("registry returned an invalid stable version")
	}
	return metadata.Version, nil
}

func installNewerVersion(packageName, version string) error {
	parsed, ok := parseVersion(version)
	if !ok {
		return errors.New("invalid stable version")
	}
	if packageName != "@openai/codex" && packageName != "@anthropic-ai/claude-code" {
		return errors.New("unknown CLI package")
	}

	for {
		current := latestVersions.Load()
		oldVersion := current.Codex
		if packageName == "@anthropic-ai/claude-code" {
			oldVersion = current.ClaudeCode
		}
		oldParsed, ok := parseVersion(oldVersion)
		if !ok || compareParsedVersions(parsed, oldParsed) <= 0 {
			return nil
		}
		if packageName == "@openai/codex" {
			minimum, _ := parseVersion(minimumCodexVersion)
			if compareParsedVersions(parsed, minimum) < 0 {
				return fmt.Errorf("release is below required minimum %s", minimumCodexVersion)
			}
		}
		next := *current
		if packageName == "@openai/codex" {
			next.Codex = version
		} else {
			next.ClaudeCode = version
		}
		if latestVersions.CompareAndSwap(current, &next) {
			return nil
		}
	}
}

func compareVersions(a, b string) int {
	left, leftOK := parseVersion(a)
	right, rightOK := parseVersion(b)
	if !leftOK || !rightOK {
		return strings.Compare(a, b)
	}
	return compareParsedVersions(left, right)
}

func parseVersion(version string) ([3]uint64, bool) {
	var parsed [3]uint64
	parts := strings.Split(version, ".")
	if len(parts) != len(parsed) {
		return parsed, false
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil || part == "" || strconv.FormatUint(value, 10) != part {
			return parsed, false
		}
		parsed[i] = value
	}
	return parsed, true
}

func compareParsedVersions(a, b [3]uint64) int {
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}
