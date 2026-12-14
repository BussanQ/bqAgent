package server

import (
	"context"
	"sync"
)

type KeyedLocker struct {
	mu    sync.Mutex
	locks map[string]*lockEntry
}

type lockEntry struct {
	held chan struct{}
	refs int
}

func NewKeyedLocker() *KeyedLocker {
	return &KeyedLocker{locks: make(map[string]*lockEntry)}
}

func (locker *KeyedLocker) Lock(key string) func() {
	unlock, _ := locker.LockContext(context.Background(), key)
	return unlock
}

func (locker *KeyedLocker) LockContext(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if key == "" {
		return func() {}, nil
	}
	entry := locker.acquireEntry(key)
	select {
	case entry.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-entry.held
			locker.releaseEntry(key, entry)
			return nil, err
		}
		return func() { <-entry.held; locker.releaseEntry(key, entry) }, nil
	case <-ctx.Done():
		locker.releaseEntry(key, entry)
		return nil, ctx.Err()
	}
}

func (locker *KeyedLocker) TryLock(key string) (func(), bool) {
	if key == "" {
		return func() {}, true
	}

	entry := locker.acquireEntry(key)
	select {
	case entry.held <- struct{}{}:
	default:
		locker.releaseEntry(key, entry)
		return nil, false
	}
	return func() {
		<-entry.held
		locker.releaseEntry(key, entry)
	}, true
}

func (locker *KeyedLocker) acquireEntry(key string) *lockEntry {
	locker.mu.Lock()
	defer locker.mu.Unlock()
	entry, ok := locker.locks[key]
	if !ok {
		entry = &lockEntry{held: make(chan struct{}, 1)}
		locker.locks[key] = entry
	}
	entry.refs++
	return entry
}

func (locker *KeyedLocker) releaseEntry(key string, entry *lockEntry) {
	locker.mu.Lock()
	defer locker.mu.Unlock()
	entry.refs--
	if entry.refs <= 0 {
		delete(locker.locks, key)
	}
}
