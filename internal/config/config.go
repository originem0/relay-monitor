package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"relay-monitor/internal/provider"
)

// Duration wraps time.Duration for TOML string parsing ("30m", "4s", etc.).
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalText(text []byte) error {
	var err error
	d.Duration, err = time.ParseDuration(string(text))
	return err
}

func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.Duration.String()), nil
}

// ProxyConfig holds reverse-proxy settings.
type ProxyConfig struct {
	Enabled                bool     `toml:"enabled"`
	APIKey                 string   `toml:"api_key"`
	RequestTimeout         Duration `toml:"request_timeout"`
	StreamFirstByteTimeout Duration `toml:"stream_first_byte_timeout"`
	StreamIdleTimeout      Duration `toml:"stream_idle_timeout"`
	MaxRetries             int      `toml:"max_retries"`
	RetryUncertain         bool     `toml:"retry_uncertain"`
	MaxConcurrentRequests  int      `toml:"max_concurrent_requests"`
	MaxRequestsPerMinute   int      `toml:"max_requests_per_minute"`
	MaxRequestBodyBytes    int64    `toml:"max_request_body_bytes"`
	MaxResponsesBodyBytes  int64    `toml:"max_responses_body_bytes"`
}

// AppConfig holds all application settings.
type AppConfig struct {
	Listen           string            `toml:"listen"`
	AdminPassword    string            `toml:"admin_password"`
	CheckInterval    Duration          `toml:"check_interval"`
	RetentionDays    int               `toml:"retention_days"`
	MaxConcurrency   int               `toml:"max_concurrency"`
	RequestInterval  Duration          `toml:"request_interval"`
	SSLVerify        bool              `toml:"ssl_verify"`
	TLSCAFiles       map[string]string `toml:"tls_ca_files"`
	DataDir          string            `toml:"data_dir"`
	BalanceThreshold float64           `toml:"balance_threshold"`
	ProvidersFile    string            `toml:"providers_file"`
	ExternalURL      string            `toml:"external_url"`
	OutboundProxyURL string            `toml:"outbound_proxy_url"`
	// MaxModelsPerProvider caps models tested per station per run; 0 disables
	// the cap. Guards against one relay with a huge catalog dominating (and
	// getting hammered by) every check.
	WatchModels          []string    `toml:"watch_models"`
	MaxModelsPerProvider int         `toml:"max_models_per_provider"`
	Proxy                ProxyConfig `toml:"proxy"`
}

// DefaultConfig returns an AppConfig with sensible defaults.
func DefaultConfig() *AppConfig {
	return &AppConfig{
		Listen:           "127.0.0.1:8080",
		CheckInterval:    Duration{8 * time.Hour},
		RetentionDays:    7,
		MaxConcurrency:   16,
		RequestInterval:  Duration{2 * time.Second},
		SSLVerify:        true,
		DataDir:          ".",
		BalanceThreshold: 5.0,
		ProvidersFile:    "providers.json",
		// 40 keeps every station's flagship lineup while cutting a 276-model
		// catalog to a sane share of the run. Set 0 to test everything.
		MaxModelsPerProvider: 40,
		Proxy: ProxyConfig{
			RequestTimeout:         Duration{30 * time.Second},
			StreamFirstByteTimeout: Duration{30 * time.Second},
			StreamIdleTimeout:      Duration{60 * time.Second},
			MaxRetries:             2,
			MaxConcurrentRequests:  16,
			MaxRequestsPerMinute:   120,
			MaxRequestBodyBytes:    8 * 1024 * 1024,
			MaxResponsesBodyBytes:  2 * 1024 * 1024,
		},
	}
}

// LoadConfig reads a TOML config file. Missing fields keep their defaults.
// If the file doesn't exist, returns DefaultConfig.
func LoadConfig(path string) (*AppConfig, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read config: %w", err)
	}

	meta, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if keys := meta.Undecoded(); len(keys) > 0 {
		return nil, fmt.Errorf("unknown setting %s", keys[0])
	}
	if !cfg.SSLVerify {
		return nil, fmt.Errorf("ssl_verify must be true; configure private CA certificates by upstream host in tls_ca_files")
	}
	if cfg.CheckInterval.Duration <= 0 || cfg.Proxy.RequestTimeout.Duration <= 0 ||
		cfg.Proxy.StreamFirstByteTimeout.Duration <= 0 || cfg.Proxy.StreamIdleTimeout.Duration <= 0 || cfg.Proxy.MaxRetries < 0 {
		return nil, fmt.Errorf("check_interval and proxy timeouts must be positive, max_retries must be nonnegative")
	}

	// Clamp values that would break the runtime if mis-set. A zero
	// max_concurrency deadlocks the checker (unbuffered semaphore released only
	// by the same goroutine); a zero/negative retention_days makes Cleanup wipe
	// all history. Fall back to the documented defaults rather than honoring an
	// obviously invalid value.
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = DefaultConfig().MaxConcurrency
	}
	if cfg.RetentionDays < 1 {
		cfg.RetentionDays = DefaultConfig().RetentionDays
	}
	if cfg.RequestInterval.Duration < 0 {
		cfg.RequestInterval.Duration = 0
	}
	// A negative cap is meaningless; treat it as the explicit "no cap" value
	// rather than silently testing zero models per provider.
	if cfg.MaxModelsPerProvider < 0 {
		cfg.MaxModelsPerProvider = 0
	}

	return cfg, nil
}

