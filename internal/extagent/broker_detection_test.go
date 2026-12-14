package extagent

import (
	"context"
	"errors"
	"testing"
)

func TestLazyBrokerDoesNotProbeForBuiltinTurns(t *testing.T) {
	root := t.TempDir()
	broker := NewLazyBroker(t.Context(), NewStateStore(root), Config{WorkspaceRoot: root}, nil, nil)
	defer broker.Close()
	calls := 0
	broker.startDetection = func() { calls++; broker.publishDetections(nil) }
	if name, _, _, err := broker.Resolve("hello", "sample", "", false); err != nil || name != "" {
		t.Fatalf("name=%q err=%v", name, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := broker.waitForDetections(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("probed before a native request")
	}
	if err := broker.waitForDetections(t.Context()); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
