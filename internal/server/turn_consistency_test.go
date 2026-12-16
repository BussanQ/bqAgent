package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/subagent"
	"bqagent/internal/tools"
	"bqagent/internal/transcript"
	"bqagent/internal/turn"
)

type concurrentWriterClient struct {
	taskScriptClient
	during func()
}

func (c *concurrentWriterClient) CreateChatCompletion(context.Context, string, []map[string]any, []tools.Definition) (agent.AssistantMessage, error) {
	c.during()
	return agent.AssistantMessage{Content: "answer-A"}, nil
}

func TestRegressionIndependentServices(t *testing.T) {
	root := t.TempDir()
	c := &concurrentWriterClient{}
	a := NewService(ServiceOptions{WorkspaceRoot: root, Client: c, SystemPrompt: "test"})
	b := NewService(ServiceOptions{WorkspaceRoot: root, Client: &taskScriptClient{}, SystemPrompt: "test"})
	s, e := a.store.Create(session.CreateOptions{Chat: true})
	if e != nil {
		t.Fatal(e)
	}
	var conflict error
	c.during = func() {
		r, err := b.HandleTurn(context.Background(), TurnRequest{SessionID: s.ID(), Message: "/fast on"})
		t.Logf("B reply=%q err=%v", r.Reply, err)
		conflict = err
		if _, err = b.HandleTurn(context.Background(), TurnRequest{Message: "/fast on"}); err != nil {
			t.Fatal(err)
		}
	}
	_, e = a.HandleTurn(context.Background(), TurnRequest{SessionID: s.ID(), Message: "question-A"})
	if e != nil {
		t.Fatal(e)
	}
	end, e := a.store.Open(s.ID())
	if e != nil {
		t.Fatal(e)
	}
	ms, e := end.LoadMessages()
	if e != nil {
		t.Fatal(e)
	}
	var texts []any
	for _, m := range ms {
		if m["role"] != "system" {
			texts = append(texts, m["content"])
		}
	}
	if !errors.Is(conflict, session.ErrContextBusy) || end.Meta().FastMode || len(texts) != 2 {
		t.Errorf("B succeeded, lost fast flag, history=%q", texts)
	}
}

func TestRegressionWaitingTurnStop(t *testing.T) {
	for name, request := range map[string]TurnRequest{
		"command":    {Message: "/fast on"},
		"mode":       {Message: "/ask"},
		"attachment": {Message: "save", Files: []FileAttachment{{Name: "sample.txt", Data: []byte("data")}}},
	} {
		t.Run(name, func(t *testing.T) { checkWaitingTurnStop(t, request) })
	}
}

func checkWaitingTurnStop(t *testing.T, request TurnRequest) {
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: &taskScriptClient{}, SystemPrompt: "test"})
	s, e := svc.store.Create(session.CreateOptions{Chat: true})
	if e != nil {
		t.Fatal(e)
	}
	release := svc.locker.Lock(s.ID())
	done := make(chan error, 1)
	go func() {
		request.SessionID, request.TurnID = s.ID(), "pending"
		_, err := svc.HandleTurn(context.Background(), request)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		svc.locker.mu.Lock()
		waiting := svc.locker.locks[s.ID()].refs == 2
		svc.locker.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			release()
			t.Fatal("not waiting")
		}
		runtime.Gosched()
	}
	stopped := svc.StopTurn("pending")
	defer release()
	var err error
	select {
	case err = <-done:
	case <-time.After(time.Second):
		t.Fatal("stop waited for session lock")
	}
	end, e := svc.store.Open(s.ID())
	if e != nil {
		t.Fatal(e)
	}
	if _, err := os.Stat(filepath.Join(svc.workspaceRoot, ".agent", "uploads")); !os.IsNotExist(err) {
		t.Fatal("queued attachment wrote to disk", err)
	}
	if rows, err := end.LoadMessages(); err != nil || len(rows) > 0 {
		t.Fatal("queued turn wrote to the transcript", rows, err)
	}
	if !stopped || !errors.Is(err, context.Canceled) || end.Meta().CurrentMode != "" || end.Meta().FastMode || end.Meta().Status != session.StatusCreated {
		t.Errorf("stopped=%v err=%v fast=%v status=%v", stopped, err, end.Meta().FastMode, end.Meta().Status)
	}
}

func TestCommitMessageFromDiffUsesSingleModelCall(t *testing.T) {
	const prompt = "Write a commit message\n- Use a short subject\n- Reply with the message only\n<changes>\ndiff --git a/a.go b/a.go\n@@ -1 +1 @@\n-    old()\n+    newCall()\n</changes>"
	const reply = "Use the new call"
	client := &taskScriptClient{responses: []agent.AssistantMessage{
		{Content: reply, Usage: agent.TokenUsage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}},
	}}
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: client, SystemPrompt: "test", RunTraceEnabled: true})
	r, err := svc.HandleTurnWithOptions(t.Context(), TurnRequest{Message: prompt}, TurnOptions{Stream: true})
	if err != nil || len(client.messages) != 1 || r.Reply != reply || r.Outcome.Status != turn.Completed || r.Outcome.Notice != "" {
		t.Fatalf("err=%v requests=%d outcome=%+v reply=%q", err, len(client.messages), r.Outcome, r.Reply)
	}
	meta, err := svc.traceStore.Load(r.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Usage.TotalTokens != 10 || len(meta.ByPurpose) != 1 || meta.ByPurpose["main"].Calls != 1 {
		t.Fatalf("unexpected model usage: %+v", meta.ByPurpose)
	}
}

