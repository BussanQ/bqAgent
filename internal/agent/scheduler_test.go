package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"bqagent/internal/tools"
)

func TestToolAccessDefaultsToSerial(t *testing.T) {
	app := &Agent{}
	for _, name := range []string{"memory", "mem_save", "install_skill", "mcp_test", "future_tool", "consult_group_agent"} {
		if !app.hasSpecialToolCalls([]ToolCall{{Function: FunctionCall{Name: name}}, {Function: FunctionCall{Name: "grep"}}}) {
			t.Fatal(name)
		}
	}
	if app.hasSpecialToolCalls([]ToolCall{{Function: FunctionCall{Name: "grep"}}, {Function: FunctionCall{Name: "read_file"}}}) {
		t.Fatal("reads serialized")
	}
}

func TestReadBatchLimitsStartsAndPairsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var started atomic.Int32
	app := NewWithOptions(&stubClient{}, "test", Options{Functions: map[string]tools.Function{
		"read_file": func(ctx context.Context, _ map[string]any) (string, error) {
			if started.Add(1) == maxParallelTools {
				cancel()
			}
			<-ctx.Done()
			return "", ctx.Err()
		},
	}})
	calls := make([]ToolCall, 1000)
	for i := range calls {
		calls[i] = ToolCall{ID: fmt.Sprint(i), Function: FunctionCall{Name: "read_file", Arguments: "{}"}}
	}
	results := app.runReadBatch(ctx, calls)
	if started.Load() != maxParallelTools || len(results) != len(calls) {
		t.Fatalf("started %d results %d", started.Load(), len(results))
	}
	for i, result := range results {
		if !strings.Contains(result.content, "canceled") {
			t.Fatalf("unpaired result %d %+v", i, result)
		}
	}
}
