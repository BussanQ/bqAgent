package subagent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"bqagent/internal/safepath"
)

type Store struct{ workspaceRoot string }

func NewStore(workspaceRoot string) *Store { return &Store{workspaceRoot: workspaceRoot} }

func canonicalTaskID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if err := safepath.ValidateComponent(id); err != nil {
		return "", fmt.Errorf("invalid subagent task id: %w", err)
	}
	return id, nil
}

func (s *Store) taskDir(id string) (string, error) {
	id, err := canonicalTaskID(id)
	if err != nil {
		return "", err
	}
	return safepath.Resolve(s.workspaceRoot, filepath.Join(".agent", "subagents", id))
}

// openTaskRoot pins the task directory beneath workspaceRoot. In particular, it
// does not follow a task-directory symlink to a location outside the workspace.
func (s *Store) openTaskRoot(id string, create bool) (*os.Root, string, error) {
	canonicalID, err := canonicalTaskID(id)
	if err != nil {
		return nil, "", err
	}
	workspace, err := os.OpenRoot(s.workspaceRoot)
	if err != nil {
		return nil, "", err
	}
	defer workspace.Close()
	relative := filepath.Join(".agent", "subagents", canonicalID)
	if create {
		if err := workspace.MkdirAll(relative, 0o755); err != nil {
			return nil, "", err
		}
	}
	taskRoot, err := workspace.OpenRoot(relative)
	if err != nil {
		return nil, "", fmt.Errorf("open subagent task directory: %w", err)
	}
	return taskRoot, canonicalID, nil
}

func (s *Store) Create(options SpawnOptions) (*Task, error) {
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	retries := options.Retries
	if retries < 0 {
		retries = 0
	}
	task := &Task{
		ID:              newID(),
		ParentSessionID: options.ParentSessionID,
		ParentTurnID:    options.ParentTurnID,
		ParentRunID:     options.ParentRunID,
		ExecutionID:     newExecutionID(),
		LeaseID:         newLeaseID(),
		Agent:           options.Agent,
		Prompt:          strings.TrimSpace(options.Prompt),
		Status:          StatusQueued,
		Budget:          Budget{Timeout: timeout, TimeoutSec: int64(timeout.Seconds()), Retries: retries, MaxLogSize: 10 << 20},
		IncludeDirty:    options.IncludeDirty,
		CreatedAt:       time.Now().UTC(),
	}
	if task.Prompt == "" {
		return nil, fmt.Errorf("subagent task is required")
	}
	if err := s.Save(task); err != nil {
		return nil, err
	}
	taskRoot, _, err := s.openTaskRoot(task.ID, false)
	if err != nil {
		return nil, err
	}
	defer taskRoot.Close()
	if err := taskRoot.WriteFile("output.log", nil, 0o644); err != nil {
		return nil, err
	}
	_ = s.Event(task.ID, "queued", map[string]any{"agent": task.Agent})
	return task, nil
}

