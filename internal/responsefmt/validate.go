package responsefmt

import (
	"encoding/json"
	"fmt"
)

type PayloadFacts struct {
	OutputItems     int
	HasOutput       bool
	HasFunctionCall bool
}

type StreamEventFacts struct {
	ResponseID      string
	HasOutput       bool
	Completed       bool
	HasFunctionCall bool
}

func ValidatePayload(body []byte, requireToolCall bool) error {
	_, err := InspectPayload(body, requireToolCall)
	return err
}

func InspectPayload(body []byte, requireToolCall bool) (PayloadFacts, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return PayloadFacts{}, fmt.Errorf("invalid JSON: %w", err)
	}

	return inspectOutput(payload, requireToolCall)
}

func inspectOutput(payload map[string]any, requireToolCall bool) (PayloadFacts, error) {
	status, _ := payload["status"].(string)
	if payload["error"] != nil || status == "failed" || status == "cancelled" {
		return PayloadFacts{}, fmt.Errorf("upstream response status %q", status)
	}
	outputVal, ok := payload["output"]
	if !ok {
		return PayloadFacts{}, fmt.Errorf("missing output field")
	}
	output, ok := outputVal.([]any)
	if !ok {
		return PayloadFacts{}, fmt.Errorf("output is not an array")
	}

	if len(output) == 0 && status != "queued" && status != "in_progress" && status != "incomplete" {
		return PayloadFacts{}, fmt.Errorf("empty response output")
	}
	facts := PayloadFacts{OutputItems: len(output)}
	for i, itemVal := range output {
		hasFunctionCall, err := validateOutputItem(itemVal, "output", i)
		if err != nil {
			return PayloadFacts{}, err
		}
		item, _ := itemVal.(map[string]any)
		if hasFunctionCall {
			if !isCompleteTool(item) {
				return PayloadFacts{}, fmt.Errorf("incomplete tool call in output")
			}
			facts.HasFunctionCall = true
		}
		facts.HasOutput = facts.HasOutput || meaningfulItem(item)
	}

	if !facts.HasOutput && !facts.HasFunctionCall && status != "incomplete" && status != "queued" && status != "in_progress" {
		return PayloadFacts{}, fmt.Errorf("response has no output content")
	}
	if requireToolCall && !facts.HasFunctionCall && status != "queued" && status != "in_progress" && status != "incomplete" {
		return PayloadFacts{}, fmt.Errorf("required tool call missing from output")
	}
	return facts, nil
}

func isCompleteTool(item map[string]any) bool {
	name, _ := item["name"].(string)
	id, _ := item["call_id"].(string)
	switch item["type"] {
	case "function_call":
		args, _ := item["arguments"].(string)
		return name != "" && id != "" && json.Valid([]byte(args))
	case "custom_tool_call":
		_, input := item["input"].(string)
		return name != "" && id != "" && input
	default:
		return item["status"] != "failed"
	}
}

func meaningfulItem(item map[string]any) bool {
	typ, _ := item["type"].(string)
	if typ == "message" {
		parts, _ := item["content"].([]any)
		for _, p := range parts {
			part, _ := p.(map[string]any)
			if txt, _ := part["text"].(string); txt != "" {
				return true
			}
			if txt, _ := part["refusal"].(string); txt != "" {
				return true
			}
			if part["type"] == "output_audio" || part["type"] == "output_image" {
				return true
			}
		}
		return false
	}
	// Reasoning alone has no user-visible result. Other typed output items
	// include tool and approval records consumed directly by Responses clients.
	return typ != "" && typ != "reasoning"
}

func ValidateStreamEvent(body []byte) (StreamEventFacts, error) {
	var event map[string]any
	if err := json.Unmarshal(body, &event); err != nil {
		return StreamEventFacts{}, fmt.Errorf("invalid stream JSON: %w", err)
	}

	eventType, _ := event["type"].(string)
	if eventType == "" {
		return StreamEventFacts{}, fmt.Errorf("stream event missing type")
	}
	if isUpstreamErrorEvent(eventType) {
		return StreamEventFacts{}, fmt.Errorf("%w: %s", ErrUpstreamEvent, streamErrorMessage(event))
	}

	facts := StreamEventFacts{Completed: eventType == "response.completed"}
	if eventType == "response.incomplete" {
		return facts, ErrIncomplete
	}
	if resp, ok := event["response"].(map[string]any); ok {
		facts.ResponseID, _ = resp["id"].(string)
		if status, _ := resp["status"].(string); facts.Completed && status != "" && status != "completed" {
			return facts, fmt.Errorf("invalid completed response status %q", status)
		}
	}
	if facts.Completed {
		if resp, ok := event["response"].(map[string]any); ok {
			if _, hasOutput := resp["output"]; hasOutput {
				out, err := inspectOutput(resp, false)
				// Streaming relays sometimes send output only in earlier events.
				list, _ := resp["output"].([]any)
				if err != nil && (list == nil || len(list) > 0 || resp["error"] != nil) {
					return facts, err
				}
				facts.HasOutput = out.HasOutput
				facts.HasFunctionCall = out.HasFunctionCall
			}
		}
	}
	if delta, _ := event["delta"].(string); delta != "" && (eventType == "response.output_text.delta" || eventType == "response.refusal.delta") {
		facts.HasOutput = true
	}
	if text, _ := event["text"].(string); text != "" && eventType == "response.output_text.done" {
		facts.HasOutput = true
	}
	if eventType == "response.output_item.done" {
		item, _ := event["item"].(map[string]any)
		if item == nil {
			item, _ = event["output_item"].(map[string]any)
		}
		facts.HasOutput = meaningfulItem(item)
	}
	for _, key := range []string{"item", "output_item"} {
		if raw, ok := event[key]; ok {
			hasFunctionCall, err := validateOutputItem(raw, key, -1)
			if err != nil {
				return StreamEventFacts{}, err
			}
			if hasFunctionCall && eventType == "response.output_item.done" {
				item, _ := raw.(map[string]any)
				facts.HasFunctionCall = isCompleteTool(item) || facts.HasFunctionCall
			}
		}
	}
	for _, key := range []string{"part", "content_part"} {
		if raw, ok := event[key]; ok {
			if err := validatePart(raw, key, key, -1, -1); err != nil {
				return StreamEventFacts{}, err
			}
		}
	}

	switch eventType {
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta":
		if _, ok := event["delta"].(string); !ok {
			return StreamEventFacts{}, fmt.Errorf("%s missing delta", eventType)
		}
	case "response.output_text.done", "response.refusal.done":
		// Some OpenAI-compatible relays omit the redundant final text field on
		// *.done events and rely on prior deltas or the later output_item.done.
		// Treat a missing field as acceptable, but still reject wrong types.
		if raw, exists := event["text"]; exists {
			if _, ok := raw.(string); !ok {
				return StreamEventFacts{}, fmt.Errorf("%s text is not a string", eventType)
			}
		}
	case "response.function_call_arguments.done":
		if raw, exists := event["arguments"]; exists {
			if _, ok := raw.(string); !ok {
				return StreamEventFacts{}, fmt.Errorf("%s arguments is not a string", eventType)
			}
		}
	}

	return facts, nil
}

