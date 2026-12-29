package distributed_locker

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/werf/lockgate"
)

type DistributedLocker struct {
	mux               sync.Mutex
	leaseRenewWorkers map[string]*LeaseRenewWorkerDescriptor

	Backend DistributedLockerBackend
}

type LeaseRenewWorkerDescriptor struct {
	DoneChan           chan struct{}
	StoppedChan        chan struct{}
	SharedLeaseCounter int64

	cancel context.CancelFunc
}

func NewDistributedLocker(backend DistributedLockerBackend) *DistributedLocker {
	return &DistributedLocker{
		Backend:           backend,
		leaseRenewWorkers: make(map[string]*LeaseRenewWorkerDescriptor),
	}
}

func (l *DistributedLocker) Acquire(ctx context.Context, lockName string, opts lockgate.AcquireOptions) (bool, lockgate.LockHandle, error) {
	debug("(acquire %q) opts=%#v", lockName, opts)
	return l.acquire(ctx, lockName, opts, true, time.Now())
}

func (l *DistributedLocker) HoldLease(ctx context.Context, lockName string, uuid string) {
	debug("(hold %q) uuid=%s", lockName, uuid)
	lockHandle := lockgate.LockHandle{UUID: uuid, LockName: lockName}
	done := make(chan struct{})
	opts := lockgate.AcquireOptions{
		OnLostLeaseFunc: func(lockHandle lockgate.LockHandle) error {
			debug("(lost lease %q) uuid=%s", lockHandle.LockName, lockHandle.UUID)
			close(done)
			return nil
		},
	}
	l.runLeaseRenewWorker(lockHandle, opts)

	ticker := time.NewTicker(DistributedLockLeaseRenewPeriodSeconds * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			debug("done holding lease")
			return
		case <-ctx.Done():
			debug("(hold %q) uuid=%s stop: %s", lockName, uuid, ctx.Err())
			// With ctx done this tells the worker to stop without waiting for it.
			_ = l.stopLeaseRenewWorker(ctx, lockHandle)
			return
		case <-ticker.C:
			if !l.isLeaseRenewWorkerActive(lockHandle) {
				return
			}
		}
	}
}

func (l *DistributedLocker) acquire(ctx context.Context, lockName string, opts lockgate.AcquireOptions, shouldCallOnWait bool, startedAcquireAt time.Time) (bool, lockgate.LockHandle, error) {
RETRY_ACQUIRE:
	if err := ctx.Err(); err != nil {
		return false, lockgate.LockHandle{}, fmt.Errorf("acquire lock %q: %w", lockName, err)
	}

	if opts.Timeout != 0 {
		if time.Now().After(startedAcquireAt.Add(opts.Timeout)) {
			return false, lockgate.LockHandle{}, fmt.Errorf("timeout")
		}
	}

	if lockHandle, err := l.Backend.Acquire(ctx, lockName, AcquireOptions{Shared: opts.Shared, AcquirerId: opts.AcquirerId}); IsErrShouldWait(err) {
		if opts.NonBlocking {
			debug("(acquire %q) non blocking acquire done: lock not taken!", lockName)
			return false, lockgate.LockHandle{}, nil
		}

		debug("(acquire %q) poll lock: will retry in %d seconds", lockName, DistributedLockPollRetryPeriodSeconds)
		debug("(acquire %q) ---", lockName)

		if opts.OnWaitFunc != nil && shouldCallOnWait {
			var acquireLocked bool
			var acquireHandle lockgate.LockHandle
			var acquireErr error

			if err := opts.OnWaitFunc(lockName, func() error {
				sleep(ctx, DistributedLockPollRetryPeriodSeconds*time.Second)
				acquireLocked, acquireHandle, acquireErr = l.acquire(ctx, lockName, opts, false, startedAcquireAt)
				return acquireErr
			}); err != nil {
				return acquireLocked, acquireHandle, err
			}

			return acquireLocked, acquireHandle, acquireErr
		} else {
			sleep(ctx, DistributedLockPollRetryPeriodSeconds*time.Second)
			goto RETRY_ACQUIRE
		}
	} else if err != nil {
		return false, lockgate.LockHandle{}, err
	} else {
		l.runLeaseRenewWorker(lockHandle, opts)
		return true, lockHandle, nil
	}
}

