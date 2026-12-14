package evalharness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	apptrace "bqagent/internal/trace"
)

func TestRegressionCheckpointVerifier(t *testing.T) {
	task := Task{Verifiers: []Verifier{{Type: "checkpoint_resume", Value: "resumed", Required: true}}}
	if Verify(task, "nothing was resumed", t.TempDir())[0].Passed {
		t.Error("negative phrase passed without a checkpoint")
	}
}

func TestStructuredVerifiersRequireEvidence(t *testing.T) {
	e := &Evidence{SessionID: "s", PreviousSessionID: "s", Outcome: "completed", Persisted: true, CheckpointRestored: true, PriorTurnRestored: true, Tools: []string{"read_file", "write_file"}, ChangedFiles: []string{"config.txt"}, Skills: []string{skillPath}, TraceErrors: []string{"timeout"}, Recalled: []string{projectFact}, Channel: "http", ChannelReply: skillMarker, ChannelRunID: "run"}
	for _, v := range []Verifier{{Type: "checkpoint_resume", Value: "resumed"}, {Type: "session_state", Value: "continued"}, {Type: "trace_field", Value: "timeout"}, {Type: "tool_sequence", Value: "read_file write_file"}, {Type: "git_diff", Path: "config.txt"}, {Type: "skill_output", Path: skillPath, Value: skillMarker}, {Type: "memory_recall", Value: projectFact}, {Type: "channel_response", Path: "http", Value: "run_id"}} {
		task := Task{Verifiers: []Verifier{v}}
		if Verify(task, "success "+v.Value, t.TempDir())[0].Passed || (&Evidence{}).matches(v, skillMarker) || !e.matches(v, skillMarker) {
			t.Errorf("evidence for %s", v.Type)
		}
	}
	if e.matches(Verifier{Type: "tool_sequence", Value: "write_file read_file"}, "") {
		t.Fatal("accepted reversed sequence")
	}
	e.SessionID = "different"
	if e.matches(Verifier{Type: "checkpoint_resume", Value: "resumed"}, "") {
		t.Fatal("accepted unrelated checkpoint")
	}
}