// Save creates a new task snapshot. Existing tasks must use Update so a stale
// in-memory task can never overwrite a newer on-disk snapshot.
func (s *Store) Save(task *Task) error {
	if task == nil {
		return fmt.Errorf("task is required")
	}
	normalizeTask(task)
	taskRoot, canonicalID, err := s.openTaskRoot(task.ID, true)
	if err != nil {
		return err
	}
	defer taskRoot.Close()
	unlock, err := lockTaskRoot(taskRoot)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := taskRoot.Stat("meta.json"); err == nil {
		return fmt.Errorf("subagent task %s already exists; use Update", canonicalID)
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeJSONRoot(taskRoot, "meta.json", task)
}

func normalizeTask(task *Task) {
	if task.Budget.Timeout > 0 {
		task.Budget.TimeoutSec = int64(task.Budget.Timeout.Seconds())
	} else if task.Budget.TimeoutSec > 0 {
		task.Budget.Timeout = time.Duration(task.Budget.TimeoutSec) * time.Second
	}
}

func (s *Store) Load(id string) (*Task, error) {
	taskRoot, canonicalID, err := s.openTaskRoot(id, false)
	if err != nil {
		return nil, err
	}
	defer taskRoot.Close()
	return loadTaskRoot(taskRoot, canonicalID)
}

func loadTaskRoot(taskRoot *os.Root, canonicalID string) (*Task, error) {
	content, err := taskRoot.ReadFile("meta.json")
	if err != nil {
		return nil, err
	}
	var task Task
	if err := json.Unmarshal(content, &task); err != nil {
		return nil, err
	}
	taskID, err := canonicalTaskID(task.ID)
	if err != nil {
		return nil, fmt.Errorf("invalid subagent metadata id: %w", err)
	}
	if taskID != canonicalID {
		return nil, fmt.Errorf("subagent metadata id %q does not match requested id %q", task.ID, canonicalID)
	}
	task.ID = canonicalID
	normalizeTask(&task)
	return &task, nil
}

// Update serializes a read-modify-write operation across processes. expectedLease
// must match when non-empty; allowed must contain the current status. The callback
// runs while the per-task lock is held and may perform small associated writes.
func (s *Store) Update(id, expectedLease string, allowed []Status, mutate func(*Task) error) (*Task, error) {
	taskRoot, canonicalID, err := s.openTaskRoot(id, false)
	if err != nil {
		return nil, err
	}
	defer taskRoot.Close()
	unlock, err := lockTaskRoot(taskRoot)
	if err != nil {
		return nil, err
	}
	defer unlock()
	task, err := loadTaskRoot(taskRoot, canonicalID)
	if err != nil {
		return nil, err
	}
	if expectedLease != "" && task.LeaseID != expectedLease {
		return nil, fmt.Errorf("subagent task %s lease no longer matches", canonicalID)
	}
	if len(allowed) > 0 && !hasStatus(allowed, task.Status) {
		return nil, fmt.Errorf("subagent task %s cannot transition from %s", canonicalID, task.Status)
	}
	previousStatus := task.Status
	if mutate != nil {
		if err := mutate(task); err != nil {
			return nil, err
		}
	}
	if !validStatusTransition(previousStatus, task.Status) {
		return nil, fmt.Errorf("subagent task %s cannot transition from %s to %s", canonicalID, previousStatus, task.Status)
	}
	normalizeTask(task)
	if err := writeJSONRoot(taskRoot, "meta.json", task); err != nil {
		return nil, err
	}
	return task, nil
}

func hasStatus(statuses []Status, current Status) bool {
	for _, status := range statuses {
		if status == current {
			return true
		}
	}
	return false
}

func validStatusTransition(from, to Status) bool {
	if from == to {
		return true
	}
	switch from {
	case StatusQueued:
		return to == StatusRunning || to == StatusInterrupted || to == StatusCanceled
	case StatusRunning:
		return to == StatusCompleted || to == StatusFailed || to == StatusInterrupted || to == StatusCanceled
	case StatusFailed, StatusInterrupted:
		return to == StatusQueued
	default: // completed and canceled are terminal.
		return false
	}
}

func (s *Store) List() ([]Task, error) {
	root, err := safepath.Resolve(s.workspaceRoot, filepath.Join(".agent", "subagents"))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var tasks []Task
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "worktrees" || entry.Name() == ".meta.lock" {
			continue
		}
		task, loadErr := s.Load(entry.Name())
		if loadErr == nil {
			tasks = append(tasks, *task)
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })
	return tasks, nil
}

func (s *Store) Dir(id string) (string, error) { return s.taskDir(id) }

func (s *Store) Event(id, eventType string, data map[string]any) error {
	taskRoot, _, err := s.openTaskRoot(id, false)
	if err != nil {
		return err
	}
	defer taskRoot.Close()
	return appendJSONLRoot(taskRoot, "events.jsonl", map[string]any{"time": time.Now().UTC(), "type": eventType, "data": data})
}
