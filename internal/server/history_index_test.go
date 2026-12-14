package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"bqagent/internal/agent"
	"bqagent/internal/session"
	"bqagent/internal/transcript"
)

func TestHistoryIndexBoundsTailAndPreservesProjection(t *testing.T) {
	root := t.TempDir()
	svc := NewService(ServiceOptions{WorkspaceRoot: root})
	s, err := svc.store.Create(session.CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for i := 0; i < 96; i++ {
		rows = append(rows, map[string]any{"role": "user", "content": strings.Repeat("中", 2048)}, map[string]any{"role": "assistant", "content": "ok"})
	}
	rows = append(rows, map[string]any{"role": "user", "content": "last"},
		map[string]any{"role": "assistant", "tool_calls": []agent.ToolCall{{ID: "a", Function: agent.FunctionCall{Name: "read_file", Arguments: "{}"}}}},
		map[string]any{"role": "tool", "tool_call_id": "a", "content": "last tool details"},
		map[string]any{"role": transcript.CandidateRole, "content": "unapproved"},
		map[string]any{"role": "assistant", "content": "final"})
	if err := s.RewriteMessages(rows); err != nil {
		t.Fatal(err)
	}
	check := func(budget int) {
		t.Helper()
		got, err := svc.conversationHistory(s.ID(), budget, true)
		if err != nil {
			t.Fatal(err)
		}
		baseline := NewService(ServiceOptions{WorkspaceRoot: root})
		baseline.historyIndexes = nil
		want, err := baseline.conversationHistory(s.ID(), budget, true)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("projection differs at %d: omitted %d/%d messages %d/%d err %v", budget, got.Omitted, want.Omitted, len(got.Messages), len(want.Messages), err)
		}
	}
	check(-1)
	check(200)
	info, err := os.Stat(s.MessagesPath())
	if err != nil {
		t.Fatal(err)
	}
	idx := svc.historyIndexes.get(s.MessagesPath(), info)
	if idx == nil {
		t.Fatal("no segment index")
	}
	start, count := idx.window(200)
	if count == 0 || start < info.Size()/2 {
		t.Fatalf("start=%d size=%d omitted=%d", start, info.Size(), count)
	}
	t.Logf("journal=%d warm read=%d budget=200 omitted before final trim=%d", info.Size(), info.Size()-start, count)
	view, positions, _, err := svc.loadHistoryWindow(s, 200, true, false)
	if err != nil || len(view) < 4 || len(view) != len(positions) {
		t.Fatalf("window=%d offsets=%d err=%v", len(view), len(positions), err)
	}
	for i, offset := range positions {
		row, err := s.ReadMessageAt(offset, 1<<20)
		if err != nil || !reflect.DeepEqual(row, view[i]) {
			t.Fatalf("invalid absolute offset %d", offset)
		}
	}
	check(1)
	check(historyBytes([]ConversationHistoryMessage{{Role: "assistant", Content: "final"}}))
	if err := s.RecordMessage(map[string]any{"role": "user", "content": "append"}); err != nil {
		t.Fatal(err)
	}
	check(124)
	rows[len(rows)-1]["content"] = "rewritten"
	if err := s.RewriteMessages(rows); err != nil {
		t.Fatal(err)
	}
	check(128)
	if err := s.StartContext("clear-test", "", func(next *session.Session) error {
		return next.RecordMessage(map[string]any{"role": "user", "content": "current"})
	}); err != nil {
		t.Fatal(err)
	}
	check(2)
	check(129)
	if err := s.RewindContext("rewind-test", "codex", "target", func(next *session.Session) error {
		return next.RecordMessage(map[string]any{"role": "user", "content": "restored"})
	}); err != nil {
		t.Fatal(err)
	}
	check(128)
}

func TestHistoryIndexFallsBackForExternalInputs(t *testing.T) {
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir()})
	s, err := svc.store.Create(session.CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	msg := map[string]any{"role": "user", "content": "once", transcript.ExternalInputKey: "external"}
	if err := s.RecordMessages(msg, map[string]any{"role": "assistant", "content": strings.Repeat("a", historySegmentBytes)}, msg); err != nil {
		t.Fatal(err)
	}
	h, err := svc.ConversationHistory(s.ID(), 64)
	info, statErr := os.Stat(s.MessagesPath())
	if statErr != nil {
		t.Fatal(statErr)
	}
	if idx := svc.historyIndexes.get(s.MessagesPath(), info); idx == nil || !idx.fallback {
		t.Fatal("fallback not cached")
	}
	if err != nil || len(h.Messages) != 1 || h.Messages[0].Role != "assistant" || h.Omitted != 1 {
		t.Fatalf("%+v %v", h, err)
	}
}

func TestDeleteConversationRemovesWriterLock(t *testing.T) {
	svc := NewService(ServiceOptions{WorkspaceRoot: t.TempDir()})
	s, err := svc.store.Create(session.CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := svc.store.OpenForWrite(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	release()
	path := filepath.Join(filepath.Dir(s.Dir()), "."+s.ID()+".writer.lock")
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	new(handler).deleteConversation(w, svc, s.ID())
	if _, err = os.Stat(path); w.Code != 200 || !os.IsNotExist(err) {
		t.Fatal(w.Body.String(), err)
	}
}