func TestTraceEvidenceUsesSuccessfulToolsAndActualErrors(t *testing.T) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for _, data := range []map[string]any{
		{"name": "write_file", "error_category": "tool_arguments", "call_status": "error"},
		{"name": "read_file", "call_status": "success", "arguments": map[string]string{"path": skillPath}, "result_summary": skillMarker},
		{"name": "memory", "call_status": "success", "result_summary": `{"results":[{"entry":{"id":"1","content":"Go","state":"active"}}]}`},
	} {
		if err := enc.Encode(apptrace.Event{Type: "tool_call", Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	var e Evidence
	if err := e.readEvents(strings.NewReader(b.String()), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(e.Skills) != 1 || len(e.Recalled) != 1 || len(e.TraceErrors) != 1 || !e.matches(Verifier{Type: "tool_sequence", Value: "read_file memory"}, "") {
		t.Fatalf("evidence=%+v", e)
	}
}

func TestManifestRequiresScenariosForBehavioralTasks(t *testing.T) {
	m, err := Load("../../eval/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range m.Tasks {
		if task.Fixture == "" {
			for _, v := range task.Verifiers {
				if v.Type != "contains" && v.Type != "regex" {
					t.Fatalf("missing fixture for %s", task.ID)
				}
			}
			continue
		}
		if _, err := script(task); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGradingRequiresPersistenceCompactionAndRecallPrecision(t *testing.T) {
	task := Task{Verifiers: []Verifier{{Type: "checkpoint_resume", Value: "compacted"}}}
	e := &Evidence{Outcome: "completed", SessionID: "s", PreviousSessionID: "s", Persisted: true, CheckpointRestored: true}
	if grade(task, "offline_agent", "resumed", "", e, nil, time.Now()).Passed {
		t.Fatal("ordinary resume accepted as compacted")
	}
	e.Compacted = true
	if !grade(task, "offline_agent", "resumed", "", e, nil, time.Now()).Passed {
		t.Fatal("compaction rejected")
	}
	task.Verifiers = []Verifier{{Type: "memory_recall", Value: projectFact, Limit: 1}}
	e.Recalled = []string{projectFact, "noise"}
	if grade(task, "live", "found", "", e, nil, time.Now()).Passed {
		t.Fatal("irrelevant matches beyond limit")
	}
	e.Recalled = e.Recalled[:1]
	for _, outcome := range []string{"budget_limited", "failed", "interrupted"} {
		e.Outcome = outcome
		if grade(task, "live", "found", "", e, nil, time.Now()).Passed {
			t.Fatal(outcome)
		}
	}
	e.Outcome = "completed"
	e.Persisted = false
	if grade(task, "live", "found", "", e, nil, time.Now()).Passed {
		t.Fatal("unpersisted output passed")
	}
}

func TestReportPreservesMultiTurnCostsAndSource(t *testing.T) {
	root := t.TempDir()
	store := apptrace.NewStore(root)
	var e Evidence
	for i, purpose := range []string{"main", "checkpoint"} {
		r, err := store.Create("s", "", "", "eval", "mock", "input")
		if err != nil {
			t.Fatal(err)
		}
		r.ModelCallWithMetadata("context", apptrace.TokenUsage{TotalTokens: 10 + i, Estimated: i > 0}, time.Second, nil, apptrace.ModelCallMetadata{Purpose: purpose})
		if err := e.collectUsage(store, r.RunID()); err != nil {
			t.Fatal(err)
		}
		if e.Turns[i].ByPurpose[purpose].Calls != 1 {
			t.Fatal(e.Turns)
		}
	}
	dir, err := WriteReport(root, Report{ID: "sample", Results: []TaskResult{{ID: "resume", Source: "offline_agent", Evidence: &e}}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil || !strings.Contains(string(data), "21 tokens (includes estimates)") || !strings.Contains(string(data), "offline_agent") {
		t.Fatal(string(data), err)
	}
}

func TestExpectedSessionStateAndLiveToolOrder(t *testing.T) {
	task := Task{Verifiers: []Verifier{{Type: "session_state", Value: "blocked"}, {Type: "tool_sequence", Value: "read_file write_file"}}}
	e := &Evidence{SessionID: "s", Outcome: "blocked", Persisted: true, Tools: []string{"read_file", "inspect", "write_file", "read_file"}}
	if !grade(task, "live", "done", "", e, nil, time.Now()).Passed {
		t.Fatal("unexpected live failure")
	}
	if grade(task, "offline_agent", "done", "", e, nil, time.Now()).Passed {
		t.Fatal("inexact replay")
	}
	e.Tools = []string{"write_file", "read_file"}
	if grade(task, "live", "done", "", e, nil, time.Now()).Passed {
		t.Fatal("reversed sequence")
	}
}
func TestSkillPathEvidenceStaysInWorkspace(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"./" + skillPath, filepath.Join(root, skillPath), filepath.Join(t.TempDir(), skillPath)} {
		var b strings.Builder
		if err := json.NewEncoder(&b).Encode(apptrace.Event{Type: "tool_call", Data: map[string]any{"name": "read_file", "arguments": map[string]string{"path": path}, "call_status": "success", "result_summary": skillMarker}}); err != nil {
			t.Fatal(err)
		}
		var e Evidence
		want := !filepath.IsAbs(path) || strings.HasPrefix(path, root+string(filepath.Separator))
		if err := e.readEvents(strings.NewReader(b.String()), root); err != nil || (len(e.Skills) == 1) != want {
			t.Fatal(path, e.Skills, err)
		}
	}
}

func TestPersistedOutputUsesChannelAndResponsePhases(t *testing.T) {
	store := session.NewStore(t.TempDir())
	s, err := store.Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	msg := agent.AssistantMessage{Phase: "final_answer", Content: "draft plus final", ResponseItems: []json.RawMessage{json.RawMessage(`{"type":"message","phase":"commentary","content":[{"type":"output_text","text":"draft"}]}`), json.RawMessage(`{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"<think>hidden</think>ok\n"}]}`)}}
	if err = s.RecordMessage(msg.RequestMessage()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channel, text string
		want          bool
	}{{"qq", "ok", true}, {"weixin", "ok", true}, {"http", "<think>hidden</think>ok\n", true}, {"http", "ok", false}, {"qq", "draft", false}} {
		e := Evidence{SessionID: s.ID(), Channel: tc.channel}
		if err = e.checkSession(store, tc.text); err != nil || e.Persisted != tc.want {
			t.Fatal(tc, e, err)
		}
	}
}

func TestLiveFaultInjectionUsesModelOnlyForRecovery(t *testing.T) {
	for _, fixture := range []string{"invalid-args", "unknown-tool"} {
		model := &scriptedClient{replies: []agent.AssistantMessage{{Content: "recovered"}}}
		client := injectFault(model, Task{Fixture: fixture})
		first, err := client.CreateChatCompletion(t.Context(), "", nil, nil)
		if err != nil || len(first.ToolCalls) != 1 || len(model.replies) != 1 {
			t.Fatal(fixture, first, err)
		}
		call := first.ToolCalls[0].Function
		if fixture == "invalid-args" && json.Valid([]byte(call.Arguments)) || fixture == "unknown-tool" && call.Name != "unknown_for_eval" {
			t.Fatal(call)
		}
		next, err := client.CreateChatCompletion(t.Context(), "", nil, nil)
		if err != nil || next.Content != "recovered" {
			t.Fatal(next, err)
		}
	}
}

func TestEvalGitDiffDisablesConfiguredColor(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "color.diff")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.txt"), []byte("mode=on"), 0600); err != nil {
		t.Fatal(err)
	}
	var e Evidence
	if err := checkGitDiff(t.Context(), root, &e); err != nil || len(e.ChangedFiles) != 1 {
		t.Fatal(e, err)
	}
}

func TestUnsupportedEvalChannel(t *testing.T) {
	if _, err := runChannel(t.Context(), Task{Fixture: "channel-other"}, nil, "", agent.Options{}, &Evidence{}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatal(err)
	}
}

// Exercise the real fixture manifest with scripted models and isolated workspaces.
func TestBehavioralManifestReplay(t *testing.T) {
	m, err := Load("../../eval/tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures Manifest
	for _, task := range m.Tasks {
		if task.Fixture != "" {
			fixtures.Tasks = append(fixtures.Tasks, task)
		}
	}
	report := RunReplay(fixtures, "all", t.TempDir(), false)
	if len(report.Results) != 16 {
		t.Fatalf("expected 16 behavioral tasks, got %d", len(report.Results))
	}
	for _, result := range report.Results {
		if !result.Passed || result.Source != "offline_agent" || result.Evidence == nil || !result.Evidence.Persisted || len(result.Evidence.Turns) == 0 {
			t.Errorf("%s: %s verifiers=%+v evidence=%+v", result.ID, result.Error, result.Verifiers, result.Evidence)
		}
	}
}
