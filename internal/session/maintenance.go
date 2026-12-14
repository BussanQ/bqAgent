package session

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

type maintenanceRun struct {
	done   chan struct{}
	errors []error
}

var maintenanceByWorkspace sync.Map

// Maintenance is optional. Multiple callers requesting the same workspace
// and retention policy share a scan, and busy sessions are left untouched.
func (s *Store) MaintainExistingSessions() []error {
	if s == nil || s.options.TranscriptMode != TranscriptModeCompact {
		return nil
	}
	key := struct {
		root, agent string
		limit       int64
	}{s.workspaceRoot, s.agentDir, s.options.OutputMaxBytes}
	run := &maintenanceRun{done: make(chan struct{})}
	if current, ok := maintenanceByWorkspace.LoadOrStore(key, run); ok {
		running := current.(*maintenanceRun)
		<-running.done
		return append([]error(nil), running.errors...)
	}
	defer close(run.done)
	defer maintenanceByWorkspace.Delete(key)
	run.errors = s.maintainExisting()
	return append([]error(nil), run.errors...)
}

func (s *Store) maintainExisting() []error {
	ids, err := s.sessionIDs()
	if err != nil {
		return []error{err}
	}
	errorsFound := make([]error, 0)
	for _, id := range ids {
		if err := s.maintain(id); err != nil && !errors.Is(err, ErrWorkspaceMismatch) && !errors.Is(err, ErrContextBusy) && !errors.Is(err, ErrRewindPending) {
			errorsFound = append(errorsFound, fmt.Errorf("session %s: %w", id, err))
		}
	}
	return errorsFound
}

func (s *Store) maintain(id string) error {
	saved, release, err := s.OpenForWrite(id)
	if errors.Is(err, os.ErrNotExist) {
		// A creator may have discarded an unused session since enumeration.
		// Still report missing metadata in a directory that exists.
		dir, dirErr := s.sessionDir(id)
		legacy, legacyErr := s.legacySessionDir(id)
		if dirErr == nil && legacyErr == nil {
			_, currentErr := os.Lstat(dir)
			_, oldErr := os.Lstat(legacy)
			if os.IsNotExist(currentErr) && os.IsNotExist(oldErr) {
				return nil
			}
		}
	}
	if err != nil {
		return err
	}
	defer release()
	if saved.Meta().Status == StatusRunning || saved.TranscriptMode() != TranscriptModeCompact {
		return nil
	}
	if _, err = os.Stat(saved.WorkingMessagesPath()); err == nil {
		if _, err = saved.loadSeparateWorkingMessages(); err != nil {
			return err
		}
		if _, _, err = saved.LoadResumableMessages(); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return saved.TrimOutputLog()
}
