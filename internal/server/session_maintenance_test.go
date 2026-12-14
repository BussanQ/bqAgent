package server

import (
	"os"
	"path/filepath"
	"testing"

	"bqagent/internal/session"
)

func TestNewServiceStoresSessionsInGlobalAgentDirectory(t *testing.T) {
	workspaceRoot := t.TempDir()
	agentDir := filepath.Join(t.TempDir(), ".agent")
	service := NewService(ServiceOptions{WorkspaceRoot: workspaceRoot, AgentDir: agentDir})

	savedSession, err := service.store.Create(session.CreateOptions{Task: "global session"})
	if err != nil {
		t.Fatal(err)
	}
	if savedSession.Dir() != filepath.Join(agentDir, "sessions", session.WorkspaceDirectoryName(workspaceRoot), savedSession.ID()) {
		t.Fatalf("session dir = %q, want global agent directory", savedSession.Dir())
	}
	if _, err := os.Stat(filepath.Join(workspaceRoot, ".agent")); !os.IsNotExist(err) {
		t.Fatalf("service created workspace .agent: %v", err)
	}
}

func TestNewServicePreservesFullTranscripts(t *testing.T) {
	root := t.TempDir()
	fullStore := session.NewStore(root, session.Options{TranscriptMode: session.TranscriptModeFull, OutputMaxBytes: session.DefaultOutputMaxBytes})
	savedSession, err := fullStore.Create(session.CreateOptions{Task: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := savedSession.RecordMessage(map[string]any{"role": "tool", "content": "legacy raw result"}); err != nil {
		t.Fatal(err)
	}
	if err := savedSession.SaveWorkingMessages([]map[string]any{{"role": "assistant", "content": "compact summary"}}); err != nil {
		t.Fatal(err)
	}
	if err := savedSession.MarkCompleted(); err != nil {
		t.Fatal(err)
	}

	options := session.Options{TranscriptMode: session.TranscriptModeCompact, OutputMaxBytes: session.DefaultOutputMaxBytes}
	_ = NewService(ServiceOptions{WorkspaceRoot: root, SessionOptions: &options})
	messages, err := savedSession.LoadMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0]["content"] != "legacy raw result" {
		t.Fatalf("maintained messages = %#v", messages)
	}
}

func TestNewServiceDefersAllSessionMaintenance(t *testing.T) {
	root := t.TempDir()
	store := session.NewStore(root)
	var existing []*session.Session
	for range 12 {
		s, err := store.Create(session.CreateOptions{Chat: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.MarkCompleted(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.WorkingMessagesPath(), []byte("{\"role\":\"user\",\"content\":\"pending\"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		existing = append(existing, s)
	}
	_ = NewService(ServiceOptions{WorkspaceRoot: root})
	for _, s := range existing {
		if _, err := os.Stat(s.WorkingMessagesPath()); err != nil {
			t.Fatal("snapshot changed on startup", err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(s.Dir()), "."+s.ID()+".writer.lock")); !os.IsNotExist(err) {
			t.Fatal("unexpected startup lease", err)
		}
	}
	t.Logf("%d existing sessions, 0 writer locks or migrations on startup", len(existing))
}
