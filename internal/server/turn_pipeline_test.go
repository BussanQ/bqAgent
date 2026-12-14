package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"bqagent/internal/agent"
	"bqagent/internal/extagent"
	"bqagent/internal/session"
	"bqagent/internal/tools"
	"bqagent/internal/turn"
)

func assertTurnCommitted(t *testing.T, service *ConversationService, response TurnResponse) *session.Session {
	t.Helper()
	saved, err := service.store.Open(response.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	meta := saved.Meta()
	if meta.LastTurnOutcome == nil || *meta.LastTurnOutcome != response.Outcome || string(meta.Status) != string(response.Outcome.Status) {
		t.Fatalf("API outcome=%+v, saved=%+v", response.Outcome, meta)
	}
	run, err := service.traceStore.Load(response.RunID)
	if err != nil || run.FinishedAt == nil || run.SessionID != saved.ID() || run.TurnID != response.TurnID || run.Outcome == nil || *run.Outcome != response.Outcome || string(run.Status) != string(meta.Status) {
		t.Fatalf("trace=%+v err=%v response=%+v", run, err, response)
	}
	return saved
}

func TestTurnFinalizerPublishesAfterCommit(t *testing.T) {
	for name, inv := range map[string]Invocation{"chat": Chat, "foreground": Foreground, "background": Background, "evaluation": Evaluation} {
		t.Run(name, func(t *testing.T) {
			service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), SystemPrompt: "base", Client: &modelRecordingClient{}, RunTraceEnabled: true})
			var id string
			var final []turn.Event
			response, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{Message: "question"}, TurnOptions{Invocation: inv, Stream: true, SessionSink: func(s string) { id = s }, MessageSink: func(event turn.Event) {
				if event.Phase != "final_answer" {
					return
				}
				final = append(final, event)
				saved, err := service.store.Open(id)
				if err != nil {
					t.Fatal(err)
				}
				trace, err := service.traceStore.Load(saved.Meta().LastRunID)
				if err != nil || trace.FinishedAt == nil || saved.Meta().Status != session.StatusCompleted {
					t.Fatalf("event before settlement: %+v %v", trace, err)
				}
				history, err := saved.LoadWorkingMessages()
				if err != nil || len(history) == 0 || history[len(history)-1]["content"] != event.Text {
					t.Fatalf("history before delivery: %v %v", history, err)
				}
				_, release, err := service.store.OpenForWrite(id)
				if err == nil {
					release()
				}
				if !errors.Is(err, session.ErrContextBusy) {
					t.Errorf("lease released before publication, err=%v", err)
				}
			}})
			if err != nil || len(final) != 1 || final[0].TurnID != response.TurnID || final[0].Text != response.Reply || response.Reply != "ok" {
				t.Fatalf("result=%+v final=%v err=%v", response, final, err)
			}
			saved := assertTurnCommitted(t, service, response)
			if saved.Meta().Chat == inv.single() || saved.Meta().Background != (inv == Background) {
				t.Fatalf("session kind lost: %+v", saved.Meta())
			}
		})
	}
}

func TestTurnFinalizerSnapshotFailureSuppressesFinalAnswer(t *testing.T) {
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: &modelRecordingClient{}, RunTraceEnabled: true, SystemPrompt: "base", SessionOptions: &session.Options{TranscriptMode: session.TranscriptModeFull}})
	final := false
	response, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{Message: "hello"}, TurnOptions{
		SessionSink: func(id string) {
			saved, err := service.store.Open(id)
			if err != nil {
				t.Fatal(err)
			}
			// Full mode can still append the journal, but atomic snapshot replacement fails.
			if err := os.Mkdir(saved.WorkingMessagesPath(), 0700); err != nil {
				t.Fatal(err)
			}
		},
		MessageSink: func(e turn.Event) {
			if e.Phase == "final_answer" {
				final = true
			}
		},
	})
	if err == nil || response.Outcome.Status != turn.Failed || final || response.Reply != "" {
		t.Fatalf("err=%v final=%v result=%+v", err, final, response)
	}
	assertTurnCommitted(t, service, response)
}

