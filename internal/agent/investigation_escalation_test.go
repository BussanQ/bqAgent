package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func investigationResponses(n int) []AssistantMessage {
	var responses []AssistantMessage
	for i := 0; i < n; i++ {
		call := investigationTestCall("read_file", map[string]any{"path": fmt.Sprintf("%d.go", i)})
		call.ID = fmt.Sprintf("read-%d", i)
		responses = append(responses, AssistantMessage{ToolCalls: []ToolCall{call}})
	}
	return responses
}

// Capture both the option and tool definitions on the client path used by the loop.
type investigationReminderClient struct{ stubClient }

func (c *investigationReminderClient) CreateChatCompletionWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions) (AssistantMessage, error) {
	c.options = append(c.options, options)
	return c.CreateChatCompletion(ctx, model, messages, definitions)
}

func (c *investigationReminderClient) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, messages []map[string]any, definitions []tools.Definition, options ChatCompletionOptions, _ func(string)) (AssistantMessage, error) {
	return c.CreateChatCompletionWithOptions(ctx, model, messages, definitions, options)
}

func TestInvestigationDecisionReminderKeepsToolsAvailable(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			client := &investigationReminderClient{}
			client.responses = investigationResponses(21)
			edit := investigationTestCall("edit_file", map[string]any{"path": "a.go", "old_string": "old", "new_string": "new"})
			edit.ID = "edit"
			client.responses = append(client.responses, AssistantMessage{ToolCalls: []ToolCall{edit}}, AssistantMessage{Content: "done"})
			edits := 0
			recorder := &capturingRecorder{}
			app := NewWithOptions(client, "test", Options{Stream: stream, Context: ContextConfig{Enabled: false}, Recorder: recorder, Functions: map[string]tools.Function{
				"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil },
				"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
			}})
			result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix handler"}}, 30)
			if err != nil || result.Outcome.Status != turn.Completed || result.Reply != "done" || edits != 1 || len(client.options) != 23 {
				t.Fatalf("outcome=%+v reply=%q err=%v edits=%d requests=%d", result.Outcome, result.Reply, err, edits, len(client.options))
			}
			for i, opt := range client.options {
				if opt.DisableTools || len(client.definitions[i]) == 0 {
					t.Fatalf("request %d omitted tools", i)
				}
			}
			for _, history := range [][]map[string]any{result.Messages, recorder.recorded, client.messages[21]} {
				reminders := 0
				for i, m := range history {
					if m["role"] != "developer" || m["content"] != investigationDecisionPrompt {
						continue
					}
					reminders++
					if i == 0 || history[i-1]["tool_call_id"] != "read-20" {
						t.Fatal("decision reminder did not follow the last investigation result")
					}
				}
				if reminders != 1 {
					t.Fatalf("decision reminders = %d, want 1", reminders)
				}
			}
		})
	}
}

func TestInvestigationDecisionReminderAllowsFurtherLookups(t *testing.T) {
	client := &stubClient{responses: investigationResponses(25)}
	edit := investigationTestCall("edit_file", map[string]any{"path": "a.go"})
	edit.ID = "edit"
	client.responses = append(client.responses, AssistantMessage{ToolCalls: []ToolCall{edit}}, AssistantMessage{Content: "done"})
	reads, edits := 0, 0
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { reads++; return "source", nil },
		"edit_file": func(context.Context, map[string]any) (string, error) { edits++; return "edited", nil },
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "fix handler"}}, 40)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != "done" || reads != 25 || edits != 1 {
		t.Fatalf("outcome=%+v reply=%q err=%v reads=%d edits=%d", result.Outcome, result.Reply, err, reads, edits)
	}
}

func TestInvestigationEscalationCancellationWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &stubClient{responses: investigationResponses(21)}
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
		t.Fatalf("outcome=%+v err=%v calls=%d", result.Outcome, err, len(client.options))
	}
}

func TestInvestigationDecisionReminderAllowsPlainTextCompletion(t *testing.T) {
	const report = "结论：入口未检查空值，证据为 a.go:1。"
	client := &stubClient{responses: append(investigationResponses(21), AssistantMessage{Content: report})}
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"read_file": func(context.Context, map[string]any) (string, error) { return "source", nil },
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "review only"}}, 30)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != report || len(client.options) != 22 {
		t.Fatalf("outcome=%+v reply=%q err=%v calls=%d", result.Outcome, result.Reply, err, len(client.options))
	}
}

func TestInvestigationEscalationMilestoneLowersOnlyOneLevel(t *testing.T) {
	g := investigationGuard{limit: 12, level: investigationDecisionLevel, rounds: 2}
	investigationTestRound(&g, guardCall("write_file", `{"path":"/tmp/plan","content":"todo"}`), "ok", true)
	if g.level != investigationDecisionLevel {
		t.Fatal("temporary output reset escalation")
	}
	investigationTestRound(&g, guardCall("edit_file", `{"path":"a.go"}`), "ok", true)
	if g.level != investigationDecisionLevel-1 || g.rounds != 0 {
		t.Fatalf("guard=%+v", g)
	}
	investigationTestRound(&g, guardCall("bash", `{"command":"go test ./x -run '^TestOne$'"}`), "ok", true)
	if g.level != 0 || g.edited {
		t.Fatalf("verified edit did not reset stage: %+v", g)
	}
}
