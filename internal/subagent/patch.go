package subagent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"bqagent/internal/privatefile"
	apptrace "bqagent/internal/trace"
)

func runGitInput(dir, index string, input []byte, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if index != "" {
		cmd.Env = append(cmd.Environ(), "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = bytes.NewReader(input)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(diagnostic.String()))
	}
	return string(out), nil
}

func deliverablePath(path string) bool {
	return allowedPatchPath(path, false)
}

func allowedPatchPath(path string, modified bool) bool {
	lower := strings.ToLower(filepath.ToSlash(path))
	if !filepath.IsLocal(path) || strings.Contains("/"+lower, "/.agent/") {
		return false
	}
	if modified {
		switch filepath.Base(path) {
		case ".env.example", ".env.sample", ".env.template":
			return true
		}
	}
	base := strings.ToLower(filepath.Base(path))
	// Match credential filenames, not source modules such as token_budget.go.
	ext := filepath.Ext(base)
	switch ext {
	case "", ".json", ".yaml", ".yml", ".key", ".pem", ".txt", ".toml", ".ini":
		switch strings.TrimSuffix(base, ext) {
		case "credential", "credentials", "token", "tokens", "secret", "secrets":
			return false
		}
	}
	return !strings.HasPrefix(base, ".env")
}

// Never stage in the parent or agent's index. Include tracked deletions and
// safe new files, including those not staged by the external agent.
func snapshotTree(root string) (string, error) { return snapshotWorkspace(root, false) }

func snapshotWorkspace(root string, parent bool) (string, error) {
	temp, err := os.MkdirTemp("", "bqagent-index-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	index := filepath.Join(temp, "index")
	return buildTreeForWorkspace(root, parent, func(input []byte, args ...string) (string, error) {
		return runGitInput(root, index, input, args...)
	})
}

func buildTreeForWorkspace(root string, parent bool, git func([]byte, ...string) (string, error)) (string, error) {
	if _, err := git(nil, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := git(nil, "add", "-u", "--", ".", ":(exclude).agent"); err != nil {
		// Git rejects the update pathspec on an empty baseline.
		tracked, listErr := git(nil, "ls-files", "--cached", "-z", "--", ".", ":(exclude).agent")
		if listErr != nil || tracked != "" {
			return "", errors.Join(err, listErr)
		}
	}
	files, err := git(nil, "ls-files", "--others", "--exclude-standard", "-z", "--", ".", ":(exclude).agent")
	if err != nil {
		return "", err
	}
	var paths bytes.Buffer
	for _, path := range strings.Split(files, "\x00") {
		if path == "" {
			continue
		}
		if !deliverablePath(path) {
			// The parent snapshot mirrors copyUntracked. Only a child
			// worktree can contain new undelivered output.
			if parent {
				continue
			}
			return "", fmt.Errorf("excluded new file %q; preserve it for manual review", path)
		}
		info, err := os.Lstat(filepath.Join(root, path))
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("unsupported new file %q", path)
		}
		paths.WriteString(path)
		paths.WriteByte(0)
	}
	if paths.Len() != 0 {
		if _, err = git(paths.Bytes(), "--literal-pathspecs", "add", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", err
		}
	}
	raw, err := git(nil, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(raw)
	if tree == "" {
		return "", errors.New("git returned an empty tree identifier")
	}
	return tree, nil
}

func diffTrees(base, final string, git func(...string) (string, error)) (string, []string, error) {
	patch, err := git("diff", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--no-ext-diff", "--no-textconv", "--binary", "--full-index", base, final, "--")
	if err != nil {
		return "", nil, err
	}
	names, err := git("diff", "--name-status", "--no-color", "--no-renames", "-z", base, final, "--")
	if err != nil {
		return "", nil, err
	}
	if (patch == "") != (names == "") {
		return "", nil, errors.New("file list and patch disagree")
	}
	if names == "" {
		return "", nil, nil
	}
	// With --no-renames each entry is exactly status NUL path NUL.
	fields := strings.Split(strings.TrimSuffix(names, "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return "", nil, errors.New("malformed Git name-status output")
	}
	changed := make([]string, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		status, name := fields[i], fields[i+1]
		if !allowedPatchPath(name, status == "M") {
			return "", nil, fmt.Errorf("patch contains restricted file %q", name)
		}
		changed = append(changed, name)
	}
	return patch, changed, nil
}

func verifyPatch(task *Task, patch []byte) error {
	for _, a := range task.Artifacts {
		if a.Kind == "git_diff" && len(patch) > 0 && a.Size == int64(len(patch)) && a.SHA256 == apptrace.HashBytes(patch) {
			return nil
		}
	}
	return errors.New("patch is empty or does not match the recorded digest")
}

// Applying changes, discarding a worktree and resuming a failed worker
// must not race. This lock is independent of short metadata updates.
func (m *Manager) lockDelivery() (*os.File, error) { return m.deliveryLock(true) }
func (m *Manager) deliveryLock(exclusive bool) (*os.File, error) {
	root, err := os.OpenRoot(m.workspaceRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(filepath.Join(".agent", "subagents"), privatefile.DirMode); err != nil {
		return nil, err
	}
	lock, err := root.OpenFile(filepath.Join(".agent", "subagents", ".delivery.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = privatefile.TryLockFile(lock, exclusive); err != nil {
		lock.Close()
		return nil, fmt.Errorf("subagent delivery: %w", err)
	}
	return lock, nil
}

func checkCleanup(task *Task, dir string) error {
	expected := task.BaseTree
	if task.Status == StatusCompleted {
		expected = task.FinalTree
		if task.PatchStatus != "empty" {
			data, err := os.ReadFile(filepath.Join(dir, "diff.patch"))
			if err != nil {
				return err
			}
			if err := verifyPatch(task, data); err != nil {
				return err
			}
		}
	}
	if expected == "" {
		return errors.New("cannot verify legacy worktree; preserve it for manual review")
	}
	tree, err := snapshotTree(task.WorktreePath)
	if err != nil {
		return err
	}
	if tree != expected {
		return errors.New("worktree contains undelivered changes; preserve it for manual review")
	}
	// A file excluded from the snapshot must not be silently discarded.
	files, err := gitOutput(task.WorktreePath, "ls-files", "--others", "--exclude-standard", "-z", "--", ".", ":(exclude).agent")
	if err != nil {
		return err
	}
	for _, file := range strings.Split(files, "\x00") {
		if file != "" && !deliverablePath(file) {
			return fmt.Errorf("worktree contains an unrecorded file %q; preserve it for manual review", file)
		}
	}
	return nil
}
