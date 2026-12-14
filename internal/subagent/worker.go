package subagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"bqagent/internal/extagent"
	apptrace "bqagent/internal/trace"
)

func (m *Manager) launchWorker(executable, id string) {
	m.acquireGlobal()
	defer m.releaseGlobal()
	task, err := m.store.Load(id)
	if err != nil {
		return
	}
	defer m.releaseParent(task.ParentSessionID)
	taskRoot, _, err := m.store.openTaskRoot(id, false)
	if err != nil {
		m.interruptLaunch(id, task.LeaseID, err)
		return
	}
	logFile, err := taskRoot.OpenFile("output.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	_ = taskRoot.Close()
	if err != nil {
		m.interruptLaunch(id, task.LeaseID, err)
		return
	}
	defer logFile.Close()
	cmd := exec.Command(executable, "--subagent-run", id, "--subagent-lease", task.LeaseID)
	cmd.Dir = m.workspaceRoot
	// The long-lived parent already exported its startup workspace environment.
	// A worker for a WebUI-selected workspace must not merge that directory's
	// .env and silently change the server-fixed runtime configuration.
	cmd.Env = workerEnvironment()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	configureWorkerProcess(cmd)
	if err := cmd.Start(); err != nil {
		m.interruptLaunch(id, task.LeaseID, err)
		return
	}
	now := time.Now().UTC()
	_, _ = m.store.Update(id, task.LeaseID, []Status{StatusQueued, StatusRunning}, func(current *Task) error {
		current.PID, current.HeartbeatAt = cmd.Process.Pid, &now
		return nil
	})
	err = cmd.Wait()
	latest, loadErr := m.store.Load(id)
	if loadErr != nil || err == nil || terminal(latest.Status) || latest.Status == StatusInterrupted || latest.Status == StatusCanceled {
		return
	}
	m.interruptLaunch(id, task.LeaseID, fmt.Errorf("subagent worker exited: %w", err))
}

func workerEnvironment() []string {
	return append(os.Environ(), "BQAGENT_SKIP_WORKSPACE_DOTENV=1")
}

// RunPersisted accepts the parent lifecycle context and the lease issued by the
// parent launcher. A queued task never runs unless its non-empty lease matches
// the current persisted lease.
func (m *Manager) RunPersisted(ctx context.Context, id string, leases ...string) error {
	lease := ""
	if len(leases) > 0 {
		lease = leases[0]
	}
	return m.run(ctx, id, lease, !m.worker)
}

func (m *Manager) run(parent context.Context, id, expectedLease string, acquire bool) error {
	if acquire {
		m.acquireGlobal()
		defer m.releaseGlobal()
	}
	task, err := m.claimQueued(id, expectedLease)
	if err != nil {
		return err
	}
	defer m.releaseParent(task.ParentSessionID)
	lease := task.LeaseID
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, task.Budget.Timeout)
	m.mu.Lock()
	m.cancels[id] = activeCancel{lease: lease, cancel: cancel}
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		if active, ok := m.cancels[id]; ok && active.lease == lease {
			delete(m.cancels, id)
		}
		m.mu.Unlock()
	}()
	heartbeatStop := make(chan struct{})
	go m.heartbeat(id, lease, heartbeatStop)
	defer close(heartbeatStop)

	if task.WorktreePath == "" {
		if err := m.createWorktree(ctx, task, lease); err != nil {
			m.finishFailed(id, lease, err, StatusRunning)
			return err
		}
		latest, loadErr := m.store.Load(id)
		if loadErr != nil || latest.LeaseID != lease || latest.Status != StatusRunning {
			return nil
		}
		task = latest
	}
	var recorder *apptrace.Recorder
	if m.traceStore != nil {
		if recorder, err = m.traceStore.Create(task.ParentSessionID, task.ParentTurnID, task.ParentRunID, "subagent", string(task.Agent), task.Prompt); err == nil {
			_, _ = m.store.Update(id, lease, []Status{StatusRunning}, func(current *Task) error { current.RunID = recorder.RunID(); return nil })
		}
	}

	var response extagent.TurnResponse
	if task.ExecutionSucceeded && task.PatchStatus == "failed" {
		response.Reply = task.Result
		response.State.ExternalSessionID = task.ExternalSessionID
		err = nil
	} else {
		for attempt := 0; attempt <= task.Budget.Retries; attempt++ {
			_, updateErr := m.store.Update(id, lease, []Status{StatusRunning}, func(current *Task) error { current.Attempt = attempt + 1; return nil })
			if updateErr != nil {
				return nil
			}
			prompt := task.Prompt
			if len(task.FollowUps) > 0 {
				prompt = task.FollowUps[len(task.FollowUps)-1]
			}
			response, err = m.broker.SendTurn(ctx, extagent.TurnRequest{BQSessionID: task.ID, Agent: task.Agent, Prompt: prompt, CWD: task.WorktreePath})
			if err == nil || ctx.Err() != nil || !transient(err) {
				break
			}
			_ = m.store.Event(id, "retry", map[string]any{"attempt": attempt + 1, "error": err.Error()})
			if attempt < task.Budget.Retries {
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-time.After(time.Duration(attempt+1) * time.Second):
				}
				if ctx.Err() != nil {
					break
				}
			}
		}
	}
	if err != nil {
		cause := err
		if errors.Is(ctx.Err(), context.Canceled) {
			if current, loadErr := m.store.Load(id); loadErr == nil && current.Status == StatusCanceled {
				if recorder != nil {
					_ = recorder.Finish("", ctx.Err())
				}
				return nil
			}
			err = m.finishInterrupted(id, lease, err)
		} else {
			err = m.finishFailed(id, lease, err, StatusRunning)
		}
		if recorder != nil {
			_ = recorder.Finish("", errors.Join(cause, err))
		}
		return err
	}
	if err := m.finishCompleted(id, lease, task, response); err != nil {
		if recorder != nil {
			_ = recorder.Finish("", err)
		}
		return err
	}
	if recorder != nil {
		taskDir, _ := m.store.Dir(id)
		recorder.AddArtifact(filepath.Join(taskDir, "diff.patch"), "git_diff")
		_ = recorder.Finish(response.Reply, nil)
	}
	return nil
}

func (m *Manager) claimQueued(id, expectedLease string) (*Task, error) {
	if expectedLease == "" {
		return nil, fmt.Errorf("subagent task %s has no execution lease", id)
	}
	now := time.Now().UTC()
	task, err := m.store.Update(id, expectedLease, []Status{StatusQueued}, func(current *Task) error {
		current.Status, current.StartedAt, current.HeartbeatAt, current.PID = StatusRunning, &now, &now, os.Getpid()
		return nil
	})
	if err == nil {
		_ = m.store.Event(id, "running", nil)
	}
	return task, err
}