func TestTurnControlCommandsPreserveFeedbackTargetAndHistory(t *testing.T) {
	client := &modelRecordingClient{}
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), SystemPrompt: "base", Client: client, Model: "initial", Models: []string{"next"}, RunTraceEnabled: true})
	first, err := service.HandleTurn(t.Context(), TurnRequest{Message: "question"})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"/ask", "/run", "/model next", "/fast on", "/feedback up"} {
		var events []turn.Event
		r, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{SessionID: first.SessionID, Message: message}, TurnOptions{MessageSink: func(e turn.Event) { events = append(events, e) }})
		if err != nil || r.RunID == first.RunID || len(events) != 1 || events[0].Text != r.Reply || events[0].Phase != "final_answer" {
			t.Fatalf("command %s, response=%+v events=%v err=%v", message, r, events, err)
		}
		saved := assertTurnCommitted(t, service, r)
		if saved.Meta().LastRunID != first.RunID || message == "/feedback up" && !strings.Contains(r.Reply, first.RunID) {
			t.Fatalf("feedback target changed after %s: %s", message, r.Reply)
		}
		history, err := saved.LoadWorkingMessages()
		if err != nil || len(history) < 2 || history[len(history)-2]["content"] != message || history[len(history)-1]["content"] != r.Reply {
			t.Fatalf("command history: %v %v", history, err)
		}
		count := 0
		for _, row := range history {
			if row["role"] == "user" && row["content"] == message {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%d submissions for %s", count, message)
		}
	}
	if len(client.models) != 1 {
		t.Fatal(client.models)
	}
}

func TestTurnControlFailureRollsBackSettings(t *testing.T) {
	for _, command := range []string{"/model next", "/fast on", "/ask"} {
		t.Run(command, func(t *testing.T) {
			service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), SystemPrompt: "base", Models: []string{"next"}, RunTraceEnabled: true})
			saved, err := service.store.Create(session.CreateOptions{Chat: true})
			if err != nil {
				t.Fatal(err)
			}
			r, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{SessionID: saved.ID(), Message: command}, TurnOptions{SessionSink: func(string) {
				if err := os.Rename(saved.MessagesPath(), saved.MessagesPath()+".backup"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(saved.MessagesPath(), 0700); err != nil {
					t.Fatal(err)
				}
			}})
			if err == nil || r.Outcome.Status != turn.Failed {
				t.Fatalf("%+v %v", r, err)
			}
			meta := assertTurnCommitted(t, service, r).Meta()
			if meta.FastMode || meta.CurrentModel != "" || storedChatMode(meta.CurrentMode) != ChatModeRun {
				t.Fatalf("settings escaped failed history append: %+v", meta)
			}
		})
	}
}

