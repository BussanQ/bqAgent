package subagent

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"bqagent/internal/extagent"
	apptrace "bqagent/internal/trace"
)

type completionFiles struct {
	result     []byte
	output     []byte
	patch      []byte
	artifacts  []byte
	finalTree  string
	headCommit string
	changed    []string
	metadata   []apptrace.Artifact
}

func (m *Manager) finishCompleted(id, lease string, task *Task, response extagent.TurnResponse) error {
	result := response.Reply
	if int64(len(result)) > task.Budget.MaxLogSize {
		result = result[:task.Budget.MaxLogSize] + "\n... [truncated]"
	}
	// Generating a git diff can take seconds on a large worktree. Do all such
	// work before obtaining the metadata lock; the final Update fences the
	// prepared data with the current lease and status so Cancel still wins.
	fail := func(cause error) error {
		finished := time.Now().UTC()
		_, saveErr := m.store.Update(id, lease, []Status{StatusRunning}, func(current *Task) error {
			current.Result, current.ExternalSessionID = result, response.State.ExternalSessionID
			current.Status, current.Error, current.FinishedAt = StatusFailed, cause.Error(), &finished
			current.ExecutionSucceeded, current.PatchStatus = true, "failed"
			return nil
		})
		if saveErr == nil {
			_ = m.store.Event(id, "patch_failed", map[string]any{"error": cause.Error()})
		}
		return errors.Join(cause, saveErr)
	}
	prepared, err := m.prepareCompletionFiles(task, result)
	if err != nil {
		return fail(err)
	}

	finished := time.Now().UTC()
	accepted := false
	_, err = m.store.Update(id, lease, []Status{StatusRunning}, func(current *Task) error {
		accepted = true
		if err := m.store.writeCompletionFiles(id, prepared); err != nil {
			return err
		}
		current.ExternalSessionID, current.Result = response.State.ExternalSessionID, result
		current.HeadCommit, current.Artifacts = prepared.headCommit, prepared.metadata
		current.ExecutionSucceeded, current.PatchStatus = true, "ready"
		current.ChangedFiles, current.FinalTree = prepared.changed, prepared.finalTree
		if len(prepared.patch) == 0 {
			current.PatchStatus = "empty"
		}
		current.FinishedAt, current.Status = &finished, StatusCompleted
		return nil
	})
	if err != nil {
		if !accepted {
			return err
		}
		return fail(err)
	} else {
		_ = m.store.Event(id, "completed", map[string]any{"external_session_id": response.State.ExternalSessionID})
	}
	return err
}

func (m *Manager) prepareCompletionFiles(task *Task, result string) (*completionFiles, error) {
	dir, err := m.store.Dir(task.ID)
	if err != nil {
		return nil, err
	}
	if task.WorktreePath == "" || task.BaseCommit == "" {
		return nil, errors.New("missing worktree baseline")
	}
	head, err := gitOutput(task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	final, err := snapshotTree(task.WorktreePath)
	if err != nil {
		return nil, err
	}
	base := task.BaseTree
	if base == "" {
		if task.IncludeDirty {
			return nil, errors.New("legacy task lacks dirty baseline; preserve the worktree for manual review")
		}
		base = task.BaseCommit
	}
	patch, changed, err := diffTrees(base, final, func(args ...string) (string, error) { return gitOutput(task.WorktreePath, args...) })
	if err != nil {
		return nil, err
	}
	patchPath := filepath.Join(dir, "diff.patch")
	metadata := []apptrace.Artifact{{Path: patchPath, Kind: "git_diff", Size: int64(len(patch)), SHA256: apptrace.HashText(patch)}}
	artifacts, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return nil, err
	}
	return &completionFiles{
		result: []byte(result + "\n"), output: []byte(result + "\n"), patch: []byte(patch),
		artifacts: append(artifacts, '\n'), headCommit: strings.TrimSpace(head), finalTree: final, metadata: metadata, changed: changed,
	}, nil
}

func (s *Store) writeCompletionFiles(id string, files *completionFiles) error {
	taskRoot, _, err := s.openTaskRoot(id, false)
	if err != nil {
		return err
	}
	defer taskRoot.Close()
	for _, file := range []struct {
		name    string
		content []byte
	}{
		{"result.md", files.result},
		{"output.log", files.output},
		{"diff.patch", files.patch},
		{"artifacts.json", files.artifacts},
	} {
		if err := writeRootAtomic(taskRoot, file.name, file.content, 0o644); err != nil {
			return err
		}
	}
	return nil
}
