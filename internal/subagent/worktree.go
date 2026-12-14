package subagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"bqagent/internal/privatefile"
)

func (m *Manager) Apply(id string) error {
	lock, err := m.lockDelivery()
	if err != nil {
		return err
	}
	defer lock.Close()
	task, err := m.store.Load(id)
	if err != nil {
		return err
	}
	if task.Status != StatusCompleted {
		return fmt.Errorf("task %s is not completed", id)
	}
	if task.AppliedAt != nil {
		return errors.New("patch already applied")
	}
	if task.PatchStatus == "empty" {
		return errors.New("task completed without file changes")
	}
	dir, err := m.store.Dir(id)
	if err != nil {
		return err
	}
	patch, err := os.ReadFile(filepath.Join(dir, "diff.patch"))
	if err != nil {
		return err
	}
	if err := verifyPatch(task, patch); err != nil {
		return err
	}
	tree, err := snapshotWorkspace(m.workspaceRoot, true)
	if err != nil {
		return err
	}
	baseline := task.BaseTree
	if baseline == "" {
		if task.IncludeDirty || task.BaseCommit == "" {
			return errors.New("cannot verify patch baseline")
		}
		raw, err := gitOutput(m.workspaceRoot, "rev-parse", task.BaseCommit+"^{tree}")
		if err != nil {
			return err
		}
		baseline = strings.TrimSpace(raw)
	}
	if tree != baseline {
		return errors.New("main workspace differs from the patch baseline")
	}
	if !task.IncludeDirty {
		dirty, err := gitOutput(m.workspaceRoot, "status", "--porcelain", "--", ".", ":(exclude).agent")
		if err != nil {
			return err
		}
		if strings.TrimSpace(dirty) != "" {
			return errors.New("main workspace must be clean before apply")
		}
	}
	if _, err = runGitInput(m.workspaceRoot, "", patch, "apply", "--check", "-"); err != nil {
		return err
	}
	args := []string{"apply"}
	if !task.IncludeDirty {
		args = append(args, "--3way")
	}
	if _, err = runGitInput(m.workspaceRoot, "", patch, append(args, "-")...); err != nil {
		return err
	}
	now := time.Now().UTC()
	if _, err = m.store.Update(id, task.LeaseID, []Status{StatusCompleted}, func(t *Task) error { t.AppliedAt = &now; t.PatchStatus = "applied"; return nil }); err != nil {
		return fmt.Errorf("patch applied but receipt failed: %w", err)
	}
	return m.store.Event(id, "applied", nil)
}

func (m *Manager) Cleanup(id string) error {
	lock, err := m.lockDelivery()
	if err != nil {
		return err
	}
	defer lock.Close()
	task, err := m.store.Load(id)
	if err != nil {
		return err
	}
	if task.PatchStatus == "failed" {
		return errors.New("patch creation failed; resume artifact generation before cleanup")
	}
	if !terminal(task.Status) && task.Status != StatusInterrupted {
		return fmt.Errorf("task %s is still active", id)
	}
	if task.WorktreePath != "" {
		dir, err := m.store.Dir(id)
		if err != nil {
			return err
		}
		if filepath.Clean(task.WorktreePath) != filepath.Join(dir, "worktree") {
			return errors.New("worktree does not belong to this task")
		}
		if err := checkCleanup(task, dir); err != nil {
			return err
		}
		cmd := exec.Command("git", "worktree", "remove", "--force", task.WorktreePath)
		cmd.Dir = m.workspaceRoot
		if output, removeErr := cmd.CombinedOutput(); removeErr != nil {
			return fmt.Errorf("git worktree remove failed: %w: %s", removeErr, strings.TrimSpace(string(output)))
		}
	}
	_, err = m.store.Update(id, task.LeaseID, []Status{task.Status}, func(current *Task) error { current.WorktreePath = ""; return nil })
	return err
}