func (l *DistributedLocker) Release(ctx context.Context, handle lockgate.LockHandle) error {
	debug("(release lock %q) %#v", handle.LockName, handle)
	return l.release(ctx, handle)
}

func (l *DistributedLocker) release(ctx context.Context, handle lockgate.LockHandle) error {
	if err := l.stopLeaseRenewWorker(ctx, handle); err != nil {
		return err
	}

	err := ctx.Err()
	if err == nil {
		err = l.Backend.Release(ctx, handle)
	}
	if IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err) {
		// TODO: maybe should call OnLostLease handler func
		// TODO: which should be saved
		return err
	} else if err != nil && ctx.Err() != nil {
		l.restoreSharedHolder(handle)
		return fmt.Errorf("release lock %q: %w", handle.LockName, err)
	} else if err != nil {
		return err
	} else {
		return nil
	}
}

// restoreSharedHolder counts again a holder whose release the backend may not know
// about. The last holder has stopped the worker: its lease is left to expire.
func (l *DistributedLocker) restoreSharedHolder(handle lockgate.LockHandle) {
	l.mux.Lock()
	defer l.mux.Unlock()

	if desc, hasKey := l.leaseRenewWorkers[handle.UUID]; hasKey {
		desc.SharedLeaseCounter++
	}
}

func (l *DistributedLocker) runLeaseRenewWorker(handle lockgate.LockHandle, opts lockgate.AcquireOptions) {
	debug("(runLeaseRenewWorker %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	defer func() {
		debug("(runLeaseRenewWorker %q %q) unlock", handle.LockName, handle.UUID)
		l.mux.Unlock()
	}()
	debug("(runLeaseRenewWorker %q %q) after lock", handle.LockName, handle.UUID)

	if desc, hasKey := l.leaseRenewWorkers[handle.UUID]; !hasKey {
		// Not the context of the acquirer: the lease is renewed until Release.
		ctx, cancel := context.WithCancel(context.Background())
		desc := &LeaseRenewWorkerDescriptor{
			DoneChan:           make(chan struct{}),
			StoppedChan:        make(chan struct{}),
			SharedLeaseCounter: 1,
			cancel:             cancel,
		}
		l.leaseRenewWorkers[handle.UUID] = desc
		go func() {
			defer cancel()
			defer close(desc.StoppedChan)
			l.leaseRenewWorker(ctx, handle, opts, desc.DoneChan)
		}()
	} else {
		desc.SharedLeaseCounter++
	}
}

func (l *DistributedLocker) leaseRenewWorker(ctx context.Context, handle lockgate.LockHandle, opts lockgate.AcquireOptions, doneChan chan struct{}) {
	// The lease counts as just renewed.
	lastRenewAt := time.Now()

	ticker := time.NewTicker(DistributedLockLeaseRenewPeriodSeconds * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			debug("(leaseRenewWorker %q %q) tick!", handle.LockName, handle.UUID)

			// This tick may have waited for a slow renewal: without the reset the next one
			// could follow at once.
			ticker.Reset(DistributedLockLeaseRenewPeriodSeconds * time.Second)

			if !l.isLeaseRenewWorkerActive(handle) {
				debug("(leaseRenewWorker %q %q) already stopped, ignore check", handle.LockName, handle.UUID)
				continue
			}

			debug("(leaseRenewWorker %q %q) do lease renew", handle.LockName, handle.UUID)

			err := l.renewLease(ctx, handle, lastRenewAt)
			// Aborted by stopLeaseRenewWorker: neither a lock server error nor a lost lease.
			if ctx.Err() != nil {
				return
			}

			lost := IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err)
			if err == nil {
				lastRenewAt = time.Now()
			} else if !lost {
				fmt.Fprintf(os.Stderr, "ERROR: lock server respond with an error: %s\n", err)
				lost = time.Since(lastRenewAt) >= DistributedLockLeaseTTLSeconds*time.Second
			}

			if lost {
				fmt.Fprintf(os.Stderr, "ERROR: lost lease %s for lock %q\n", handle.UUID, handle.LockName)
				if opts.OnLostLeaseFunc != nil {
					if err := opts.OnLostLeaseFunc(handle); err != nil {
						fmt.Fprintf(os.Stderr, "ERROR: lost lease handler error: %s\n", err)
					}
				}
				return
			}

		case <-doneChan:
			debug("(leaseRenewWorker %q %q) stopped!", handle.LockName, handle.UUID)
			return
		}
	}
}

