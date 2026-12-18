package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/responsefmt"
)

type CapabilityProbe struct {
	ToolUse   *bool
	Streaming *bool
}

type ResponsesCapabilities struct {
	Basic     *bool
	ToolUse   *bool
	Streaming *bool
}

// ProbeToolUse tests if a model supports function calling / tool use.
func ProbeToolUse(ctx context.Context, client *http.Client, baseURL, apiKey, modelID, apiFormat string, profile clientprofile.Config) *bool {
	mode := profile.ModeFor(modelID)
	if mode == clientprofile.ModeClaudeCode {
		return probeAnthropicToolUse(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
	}
	if mode == clientprofile.ModeCodex || apiFormat == "responses" {
		return probeResponsesToolUse(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
	}
	return probeChatToolUse(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
}

// ProbeStreaming tests if a model supports streaming responses.
func ProbeStreaming(ctx context.Context, client *http.Client, baseURL, apiKey, modelID, apiFormat string, profile clientprofile.Config) *bool {
	mode := profile.ModeFor(modelID)
	if mode == clientprofile.ModeClaudeCode {
		return probeAnthropicStreaming(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
	}
	if mode == clientprofile.ModeCodex || apiFormat == "responses" {
		return probeResponsesStreaming(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
	}
	return probeChatStreaming(ctx, client, baseURL, apiKey, modelID, profile.WithMode(mode))
}

// ProbeCapabilities tests both tool_use and streaming for a chat-format model.
func ProbeCapabilities(ctx context.Context, client *http.Client, baseURL, apiKey, modelID, apiFormat string, profile clientprofile.Config) CapabilityProbe {
	streaming := ProbeStreaming(ctx, client, baseURL, apiKey, modelID, apiFormat, profile)
	waitInterval(ctx, time.Second) // Brief pause between probes
	toolUse := ProbeToolUse(ctx, client, baseURL, apiKey, modelID, apiFormat, profile)
	return CapabilityProbe{
		ToolUse:   toolUse,
		Streaming: streaming,
	}
}

// ProbeResponsesCapabilities probes /responses support more precisely than a single boolean.
func ProbeResponsesCapabilities(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config, streamDemand bool) ResponsesCapabilities {
	mode := profile.ModeFor(modelID)
	profile = profile.WithMode(mode)
	basic, streamOnly := probeResponsesBasic(ctx, client, baseURL, apiKey, modelID, profile)
	if basic == nil {
		return ResponsesCapabilities{}
	}
	if !*basic {
		caps := ResponsesCapabilities{Basic: basic}
		if streamDemand || streamOnly {
			caps.Streaming = probeResponsesStreaming(ctx, client, baseURL, apiKey, modelID, profile)
		}
		return caps
	}

	waitInterval(ctx, time.Second)
	streaming := probeResponsesStreaming(ctx, client, baseURL, apiKey, modelID, profile)
	waitInterval(ctx, time.Second)
	toolUse := probeResponsesToolUse(ctx, client, baseURL, apiKey, modelID, profile)

	return ResponsesCapabilities{
		Basic:     basic,
		ToolUse:   toolUse,
		Streaming: streaming,
	}
}

func probeChatToolUse(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	payload, _ := json.Marshal(map[string]any{
		"model":    modelID,
		"messages": []map[string]string{{"role": "user", "content": "What is the weather in Beijing?"}},
		"tools": []map[string]any{
			{
				"type": "function",
				"function": map[string]any{
					"name":        "get_weather",
					"description": "Get weather for a city",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"city": map[string]string{"type": "string"},
						},
						"required": []string{"city"},
					},
				},
			},
		},
		"tool_choice": "required",
		"max_tokens":  200,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return classifyCapabilityStatus(resp.StatusCode)
	}

	body, tooLarge, err := readLimited(resp.Body)
	if err != nil || tooLarge {
		return nil
	}

	var result map[string]any
	if json.Unmarshal(body, &result) != nil {
		return boolPtr(false)
	}

	choices, _ := result["choices"].([]any)
	if len(choices) == 0 {
		return boolPtr(false)
	}
	first, _ := choices[0].(map[string]any)
	msg, _ := first["message"].(map[string]any)
	toolCalls, exists := msg["tool_calls"]
	if !exists {
		return boolPtr(false)
	}
	calls, _ := toolCalls.([]any)
	for _, raw := range calls {
		c, _ := raw.(map[string]any)
		fn, _ := c["function"].(map[string]any)
		var args struct{ City string }
		if strVal(c, "id") != "" && strVal(fn, "name") == "get_weather" && json.Unmarshal([]byte(strVal(fn, "arguments")), &args) == nil && args.City != "" {
			return boolPtr(true)
		}
	}
	return boolPtr(false)
}

func probeChatStreaming(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	payload, _ := json.Marshal(map[string]any{
		"model":      modelID,
		"messages":   []map[string]string{{"role": "user", "content": "Say hello"}},
		"stream":     true,
		"max_tokens": 50,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return classifyCapabilityStatus(resp.StatusCode)
	}

	return completedStream(resp, "chat")
}

func probeResponsesBasic(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) (*bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/responses"
	payload, _ := json.Marshal(map[string]any{
		"model": modelID,
		"input": "Say hello in one short sentence.",
		"store": false,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _, _ := readLimited(resp.Body)
		if isStreamOnlyRejection(resp.StatusCode, string(body)) {
			return boolPtr(false), true
		}
		return classifyCapabilityStatus(resp.StatusCode), false
	}

	body, tooLarge, err := readLimited(resp.Body)
	if err != nil || tooLarge {
		return nil, false
	}

	facts, err := responsefmt.InspectPayload(body, false)
	if err != nil {
		return boolPtr(false), false
	}
	return boolPtr(facts.OutputItems > 0), false
}

func probeResponsesToolUse(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/responses"
	payload, _ := json.Marshal(map[string]any{
		"model": modelID,
		"input": "What is the weather in Beijing?",
		"tools": []map[string]any{
			{
				"type":        "function",
				"name":        "get_weather",
				"description": "Get weather for a city",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"city": map[string]string{"type": "string"},
					},
					"required":             []string{"city"},
					"additionalProperties": false,
				},
			},
		},
		"tool_choice": "required",
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return classifyCapabilityStatus(resp.StatusCode)
	}

	body, tooLarge, err := readLimited(resp.Body)
	if err != nil || tooLarge {
		return nil
	}

	if _, err := responsefmt.InspectPayload(body, true); err != nil {
		return boolPtr(false)
	}
	var sample struct{ Output []probeCall }
	if json.Unmarshal(body, &sample) != nil {
		return boolPtr(false)
	}
	for _, call := range sample.Output {
		var args struct{ City string }
		if call.Name == "get_weather" && call.CallID != "" && json.Unmarshal([]byte(call.Arguments), &args) == nil && args.City != "" {
			return boolPtr(true)
		}
	}
	return boolPtr(false)
}

func probeResponsesStreaming(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	_, ok := responsesSample(ctx, client, baseURL, apiKey, modelID, "Say hello", profile, withoutTools)
	return ok
}

func probeAnthropicToolUse(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/messages"
	payload, _ := json.Marshal(map[string]any{
		"model":      modelID,
		"max_tokens": 128,
		"messages":   []map[string]string{{"role": "user", "content": "What is the weather in Beijing?"}},
		"tools": []map[string]any{{
			"name":        "get_weather",
			"description": "Get weather for a city",
			"input_schema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"city": map[string]string{"type": "string"}},
				"required":   []string{"city"},
			},
		}},
		"tool_choice": map[string]string{"type": "tool", "name": "get_weather"},
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return classifyCapabilityStatus(resp.StatusCode)
	}

	body, tooLarge, err := readLimited(resp.Body)
	if err != nil || tooLarge {
		return nil
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	if json.Unmarshal(body, &result) != nil {
		return boolPtr(false)
	}
	for _, item := range result.Content {
		if item.Type == "tool_use" {
			return boolPtr(true)
		}
	}
	return boolPtr(false)
}

func probeAnthropicStreaming(ctx context.Context, client *http.Client, baseURL, apiKey, modelID string, profile clientprofile.Config) *bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	url := strings.TrimRight(baseURL, "/") + "/messages"
	payload, _ := json.Marshal(map[string]any{
		"model":      modelID,
		"max_tokens": 32,
		"messages":   []map[string]string{{"role": "user", "content": "Say hello"}},
		"stream":     true,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	profile.ApplyHeaders(req, modelID)

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return classifyCapabilityStatus(resp.StatusCode)
	}
	return completedStream(resp, "anthropic")
}

func classifyCapabilityStatus(statusCode int) *bool {
	switch {
	case statusCode == http.StatusBadRequest,
		statusCode == http.StatusNotFound,
		statusCode == http.StatusMethodNotAllowed,
		statusCode == http.StatusUnsupportedMediaType,
		statusCode == http.StatusUnprocessableEntity:
		return boolPtr(false)
	case statusCode == http.StatusUnauthorized,
		statusCode == http.StatusForbidden,
		statusCode == http.StatusRequestTimeout,
		statusCode == http.StatusConflict,
		statusCode == http.StatusTooEarly,
		statusCode == http.StatusTooManyRequests,
		statusCode >= 500:
		return nil
	default:
		return nil
	}
}

func boolPtr(v bool) *bool {
	b := v
	return &b
}
