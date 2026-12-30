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
	// Release must be called once for every successful Acquire, even if the lease was lost.
	// If it returns the error of ctx, call it again with a live context: otherwise the lease
	// of a shared lock may stay renewed. After any other error the lock is already given up:
	// do not call Release again.
	//
	// Known limitation: if the storage has released a shared lock but the response was lost,
	// the second call releases the share of another holder.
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

	// If OnWaitFunc returns an error after doWait has acquired a distributed lock, the lock
	// stays held: Acquire returns the error together with true and the handle, WithAcquire
	// returns only the error.
	OnWaitFunc func(lockName string, doWait func() error) error
	// OnLostLeaseFunc runs when renewing the lease finds it lost or fails after the lease has
	// expired. It must not call Release for this lock: Release waits for the handler to
	// return.
	OnLostLeaseFunc func(lock LockHandle) error
}

// WithAcquire releases the lock even if ctx is done by then.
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