func isUpstreamErrorEvent(eventType string) bool {
	switch eventType {
	case "error", "response.error", "response.failed":
		return true
	default:
		return false
	}
}

func streamErrorMessage(event map[string]any) string {
	if raw, ok := event["error"]; ok {
		switch v := raw.(type) {
		case string:
			if v != "" {
				return v
			}
		case map[string]any:
			if msg, _ := v["message"].(string); msg != "" {
				return msg
			}
			if typ, _ := v["type"].(string); typ != "" {
				return typ
			}
		}
	}
	if msg, _ := event["message"].(string); msg != "" {
		return msg
	}
	return "unknown upstream error"
}

func validateOutputItem(raw any, field string, index int) (bool, error) {
	item, ok := raw.(map[string]any)
	if !ok {
		if index >= 0 {
			return false, fmt.Errorf("%s[%d] is not an object", field, index)
		}
		return false, fmt.Errorf("%s is not an object", field)
	}

	itemType, _ := item["type"].(string)
	if itemType == "" {
		if index >= 0 {
			return false, fmt.Errorf("%s[%d] missing type", field, index)
		}
		return false, fmt.Errorf("%s missing type", field)
	}

	hasFunctionCall := false
	switch itemType {
	case "function_call", "custom_tool_call", "web_search_call", "file_search_call", "code_interpreter_call", "computer_call", "image_generation_call", "mcp_call", "local_shell_call", "shell_call", "apply_patch_call":
		hasFunctionCall = true
	}
	if itemType == "function_call" {
		if name, _ := item["name"].(string); name == "" {
			if index >= 0 {
				return false, fmt.Errorf("%s[%d] function_call missing name", field, index)
			}
			return false, fmt.Errorf("%s function_call missing name", field)
		}
	}
	if err := validateParts(item["content"], field, index, "content"); err != nil {
		return false, err
	}
	if err := validateParts(item["summary"], field, index, "summary"); err != nil {
		return false, err
	}
	return hasFunctionCall, nil
}

func validateParts(raw any, field string, index int, child string) error {
	if raw == nil {
		return nil
	}
	parts, ok := raw.([]any)
	if !ok {
		if index >= 0 {
			return fmt.Errorf("%s[%d].%s is not an array", field, index, child)
		}
		return fmt.Errorf("%s.%s is not an array", field, child)
	}
	for partIndex, partVal := range parts {
		partField := child
		if index < 0 {
			partField = field
		}
		if err := validatePart(partVal, field, partField, index, partIndex); err != nil {
			return err
		}
	}
	return nil
}

func validatePart(raw any, field string, child string, index int, partIndex int) error {
	part, ok := raw.(map[string]any)
	if !ok {
		switch {
		case index >= 0 && partIndex >= 0:
			return fmt.Errorf("%s[%d].%s[%d] is not an object", field, index, child, partIndex)
		case partIndex >= 0:
			return fmt.Errorf("%s[%d] is not an object", child, partIndex)
		default:
			return fmt.Errorf("%s is not an object", field)
		}
	}

	partType, _ := part["type"].(string)
	if partType == "" {
		switch {
		case index >= 0 && partIndex >= 0:
			return fmt.Errorf("%s[%d].%s[%d] missing type", field, index, child, partIndex)
		case partIndex >= 0:
			return fmt.Errorf("%s[%d] missing type", child, partIndex)
		default:
			return fmt.Errorf("%s missing type", field)
		}
	}

	switch partType {
	case "output_text", "input_text", "text", "summary_text":
		if _, ok := part["text"].(string); !ok {
			switch {
			case index >= 0 && partIndex >= 0:
				return fmt.Errorf("%s[%d].%s[%d] missing text", field, index, child, partIndex)
			case partIndex >= 0:
				return fmt.Errorf("%s[%d] missing text", child, partIndex)
			default:
				return fmt.Errorf("%s missing text", field)
			}
		}
	}
	return nil
}