func TestRegressionAskFileRequest(t *testing.T) {
	c := &taskScriptClient{}
	for i := 0; i < 5; i++ {
		c.responses = append(c.responses, agent.AssistantMessage{Content: "请切换到 Run 模式再生成文件。"})
	}
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: c, SystemPrompt: "test"})
	r, err := svc.HandleTurnWithOptions(context.Background(), TurnRequest{Mode: ChatModeAsk, Message: "生成 result.json"}, TurnOptions{MaxIterations: 5})
	if err != nil || len(c.messages) != 1 {
		t.Errorf("ask requests=%d outcome=%v reply=%q err=%v", len(c.messages), r.Outcome.Status, r.Reply, err)
	}
}

func TestRejectedDraftNotRestoredAcrossModes(t *testing.T) {
	for _, mode := range []session.TranscriptMode{session.TranscriptModeCompact, session.TranscriptModeFull} {
		for _, repair := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/repair=%v", mode, repair), func(t *testing.T) {
				root := t.TempDir()
				c := &taskScriptClient{responses: []agent.AssistantMessage{
					{Content: "unproven conclusion"},
					{Content: "Created report.json"},
				}}
				svc := NewService(ServiceOptions{Client: c, WorkspaceRoot: root, SessionOptions: &session.Options{TranscriptMode: mode}, SystemPrompt: "test", RunTraceEnabled: true})
				maxIterations := 1
				if repair {
					maxIterations = 2
				}
				var final turn.Event
				result, err := svc.HandleTurnWithOptions(t.Context(), TurnRequest{Message: "Write report.json"}, TurnOptions{MaxIterations: maxIterations, Stream: true, MessageSink: func(event turn.Event) {
					// Simulate the missing file being supplied before the next attempt.
					if repair && event.Kind == "message.completed" && event.Phase == "commentary" {
						if err := os.WriteFile(filepath.Join(root, "report.json"), []byte("{}"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					if event.Phase == "final_answer" {
						final = event
					}
				}})
				if err != nil || final.Text == "" || final.Text != result.Reply || repair != (result.Reply == "Created report.json") {
					t.Fatalf("final=%v result=%+v err=%v", final, result, err)
				}
				trace, err := svc.traceStore.Load(result.RunID)
				if err != nil || trace.FinalSummary != final.Text || trace.Outcome == nil || trace.Outcome.Status != result.Outcome.Status {
					t.Fatalf("trace=%+v %v", trace, err)
				}
				saved, err := svc.store.Open(result.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(saved.MessagesPath())
				if err != nil || strings.Contains(string(raw), "unproven conclusion") != (mode == session.TranscriptModeFull) {
					t.Fatalf("unexpected raw %s %v", raw, err)
				}
				rows, err := saved.LoadMessages()
				if err != nil || len(rows) == 0 {
					t.Fatal(err)
				}
				meta, ok := rows[len(rows)-1][transcript.DeliveryKey].(map[string]any)
				if !ok || meta["turn_id"] != result.TurnID || meta["item_id"] != final.ItemID || meta["replaces"] == "" {
					t.Fatalf("delivery=%+v", meta)
				}
				nextClient := &taskScriptClient{responses: []agent.AssistantMessage{{Content: "second"}}}
				next := NewService(ServiceOptions{Client: nextClient, WorkspaceRoot: root, SystemPrompt: "test"})
				h, err := next.ConversationHistory(saved.ID(), 0)
				if err != nil || len(h.Messages) == 0 || h.Messages[len(h.Messages)-1].Content != result.Reply {
					t.Fatal(h, err)
				}
				if _, err = next.HandleTurn(t.Context(), TurnRequest{SessionID: saved.ID(), Message: "next"}); err != nil {
					t.Fatal(err)
				}
				input := fmt.Sprint(nextClient.messages)
				if !strings.Contains(input, final.Text) || strings.Contains(input, "unproven conclusion") {
					t.Fatal(input)
				}
			})
		}
	}
}

func TestSubagentResultDistinguishesPatchState(t *testing.T) {
	for state, want := range map[string]string{"failed": "重试生成", "empty": "没有文件变更", "applied": "已应用"} {
		text := subagentResult(&subagent.Task{ID: "task", PatchStatus: state, Result: "preserved result", WorktreePath: "work"})
		if !strings.Contains(text, want) || !strings.Contains(text, "preserved result") || strings.Contains(text, "diff.patch") {
			t.Fatal(text)
		}
	}
}