func (m *Manager) createWorktree(ctx context.Context, task *Task, lease string) (err error) {
	// Workers may take concurrent snapshots, but never during Apply or Cleanup.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lock, err := m.deliveryLock(false)
		if err == nil {
			defer lock.Close()
			break
		}
		if !errors.Is(err, privatefile.ErrLockBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	base, err := gitOutput(m.workspaceRoot, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	dir, err := m.store.Dir(task.ID)
	if err != nil {
		return err
	}
	worktree := filepath.Join(dir, "worktree")
	cmd := exec.Command("git", "worktree", "add", "--detach", worktree, strings.TrimSpace(base))
	cmd.Dir = m.workspaceRoot
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	// The worker has not started and no task owns this new checkout yet.
	// Undo a partial initialization so a subsequent resume can retry it.
	defer func() {
		if err != nil {
			_, cleanupErr := gitOutput(m.workspaceRoot, "worktree", "remove", "--force", worktree)
			err = errors.Join(err, cleanupErr)
		}
	}()
	if task.IncludeDirty {
		if err := m.copyDirtyToWorktree(worktree, dir); err != nil {
			return err
		}
	}
	initial, err := snapshotTree(worktree)
	if err != nil {
		return err
	}
	_, err = m.store.Update(task.ID, lease, []Status{StatusRunning}, func(current *Task) error {
		current.BaseTree = initial
		current.BaseCommit, current.WorktreePath = strings.TrimSpace(base), worktree
		return nil
	})
	return err
}

func (m *Manager) copyDirtyToWorktree(worktree, dir string) error {
	patch, err := gitOutput(m.workspaceRoot, "diff", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--binary", "--no-ext-diff", "--no-textconv", "HEAD", "--", ".", ":(exclude).agent")
	if err != nil {
		return err
	}
	if strings.TrimSpace(patch) != "" {
		patchPath := filepath.Join(dir, "initial.patch")
		if err := os.WriteFile(patchPath, []byte(patch), 0o600); err != nil {
			return err
		}
		apply := exec.Command("git", "apply", patchPath)
		apply.Dir = worktree
		if output, err := apply.CombinedOutput(); err != nil {
			return fmt.Errorf("copy dirty diff failed: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	return m.copyUntracked(worktree)
}

func (m *Manager) copyUntracked(worktree string) error {
	sourceRoot, err := os.OpenRoot(m.workspaceRoot)
	if err != nil {
		return err
	}
	defer sourceRoot.Close()
	targetRoot, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer targetRoot.Close()

	output, err := gitOutput(m.workspaceRoot, "ls-files", "--others", "--exclude-standard", "-z", "--", ".", ":(exclude).agent")
	if err != nil {
		return err
	}
	for _, relative := range strings.Split(output, "\x00") {
		relative = filepath.Clean(relative)
		if relative == "." || relative == "" {
			continue
		}
		if !deliverablePath(relative) {
			continue
		}
		info, statErr := sourceRoot.Lstat(relative)
		if statErr != nil {
			return fmt.Errorf("stat untracked source %q: %w", relative, statErr)
		}
		if !info.Mode().IsRegular() || info.Size() > 10<<20 {
			return fmt.Errorf("cannot copy untracked file %q: expected a regular file up to 10 MiB", relative)
		}
		if err := targetRoot.MkdirAll(filepath.Dir(relative), 0o755); err != nil {
			return fmt.Errorf("create untracked target %q: %w", relative, err)
		}
		content, readErr := sourceRoot.ReadFile(relative)
		if readErr != nil {
			return fmt.Errorf("read untracked source %q: %w", relative, readErr)
		}
		if err := targetRoot.WriteFile(relative, content, info.Mode().Perm()); err != nil {
			return fmt.Errorf("write untracked target %q: %w", relative, err)
		}
	}
	return nil
}

func (m *Manager) validateGit(includeDirty bool) error {
	if _, err := gitOutput(m.workspaceRoot, "rev-parse", "--is-inside-work-tree"); err != nil {
		return fmt.Errorf("subagents require a git workspace: %w", err)
	}
	status, err := gitOutput(m.workspaceRoot, "status", "--porcelain", "--", ".", ":(exclude).agent")
	if err != nil {
		return err
	}
	if strings.TrimSpace(status) != "" && !includeDirty {
		return fmt.Errorf("workspace has uncommitted changes; commit them or pass --include-dirty")
	}
	return nil
}

func gitOutput(dir string, args ...string) (string, error) {
	return runGitInput(dir, "", nil, args...)
}
