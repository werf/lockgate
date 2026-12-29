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
	// Release gives up the lock or, if it is shared, the share of one holder. Call it once
	// for every successful Acquire, even if the lease was lost. "unknown id" means that
	// there is nothing to release.
	//
	// Release returns the error of ctx if it is done before a distributed lock is
	// released. In that case call Release again with a live context: it does not affect
	// the other holders. Without the second call the lease expires on its own, unless the
	// lock is shared and has other holders in this Locker, at that moment or later. Then
	// the lease is renewed for as long as the process lives, even after they have
	// released the lock. After any other error do not call Release again: the lock or
	// the share is already given up.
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

	// OnWaitFunc runs when the lock is taken and calls doWait to wait for it. If it returns
	// an error after doWait has acquired a distributed lock, Acquire returns that error
	// together with true and the handle: the lock is held until Release, which
	// WithAcquire does not call in this case. FileLocker releases the lock itself.
	OnWaitFunc func(lockName string, doWait func() error) error
	// OnLostLeaseFunc runs when renewing the lease finds it lost, or on the first attempt
	// to renew it that fails after the lease has expired. An attempt without a response
	// at the expiry counts as failed. An attempt that starts after the expiry can still
	// save a lease that nobody has taken, until a renewal period has passed since then.
	//
	// The TTL is counted from the response of the storage. So the call may be late by the
	// time that the slowest successful response took, and a lease that has expired between
	// two slow successful renewals may go unreported.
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
