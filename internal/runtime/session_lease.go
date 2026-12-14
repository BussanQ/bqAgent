package runtime

import (
	"context"
	"errors"

	"bqagent/internal/session"
)

type SessionQueue interface {
	LockContext(context.Context, string) (func(), error)
}

// CreateSession acquires the first lease and rolls back an abandoned creation.
func CreateSession(ctx context.Context, store *session.Store, options session.CreateOptions, queue SessionQueue) (*session.Session, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	fresh, err := store.Create(options)
	if err != nil {
		return nil, nil, err
	}
	saved, release, err := AcquireSession(ctx, store, fresh.ID(), queue)
	if err != nil {
		if cleanupErr := fresh.DiscardUnstarted(); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}
	return saved, release, err
}

// AcquireSession orders the optional in-process queue before the OS writer
// lease. Acquire the lease before looking at mutable metadata or snapshots.
func AcquireSession(ctx context.Context, store *session.Store, id string, queue SessionQueue) (*session.Session, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	id, err := session.CanonicalID(id)
	if err != nil {
		return nil, nil, err
	}
	unlock := func() {}
	if queue != nil {
		unlock, err = queue.LockContext(ctx, id)
		if err != nil {
			return nil, nil, err
		}
	}
	saved, release, err := store.OpenForWrite(id)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	closeLease := func() { release(); unlock() }
	if err := ctx.Err(); err != nil {
		closeLease()
		return nil, nil, err
	}
	return saved, closeLease, nil
}
