package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"relay-monitor/internal/provider"
)

func TestTypicalResponsesWorkloadUsesMatchingJointCounts(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "sample.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	var rows []TraceRow
	add := func(model, detail string, n int, dt time.Duration) {
		for range n {
			rows = append(rows, TraceRow{TraceID: fmt.Sprint("r", len(rows)), Model: model, Endpoint: "responses", Stream: true, HasTools: true, ReceivedAt: now.Add(dt), FinalStatus: "ok", DetailJSON: []byte(detail)})
		}
	}
	add("m", `{"tool_required":false,"responses_workload":{"user_turns":3,"function_tools":1}}`, 3, 0)
	add("m", `{"tool_required":false,"responses_workload":{"user_turns":1,"function_tools":4}}`, 2, 0)
	add("m", `{"tool_required":true,"responses_workload":{"user_turns":2,"function_tools":3}}`, 4, 0)
	add("m", `{"tool_required":false,"responses_workload":{"user_turns":1,"function_tools":4}}`, 5, -8*24*time.Hour)
	add("m", `{"tool_required":false,"responses_workload":{"user_turns":9,"function_tools":99}}`, 10, 0)
	add("m", `{"tool_required":false}`, 2, 0)
	add("m", `bad legacy row`, 1, 0)
	add("other", `{"tool_required":false,"responses_workload":{"user_turns":1,"function_tools":4}}`, 4, 0)
	if err := st.InsertTraces(rows); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model                 string
		required              bool
		turns, tools, matches int
	}{{"m", false, 3, 1, 3}, {"m", true, 2, 3, 4}, {"new", false, 2, 2, 0}} {
		shape, n, err := st.TypicalResponsesWorkload(tc.model, tc.required)
		if err != nil || shape != (provider.ResponsesWorkload{UserTurns: tc.turns, FunctionTools: tc.tools}) || n != tc.matches {
			t.Fatalf("shape %+v matched %d err %v", shape, n, err)
		}
	}
}
