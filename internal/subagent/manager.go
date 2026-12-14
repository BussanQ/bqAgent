package subagent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bqagent/internal/extagent"
	apptrace "bqagent/internal/trace"
)

type activeCancel struct {
	lease  string
	cancel context.CancelFunc
}

type Manager struct {
	workspaceRoot string
	store         *Store
	broker        *extagent.Broker
	traceStore    *apptrace.Store
	worker        bool

	mu            sync.Mutex
	cond          *sync.Cond
	activeGlobal  int
	globalLimit   int
	cancels       map[string]activeCancel
	runningParent map[string]int
	monitored     map[string]string
}

func NewManager(workspaceRoot string, broker *extagent.Broker, runTraceEnabled bool) *Manager {
	return newManager(workspaceRoot, broker, runTraceEnabled, true, false)
}
func NewOneShotManager(workspaceRoot string, broker *extagent.Broker, runTraceEnabled bool) *Manager {
	return newManager(workspaceRoot, broker, runTraceEnabled, false, false)
}
func NewWorkerManager(workspaceRoot string, broker *extagent.Broker, runTraceEnabled bool) *Manager {
	return newManager(workspaceRoot, broker, runTraceEnabled, false, true)
}

func newManager(workspaceRoot string, broker *extagent.Broker, runTraceEnabled, reconcile, worker bool) *Manager {
	manager := &Manager{
		workspaceRoot: workspaceRoot, store: NewStore(workspaceRoot), broker: broker, worker: worker,
		globalLimit: maxGlobalSubagents, cancels: map[string]activeCancel{}, runningParent: map[string]int{}, monitored: map[string]string{},
	}
	manager.cond = sync.NewCond(&manager.mu)
	if runTraceEnabled {
		manager.traceStore = apptrace.NewStore(workspaceRoot)
	}
	if reconcile {
		manager.reconcile()
	}
	return manager
}

func (m *Manager) Spawn(options SpawnOptions) (*Task, error) {
	if m == nil || m.broker == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	if options.Agent == extagent.AgentDefault || m.broker.Detection(options.Agent).Preferred == nil {
		return nil, fmt.Errorf("agent %q is unavailable", options.Agent)
	}
	if err := m.validateGit(options.IncludeDirty); err != nil {
		return nil, err
	}
	if !m.reserveParent(options.ParentSessionID) {
		return nil, fmt.Errorf("parent session already has 3 active subagents")
	}
	task, err := m.store.Create(options)
	if err != nil {
		m.releaseParent(options.ParentSessionID)
		return nil, err
	}
	m.start(task.ID)
	return task, nil
}

func (m *Manager) start(id string) {
	task, err := m.store.Load(id)
	if err != nil {
		return
	}
	executable, err := os.Executable()
	if err != nil || strings.Contains(strings.ToLower(filepath.Base(executable)), ".test") {
		go func() { _ = m.run(context.Background(), id, task.LeaseID, true) }()
		return
	}
	go m.launchWorker(executable, id)
}

func (m *Manager) List(status Status) ([]Task, error) {
	tasks, err := m.store.List()
	if err != nil || status == "" {
		return tasks, err
	}
	filtered := tasks[:0]
	for _, task := range tasks {
		if task.Status == status {
			filtered = append(filtered, task)
		}
	}
	return filtered, nil
}
func (m *Manager) Status(id string) (*Task, error) { return m.store.Load(id) }

