package subagent

import (
	"fmt"
	"os"
	"time"
)

func (m *Manager) reconcile() {
	tasks, _ := m.store.List()
	for i := range tasks {
		task := tasks[i]
		if task.Status != StatusQueued && task.Status != StatusRunning {
			continue
		}
		healthy := task.Status == StatusRunning && task.PID > 0 && task.HeartbeatAt != nil && time.Since(*task.HeartbeatAt) < 15*time.Second && workerProcessAlive(task.PID)
		if healthy {
			if task.LeaseID == "" {
				adopted, err := m.store.Update(task.ID, "", []Status{StatusRunning}, func(current *Task) error {
					if current.LeaseID != "" {
						return fmt.Errorf("subagent task %s was already adopted", current.ID)
					}
					current.LeaseID = newLeaseID()
					if current.ExecutionID == "" {
						current.ExecutionID = newExecutionID()
					}
					return nil
				})
				if err != nil {
					continue
				}
				task = *adopted
			}
			m.reserveExisting(task)
			continue
		}
		lease := task.LeaseID
		_, _ = m.store.Update(task.ID, lease, []Status{StatusQueued, StatusRunning}, func(current *Task) error {
			current.Status, current.Error, current.LeaseID = StatusInterrupted, "manager restarted while task was active", ""
			return nil
		})
	}
}

func (m *Manager) reserveExisting(task Task) {
	m.mu.Lock()
	if _, exists := m.monitored[task.ID]; exists {
		m.mu.Unlock()
		return
	}
	m.monitored[task.ID] = task.LeaseID
	m.activeGlobal++ // Existing processes count even when a prior manager exceeded the limit.
	m.runningParent[task.ParentSessionID]++
	m.mu.Unlock()
	go m.monitorExisting(task.ID, task.ParentSessionID, task.LeaseID)
}
func (m *Manager) releaseExisting(id, parent, lease string) {
	m.mu.Lock()
	if current, ok := m.monitored[id]; !ok || current != lease {
		m.mu.Unlock()
		return
	}
	delete(m.monitored, id)
	if m.activeGlobal > 0 {
		m.activeGlobal--
	}
	if m.runningParent[parent] > 0 {
		m.runningParent[parent]--
	}
	m.cond.Broadcast()
	m.mu.Unlock()
}
func (m *Manager) monitorExisting(id, parent, lease string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		task, err := m.store.Load(id)
		if err != nil || terminal(task.Status) || task.Status == StatusInterrupted || task.LeaseID != lease {
			m.releaseExisting(id, parent, lease)
			return
		}
		if task.Status != StatusRunning || task.PID <= 0 || task.HeartbeatAt == nil || time.Since(*task.HeartbeatAt) >= 15*time.Second || !workerProcessAlive(task.PID) {
			_, _ = m.store.Update(id, lease, []Status{StatusRunning}, func(current *Task) error {
				current.Status, current.Error, current.LeaseID = StatusInterrupted, "subagent worker is no longer alive", ""
				return nil
			})
			m.releaseExisting(id, parent, lease)
			return
		}
	}
}
func (m *Manager) heartbeat(id, lease string, stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			utc := now.UTC()
			if _, err := m.store.Update(id, lease, []Status{StatusRunning}, func(task *Task) error { task.HeartbeatAt, task.PID = &utc, os.Getpid(); return nil }); err != nil {
				return
			}
		}
	}
}
