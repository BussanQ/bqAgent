package agent

import (
	"strings"
	"testing"

	"bqagent/internal/tools"
)

func TestUsageBaselineInvalidatesOnShapeAndContent(t *testing.T) {
	a := NewWithOptions(&stubClient{}, "original", Options{})
	m := []map[string]any{{"role": "user", "content": "one"}, {"role": "developer", "content": "protected"}}
	opts := ChatCompletionOptions{}
	a.rememberServerPromptUsage(m, nil, opts, 321)
	check := func(want string, defs []tools.Definition) {
		t.Helper()
		if _, source := a.estimateRequestTokens(m, defs, opts); source != want {
			t.Fatalf("source %s want %s", source, want)
		}
	}
	check("usage+estimate", nil)
	check("estimate", []tools.Definition{{Type: "function"}})
	opts.DisableTools = true
	check("estimate", nil)
	opts.DisableTools = false
	a.model = "other"
	check("estimate", nil)
	a.model = "original"
	m[1]["content"] = "new tail"
	check("estimate", nil)
	m[1]["content"] = "protected"
	check("usage+estimate", nil)
	m[0]["content"] = "changed"
	check("estimate", nil)
}

func TestRequestBudgetReusesNormalizedLongHistory(t *testing.T) {
	// Compare against the cost of one extra normalization on the very same
	// input. A relative check avoids hard-coding toolchain allocation counts.
	history := make([]map[string]any, 256)
	for i := range history {
		history[i] = map[string]any{"role": "user", "content": strings.Repeat("x", 128)}
	}
	a := NewWithOptions(&stubClient{}, "test", Options{Context: ContextConfig{Enabled: true, MaxInputTokens: 100000, CompressionTriggerTokens: 90000}})
	var result []map[string]any
	run := func(messages []map[string]any) {
		var err error
		result, _, err = a.buildRequestMessagesChecked(t.Context(), messages, nil, ChatCompletionOptions{})
		if err != nil || len(result) != len(history) {
			t.Fatalf("unexpected budget %v %d", err, len(result))
		}
	}
	normal := testing.AllocsPerRun(3, func() { run(history) })
	duplicated := testing.AllocsPerRun(3, func() { run(repairToolHistory(duplicateMessages(history))) })
	t.Logf("%d rows, allocations per request %.0f, with extra normalization %.0f", len(history), normal, duplicated)
	if normal > 1.5*(duplicated-normal) {
		t.Fatal("building a request costs more than 1.5 normalization passes")
	}
	result[0]["content"] = "changed"
	if history[0]["content"] == "changed" {
		t.Fatal("request mutated source history")
	}
}

func TestReviewBudgetDropsOnlyOversizedDraft(t *testing.T) {
	a := NewWithOptions(&stubClient{}, "test", Options{Context: ContextConfig{Enabled: true, MaxInputTokens: 512, TargetInputTokens: 400}})
	messages := []map[string]any{{"role": "user", "content": "original"}}
	review := []map[string]any{{"role": "assistant", "content": strings.Repeat("draft", 4000)}, {"role": "developer", "content": "repair"}}
	req, history, err := a.buildTurnRequest(t.Context(), messages, nil, ChatCompletionOptions{}, review)
	if err != nil || len(req) != 2 || req[1]["content"] != "repair" || len(history) != 1 || cap(history) != 1 || history[0]["content"] != "original" {
		t.Fatal(len(req), history, err)
	}
}

func TestReviewDraftCannotTriggerHistoryCompression(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{{Content: "summary"}}}
	rec := &capturingRecorder{}
	a := NewWithOptions(client, "test", Options{Recorder: rec, Context: ContextConfig{Enabled: true, MaxInputTokens: 2000, CompressionTriggerTokens: 600, TargetInputTokens: 500, KeepLastTurns: 1, SummarizationEnabled: true}})
	messages := overBudgetMessages()
	review := []map[string]any{{"role": "assistant", "content": strings.Repeat("draft ", 320)}, {"role": "developer", "content": "repair"}}
	tokens, _ := a.estimateRequestTokens(append(messages, review...), nil, ChatCompletionOptions{})
	if tokens < 600 || tokens >= 2000 {
		t.Fatal(tokens)
	}
	req, history, err := a.buildTurnRequest(t.Context(), messages, nil, ChatCompletionOptions{}, review)
	if err != nil || len(req) != len(messages)+1 || len(history) != len(messages) || req[len(history)]["content"] != "repair" || len(client.messages) != 0 || rec.checkpoint != "" {
		t.Fatal(err, req, history, client.messages, rec.checkpoint)
	}
}

func TestReviewBudgetIncludesTaskAndProviderCount(t *testing.T) {
	task := activeTestTask()
	client := &funcCountingClient{stubClient: &stubClient{}, count: func(rows []map[string]any) InputTokenCount {
		if countSnapshots(rows) != 1 {
			t.Fatalf("expected one task snapshot, got %d", countSnapshots(rows))
		}
		for _, row := range rows {
			if row["content"] == "draft" {
				return InputTokenCount{Tokens: 1700, Exact: true}
			}
		}
		return InputTokenCount{Tokens: 900, Exact: true}
	}}
	app := NewWithOptions(client, "test", Options{TaskStore: &memoryTaskStore{state: &task}, Context: ContextConfig{Enabled: true, MaxInputTokens: 2000, CompressionTriggerTokens: 1700, ExactCountTriggerPercent: 1}})
	app.task = &task
	review := []map[string]any{{"role": "assistant", "content": "draft"}, {"role": "developer", "content": "feedback"}}
	for _, draft := range []string{"draft", "short"} {
		review[0]["content"] = draft
		req, history, err := app.buildTurnRequest(t.Context(), []map[string]any{{"role": "user", "content": "original"}}, nil, ChatCompletionOptions{}, review)
		if err != nil || len(history) != 2 || countSnapshots(history) != 1 || req[len(req)-1]["content"] != "feedback" || (len(req) == 4) != (draft == "short") {
			t.Fatal(err, req, history)
		}
	}
}