// LoadProviders reads providers from a JSON file, deduplicating by hostname.
// Returns an empty slice (not nil) if the file doesn't exist.
func LoadProviders(path string) ([]provider.Provider, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []provider.Provider{}, nil
		}
		return nil, fmt.Errorf("read providers: %w", err)
	}

	var raw []provider.Provider
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse providers: %w", err)
	}

	// Deduplicate by hostname
	seen := make(map[string]int) // hostname -> index in result
	var providers []provider.Provider
	names := make(map[string]bool)
	for _, p := range raw {
		if !ValidBaseURL(p.BaseURL) || !provider.ValidName(p.Name) || p.APIKey == "" || !provider.ValidClientMode(p.ClientMode) {
			return nil, fmt.Errorf("invalid configuration for provider %q", p.Name)
		}
		host := strings.ToLower(extractHost(p.BaseURL))
		if idx, exists := seen[host]; exists {
			if providers[idx].Name != p.Name || providers[idx].EvidenceKey() != p.EvidenceKey() || (providers[idx].AccessToken != "" && p.AccessToken != "" && providers[idx].AccessToken != p.AccessToken) {
				return nil, fmt.Errorf("conflicting provider accounts on host %q", host)
			}
			// Merge: keep existing, absorb missing fields from duplicate.
			if p.AccessToken != "" && providers[idx].AccessToken == "" {
				providers[idx].AccessToken = p.AccessToken
			}
			if p.LastKnownQuota > 0 && providers[idx].LastKnownQuota == 0 {
				providers[idx].LastKnownQuota = p.LastKnownQuota
			}
			if p.ClientMode != "" && providers[idx].ClientMode == "" {
				providers[idx].ClientMode = p.ClientMode
			}
			if p.CodexUserAgent != "" && providers[idx].CodexUserAgent == "" {
				providers[idx].CodexUserAgent = p.CodexUserAgent
			}
			if p.CodexOriginator != "" && providers[idx].CodexOriginator == "" {
				providers[idx].CodexOriginator = p.CodexOriginator
			}
			if p.ClaudeCodeUserAgent != "" && providers[idx].ClaudeCodeUserAgent == "" {
				providers[idx].ClaudeCodeUserAgent = p.ClaudeCodeUserAgent
			}
			if p.AnthropicVersion != "" && providers[idx].AnthropicVersion == "" {
				providers[idx].AnthropicVersion = p.AnthropicVersion
			}
			if p.AnthropicBeta != "" && providers[idx].AnthropicBeta == "" {
				providers[idx].AnthropicBeta = p.AnthropicBeta
			}
			continue
		}
		name := strings.ToLower(p.Name)
		if names[name] {
			return nil, fmt.Errorf("duplicate provider name %q", p.Name)
		}
		names[name] = true
		seen[host] = len(providers)
		providers = append(providers, p)
	}

	// Dedup is applied in-memory only. A read must not mutate the file on disk;
	// persisting the deduped list is left to explicit writes (add/remove/edit).
	return providers, nil
}

func extractHost(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	return u.Hostname()
}

// SameHost checks if two base URLs point to the same hostname. Providers on the
// same host are treated as one station (same account/key/balance) even when
// their base paths differ (e.g. /v1 vs /v2) — see LoadProviders dedup.
func SameHost(a, b string) bool {
	return strings.EqualFold(extractHost(a), extractHost(b))
}

func ValidBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// SaveProviders writes providers to a JSON file with readable formatting.
func SaveProviders(path string, providers []provider.Provider) error {
	data, err := json.MarshalIndent(providers, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal providers: %w", err)
	}
	return AtomicWrite(path, append(data, '\n'), 0600)
}

// AtomicWrite writes a private file, fsyncs it, atomically renames it into place,
// and syncs the containing directory so the rename survives a power loss.
func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func SyncDirectory(path string) error { return syncDirectory(path) }
