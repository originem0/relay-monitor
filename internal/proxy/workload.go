package proxy

import (
	"bytes"
	"encoding/json"

	"relay-monitor/internal/provider"
)

// Extract only the user turn count. An unfamiliar wire shape must still pass
// through the proxy unchanged. In particular no input text enters a trace.
type inputTurns int

func (n *inputTurns) UnmarshalJSON(raw []byte) error {
	*n = 0
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		*n = 1
	case '[':
		dec := json.NewDecoder(bytes.NewReader(raw))
		if _, err := dec.Token(); err != nil {
			return nil
		}
		for dec.More() && int(*n) < provider.MaxProbeUserTurns {
			var item struct{ Role string }
			if err := dec.Decode(&item); err != nil {
				*n = 0
				return nil
			}
			if item.Role == "user" {
				*n = *n + 1
			}
		}
	}
	return nil
}

// Classify hosted tools for the existing retry policy and count local functions
// for the simulator in one pass over the tool list.
func (r proxyRequestMeta) toolProfile(format string, required bool) (hosted bool, workload *provider.ResponsesWorkload) {
	if format != "responses" || !hasTools(r.Tools) {
		return false, nil
	}
	// The fixture uses local functions with either automatic or required
	// selection. Hosted tools, tool_choice=none and restricted subsets are
	// different workloads.
	dec := json.NewDecoder(bytes.NewReader(r.Tools))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return false, nil
	}
	count := 0
	onlyFunctions := true
	for dec.More() {
		var tool struct{ Type string }
		if err := dec.Decode(&tool); err != nil {
			return false, nil
		}
		switch tool.Type {
		case "function":
			count = min(count+1, provider.MaxProbeFunctions)
		case "custom":
			onlyFunctions = false
		default:
			return true, nil
		}
	}
	choice := string(bytes.TrimSpace(r.ToolChoice))
	if !onlyFunctions || count == 0 || !r.Stream || r.Input == 0 || r.PreviousResponseID != "" ||
		(choice != "" && choice != "null" && choice != `"auto"` && !required) {
		return false, nil
	}
	return false, &provider.ResponsesWorkload{UserTurns: int(r.Input), FunctionTools: count}
}
