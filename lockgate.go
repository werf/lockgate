package lockgate

import (
	"context"
	"time"
)

// Locker is an abstract interface to interact with the locker.
// Locker implementation is always thread safe so it is possible
// to use a single Locker in multiple goroutines.
//
// Note that LockHandle objects should be managed by the user manually to
// acquire multiple locks from the same process: to release a lock user must pass
// the same LockHandle object that was given by Acquire method to the Release method.
//
// A context bounds only the call it is passed to: an acquired lock is held until
// Release. A Release cut short by its context leaves a distributed lock leased
// until the lease expires.
type Locker interface {
	Acquire(ctx context.Context, lockName string, opts AcquireOptions) (bool, LockHandle, error)
	Release(ctx context.Context, lock LockHandle) error
}

type LockHandle struct {
	UUID     string `json:"uuid"`
	LockName string `json:"lockName"`
}

type AcquireOptions struct {
	NonBlocking bool
	Timeout     time.Duration
	Shared      bool
	AcquirerId  string

	OnWaitFunc func(lockName string, doWait func() error) error
	// OnLostLeaseFunc runs when renewing the lease finds it lost or keeps failing for
	// longer than the lease TTL. It must not call Release for this lock: Release waits
	// for the handler to return.
	OnLostLeaseFunc func(lock LockHandle) error
}

func WithAcquire(ctx context.Context, locker Locker, lockName string, opts AcquireOptions, f func(acquired bool) error) (resErr error) {
	if acquired, lock, err := locker.Acquire(ctx, lockName, opts); err != nil {
		return err
	} else {
		if acquired {
			defer func() {
				if err := locker.Release(ctx, lock); err != nil {
					if resErr == nil {
						resErr = err
					}
				}
			}()
		}

		resErr = f(acquired)
	}

	return
}
