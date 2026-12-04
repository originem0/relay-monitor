package responsefmt

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const MaxEventBytes = 4 << 20

var ErrToolMissing = errors.New("required tool call missing from streamed response")
var ErrIncomplete = errors.New("upstream response incomplete")
var ErrUpstreamEvent = errors.New("upstream error event")
var ErrEventTooLarge = errors.New("upstream SSE event exceeds size limit")

// ReadEvents delivers complete SSE blocks. A callback stops at a protocol
// terminal event; a clean transport EOF without such an event is incomplete.
func ReadEvents(r io.Reader, visit func(block, data string) (bool, error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), MaxEventBytes+1)
	var block, data strings.Builder
	dataLines := 0
	flush := func() (bool, error) {
		done, err := visit(block.String(), data.String())
		block.Reset()
		data.Reset()
		dataLines = 0
		return done, err
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if block.Len() > 0 {
				done, err := flush()
				if done || err != nil {
					return err
				}
			}
			continue
		}
		if block.Len()+len(line)+1 > MaxEventBytes {
			return ErrEventTooLarge
		}
		block.WriteString(line)
		block.WriteByte('\n')
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			if dataLines > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(value, " "))
			dataLines++
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if block.Len() > 0 {
		done, err := flush()
		if done || err != nil {
			return err
		}
	}
	return io.ErrUnexpectedEOF
}

type StreamState struct {
	ResponseID  string
	Format      string
	RequireTool bool
	HasOutput   bool
	HasTool     bool
}

func (s *StreamState) Observe(data string) (bool, error) {
	if data == "" {
		return false, nil
	}
	terminal := strings.TrimSpace(data) == "[DONE]"
	if !terminal {
		switch s.Format {
		case "responses":
			facts, err := ValidateStreamEvent([]byte(data))
			if err != nil {
				return false, err
			}
			if facts.ResponseID != "" {
				s.ResponseID = facts.ResponseID
			}
			s.HasTool = s.HasTool || facts.HasFunctionCall
			s.HasOutput = s.HasOutput || facts.HasOutput
			terminal = facts.Completed
		case "chat":
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content      string
						ToolCalls    []json.RawMessage `json:"tool_calls"`
						FunctionCall json.RawMessage   `json:"function_call"`
						Refusal      string
						Audio        json.RawMessage
					}
				}
				Usage json.RawMessage
				Error json.RawMessage
			}
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				return false, err
			}
			if (len(chunk.Choices) == 0 && len(chunk.Usage) == 0) || len(chunk.Error) > 0 && string(chunk.Error) != "null" {
				return false, errors.New("invalid chat stream chunk")
			}
			for _, c := range chunk.Choices {
				s.HasTool = s.HasTool || len(c.Delta.ToolCalls) > 0 || len(c.Delta.FunctionCall) > 0
				s.HasOutput = s.HasOutput || c.Delta.Content != "" || c.Delta.Refusal != "" || len(c.Delta.Audio) > 0
			}
		case "anthropic":
			var e struct {
				Type         string
				Delta        struct{ Text string }
				ContentBlock struct{ Type, Text string } `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				return false, err
			}
			if e.Type == "" || e.Type == "error" {
				return false, errors.New("invalid messages stream event")
			}
			s.HasOutput = s.HasOutput || e.Delta.Text != "" || e.ContentBlock.Text != ""
			s.HasTool = s.HasTool || e.ContentBlock.Type == "tool_use"
			terminal = e.Type == "message_stop"
		default:
			return false, fmt.Errorf("unknown stream format %q", s.Format)
		}
	}
	if terminal {
		if s.RequireTool && !s.HasTool {
			return false, ErrToolMissing
		}
		if !s.HasOutput && !s.HasTool {
			return false, errors.New("stream ended without output")
		}
	}
	return terminal, nil
}