// renewLease gives up when the lease expires, even if the backend ignores ctx: from
// then on another process can take the lock. Until then, if only ctx is done, it waits
// for the backend, so that Release does not overlap with a renewal.
//
// After that a backend that ignores ctx may still be renewing the lease, in a goroutine
// that stays until the backend returns, while Release with a live context releases it.
// The backends of this package cancel the request with ctx and reject a late renewal of
// a released lease: it has no holders or another UUID.
func (l *DistributedLocker) renewLease(ctx context.Context, handle lockgate.LockHandle, lastRenewAt time.Time) error {
	timeout := DistributedLockLeaseTTLSeconds*time.Second - time.Since(lastRenewAt)
	if timeout <= 0 {
		// The lease has expired between two attempts. It can still be renewed if nobody
		// has taken it.
		timeout += DistributedLockLeaseRenewPeriodSeconds * time.Second
	}
	if timeout <= 0 {
		// The process was paused: no time is left for an attempt.
		return context.DeadlineExceeded
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	renewed := make(chan error, 1)
	go func() { renewed <- l.Backend.RenewLease(ctx, handle) }()
	select {
	case err := <-renewed:
		return err
	case <-timer.C:
	}

	// Both channels may be ready: the result of the backend wins.
	select {
	case err := <-renewed:
		return err
	default:
		return context.DeadlineExceeded
	}
}

func (l *DistributedLocker) isLeaseRenewWorkerActive(handle lockgate.LockHandle) bool {
	debug("(isLeaseRenewWorkerActive %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	defer func() {
		debug("(isLeaseRenewWorkerActive%q %q) unlock", handle.LockName, handle.UUID)
		l.mux.Unlock()
	}()
	debug("(isLeaseRenewWorkerActive %q %q) after lock", handle.LockName, handle.UUID)

	_, hasKey := l.leaseRenewWorkers[handle.UUID]
	return hasKey
}

func (l *DistributedLocker) stopLeaseRenewWorker(ctx context.Context, handle lockgate.LockHandle) error {
	debug("(stopLeaseRenewWorker %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	isLocked := true
	unlockFunc := func() {
		debug("(stopLeaseRenewWorker %q %q) unlock", handle.LockName, handle.UUID)
		if isLocked {
			l.mux.Unlock()
			isLocked = false
		}
	}
	defer unlockFunc()
	debug("(stopLeaseRenewWorker %q %q) after lock", handle.LockName, handle.UUID)

	if desc, hasKey := l.leaseRenewWorkers[handle.UUID]; !hasKey {
		return fmt.Errorf("unknown id %q for lock %q", handle.UUID, handle.LockName)
	} else {
		desc.SharedLeaseCounter--
		if desc.SharedLeaseCounter == 0 {
			delete(l.leaseRenewWorkers, handle.UUID)
			unlockFunc()

			// The worker may have already exited on a lost lease: signal by close, never by send.
			close(desc.DoneChan)
			desc.cancel()
			debug("(stopLeaseRenewWorker %q %q) after DoneChan close, waiting for worker to stop", handle.LockName, handle.UUID)
			// The caller checks ctx: both channels may be ready.
			select {
			case <-desc.StoppedChan:
				debug("(stopLeaseRenewWorker %q %q) worker stopped", handle.LockName, handle.UUID)
			case <-ctx.Done():
			}
		}
	}

	return nil
}

// sleep returns early when ctx is done: check ctx after it.
func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
