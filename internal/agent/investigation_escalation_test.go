package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func decisionResponse(action string) AssistantMessage {
	data, _ := json.Marshal(investigationDecision{Action: action, Facts: "a.go:1 confirms the entry point", Deliverable: "fix the handler", NextStep: "edit a.go and run its focused test", Blocker: "need the handler signature", Report: "已确认入口；其余工作尚未完成。"})
	return AssistantMessage{Content: string(data)}
}

func investigationResponses(n int) []AssistantMessage {
	var responses []AssistantMessage
	for i := 0; i < n; i++ {
		call := investigationTestCall("read_file", map[string]any{"path": fmt.Sprintf("%d.go", i)})
		call.ID = fmt.Sprintf("read-%d", i)
		responses = append(responses, AssistantMessage{Content: "I will implement next.", ToolCalls: []ToolCall{call}})
	}
	return responses
}

func TestInvestigationEscalationDecisionRestoresTools(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			client := &stubClient{responses: investigationResponses(21)}
			edit := investigationTestCall("edit_file", map[string]any{"path": "a.go", "old_string": "old", "new_string": "new"})
			edit.ID = "edit"
			decision := AssistantMessage{Content: `{"action":"implement","facts":"a.go:1 handles <tool_call> and </tool_call>","deliverable":"fix the handler","next_step":"edit a.go and run its focused test","blocker":"","report":"confirmed"}`}
			client.responses = append(client.responses, decision, AssistantMessage{ToolCalls: []ToolCall{edit}}, AssistantMessage{Content: "done"})
			reads, edits := 0, 0
			recorder := &capturingRecorder{}
			app := NewWithOptions(client, "test", Options{Stream: stream, Context: ContextConfig{Enabled: false}, Recorder: recorder, Functions: map[string]tools.Function{
				"read_file": func(context.Context, map[string]any) (string, error) { reads++; return "source", nil },
				"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
			}})
			result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix handler"}}, 30)
			if err != nil || result.Reply != "done" || reads != 21 || edits != 1 {
				t.Fatalf("result=%+v err=%v reads=%d edits=%d", result, err, reads, edits)
			}
			for i, opt := range client.options {
				if opt.DisableTools != (i == 21) {
					t.Fatalf("request %d DisableTools=%v", i, opt.DisableTools)
				}
			}
			for _, history := range [][]map[string]any{result.Messages, recorder.recorded, client.messages[22]} {
				found := false
				for _, m := range history {
					if strings.Contains(contentText(m["content"]), "调查结论：a.go:1 handles <tool_call> and </tool_call>") {
						found = true
					}
				}
				if !found {
					t.Fatal("decision facts were not persisted")
				}
			}
		})
	}
}

func TestInvestigationEscalationContinuesToEditAfterThreeLookups(t *testing.T) {
	client := &stubClient{responses: investigationResponses(21)}
	grep := investigationTestCall("grep", map[string]any{"pattern": "handler"})
	grep.ID = "grep-handler"
	edit := investigationTestCall("edit_file", map[string]any{"path": "a.go", "old_string": "old", "new_string": "new"})
	edit.ID = "edit"
	client.responses = append(client.responses, decisionResponse("investigate"), AssistantMessage{ToolCalls: []ToolCall{grep}})
	for _, path := range []string{"a.go", "handler.go"} {
		read := investigationTestCall("read_file", map[string]any{"path": path})
		read.ID = "read-" + path
		client.responses = append(client.responses, AssistantMessage{ToolCalls: []ToolCall{read}})
	}
	client.responses = append(client.responses, AssistantMessage{ToolCalls: []ToolCall{edit}}, AssistantMessage{Content: "done"})

	reads, greps, edits := 0, 0, 0
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { reads++; return "source", nil },
		"grep":      func(context.Context, map[string]any) (string, error) { greps++; return "a.go:1", nil },
		"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix handler"}}, 40)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != "done" || reads != 23 || greps != 1 || edits != 1 {
		t.Fatalf("outcome=%+v reply=%q err=%v reads=%d greps=%d edits=%d", result.Outcome, result.Reply, err, reads, greps, edits)
	}
	for i, opt := range client.options {
		if opt.DisableTools != (i == 21) {
			t.Fatalf("request %d DisableTools=%v", i, opt.DisableTools)
		}
	}
}

