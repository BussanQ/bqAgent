package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func TestRequestedOutputPaths(t *testing.T) {
	for _, tc := range []struct {
		request string
		want    []string
	}{
		{"Transcribe `/app/input.wav` to a MusicXML score at `/app/score.musicxml`.", []string{"/app/score.musicxml"}},
		{"请将录音保存为 `/app/score.musicxml`。", []string{"/app/score.musicxml"}},
		{"Write the file `reports/voice list.json`.\nOutput file: results.csv", []string{"reports/voice list.json", "results.csv"}},
		{"Inspect /app/input.wav and explain the findings.\n```\nWrite /app/example.xml\n```", nil},
		{"Convert `source.xml` and tell me which elements are missing.", nil},
	} {
		if got := requestedOutputPaths(tc.request); !slices.Equal(got, tc.want) {
			t.Errorf("requestedOutputPaths(%q) = %q, want %q", tc.request, got, tc.want)
		}
	}
}

func TestDeliverableRequestSurvivesCompactionVerbatim(t *testing.T) {
	request := "Transcribe `/app/input.wav` to `/app/score.musicxml`.\n" + strings.Repeat("Long source description. ", 20) +
		"Order: Soprano, Alto, Tenor, Bass; key and final barline are required.\n" + strings.Repeat("Additional context. ", 20)
	client := &stubClient{optionResponses: []AssistantMessage{{Content: "Analyzed the audio. No file written yet."}}}
	app := NewWithOptions(client, "test", Options{Context: ContextConfig{
		Enabled: true, MaxInputTokens: 5000, TargetInputTokens: 120, KeepLastTurns: 1,
	}})
	history := []map[string]any{{"role": "user", "content": request}, {"role": "assistant", "content": strings.Repeat("working ", 300)}}
	compacted, ok := app.summarizeMessages(context.Background(), history, 120)
	if !ok {
		t.Fatal("expected a summary")
	}
	i := latestUserMessageIndex(compacted)
	if i < 0 || compacted[i]["content"] != request {
		t.Fatal("compaction did not preserve the original output path and format requirements verbatim")
	}
}

func TestTurnChecksRequestedMusicXMLBeforeCompletion(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "score.musicxml")
	call := func(id, content string) AssistantMessage {
		c := investigationTestCall("write_file", map[string]any{"path": path, "content": content})
		c.ID = id
		return AssistantMessage{ToolCalls: []ToolCall{c}}
	}
	client := &stubClient{responses: []AssistantMessage{
		{Content: "Done: notes.csv."},
		call("empty", ""), {Content: "Done."},
		call("malformed", "<score-partwise>"), {Content: "Done."},
		call("valid", `<score-partwise><part id="P1"><measure number="1"><note><rest/></note></measure></part></score-partwise>`), {Content: "Done: score.musicxml."},
		{Content: `{"checks":[{"id":1,"pass":true,"basis":"The saved score includes the transcribed rest.","evidence":"<note><rest/></note>"}]}`},
	}}
	app := NewWithOptions(client, "test", Options{WorkspaceRoot: workspace, Context: ContextConfig{Enabled: false}, Functions: map[string]tools.Function{
		"write_file": func(_ context.Context, args map[string]any) (string, error) {
			return "saved", os.WriteFile(path, []byte(args["content"].(string)), 0600)
		},
	}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": fmt.Sprintf("Save the transcription to `%s`.", path)}}, 10)
	if err != nil || result.Outcome.Status != turn.Completed || result.Reply != "Done: score.musicxml." || len(client.messages) != 8 {
		t.Fatalf("outcome=%+v reply=%q requests=%d err=%v", result.Outcome, result.Reply, len(client.messages), err)
	}
	for i, want := range map[int]string{1: "交付文件检查未通过", 3: "file is empty", 5: "invalid XML"} {
		text := buildSummaryInput(client.messages[i])
		if !strings.Contains(text, path) || !strings.Contains(text, want) {
			t.Fatalf("request %d does not contain the failure for %s", i, path)
		}
	}
}

func TestTurnDoesNotCompleteWithMissingDeliverableAtBudgetLimit(t *testing.T) {
	client := &stubClient{responses: []AssistantMessage{{Content: "Done."}}}
	app := NewWithOptions(client, "test", Options{WorkspaceRoot: t.TempDir(), Context: ContextConfig{Enabled: false}})
	result, err := app.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "Write score.musicxml."}}, 1)
	if err != nil || result.Outcome.Status != turn.BudgetLimited || !strings.Contains(result.Reply, "score.musicxml") {
		t.Fatalf("outcome=%+v reply=%q err=%v", result.Outcome, result.Reply, err)
	}
}
