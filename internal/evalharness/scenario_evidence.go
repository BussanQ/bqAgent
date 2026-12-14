package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"bqagent/internal/agent"
	"bqagent/internal/memory"
	"bqagent/internal/server"
	"bqagent/internal/session"
	"bqagent/internal/tools"
	apptrace "bqagent/internal/trace"
)

// Execution, trace parsing and session inspection may fail independently.
func (e *Evidence) collectTurnEvidence(root, runID string, store *session.Store, output string, runErr error) error {
	if runID != "" {
		runErr = errors.Join(runErr, e.readRunEvents(root, runID))
	}
	if e.SessionID != "" {
		runErr = errors.Join(runErr, e.checkSession(store, output))
	}
	return runErr
}

func (e *Evidence) checkSession(store *session.Store, output string) error {
	s, err := store.Open(e.SessionID)
	if err != nil {
		return err
	}
	e.Persisted = false
	e.Outcome = string(s.Meta().Status)
	if e.Channel != "" && e.Channel != "http" {
		e.ChannelRunID = s.Meta().LastRunID
	}
	rows, err := s.LoadMessages()
	if err != nil {
		return err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i]["role"] == "user" {
			break
		}
		if rows[i]["role"] == "assistant" {
			visible := agent.PersistedFinalContent(rows[i])
			if e.Channel == "qq" || e.Channel == "weixin" {
				visible = server.SanitizeChannelReply(visible)
			}
			e.Persisted = output != "" && visible == output
			break
		}
	}
	return nil
}

func checkGitDiff(ctx context.Context, root string, e *Evidence) error {
	// Keep the comparison file outside the model's workspace, and create it
	// after the turn so the agent cannot accidentally change the baseline.
	before, err := os.CreateTemp("", "eval-baseline-*")
	if err != nil {
		return err
	}
	defer os.Remove(before.Name())
	_, writeErr := before.WriteString("mode=off")
	if err := errors.Join(writeErr, before.Close()); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "diff", "--no-color", "--no-index", "--no-ext-diff", "--no-textconv", "--", before.Name(), "config.txt")
	cmd.Dir = root
	patch, err := cmd.Output()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.HasPrefix(string(patch), "diff --git ") {
		return fmt.Errorf("git diff: %w", err)
	}
	e.ChangedFiles = append(e.ChangedFiles, "config.txt")
	return nil
}

// Keep structured hits in memory until the corresponding successful trace
// event is read. The trace preview can end in the middle of a JSON value.
func (e *Evidence) captureRecall(fn tools.Function) tools.Function {
	e.recallByHash = make(map[string][]string)
	var mu sync.Mutex
	return func(ctx context.Context, args map[string]any) (string, error) {
		result, err := fn(ctx, args)
		action, _ := args["action"].(string)
		if err == nil && strings.EqualFold(strings.TrimSpace(action), "search") {
			hits := recallContents(result)
			key := apptrace.HashText(result)
			mu.Lock()
			e.recallByHash[key] = hits
			mu.Unlock()
		}
		return result, err
	}
}

func recallContents(result string) []string {
	var decoded struct {
		Results []memory.Result `json:"results"`
	}
	if json.Unmarshal([]byte(result), &decoded) != nil {
		return nil
	}
	var hits []string
	for _, r := range decoded.Results {
		if r.Entry.ID != "" && r.Entry.State == "active" {
			hits = append(hits, r.Entry.Content)
		}
	}
	return hits
}