func TestTurnExternalSessionUsesCommonFinalizer(t *testing.T) {
	root := t.TempDir()
	broker := newGroupTestBroker(root, &groupACPLog{prompts: map[string][]string{}}, extagent.AgentCursor)
	defer broker.Close()
	service := NewConversationService(ServiceOptions{WorkspaceRoot: root, ExternalBroker: broker, SystemPrompt: "base", RunTraceEnabled: true})
	id := ""
	for _, message := range []string{"/cursor hello", "again", "/default"} {
		r, err := service.HandleTurn(t.Context(), TurnRequest{SessionID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		id = r.SessionID
		saved := assertTurnCommitted(t, service, r)
		if message == "/default" {
			if r.ActiveAgent != "" {
				t.Fatalf("still routed to %q", r.ActiveAgent)
			}
		} else if r.ReplyAgent != extagent.AgentCursor || r.Reply != "cursor 结论" {
			t.Fatalf("%+v", r)
		}
		history, err := saved.LoadWorkingMessages()
		if err != nil || len(history) == 0 || history[len(history)-1]["content"] != r.Reply {
			t.Fatalf("history=%v err=%v", history, err)
		}
	}
}

func TestChannelDeliveryRetriesWithoutRepeatingTurn(t *testing.T) {
	client := &modelRecordingClient{}
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: client, SystemPrompt: "base", RunTraceEnabled: true})
	runner := NewChannelTurnRunner(service)
	var state ChannelConversationState
	sends := 0
	transient := errors.New("delivery failed")
	options := ChannelTurnOptions{
		PeerKey: "local", DedupeKey: "one", Message: "question",
		LoadState:    func() (ChannelConversationState, error) { return state, nil },
		SaveState:    func(s ChannelConversationState) error { state = s; return nil },
		SendProgress: func(context.Context, string) error { return nil },
		SendReply: func(_ context.Context, reply string) error {
			sends++
			if reply != "ok" {
				t.Fatalf("reply=%q", reply)
			}
			if sends == 1 {
				return transient
			}
			return nil
		}}
	if _, err := runner.Process(t.Context(), options); !errors.Is(err, transient) {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := runner.Process(t.Context(), options); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.models) != 1 || sends != 2 || state.PendingReply != "" || state.LastCompletedKey != "one" {
		t.Fatalf("delivery=%+v calls=%d sends=%d", state, len(client.models), sends)
	}
}

func TestChannelPeerWaitHonorsCancellation(t *testing.T) {
	runner := NewChannelTurnRunner(NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir()}))
	unlock := runner.locker.Lock("busy")
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runner.Process(ctx, ChannelTurnOptions{PeerKey: "busy", Message: "hello", LoadState: func() (ChannelConversationState, error) {
			return ChannelConversationState{}, errors.New("unexpected state load")
		}, SaveState: func(ChannelConversationState) error { return nil }, SendReply: func(context.Context, string) error { return nil }})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait ignored deadline")
	}
}

func TestTurnCancelledBeforeDispatchRollsBackMode(t *testing.T) {
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), SystemPrompt: "base", RunTraceEnabled: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := service.HandleTurnWithOptions(ctx, TurnRequest{Message: "/ask"}, TurnOptions{SessionSink: func(string) { cancel() }})
	if !errors.Is(err, context.Canceled) || r.Outcome.Status != turn.Interrupted || r.Mode != ChatModeRun {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	saved := assertTurnCommitted(t, service, r)
	history, err := saved.LoadMessages()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range history {
		if row["role"] == "user" {
			t.Fatalf("cancelled command reached history: %v", history)
		}
	}
}

