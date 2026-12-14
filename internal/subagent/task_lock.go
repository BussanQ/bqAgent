package subagent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type taskLockOwner struct {
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func lockTaskDir(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(dir, ".meta.lock")
	owner := taskLockOwner{Token: newToken(), PID: os.Getpid()}
	deadline := time.Now().Add(leaseLockStaleAfter + 2*time.Second)
	for {
		err := os.Mkdir(lockDir, 0o700)
		if err == nil {
			content, marshalErr := json.Marshal(owner)
			if marshalErr != nil {
				_ = os.Remove(lockDir)
				return nil, marshalErr
			}
			if writeErr := os.WriteFile(filepath.Join(lockDir, "owner.json"), content, 0o600); writeErr != nil {
				_ = os.RemoveAll(lockDir)
				return nil, writeErr
			}
			return func() { unlockTaskDir(lockDir, owner.Token) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if info, statErr := os.Stat(lockDir); statErr == nil && time.Since(info.ModTime()) > leaseLockStaleAfter {
			if staleTaskLock(lockDir) {
				_ = os.RemoveAll(lockDir)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for subagent task lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func staleTaskLock(lockDir string) bool {
	content, err := os.ReadFile(filepath.Join(lockDir, "owner.json"))
	if err != nil {
		return false
	}
	var owner taskLockOwner
	if err := json.Unmarshal(content, &owner); err != nil || owner.Token == "" || owner.PID <= 0 {
		return false
	}
	return !workerProcessAlive(owner.PID)
}

func unlockTaskDir(lockDir, token string) {
	content, err := os.ReadFile(filepath.Join(lockDir, "owner.json"))
	if err != nil {
		return
	}
	var owner taskLockOwner
	if json.Unmarshal(content, &owner) != nil || owner.Token != token {
		return
	}
	_ = os.RemoveAll(lockDir)
}

// lockTaskRoot retains the existing lease-lock protocol while keeping every
// lock operation rooted in the already-validated task directory.
func lockTaskRoot(taskRoot *os.Root) (func(), error) {
	const lockDir = ".meta.lock"
	owner := taskLockOwner{Token: newToken(), PID: os.Getpid()}
	deadline := time.Now().Add(leaseLockStaleAfter + 2*time.Second)
	for {
		err := taskRoot.Mkdir(lockDir, 0o700)
		if err == nil {
			content, marshalErr := json.Marshal(owner)
			if marshalErr != nil {
				_ = taskRoot.Remove(lockDir)
				return nil, marshalErr
			}
			if writeErr := taskRoot.WriteFile(filepath.Join(lockDir, "owner.json"), content, 0o600); writeErr != nil {
				_ = taskRoot.RemoveAll(lockDir)
				return nil, writeErr
			}
			return func() { unlockTaskRoot(taskRoot, owner.Token) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if info, statErr := taskRoot.Stat(lockDir); statErr == nil && time.Since(info.ModTime()) > leaseLockStaleAfter {
			if staleTaskRootLock(taskRoot) {
				_ = taskRoot.RemoveAll(lockDir)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for subagent task lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func staleTaskRootLock(taskRoot *os.Root) bool {
	content, err := taskRoot.ReadFile(filepath.Join(".meta.lock", "owner.json"))
	if err != nil {
		return false
	}
	var owner taskLockOwner
	if err := json.Unmarshal(content, &owner); err != nil || owner.Token == "" || owner.PID <= 0 {
		return false
	}
	return !workerProcessAlive(owner.PID)
}

func unlockTaskRoot(taskRoot *os.Root, token string) {
	content, err := taskRoot.ReadFile(filepath.Join(".meta.lock", "owner.json"))
	if err != nil {
		return
	}
	var owner taskLockOwner
	if json.Unmarshal(content, &owner) != nil || owner.Token != token {
		return
	}
	_ = taskRoot.RemoveAll(".meta.lock")
}
