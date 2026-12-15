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

func rejectedReviewResult(t *testing.T) (*Service, TurnResponse) {
	t.Helper()
	c := &taskScriptClient{responses: []agent.AssistantMessage{
		{Content: "全部达标", Usage: agent.TokenUsage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}},
		{Content: `{"checks":[{"id":1,"pass":false,"gap":"缺少证据"}]}`, Usage: agent.TokenUsage{PromptTokens: 18, CompletionTokens: 2, TotalTokens: 20}},
	}}
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: c, SystemPrompt: "test", RunTraceEnabled: true, DeliveryReviewEnabled: true})
	r, err := svc.HandleTurnWithOptions(context.Background(), TurnRequest{Message: "请逐项审核方案并说明依据"}, TurnOptions{MaxIterations: 1})
	if err != nil || len(c.messages) != 2 || r.Outcome.Reason != "max_iterations" {
		t.Fatalf("err=%v requests=%v outcome=%v", err, len(c.messages), r.Outcome)
	}
	return svc, r
}

func TestServiceDeliveryReviewDisabledByDefault(t *testing.T) {
	client := &taskScriptClient{responses: []agent.AssistantMessage{{Content: "审核结果"}}}
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: client, SystemPrompt: "test"})
	r, err := svc.HandleTurnWithOptions(t.Context(), TurnRequest{Message: "请逐项审核方案并说明依据"}, TurnOptions{MaxIterations: 1})
	if err != nil || len(client.messages) != 1 || r.Reply != "审核结果" || r.Outcome.Status != turn.Completed || r.Outcome.Notice != "" {
		t.Fatalf("err=%v requests=%d outcome=%+v reply=%q", err, len(client.messages), r.Outcome, r.Reply)
	}
}

func TestRegressionRejectedHistory(t *testing.T) {
	svc, r := rejectedReviewResult(t)
	h, err := svc.ConversationHistory(r.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Messages) == 0 {
		t.Fatal("no messages")
	}
	last := h.Messages[len(h.Messages)-1]
	if last.Content != r.Reply {
		t.Errorf("reply=%q last history=%q role=%v", r.Reply, last.Content, last.Role)
	}
}

func TestRegressionTraceUsage(t *testing.T) {
	svc, r := rejectedReviewResult(t)
	meta, err := svc.traceStore.Load(r.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Usage.TotalTokens != 30 || meta.ByPurpose["review"].Usage.TotalTokens != 20 || meta.ByPurpose["main"].Usage.TotalTokens != 10 || meta.ByPurpose["review"].Calls != 1 {
		t.Errorf("main=10 review=20 trace=%d", meta.Usage.TotalTokens)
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
					{Content: `{"checks":[{"id":1,"pass":false,"gap":"review-only-note"},{"id":2,"pass":false,"gap":"missing paragraphs"}]}`},
					{Content: "中文标题\n\n第一段\n\n第二段"},
					{Content: `{"checks":[{"id":1,"pass":true,"basis":"标题","source":"draft","evidence":"中文标题"},{"id":2,"pass":true,"basis":"段落","source":"draft","evidence":"第一段 第二段"}]}`},
				}}
				svc := NewService(ServiceOptions{Client: c, WorkspaceRoot: root, SessionOptions: &session.Options{TranscriptMode: mode}, SystemPrompt: "test", RunTraceEnabled: true, DeliveryReviewEnabled: true})
				maxIterations := 1
				if repair {
					maxIterations = 2
				}
				var final turn.Event
				result, err := svc.HandleTurnWithOptions(t.Context(), TurnRequest{Message: "- 写一个中文标题\n- 正文两个段落"}, TurnOptions{MaxIterations: maxIterations, Stream: true, MessageSink: func(event turn.Event) {
					if event.Phase == "final_answer" {
						final = event
					}
				}})
				if err != nil || final.Text == "" || final.Text != result.Reply || repair != (result.Reply == "中文标题\n\n第一段\n\n第二段") {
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
				if err != nil || strings.Contains(string(raw), "review-only-note") || strings.Contains(string(raw), "unproven conclusion") != (mode == session.TranscriptModeFull) {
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
				if !strings.Contains(input, final.Text) || strings.Contains(input, "unproven conclusion") || strings.Contains(input, "review-only-note") {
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

type cancelledReviewClient struct {
	taskScriptClient
	cancel context.CancelFunc
}

func (c *cancelledReviewClient) CreateChatCompletionStream(ctx context.Context, _ string, _ []map[string]any, _ []tools.Definition, _ func(string)) (agent.AssistantMessage, error) {
	if c.cancel != nil {
		c.cancel()
		return agent.AssistantMessage{}, ctx.Err()
	}
	return agent.AssistantMessage{}, errors.New("private-review-error")
}

func TestReviewInterruptionAndUnavailabilityAfterReopen(t *testing.T) {
	for _, mode := range []session.TranscriptMode{session.TranscriptModeCompact, session.TranscriptModeFull} {
		for _, interrupt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%v", mode, interrupt), func(t *testing.T) {
				root := t.TempDir()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := &cancelledReviewClient{}
				client.responses = []agent.AssistantMessage{{Content: "candidate"}}
				if interrupt {
					client.cancel = cancel
				}
				svc := NewService(ServiceOptions{Client: client, WorkspaceRoot: root, SessionOptions: &session.Options{TranscriptMode: mode}, SystemPrompt: "test", RunTraceEnabled: true, DeliveryReviewEnabled: true})
				r, err := svc.HandleTurn(ctx, TurnRequest{Message: "请逐项审核并说明依据"})
				if interrupt {
					if !errors.Is(err, context.Canceled) || r.Outcome.Status != turn.Interrupted || r.Reply != "" {
						t.Fatalf("got %+v %v", r, err)
					}
				} else if err != nil || r.Reply != "candidate" || r.Outcome.Notice == "" || r.Outcome.Reason != "delivery_review_unavailable" {
					t.Fatalf("got %+v %v", r, err)
				}
				next := NewService(ServiceOptions{WorkspaceRoot: root, SystemPrompt: "test", RunTraceEnabled: true})
				h, err := next.ConversationHistory(r.SessionID, 0)
				if err != nil || len(h.Messages) == 0 || (h.Messages[len(h.Messages)-1].Content == "candidate") == interrupt {
					t.Fatalf("history %+v %v", h, err)
				}
				tr, err := next.traceStore.Load(r.RunID)
				if err != nil || tr.Outcome == nil || tr.Outcome.Status != r.Outcome.Status || tr.FinalSummary != r.Reply {
					t.Fatal(tr, err)
				}
				saved, err := next.store.Open(r.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{saved.OutputPath(), saved.MessagesPath(), filepath.Join(root, ".agent", "runs", r.RunID, "events.jsonl")} {
					raw, err := os.ReadFile(path)
					if err != nil || strings.Contains(string(raw), "private-review-error") {
						t.Fatalf("review detail leaked into %s or file missing: %v", path, err)
					}
				}
			})
		}
	}
}
