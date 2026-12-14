package checker

import (
	"net/http"
	"strings"
	"testing"
)

func TestClassifyModelFailureByUpstreamDetail(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		message   string
		wantScope failureScope
		wantClear bool
	}{
		{"invalid API token is account-scoped", 401, "Auth failed (401): Invalid token", failureProviderAccount, true},
		{"required token type stops site", 401, "valid ModelScope token is required", failureProviderAccount, false},
		{"client identity is profile scoped", 401, "unauthorized client detected", failureClientProfile, false},
		{"model permission is model scoped", 401, "model access is unauthorized", failureModel, false},
		{"empty account balance is account-scoped", 402, "Your balance is empty", failureProviderAccount, false},
		{"model payment denial is model scoped", 402, "payment required for model", failureModel, false},
		{"account ban clears snapshot", 403, "User has been banned", failureProviderAccount, true},
		{"group restriction is account-scoped", 403, "group not available for this key", failureProviderAccount, false},
		{"client version issue is profile scoped", 403, "Codex CLI version is too old", failureClientProfile, false},
		{"model permission stays model scoped", 403, "model is not allowed", failureModel, false},
		{"account rate limit is account-scoped", 429, "Rate limited, retry later", failureProviderAccount, false},
		{"model rate limit stays model scoped", 429, "Per-model rate limit exceeded", failureModel, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scope, clear := classifyModelFailure(test.status, test.message)
			if scope != test.wantScope || clear != test.wantClear {
				t.Fatalf("classifyModelFailure = (%v,%v), want (%v,%v)", scope, clear, test.wantScope, test.wantClear)
			}
		})
	}
}

func TestDiagnoseErrorAddsActionableCauseAndRetryDelay(t *testing.T) {
	for _, test := range []struct {
		code int
		body string
		want string
	}{
		{http.StatusUnauthorized, "{\"error\":{\"message\":\"Invalid token\"}}", "密钥无效"},
		{http.StatusPaymentRequired, "{\"error\":{\"message\":\"Insufficient credits\"}}", "余额或额度不足"},
		{http.StatusForbidden, "{\"error\":{\"message\":\"User has been banned\"}}", "账号已被封禁"},
		{http.StatusTooManyRequests, "{\"error\":{\"message\":\"Too many requests\"}}", "频率、并发或账号用量"},
	} {
		got := DiagnoseError(test.code, test.body, "sk-test")
		if !strings.Contains(got, test.want) {
			t.Errorf("DiagnoseError(%d) = %q, want cause %q", test.code, got, test.want)
		}
	}
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"12"}}}
	if got := diagnoseResponse(resp, "Too many requests", "sk-test"); !strings.Contains(got, "Retry-After=12") {
		t.Fatalf("429 diagnostic omitted Retry-After: %q", got)
	}
}