func TestTurnRestoreFailureClosesTraceAndReleasesLease(t *testing.T) {
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), SystemPrompt: "base", RunTraceEnabled: true})
	saved, err := service.store.Create(session.CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(saved.MessagesPath(), 0700); err != nil {
		t.Fatal(err)
	}
	r, err := service.HandleTurn(t.Context(), TurnRequest{SessionID: saved.ID(), Message: "hello"})
	if err == nil || r.Outcome.Status != turn.Failed || r.Reply != "" {
		t.Fatalf("result=%+v, err=%v", r, err)
	}
	assertTurnCommitted(t, service, r)
	_, release, err := service.store.OpenForWrite(saved.ID())
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestTurnExternalCancellationPreservesInterruptedHistory(t *testing.T) {
	root := t.TempDir()
	external := &blockingGroupACP{started: make(chan struct{})}
	broker := extagent.NewBroker(extagent.NewStateStore(root), map[extagent.AgentName]extagent.DetectionResult{
		extagent.AgentCursor: {Agent: extagent.AgentCursor, Preferred: &extagent.AgentTransport{Agent: extagent.AgentCursor, Kind: extagent.TransportACP, Command: extagent.CommandSpec{Command: "cursor-agent"}}},
	}, func(context.Context, extagent.CommandSpec, string) (extagent.ACPClient, error) { return external, nil })
	defer broker.Close()
	service := NewConversationService(ServiceOptions{WorkspaceRoot: root, SystemPrompt: "base", ExternalBroker: broker, RunTraceEnabled: true})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		select {
		case <-external.started:
			cancel()
		case <-ctx.Done():
		}
	}()
	r, err := service.HandleTurn(ctx, TurnRequest{Message: "/cursor hello"})
	if !errors.Is(err, context.Canceled) || r.Outcome.Status != turn.Interrupted || r.Reply != "" {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	history, err := assertTurnCommitted(t, service, r).LoadWorkingMessages()
	if err != nil || len(history) == 0 || history[len(history)-1]["content"] != "已停止生成。" {
		t.Fatalf("history=%v err=%v", history, err)
	}
}

func TestTurnForegroundRejectsMissingResumeSession(t *testing.T) {
	client := &modelRecordingClient{}
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), Client: client})
	for _, inv := range []Invocation{Foreground, Background} {
		r, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{SessionID: "missing-session", Message: "hello"}, TurnOptions{Invocation: inv})
		if !errors.Is(err, os.ErrNotExist) || r.SessionID != "" || len(client.models) != 0 {
			t.Fatalf("result=%+v calls=%v err=%v", r, client.models, err)
		}
	}
}

func TestTurnSavedAskPermissionsAcrossInvocations(t *testing.T) {
	for name, inv := range map[string]Invocation{"chat": Chat, "foreground": Foreground, "background": Background, "evaluation": Evaluation} {
		t.Run(name, func(t *testing.T) {
			client := &groupTestClient{responses: []agent.AssistantMessage{
				{ToolCalls: []agent.ToolCall{{ID: "denied", Function: agent.FunctionCall{Name: "write_file", Arguments: "{}"}}}},
				{Content: "read-only answer", Phase: "final_answer"},
			}}
			writes := 0
			service := NewConversationService(ServiceOptions{
				WorkspaceRoot: t.TempDir(), SystemPrompt: "base", Client: client, RunTraceEnabled: true, TaskToolEnabled: true,
				ToolDefinitions: tools.Definitions(),
				Functions:       map[string]tools.Function{"write_file": func(context.Context, map[string]any) (string, error) { writes++; return "unexpected write", nil }},
			})
			saved, err := service.store.Create(session.CreateOptions{Chat: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := saved.SetCurrentMode("ask"); err != nil {
				t.Fatal(err)
			}
			result, err := service.HandleTurnWithOptions(t.Context(), TurnRequest{SessionID: saved.ID(), Message: "inspect"}, TurnOptions{Invocation: inv, MaxIterations: 2})
			if err != nil || result.Mode != ChatModeAsk || result.Reply != "read-only answer" || writes != 0 || len(client.tools) != 2 {
				t.Fatalf("response=%+v writes=%d err=%v", result, writes, err)
			}
			for _, definitions := range client.tools {
				for _, definition := range definitions {
					if !tools.AccessFor(definition.Function.Name).ReadOnly {
						t.Fatalf("unsafe definition: %s", definition.Function.Name)
					}
				}
			}
			assertTurnCommitted(t, service, result)
		})
	}
}

func TestTurnCancelledModelChangeLeavesSelectionIntact(t *testing.T) {
	service := NewConversationService(ServiceOptions{WorkspaceRoot: t.TempDir(), Model: "one", Models: []string{"one", "two"}})
	saved, err := service.store.Create(session.CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	release := service.locker.Lock(saved.ID())
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.SelectSessionModelContext(ctx, saved.ID(), "two") }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled model change remained queued")
	}
	reopened, err := service.store.Open(saved.ID())
	if err != nil || reopened.Meta().CurrentModel != "" {
		t.Fatalf("cancelled change affected model: %v", err)
	}
}
