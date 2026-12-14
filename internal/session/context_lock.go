package session

import (
	"errors"
	"os"
	"path/filepath"

	"bqagent/internal/privatefile"
)

var ErrContextBusy = errors.New("会话正在使用中，请等待当前操作结束")

func TryLockFile(file *os.File, exclusive bool) error {
	err := privatefile.TryLockFile(file, exclusive)
	if errors.Is(err, privatefile.ErrLockBusy) {
		return ErrContextBusy
	}
	return err
}

func (s *Session) openLock(suffix string, exclusive bool) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(s.Dir()))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile("."+s.ID()+suffix, os.O_CREATE|os.O_RDWR, privatefile.FileMode)
	if err != nil {
		return nil, err
	}
	if err = TryLockFile(f, exclusive); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// OpenForWrite acquires the shared epoch gate before an exclusive writer
// lease. Nested provider reads may still pin that epoch. Never wait on a
// different process while holding the caller's in-process session lock.
func (store *Store) OpenForWrite(id string) (*Session, func(), error) {
	saved, err := store.Open(id)
	if err != nil {
		return nil, nil, err
	}
	gate, err := saved.OpenContextLock(false)
	if err != nil {
		return nil, nil, err
	}
	writer, err := saved.openLock(".writer.lock", true)
	if err != nil {
		gate.Close()
		return nil, nil, err
	}
	release := func() { writer.Close(); gate.Close() }
	fresh, err := store.Open(id)
	if err != nil || fresh.Dir() != saved.Dir() {
		release()
		if err == nil {
			err = ErrContextBusy
		}
		return nil, nil, err
	}
	return fresh, release, nil
}

func (s *Session) OpenContextLock(exclusive bool) (*os.File, error) {
	f, err := s.openLock(".context.lock", exclusive)
	if err != nil {
		return nil, err
	}
	// A provider may already have accepted a revert whose reply was lost.
	// Admit no new turns on that epoch until recovery settles the operation.
	if !exclusive {
		if err = s.RefreshContexts(); err == nil {
			var intent *PendingRewind
			intent, err = s.PendingRewind()
			if intent != nil {
				err = ErrRewindPending
			}
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// DiscardUnstarted only removes a newly published session that nobody has
// claimed or populated since its creator lost the request.
func (s *Session) DiscardUnstarted() (err error) {
	// Do not recreate a gate when cleanup has already finished.
	defer func() {
		if errors.Is(err, ErrContextBusy) || errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}()
	if _, err := os.Lstat(s.Dir()); err != nil {
		return err
	}
	gate, err := s.OpenContextLock(true)
	if err != nil {
		return err
	}
	defer gate.Close()
	fresh, err := s.store.Open(s.ID())
	if err != nil {
		return err
	}
	if fresh.Dir() != s.Dir() || fresh.meta.Status != StatusCreated || !fresh.meta.UpdatedAt.Equal(s.meta.CreatedAt) {
		return nil
	}
	entries, err := os.ReadDir(fresh.Dir())
	if err != nil {
		return err
	}
	if len(entries) != 1 || entries[0].Name() != "meta.json" {
		return nil
	}
	if err = s.store.Delete(s.ID()); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(filepath.Dir(s.Dir()), "."+s.ID()+".writer.lock"))
	_ = gate.Close()
	_ = os.Remove(gate.Name())
	return nil
}
