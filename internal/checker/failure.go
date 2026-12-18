package checker

import "strings"

type failureScope uint8

const (
	failureModel failureScope = iota
	failureClientProfile
	failureProviderAccount
)

// classifyModelFailure keeps model permissions, client identity restrictions,
// and account-wide credential or billing failures from being treated alike.
func classifyModelFailure(status int, message string) (failureScope, bool) {
	low := strings.ToLower(message)
	switch status {
	case 401:
		if strings.Contains(low, "model") && (strings.Contains(low, "permission") || strings.Contains(low, "authorized") || strings.Contains(low, "not entitled")) {
			return failureModel, false
		}
		if strings.Contains(low, "unauthorized client") || strings.Contains(low, "client detected") {
			return failureClientProfile, false
		}
		return failureProviderAccount, strings.Contains(low, "invalid token") || strings.Contains(low, "invalid api key") || strings.Contains(low, "expired token")
	case 402:
		if strings.Contains(low, "model") && (strings.Contains(low, "unavailable") || strings.Contains(low, "not allowed") || strings.Contains(low, "not entitled")) {
			return failureModel, false
		}
		if strings.Contains(low, "balance is empty") || strings.Contains(low, "insufficient credits") || strings.Contains(low, "insufficient balance") || strings.Contains(low, "account quota exceeded") {
			return failureProviderAccount, false
		}
		return failureModel, false
	case 403:
		if strings.Contains(low, "banned") || strings.Contains(low, "被封") || strings.Contains(low, "account disabled") || strings.Contains(low, "account suspended") ||
			strings.Contains(low, "insufficient quota") || strings.Contains(low, "额度不足") || strings.Contains(low, "credit limit") {
			return failureProviderAccount, true
		}
		if strings.Contains(low, "group") && (strings.Contains(low, "not available") || strings.Contains(low, "not enabled")) {
			return failureProviderAccount, false
		}
		if (strings.Contains(low, "client") || strings.Contains(low, "cli")) &&
			(strings.Contains(low, "version") || strings.Contains(low, "identity") || strings.Contains(low, "profile")) {
			return failureClientProfile, false
		}
		return failureModel, false
	case 429:
		if strings.Contains(low, "model") || strings.Contains(low, "per-model") || strings.Contains(low, "单模型") {
			return failureModel, false
		}
		return failureProviderAccount, false
	default:
		return failureModel, false
	}
}

func statusFromDiagnostic(message string) int {
	switch {
	case strings.Contains(message, "Auth failed (401)"), strings.HasPrefix(message, "HTTP 401"):
		return 401
	case strings.Contains(message, "Payment required (402)"), strings.HasPrefix(message, "HTTP 402"):
		return 402
	case strings.Contains(message, "Permission denied (403)"), strings.HasPrefix(message, "HTTP 403"):
		return 403
	case strings.Contains(message, "Rate limited (429)"), strings.HasPrefix(message, "HTTP 429"):
		return 429
	}
	return 0
}

// isStreamOnlyRejection identifies upstream policy errors that explicitly reject
// non-streaming calls and require stream=true (often returned as HTTP 403).
func isStreamOnlyRejection(status int, message string) bool {
	if status != 400 && status != 403 && status != 422 {
		return false
	}
	low := strings.ToLower(message)
	return strings.Contains(low, "stream=true") ||
		strings.Contains(low, "stream must be true") ||
		strings.Contains(low, "stream required") ||
		strings.Contains(low, "streaming only") ||
		strings.Contains(low, "only supports streaming") ||
		strings.Contains(low, "only support streaming") ||
		strings.Contains(low, "仅支持流式") ||
		strings.Contains(low, "不支持非流式")
}
