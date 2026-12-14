package runtime

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"bqagent/internal/agent"
	"bqagent/internal/memory"
	"bqagent/internal/session"
	"bqagent/internal/turn"
)

type cancelFirstLease struct{ cancel context.CancelFunc }

func (q cancelFirstLease) LockContext(ctx context.Context, _ string) (func(), error) {
	q.cancel()
	return nil, ctx.Err()
}

type unavailableQueue struct{}

func (unavailableQueue) LockContext(context.Context, string) (func(), error) {
	return nil, os.ErrPermission
}

func TestCreateSessionAbandonsOnlyUnusedSession(t *testing.T) {
	store := session.NewStore(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, _, err := CreateSession(ctx, store, session.CreateOptions{Chat: true}, cancelFirstLease{cancel}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err := CreateSession(t.Context(), store, session.CreateOptions{Chat: true}, unavailableQueue{}); err != os.ErrPermission {
		t.Fatal(err)
	}
	if list, err := store.List(0); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	saved, err := store.Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = saved.RecordMessage(map[string]any{"role": "user", "content": "keep"}); err != nil {
		t.Fatal(err)
	}
	if err = saved.DiscardUnstarted(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(saved.MessagesPath()); err != nil {
		t.Fatal(err)
	}
}
func TestFinishTurnMatchesPersistedOutcome(t *testing.T) {
	store := session.NewStore(t.TempDir())
	saved, err := store.Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := &Conversation{Session: saved}
	for _, tc := range []struct {
		cause error
		want  turn.Status
	}{{nil, turn.Completed}, {context.Canceled, turn.Interrupted}, {os.ErrPermission, turn.Failed}} {
		var result agent.TurnResult
		if err = c.FinishTurn(&result, tc.cause); err != tc.cause {
			t.Fatal(err)
		}
		reopened, err := store.Open(saved.ID())
		if err != nil || result.Outcome.Status != tc.want || *reopened.Meta().LastTurnOutcome != result.Outcome {
			t.Fatal(result.Outcome, err)
		}
	}
	if err = os.Mkdir(saved.MessagesPath(), 0700); err != nil {
		t.Fatal(err)
	}
	result := agent.TurnResult{Messages: []map[string]any{{"role": "user", "content": "x"}}, Outcome: turn.Outcome{Status: turn.Interrupted}}
	if err = c.FinishTurn(&result, nil); err == nil || result.Outcome.Status != turn.Failed || *saved.Meta().LastTurnOutcome != result.Outcome {
		t.Fatal(result.Outcome, err)
	}
}
func TestPrepareSessionNormalizesPromptBeforeMatching(t *testing.T) {
	s, err := session.NewStore(t.TempDir()).Create(session.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p := agent.PromptSnapshot{Stable: "stable", SessionContext: "frozen"}
	if _, err = PrepareSession(s, p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = PrepareSession(s, p, func() (string, error) { return "", errors.New("unnecessary refresh") }); err != nil {
		t.Fatal(err)
	}
}

func TestSessionContextKeepsHealthyMemorySource(t *testing.T) {
	bad, good := memory.NewStore(t.TempDir()), memory.NewStore(t.TempDir())
	if err := os.WriteFile(bad.EntriesPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := good.Add(memory.KindDecision, "use graphite", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(SessionContext("graphite", "", bad, good), "use graphite") {
		t.Fatal("lost other source")
	}
}
