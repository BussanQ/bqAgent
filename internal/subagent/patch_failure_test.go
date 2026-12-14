package subagent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"bqagent/internal/extagent"
	apptrace "bqagent/internal/trace"
)

func TestRegressionPatchGenerationFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	m := NewWorkerManager(root, nil, false)
	files, err := m.prepareCompletionFiles(&Task{ID: "agent_review", WorktreePath: root, BaseCommit: "abc"}, "done")
	if err == nil {
		t.Errorf("git unavailable, result accepted with head=%q and patch size=%d", files.headCommit, len(files.patch))
	}
}

func TestPatchUsesIsolatedTreeAndLiteralUntrackedPaths(t *testing.T) {
	root := t.TempDir()
	name := "new file.txt"
	if err := os.WriteFile(filepath.Join(root, name), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	var staged string
	tree, err := buildTreeForWorkspace(root, false, func(data []byte, args ...string) (string, error) {
		switch args[0] {
		case "ls-files":
			return name + "\x00", nil
		case "--literal-pathspecs":
			staged = string(data)
		case "write-tree":
			return "final\n", nil
		}
		return "", nil
	})
	if err != nil || tree != "final" || staged != name+"\x00" {
		t.Fatalf("bad tree %v %q %q", err, tree, staged)
	}
	patch, files, err := diffTrees("dirty", tree, func(args ...string) (string, error) {
		if !slices.Equal(args[len(args)-3:], []string{"dirty", "final", "--"}) {
			t.Fatal(args)
		}
		if args[1] == "--name-status" {
			return "A\x00" + name + "\x00", nil
		}
		return "patch", nil
	})
	if err != nil || patch != "patch" || !slices.Equal(files, []string{name}) {
		t.Fatal(err, patch, files)
	}
	task := &Task{Artifacts: []apptrace.Artifact{{Kind: "git_diff", Size: 5, SHA256: apptrace.HashText(patch)}}}
	if verifyPatch(task, []byte("other")) == nil || verifyPatch(task, []byte(patch)) != nil {
		t.Fatal("digest verification failed")
	}
}

func TestPatchFailureRetainsWorktreeAndResult(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	m := NewWorkerManager(root, nil, false)
	task := createTaskWithStatus(t, m.store, StatusRunning)
	task, err := m.store.Update(task.ID, task.LeaseID, []Status{StatusRunning}, func(s *Task) error { s.WorktreePath = root; s.BaseCommit = "abc"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = m.finishCompleted(task.ID, task.LeaseID, task, extagent.TurnResponse{Reply: "done"}); err == nil {
		t.Fatal("unexpected completion")
	}
	saved, err := m.store.Load(task.ID)
	if err != nil || saved.Status != StatusFailed || !saved.ExecutionSucceeded || saved.PatchStatus != "failed" || saved.WorktreePath != root || saved.Result != "done" {
		t.Fatalf("%+v %v", saved, err)
	}
	if err = m.Cleanup(saved.ID); err == nil {
		t.Fatal("cleanup removed undelivered files")
	}
}

func TestEmptyPatchAndCleanupGuards(t *testing.T) {
	patch, files, err := diffTrees("initial", "initial", func(...string) (string, error) { return "", nil })
	if err != nil || patch != "" || len(files) != 0 {
		t.Fatal(patch, files, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "diff.patch"), []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	task := &Task{Status: StatusCompleted, FinalTree: "tree", PatchStatus: "ready", Artifacts: []apptrace.Artifact{{Kind: "git_diff", Size: 5, SHA256: apptrace.HashText("right")}}}
	if err := checkCleanup(task, dir); err == nil || err.Error() != "patch is empty or does not match the recorded digest" {
		t.Fatal(err)
	}
}

func TestDeliveryExcludesConcurrentWorkspaceOperations(t *testing.T) {
	root := t.TempDir()
	m := NewWorkerManager(root, nil, false)
	task := createTaskWithStatus(t, m.store, StatusFailed)
	lock, err := m.lockDelivery()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	other := NewWorkerManager(root, nil, false)
	if err := other.Cleanup(task.ID); err == nil {
		t.Fatal("cleanup competed with delivery")
	}
}

func TestSafeSourceNamesAndConfiguredDiff(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "color.diff", "always")
	runGit(t, root, "config", "diff.noprefix", "true")
	runGit(t, root, "config", "diff.mnemonicPrefix", "true")
	git := func(args ...string) (string, error) { return gitOutput(root, args...) }
	base, err := git("write-tree")
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"credential_test.go", "secret_redactor.go", "token_budget.go"}
	for _, name := range names {
		if !deliverablePath(name) {
			t.Fatal(name)
		}
		if err = os.WriteFile(filepath.Join(root, name), []byte("package example\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Use the empty tree as the synthetic HEAD in this uncommitted repository.
	index := filepath.Join(t.TempDir(), "index")
	final, err := buildTreeForWorkspace(root, false, func(input []byte, args ...string) (string, error) {
		if args[0] == "read-tree" {
			args[1] = strings.TrimSpace(base)
		}
		return runGitInput(root, index, input, args...)
	})
	if err != nil {
		t.Fatal(err)
	}
	patch, files, err := diffTrees(strings.TrimSpace(base), strings.TrimSpace(final), git)
	if err != nil || !slices.Equal(files, names) || strings.Contains(patch, "\x1b") || !strings.HasPrefix(patch, "diff --git a/credential_test.go b/credential_test.go") {
		t.Fatal(err, files, patch)
	}
	if _, err = runGitInput(root, "", []byte(patch), "apply", "--reverse", "--check", "-"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env.local", "token.json", "credentials.json", "nested/.agent/log"} {
		_, err := buildTreeForWorkspace(root, false, func(_ []byte, args ...string) (string, error) {
			if args[0] == "ls-files" {
				return name + "\x00", nil
			}
			return "tree", nil
		})
		if err == nil || !strings.Contains(err.Error(), "excluded new file") {
			t.Fatal(name, err)
		}
		_, _, err = diffTrees("base", "committed", func(args ...string) (string, error) {
			if args[1] == "--name-status" {
				return "A\x00" + name + "\x00", nil
			}
			return "patch", nil
		})
		if err == nil {
			t.Fatal("committed restricted file escaped checks", name)
		}
	}
}

func TestDeliveryLockInitializesAndExcludesSnapshots(t *testing.T) {
	m := NewWorkerManager(t.TempDir(), nil, false)
	l, err := m.lockDelivery()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if other, err := m.deliveryLock(false); err == nil {
		other.Close()
		t.Fatal("snapshot acquired while applying")
	}
}

// Covers the full dirty-worktree lifecycle in an isolated Git repository.
func TestDirtyWorktreeSourcePatchApplyAndCleanup(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "color.diff", "always")
	runGit(t, root, "config", "diff.noprefix", "true")
	runGit(t, root, "config", "diff.mnemonicPrefix", "true")
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "README", "original\n")
	runGit(t, root, "add", "README")
	runGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "初始化测试基线")
	write(root, "README", "parent edits\n")
	write(root, ".env.local", "excluded\n")
	m := NewWorkerManager(root, nil, false)
	task := createTaskWithStatus(t, m.store, StatusRunning)
	task, err := m.store.Update(task.ID, task.LeaseID, []Status{StatusRunning}, func(current *Task) error { current.IncludeDirty = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = m.createWorktree(t.Context(), task, task.LeaseID); err != nil {
		t.Fatal(err)
	}
	task, err = m.store.Load(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(task.WorktreePath, "README")); err != nil || string(data) != "parent edits\n" {
		t.Fatal(string(data), err)
	}
	if _, err = os.Stat(filepath.Join(task.WorktreePath, ".env.local")); !os.IsNotExist(err) {
		t.Fatal("copied excluded file")
	}
	names := []string{"secret_redactor.go", "token_budget.go"}
	for _, name := range names {
		write(task.WorktreePath, name, "package demo\n")
	}
	if err = m.finishCompleted(task.ID, task.LeaseID, task, extagent.TurnResponse{Reply: "done"}); err != nil {
		t.Fatal(err)
	}
	if err = m.Apply(task.ID); err != nil {
		t.Fatal(err)
	}
	if err = m.Cleanup(task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(task.WorktreePath); !os.IsNotExist(err) {
		t.Fatal("worktree remains")
	}
	for _, name := range names {
		if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != "package demo\n" {
			t.Fatal(name, err)
		}
	}
}

func TestDiffTreesAllowsOnlyTrackedTemplateEdits(t *testing.T) {
	for _, tc := range []struct {
		status, path string
		allow        bool
	}{
		{"M", ".env.example", true}, {"M", "config/.env.sample", true}, {"M", ".env.template", true},
		{"A", ".env.example", false}, {"T", ".env.sample", false}, {"M", ".env.local", false}, {"M", "nested/.agent/.env.template", false},
	} {
		_, files, err := diffTrees("base", "final", func(args ...string) (string, error) {
			if args[1] == "--name-status" {
				return tc.status + "\x00" + tc.path + "\x00", nil
			}
			return "patch", nil
		})
		if (err == nil) != tc.allow || tc.allow && !slices.Equal(files, []string{tc.path}) {
			t.Fatal(tc, files, err)
		}
	}
}
