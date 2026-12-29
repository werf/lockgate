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
// Release.
type Locker interface {
	Acquire(ctx context.Context, lockName string, opts AcquireOptions) (bool, LockHandle, error)
	// Release returns the error of ctx if it is done before a distributed lock is
	// released. In that case call Release again with a live context. If a shared lock has
	// other holders in this Locker, the caller still holds it: without the second call
	// the lease is renewed for as long as the process lives. Otherwise the second call
	// fails with "unknown id": there is nothing to release, the lease is no longer
	// renewed and expires on its own.
	//
	// Known limitation: if the storage has released a shared lock but the response was
	// lost, the second call removes one more holder from the storage, and the lock
	// becomes free while its last holder still has it.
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
	// OnLostLeaseFunc runs when renewing the lease finds it lost, or on the first attempt
	// to renew it that fails after the lease has expired. An attempt without a response
	// at the expiry counts as failed. An attempt that starts after the expiry can still
	// save a lease that nobody has taken, until a renewal period has passed since then.
	//
	// It must not call Release for this lock: Release waits for the handler to return or
	// for its own context to be done.
	OnLostLeaseFunc func(lock LockHandle) error
}

// WithAcquire acquires the lock, calls f and releases the lock. The release does not
// depend on ctx: the lock is released even if ctx is done by then.
func WithAcquire(ctx context.Context, locker Locker, lockName string, opts AcquireOptions, f func(acquired bool) error) (resErr error) {
	if acquired, lock, err := locker.Acquire(ctx, lockName, opts); err != nil {
		return err
	} else {
		if acquired {
			defer func() {
				if err := locker.Release(context.WithoutCancel(ctx), lock); err != nil {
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
