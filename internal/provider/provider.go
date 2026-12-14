// Package provider defines relay provider configuration and model filtering/identification.
package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"relay-monitor/internal/clientprofile"
)

// Provider holds the configuration for a single relay provider.
type Provider struct {
	Name                string  `json:"name"`
	BaseURL             string  `json:"base_url"`
	APIKey              string  `json:"api_key"`
	AccessToken         string  `json:"access_token,omitempty"`
	APIFormat           string  `json:"api_format,omitempty"`
	ClientMode          string  `json:"client_mode,omitempty"` // generic, codex, claude_code, or auto (CC/CX by model family)
	CodexUserAgent      string  `json:"codex_user_agent,omitempty"`
	CodexOriginator     string  `json:"codex_originator,omitempty"`
	ClaudeCodeUserAgent string  `json:"claude_code_user_agent,omitempty"`
	AnthropicVersion    string  `json:"anthropic_version,omitempty"`
	AnthropicBeta       string  `json:"anthropic_beta,omitempty"`
	Platform            string  `json:"platform,omitempty"`
	QuotaPerUSD         float64 `json:"quota_per_usd,omitempty"`
	LastKnownQuota      float64 `json:"last_known_quota,omitempty"`
	Pinned              bool    `json:"pinned,omitempty"`
	Note                string  `json:"note,omitempty"`
	Priority            float64 `json:"priority,omitempty"`     // routing multiplier: 0=default(1.0), 2.0=double score
	Disabled            bool    `json:"disabled,omitempty"`     // skip checks AND routing when true (full stop)
	RoutePaused         bool    `json:"route_paused,omitempty"` // skip routing only; keep probing so recovery stays monitored
	UseOutboundProxy    bool    `json:"use_outbound_proxy,omitempty"`

	ClientComparison ClientComparison `json:"client_comparison,omitzero"`
}

// ClientComparison is an operator's observation from an official client.
type ClientComparison struct {
	Client      string    `json:"client"`
	Model       string    `json:"model,omitempty"`
	Result      string    `json:"result"`
	RecordedAt  time.Time `json:"recorded_at"`
	EvidenceKey string    `json:"evidence_key"`
}

type outboundProxyKey struct{}

func WithOutboundProxy(ctx context.Context, enabled bool) context.Context {
	if UsesOutboundProxy(ctx) == enabled {
		return ctx
	}
	return context.WithValue(ctx, outboundProxyKey{}, enabled)
}

func UsesOutboundProxy(ctx context.Context) bool {
	enabled, _ := ctx.Value(outboundProxyKey{}).(bool)
	return enabled
}

const (
	ClientModeGeneric    = clientprofile.ModeGeneric
	ClientModeCodex      = clientprofile.ModeCodex
	ClientModeClaudeCode = clientprofile.ModeClaudeCode
	ClientModeAuto       = clientprofile.ModeAuto
)

// NormalizeClientMode keeps old provider files backward compatible: an empty
// value means the ordinary OpenAI-compatible client used before client modes
// were introduced.
func NormalizeClientMode(mode string) string {
	return clientprofile.NormalizeMode(mode)
}

func ValidClientMode(mode string) bool {
	return clientprofile.ValidMode(mode)
}

// ResolveClientMode resolves an auto CC/CX provider per model. These relays
// expose both families behind one key but enforce different wire protocols.
func ResolveClientMode(mode, modelID string) string {
	return clientprofile.ResolveMode(mode, modelID)
}

func (p Provider) ClientProfile() clientprofile.Config {
	return clientprofile.Config{
		Mode:                p.ClientMode,
		CodexUserAgent:      p.CodexUserAgent,
		CodexOriginator:     p.CodexOriginator,
		ClaudeCodeUserAgent: p.ClaudeCodeUserAgent,
		AnthropicVersion:    p.AnthropicVersion,
		AnthropicBeta:       p.AnthropicBeta,
	}
}

func (p Provider) QuotaUnit() float64 {
	if p.QuotaPerUSD > 0 {
		return p.QuotaPerUSD
	}
	return 500000
}

