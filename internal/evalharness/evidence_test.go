package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/tools"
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
	if err := e.readEvents(strings.NewReader(b.String()), skillWorkspace(t)); err != nil {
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
	task := Task{Verifiers: []Verifier{{Required: true, Type: "checkpoint_resume", Value: "compacted"}}}
	e := &Evidence{Outcome: "completed", SessionID: "s", PreviousSessionID: "s", Persisted: true, CheckpointRestored: true}
	if grade(task, "offline_agent", "resumed", "", e, nil, time.Now()).Passed {
		t.Fatal("ordinary resume accepted as compacted")
	}
	e.Compacted = true
	if !grade(task, "offline_agent", "resumed", "", e, nil, time.Now()).Passed {
		t.Fatal("compaction rejected")
	}
	task.Verifiers = []Verifier{{Required: true, Type: "memory_recall", Value: projectFact, Limit: 1}}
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
	task := Task{Verifiers: []Verifier{{Required: true, Type: "session_state", Value: "blocked"}, {Required: true, Type: "tool_sequence", Value: "read_file write_file"}}}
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
func skillWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, skillPath)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(skillMarker), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestSkillPathEvidenceStaysInWorkspace(t *testing.T) {
	root := skillWorkspace(t)
	for _, path := range []string{"./" + skillPath, filepath.Join(root, skillPath), filepath.Join(skillWorkspace(t), skillPath)} {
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

func TestSkillEvidenceResolvesSymlinkedRoot(t *testing.T) {
	root := skillWorkspace(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Skip(err)
	}
	if !isSkillPath(alias, filepath.Join(root, skillPath)) || !isSkillPath(root, filepath.Join(alias, skillPath)) {
		t.Fatal("workspace alias mismatch")
	}
	if err := os.Remove(filepath.Join(root, skillPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(skillWorkspace(t), skillPath), filepath.Join(root, skillPath)); err != nil {
		t.Fatal(err)
	}
	if isSkillPath(alias, skillPath) {
		t.Fatal("accepted symlink outside workspace")
	}
}

func TestOptionalVerifierIsReportedWithoutAffectingGrade(t *testing.T) {
	var task Task
	if err := json.Unmarshal([]byte(`{"verifiers":[{"type":"exact","value":"ok"},{"type":"session_state","value":"blocked","required":false}]}`), &task); err != nil {
		t.Fatal(err)
	}
	e := &Evidence{SessionID: "s", Persisted: true, Outcome: "completed"}
	for _, output := range []string{"ok", "bad"} {
		got := grade(task, "live", output, "", e, nil, time.Now())
		if got.Passed != (output == "ok") || len(got.Verifiers) != 2 || !got.Verifiers[0].Required || got.Verifiers[1].Required || got.Verifiers[1].Passed {
			t.Fatal(got)
		}
	}
}

type optionProbe struct {
	scriptedClient
	seen []agent.ChatCompletionOptions
}

func (p *optionProbe) CountInputTokens(_ context.Context, _ string, _ []map[string]any, _ []tools.Definition, opts agent.ChatCompletionOptions) (agent.InputTokenCount, error) {
	p.seen = append(p.seen, opts)
	return agent.InputTokenCount{Exact: true, Tokens: 42}, nil
}
func (p *optionProbe) CreateChatCompletionWithOptions(_ context.Context, _ string, _ []map[string]any, _ []tools.Definition, opts agent.ChatCompletionOptions) (agent.AssistantMessage, error) {
	p.seen = append(p.seen, opts)
	return agent.AssistantMessage{Content: "recovered"}, nil
}
func (p *optionProbe) CreateChatCompletionStreamWithOptions(ctx context.Context, model string, m []map[string]any, defs []tools.Definition, opts agent.ChatCompletionOptions, emit func(string)) (agent.AssistantMessage, error) {
	reply, err := p.CreateChatCompletionWithOptions(ctx, model, m, defs, opts)
	emit(reply.FinalContent())
	return reply, err
}
func TestFaultRecoveryPreservesOptionalCapabilities(t *testing.T) {
	opts := agent.ChatCompletionOptions{PromptCache: agent.PromptCacheOptions{Enabled: true, Key: "key"}, ServiceTier: "priority", ReasoningEffort: agent.ReasoningEffortHigh, ResponseFormat: map[string]any{"type": "json_object"}}
	for _, fixture := range []string{"invalid-args", "unknown-tool"} {
		p := &optionProbe{}
		c := injectFault(p, Task{Fixture: fixture}).(*faultClient)
		count, err := c.CountInputTokens(t.Context(), "model", nil, nil, opts)
		if err != nil || !count.Exact || count.Tokens != 42 {
			t.Fatal(count, err)
		}
		var emitted string
		invoke := func() (agent.AssistantMessage, error) {
			if fixture == "invalid-args" {
				return c.CreateChatCompletionWithOptions(t.Context(), "model", nil, nil, opts)
			}
			return c.CreateChatCompletionStreamWithOptions(t.Context(), "model", nil, nil, opts, func(s string) { emitted += s })
		}
		if first, err := invoke(); err != nil || len(first.ToolCalls) != 1 || len(p.seen) != 1 || emitted != "" {
			t.Fatal(first, err)
		}
		if next, err := invoke(); err != nil || next.Content != "recovered" || !reflect.DeepEqual(p.seen, []agent.ChatCompletionOptions{opts, opts}) || fixture == "unknown-tool" && emitted != "recovered" {
			t.Fatal(next, err, p.seen, emitted)
		}
	}
	c := &faultClient{ChatCompletionClient: &scriptedClient{replies: []agent.AssistantMessage{{Content: "fallback"}}}}
	if _, err := c.CountInputTokens(t.Context(), "", nil, nil, opts); !errors.Is(err, agent.ErrInputTokenCountUnsupported) {
		t.Fatal(err)
	}
	if got, err := c.CreateChatCompletionStreamWithOptions(t.Context(), "", nil, nil, opts, nil); err != nil || got.Content != "fallback" {
		t.Fatal(got, err)
	}
}

func TestFailedTurnCollectsIndependentEvidence(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	s, err := store.Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("provider failed")
	if err = s.MarkFailed(cause); err != nil {
		t.Fatal(err)
	}
	trace, err := apptrace.NewStore(root).Create(s.ID(), "", "", "eval_turn", "test", "input")
	if err != nil {
		t.Fatal(err)
	}
	trace.ToolCall("read_file", nil, "ok", 0, nil, apptrace.ToolExecution{CallStatus: "success"})
	trace.ToolCall("bad_tool", nil, "", 0, context.DeadlineExceeded, apptrace.ToolExecution{CallStatus: "error"})
	e := Evidence{SessionID: s.ID()}
	err = e.collectTurnEvidence(root, trace.RunID(), store, "", cause)
	if !errors.Is(err, cause) || e.Outcome != "failed" || e.Persisted || !slices.Equal(e.Tools, []string{"read_file"}) || len(e.TraceErrors) != 1 {
		t.Fatal(err, e)
	}
	e = Evidence{SessionID: s.ID()}
	err = e.collectTurnEvidence(root, "missing", store, "", cause)
	if !errors.Is(err, cause) || !errors.Is(err, os.ErrNotExist) || e.Outcome != "failed" {
		t.Fatal(err, e)
	}
}

func TestRecallEvidenceSurvivesTruncatedTrace(t *testing.T) {
	root := t.TempDir()
	trace, err := apptrace.NewStore(root).Create("s", "", "", "eval_turn", "test", "input")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("长", 500)
	payload := `{"results":[{"entry":{"id":"1","state":"active","content":"` + long + `"}},{"entry":{"id":"2","state":"active","content":"` + long + `2"}},{"entry":{"id":"3","state":"active","content":"` + long + `3"}},{"entry":{"id":"4","state":"active","content":"Go"}}]}`
	var e Evidence
	fn := e.captureRecall(func(context.Context, map[string]any) (string, error) { return payload, nil })
	args := map[string]any{"action": "search"}
	result, err := fn(t.Context(), args)
	if err != nil || result != payload {
		t.Fatal(err)
	}
	trace.ToolCall("memory", args, result, 0, nil, apptrace.ToolExecution{CallStatus: "success"})
	if err = e.readRunEvents(root, trace.RunID()); err != nil || !slices.Equal(e.Recalled, []string{long, long + "2", long + "3", "Go"}) {
		t.Fatal(err, len(e.Recalled))
	}
}

type localSearchProbe struct{ scriptedClient }

func (*localSearchProbe) SupportsNativeWebSearch(model string) bool { return model == "test" }
func (*localSearchProbe) NativeWebSearch(_ context.Context, model, query string) (string, error) {
	return model + query, nil
}

func TestFaultClientPreservesModelToolDiscovery(t *testing.T) {
	wrapped := injectFault(&localSearchProbe{}, Task{Fixture: "unknown-tool"})
	search, ok := wrapped.(nativeSearcher)
	if !ok || !search.SupportsNativeWebSearch("test") || search.SupportsNativeWebSearch("other") {
		t.Fatal("native search capability changed")
	}
	if result, err := search.NativeWebSearch(t.Context(), "test", "query"); err != nil || result != "testquery" {
		t.Fatal(result, err)
	}
	if _, ok := wrapped.(agent.InputTokenCounter); !ok {
		t.Fatal("lost counter")
	}
}
