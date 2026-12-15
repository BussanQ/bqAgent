package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegressionRepeatedMissingFile(t *testing.T) {
	c := &stubClient{}
	for i := 0; i < 8; i++ {
		c.responses = append(c.responses, AssistantMessage{Content: "Done."})
	}
	a := NewWithOptions(c, "test", Options{WorkspaceRoot: t.TempDir(), Stage: StageConfig{RepeatedFailureLimit: 3, LoopProtection: true}})
	r, e := a.RunTurn(context.Background(), []map[string]any{{"role": "user", "content": "Write result.json."}}, 8)
	if e != nil || len(c.messages) > 3 {
		t.Errorf("requests=%d outcome=%+v error=%v", len(c.messages), r.Outcome, e)
	}
}

func TestFileFailureResetsOnlyForChangedArtifact(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	state := &runState{}
	check := func(want int) {
		t.Helper()
		err := checkOutputFile(t.Context(), root, "result.json")
		if err == nil {
			t.Fatal("invalid file accepted")
		}
		state.noteFileFailure(err)
		if state.fileFailures != want {
			t.Fatalf("%d want %d", state.fileFailures, want)
		}
	}
	check(1)
	check(2)
	path := filepath.Join(dir, "result.json")
	for _, value := range []string{"", "{", "["} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		check(1)
		check(2)
	}
	if err := os.Truncate(path, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(checkOutputFile(t.Context(), root, "result.json"), errOutputCheckLimit) {
		t.Fatal("detector capacity was treated as invalid content")
	}
}

func TestDeliveryReviewDisabledReportsFileCheckLimit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	client := &stubClient{responses: []AssistantMessage{{Content: "Done."}}}
	app := NewWithOptions(client, "test", Options{WorkspaceRoot: root})
	result, err := app.RunTurn(t.Context(), []map[string]any{{"role": "user", "content": "Write large.json."}}, 1)
	if err != nil || result.Outcome.Reason != "output_check_limit" || !strings.Contains(result.Outcome.Notice, "large.json") || len(client.options) != 1 {
		t.Fatalf("outcome=%+v requests=%d err=%v", result.Outcome, len(client.options), err)
	}
}

func TestUnverifiedOutputDoesNotMaskMissingSibling(t *testing.T) {
	root := t.TempDir()
	large := filepath.Join(root, "large.json")
	if err := os.WriteFile(large, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	paths := []string{"large.json", "other.txt"}
	if err := checkOutputFiles(t.Context(), root, paths); !errors.Is(err, os.ErrNotExist) || errors.Is(err, errOutputCheckLimit) {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other.txt"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkOutputFiles(t.Context(), root, paths); !errors.Is(err, errOutputCheckLimit) {
		t.Fatal(err)
	}
}