func TestInvestigationEscalationRetriesMissingNextStep(t *testing.T) {
	client := &stubClient{responses: investigationResponses(21)}
	missingNextStep := AssistantMessage{Content: `{"action":"implement","facts":"known","deliverable":"fix handler"}`}
	edit := investigationTestCall("edit_file", map[string]any{"path": "a.go"})
	edit.ID = "edit"
	client.responses = append(client.responses, missingNextStep, decisionResponse("implement"), AssistantMessage{ToolCalls: []ToolCall{edit}}, AssistantMessage{Content: "done"})
	edits := 0
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil },
		"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix"}}, 30)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != "done" || edits != 1 || len(client.options) != 25 {
		t.Fatalf("outcome=%+v reply=%q err=%v edits=%d calls=%d", result.Outcome, result.Reply, err, edits, len(client.options))
	}
	if !client.options[21].DisableTools || !client.options[22].DisableTools || client.options[23].DisableTools {
		t.Fatal("tools must be disabled for both decision attempts and restored afterwards")
	}
	retryRequest := client.messages[22]
	if prompt := contentText(retryRequest[len(retryRequest)-1]["content"]); !strings.Contains(prompt, "missing next_step") {
		t.Fatalf("retry prompt omitted the validation error: %q", prompt)
	}
	for _, m := range client.messages[23] {
		if strings.Contains(contentText(m["content"]), "tools are disabled for this response") {
			t.Fatal("tool-enabled request retained a decision-only instruction")
		}
	}
}

func TestInvestigationEscalationBlocksAfterFailedRetry(t *testing.T) {
	withNativeCall := decisionResponse("implement")
	withNativeCall.ToolCalls = []ToolCall{{ID: "bad", Function: FunctionCall{Name: "edit_file", Arguments: `{"path":"a.go"}`}}}
	truncated := decisionResponse("implement")
	truncated.Completion.OutputTruncated = true
	for _, tc := range []struct {
		name, cause string
		response    AssistantMessage
	}{
		{"malformed", "invalid JSON", AssistantMessage{Content: "I'll keep looking"}},
		{"native tool call", "native tool call", withNativeCall},
		{"truncated", "truncated", truncated},
		{"missing field", "missing blocker", AssistantMessage{Content: `{"action":"investigate","facts":"known","deliverable":"fix","next_step":"inspect handler"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubClient{responses: investigationResponses(21)}
			client.responses = append(client.responses, tc.response, tc.response, decisionResponse("implement"))
			edits := 0
			app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
				"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil },
				"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
			}})
			result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix"}}, 30)
			if err != nil || result.Outcome.Status != turn.Blocked || result.Outcome.Reason != "investigation_decision_invalid" || edits != 0 || len(client.options) != 23 || !strings.Contains(result.Reply, tc.cause) {
				t.Fatalf("outcome=%+v reply=%q err=%v edits=%d calls=%d", result.Outcome, result.Reply, err, edits, len(client.options))
			}
			for _, m := range result.Messages {
				if calls, ok := m["tool_calls"].([]ToolCall); ok {
					for _, call := range calls {
						if call.ID == "bad" {
							t.Fatal("unexecuted decision tool saved")
						}
					}
				}
			}
		})
	}
}

func TestInvestigationEscalationStopsOnExplicitBlocker(t *testing.T) {
	client := &stubClient{responses: append(investigationResponses(21), decisionResponse("blocked"))}
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil },
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix"}}, 30)
	if err != nil || result.Outcome.Status != turn.Blocked || result.Outcome.Reason != "investigation_stalled" || len(client.options) != 22 || !strings.Contains(result.Reply, "need the handler signature") {
		t.Fatalf("outcome=%+v reply=%q err=%v calls=%d", result.Outcome, result.Reply, err, len(client.options))
	}
}

func TestInvestigationEscalationCancellationWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &stubClient{responses: investigationResponses(21)}
	client.responses = append(client.responses, decisionResponse("implement"))
	reads := 0
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) {
			reads++
			if reads == 21 {
				cancel()
			}
			return "source", nil
		},
	}})
	result, err := app.RunTurn(ctx, []map[string]any{{"role": "user", "content": "fix"}}, 30)
	if !errors.Is(err, context.Canceled) || result.Outcome.Status != turn.Interrupted || len(client.options) != 21 {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, len(client.options))
	}
}

func TestInvestigationEscalationReadOnlyCompletion(t *testing.T) {
	client := &stubClient{responses: investigationResponses(21)}
	response := decisionResponse("complete")
	response.Content = `{"action":"complete","facts":"a.go:1 proves the issue","report":"结论：入口未检查空值，证据为 a.go:1。"}`
	client.responses = append(client.responses, response)
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil }}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "review only"}}, 30)
	if err != nil || result.Outcome.Status != turn.Completed || !strings.HasPrefix(result.Reply, "结论：") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestInvestigationEscalationMilestoneLowersOnlyOneLevel(t *testing.T) {
	g := investigationGuard{limit: 12, level: investigationDecisionLevel, rounds: 2}
	investigationTestRound(&g, guardCall("write_file", `{"path":"/tmp/plan","content":"todo"}`), "ok", true)
	if g.level != 3 {
		t.Fatal("temporary output reset escalation")
	}
	investigationTestRound(&g, guardCall("edit_file", `{"path":"a.go"}`), "ok", true)
	if g.level != 2 || g.rounds != 0 || g.decisionPending {
		t.Fatalf("guard=%+v", g)
	}
	investigationTestRound(&g, guardCall("bash", `{"command":"go test ./x -run '^TestOne$'"}`), "ok", true)
	if g.level != 0 || g.edited {
		t.Fatalf("verified edit did not reset stage: %+v", g)
	}
}