func (m *Manager) Wait(ctx context.Context, id string) (*Task, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		task, err := m.store.Load(id)
		if err != nil {
			return nil, err
		}
		if terminal(task.Status) || task.Status == StatusInterrupted {
			return task, nil
		}
		select {
		case <-ctx.Done():
			return task, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (m *Manager) Interrupt(id string) error {
	task, err := m.store.Load(id)
	if err != nil {
		return err
	}
	lease := task.LeaseID
	_, err = m.store.Update(id, lease, []Status{StatusQueued, StatusRunning}, func(current *Task) error {
		current.Status, current.Error, current.LeaseID = StatusInterrupted, "interrupted", ""
		return nil
	})
	if err != nil {
		return err
	}
	m.cancel(id, lease)
	return m.store.Event(id, "interrupted", nil)
}

func (m *Manager) Cancel(id string) error {
	task, err := m.store.Load(id)
	if err != nil {
		return err
	}
	lease := task.LeaseID
	finished := time.Now().UTC()
	_, err = m.store.Update(id, lease, []Status{StatusQueued, StatusRunning}, func(current *Task) error {
		current.Status, current.FinishedAt, current.LeaseID = StatusCanceled, &finished, ""
		return nil
	})
	if err != nil {
		return err
	}
	m.cancel(id, lease)
	return m.store.Event(id, "canceled", nil)
}

func (m *Manager) Resume(id, followUp string) (*Task, error) {
	lock, err := m.lockDelivery()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	current, err := m.store.Load(id)
	if err != nil {
		return nil, err
	}
	if !m.reserveParent(current.ParentSessionID) {
		return nil, fmt.Errorf("parent session already has 3 active subagents")
	}
	newLease, execution := newLeaseID(), newExecutionID()
	task, err := m.store.Update(id, current.LeaseID, []Status{StatusFailed, StatusInterrupted}, func(task *Task) error {
		if strings.TrimSpace(followUp) != "" {
			task.FollowUps = append(task.FollowUps, strings.TrimSpace(followUp))
		}
		if task.Attempt > 0 && task.ExternalSessionID == "" {
			task.DegradedResume = true
		}
		if strings.TrimSpace(followUp) != "" {
			task.ExecutionSucceeded = false
			task.PatchStatus = ""
		}
		task.Status, task.Error, task.FinishedAt, task.PID = StatusQueued, "", nil, 0
		task.LeaseID, task.ExecutionID = newLease, execution
		return nil
	})
	if err != nil {
		m.releaseParent(current.ParentSessionID)
		return nil, err
	}
	_ = m.store.Event(id, "queued", map[string]any{"resumed": true})
	m.start(id)
	return task, nil
}

func (m *Manager) interruptLaunch(id, lease string, cause error) error {
	finished := time.Now().UTC()
	_, err := m.store.Update(id, lease, []Status{StatusQueued, StatusRunning}, func(task *Task) error {
		task.Status, task.Error, task.FinishedAt, task.LeaseID = StatusInterrupted, cause.Error(), &finished, ""
		return nil
	})
	if err == nil {
		_ = m.store.Event(id, "interrupted", map[string]any{"error": cause.Error()})
	}
	return err
}

func (m *Manager) finishFailed(id, lease string, cause error, allowed ...Status) error {
	finished := time.Now().UTC()
	_, err := m.store.Update(id, lease, allowed, func(task *Task) error {
		task.Status, task.Error, task.FinishedAt = StatusFailed, cause.Error(), &finished
		return nil
	})
	if err == nil {
		_ = m.store.Event(id, "failed", map[string]any{"error": cause.Error()})
	}
	return err
}
func (m *Manager) finishInterrupted(id, lease string, cause error) error {
	finished := time.Now().UTC()
	_, err := m.store.Update(id, lease, []Status{StatusRunning}, func(task *Task) error {
		task.Status, task.Error, task.FinishedAt, task.LeaseID = StatusInterrupted, cause.Error(), &finished, ""
		return nil
	})
	if err == nil {
		_ = m.store.Event(id, "interrupted", map[string]any{"error": cause.Error()})
	}
	return err
}

func (m *Manager) cancel(id, lease string) {
	m.mu.Lock()
	active, ok := m.cancels[id]
	m.mu.Unlock()
	if ok && active.lease == lease {
		active.cancel()
	}
	if task, err := m.store.Load(id); err == nil && task.PID > 0 && task.PID != os.Getpid() {
		_ = terminateWorkerPID(task.PID)
	}
	if m.broker != nil {
		_ = m.broker.Clear(id)
	}
}
func (m *Manager) reserveParent(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runningParent[id] >= 3 {
		return false
	}
	m.runningParent[id]++
	return true
}
func (m *Manager) releaseParent(id string) {
	m.mu.Lock()
	if m.runningParent[id] > 0 {
		m.runningParent[id]--
	}
	m.mu.Unlock()
}
func (m *Manager) acquireGlobal() {
	m.mu.Lock()
	for m.activeGlobal >= m.globalLimit {
		m.cond.Wait()
	}
	m.activeGlobal++
	m.mu.Unlock()
}
func (m *Manager) releaseGlobal() {
	m.mu.Lock()
	if m.activeGlobal > 0 {
		m.activeGlobal--
		m.cond.Broadcast()
	}
	m.mu.Unlock()
}