// EvidenceKey identifies the endpoint and account that produced a check.
// Display settings, priority, pause and the panel token do not change model evidence.
func (p Provider) EvidenceKey() string {
	format := p.APIFormat
	if format == "" {
		format = "chat"
	}
	profile := p.ClientProfile().WithMode(NormalizeClientMode(p.ClientMode))
	identity := []any{strings.TrimRight(p.BaseURL, "/"), p.APIKey, format, profile}
	if p.UseOutboundProxy {
		// The egress can change model availability. Keep direct sites' existing evidence keys.
		identity = append(identity, "outbound proxy")
	}
	b, _ := json.Marshal(identity)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func ValidName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 100 && name != "add" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\?#\r\n<>\"'`")
}

// Stored verdicts from earlier releases remain readable. The label describes
// the observed sample, not the upstream model's provenance.
func AssessmentLabel(verdict string) string {
	switch verdict {
	case "GENUINE":
		return "达到能力基线"
	case "PLAUSIBLE":
		return "接近能力基线"
	case "SUSPECTED DOWNGRADE", "SUSPECTED":
		return "低于能力基线"
	case "LIKELY FAKE":
		return "显著低于基线"
	case "IDENTITY MISMATCH", "MISMATCH":
		return "厂商自述不符"
	case "FAIL":
		return "门槛题未通过"
	case "NETWORK ERROR", "NETWORK ISSUES":
		return "证据不足"
	default:
		return verdict
	}
}

type ModelDemand struct {
	Requests            int
	Responses           int
	Streaming           int
	StreamTools         int
	RequiredStreamTools int
	Watched             bool
}

// ResponsesWorkload counts explicit user turns and declared functions. Counts
// saturate at the largest synthetic fixture the checker sends.
type ResponsesWorkload struct {
	UserTurns     int `json:"user_turns"`
	FunctionTools int `json:"function_tools"`
}

const (
	MaxProbeUserTurns = 3
	MaxProbeFunctions = 4
)

// vendorPattern maps a keyword (matched case-insensitively) to a vendor name.
type vendorPattern struct {
	keyword string
	vendor  string
}

// vendorPatterns is checked in order; first match wins.
var vendorPatterns = []vendorPattern{
	{"claudex", "Claude"},
	{"claude", "Claude"},
	{"cursor2-claude", "Claude"},
	{"sonnet", "Claude"},
	{"opus", "Claude"},
	{"haiku", "Claude"},
	{"gpt-", "GPT"},
	{"cursor2-gpt", "GPT"},
	{"gemini", "Gemini"},
	{"grok", "Grok"},
	{"deepseek", "DeepSeek"},
	{"glm", "GLM"},
	{"kimi", "Kimi"},
	{"qwen", "Qwen"},
	{"minimax", "MiniMax"},
	{"yi-", "Yi"},
	{"llama", "Meta"},
	{"mistral", "Mistral"},
}

// IdentifyVendor returns the vendor name for a model ID based on keyword matching.
// Returns "Other" if no pattern matches.
func IdentifyVendor(modelID string) string {
	low := strings.ToLower(modelID)
	for _, family := range []string{"o1", "o3", "o4"} {
		if low == family || strings.HasPrefix(low, family+"-") {
			return "GPT"
		}
	}
	for _, p := range vendorPatterns {
		if strings.Contains(low, p.keyword) {
			return p.vendor
		}
	}
	return "Other"
}

// skipExact is the set of model IDs to skip by exact match.
var skipExact = map[string]bool{
	"grok-imagine-1.0":       true,
	"grok-imagine-1.0-small": true,
}

// skipKeywords lists substrings that mark a model as non-chat (embeddings, TTS, image gen, etc.).
var skipKeywords = []string{
	"embed", "rerank", "tts", "whisper", "dall-e",
	"stable-diffusion", "midjourney", "suno", "kling", "imagine",
	// Some OpenAI-compatible catalogs omit kind metadata for non-chat models.
	// These observed model families have dedicated image, audio, vector,
	// decision, or safety interfaces and should not fail a chat probe.
	"gpt-image", "recraft", "kolors", "diffusion", "heygen",
	"bge-", "asr-", "decision", "decide", "-guard", "moderation",
}

// ShouldSkip returns true if the model should be excluded from testing
// (image/audio/embedding models that don't support chat).
func ShouldSkip(modelID string) bool {
	if skipExact[modelID] {
		return true
	}
	low := strings.ToLower(modelID)
	for _, kw := range skipKeywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
