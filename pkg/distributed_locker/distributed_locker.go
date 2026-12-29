package distributed_locker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/werf/lockgate"
)

type DistributedLocker struct {
	mux sync.Mutex
	// leaseRenewWorkers has the workers of a lease by its UUID, oldest first. Only the last
	// one may be running: the others are kept until all their holders release the lock.
	leaseRenewWorkers map[string][]*LeaseRenewWorkerDescriptor

	Backend DistributedLockerBackend
}

type LeaseRenewWorkerDescriptor struct {
	DoneChan           chan struct{}
	StoppedChan        chan struct{}
	SharedLeaseCounter int64

	cancel      context.CancelFunc
	lastRenewAt time.Time
	// stopped is set before the worker exits, when it loses the lease or is told to stop.
	stopped bool
	lost    bool
}

func NewDistributedLocker(backend DistributedLockerBackend) *DistributedLocker {
	return &DistributedLocker{
		Backend:           backend,
		leaseRenewWorkers: make(map[string][]*LeaseRenewWorkerDescriptor),
	}
}

func (l *DistributedLocker) Acquire(ctx context.Context, lockName string, opts lockgate.AcquireOptions) (bool, lockgate.LockHandle, error) {
	debug("(acquire %q) opts=%#v", lockName, opts)
	return l.acquire(ctx, lockName, opts, true, time.Now())
}

func (l *DistributedLocker) HoldLease(ctx context.Context, lockName string, uuid string) {
	debug("(hold %q) uuid=%s", lockName, uuid)
	lockHandle := lockgate.LockHandle{UUID: uuid, LockName: lockName}
	desc := l.runLeaseRenewWorker(lockHandle, lockgate.AcquireOptions{}, false)

	select {
	case <-desc.StoppedChan:
		debug("(hold %q) uuid=%s worker stopped", lockName, uuid)
	case <-ctx.Done():
		debug("(hold %q) uuid=%s stop: %s", lockName, uuid, ctx.Err())
	}

	l.mux.Lock()
	defer l.mux.Unlock()
	// Unless the lease was lost, a stopped worker means that Release has already taken the
	// place of HoldLease among the holders.
	if desc.SharedLeaseCounter > 0 && (desc.lost || !desc.stopped) {
		l.removeSharedHolder(lockHandle, desc)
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
		if ctx.Err() != nil {
			err = fmt.Errorf("acquire lock %q: %w", lockName, withContextError(ctx, err))
		}
		return false, lockgate.LockHandle{}, err
	} else {
		l.runLeaseRenewWorker(lockHandle, opts, true)
		return true, lockHandle, nil
	}
}

// Release stops renewing the lease if the lock has no other holders in this locker, and
// releases the lock in the backend. It does not call the backend with a ctx that is
// already done. If ctx is done before the backend has released the lock, the holder
// keeps its share of the lock for the next call.
//
// The holders of a shared lock have equal handles, so Release cannot tell which of them
// calls it. It first gives up the shares whose lease is not renewed any more, after an
// unfinished Release or a lost lease, and stops the renewals only with the last share.
// So a repeated Release never stops the renewals of another holder, but a share that is
// never released keeps the lease of a later holder renewed even after its release.
func (l *DistributedLocker) Release(ctx context.Context, handle lockgate.LockHandle) error {
	debug("(release lock %q) %#v", handle.LockName, handle)
	return l.release(ctx, handle)
}

func (l *DistributedLocker) release(ctx context.Context, handle lockgate.LockHandle) error {
	desc, err := l.stopLeaseRenewWorker(ctx, handle)
	if err != nil {
		return err
	}

	err = ctx.Err()
	if err == nil {
		err = l.Backend.Release(ctx, handle)
	}
	if IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err) {
		// TODO: maybe should call OnLostLease handler func
		// TODO: which should be saved
		return err
	} else if err != nil && ctx.Err() != nil {
		l.restoreSharedHolder(handle, desc)
		return fmt.Errorf("release lock %q: %w", handle.LockName, withContextError(ctx, err))
	} else if err != nil {
		return err
	} else {
		return nil
	}
}

// removeSharedHolder must be called with the mutex locked. The last holder stops the worker.
func (l *DistributedLocker) removeSharedHolder(handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) {
	desc.SharedLeaseCounter--
	if desc.SharedLeaseCounter > 0 {
		return
	}

	workers := slices.DeleteFunc(l.leaseRenewWorkers[handle.UUID], func(d *LeaseRenewWorkerDescriptor) bool { return d == desc })
	if len(workers) == 0 {
		delete(l.leaseRenewWorkers, handle.UUID)
	} else {
		l.leaseRenewWorkers[handle.UUID] = workers
	}

	if !desc.stopped {
		desc.stopped = true
		close(desc.DoneChan)
		desc.cancel()
	}
}

// restoreSharedHolder counts again a holder whose release the backend may not know about. The
// last holder has stopped the worker: its lease is left to expire.
func (l *DistributedLocker) restoreSharedHolder(handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) {
	l.mux.Lock()
	defer l.mux.Unlock()

	if desc.SharedLeaseCounter == 0 {
		l.leaseRenewWorkers[handle.UUID] = slices.Insert(l.leaseRenewWorkers[handle.UUID], 0, desc)
	}
	desc.SharedLeaseCounter++
}

// runLeaseRenewWorker adds a holder to the running worker or, if there is none, starts
// one. An acquired lease has just been extended in the storage, unlike a held one.
func (l *DistributedLocker) runLeaseRenewWorker(handle lockgate.LockHandle, opts lockgate.AcquireOptions, acquired bool) *LeaseRenewWorkerDescriptor {
	debug("(runLeaseRenewWorker %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	defer func() {
		debug("(runLeaseRenewWorker %q %q) unlock", handle.LockName, handle.UUID)
		l.mux.Unlock()
	}()
	debug("(runLeaseRenewWorker %q %q) after lock", handle.LockName, handle.UUID)

	workers := l.leaseRenewWorkers[handle.UUID]
	if n := len(workers); n == 0 || workers[n-1].stopped {
		// Not the context of the acquirer: the lease is renewed until Release.
		ctx, cancel := context.WithCancel(context.Background())
		desc := &LeaseRenewWorkerDescriptor{
			DoneChan:           make(chan struct{}),
			StoppedChan:        make(chan struct{}),
			SharedLeaseCounter: 1,
			cancel:             cancel,
			// The lease counts as just renewed.
			lastRenewAt: time.Now(),
		}
		l.leaseRenewWorkers[handle.UUID] = append(workers, desc)
		go func() {
			defer cancel()
			defer close(desc.StoppedChan)
			l.leaseRenewWorker(ctx, handle, opts, desc)
		}()
		return desc
	} else {
		desc := workers[n-1]
		desc.SharedLeaseCounter++
		if acquired {
			desc.lastRenewAt = time.Now()
		}
		return desc
	}
}

func (l *DistributedLocker) leaseRenewWorker(ctx context.Context, handle lockgate.LockHandle, opts lockgate.AcquireOptions, desc *LeaseRenewWorkerDescriptor) {
	ticker := time.NewTicker(DistributedLockLeaseRenewPeriodSeconds * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			debug("(leaseRenewWorker %q %q) tick!", handle.LockName, handle.UUID)

			// This tick may have waited for a slow renewal: without the reset the next one
			// could follow at once.
			ticker.Reset(DistributedLockLeaseRenewPeriodSeconds * time.Second)

			if !l.isLeaseRenewWorkerActive(handle, desc) {
				debug("(leaseRenewWorker %q %q) already stopped, ignore check", handle.LockName, handle.UUID)
				continue
			}

			debug("(leaseRenewWorker %q %q) do lease renew", handle.LockName, handle.UUID)

			err := l.renewLease(ctx, handle, desc)
			// Aborted by removeSharedHolder: neither a lock server error nor a lost lease.
			if ctx.Err() != nil {
				return
			}

			gone := IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err)
			if err != nil && !gone {
				fmt.Fprintf(os.Stderr, "ERROR: lock server respond with an error: %s\n", err)
			}

			if lost := l.recordRenewal(desc, err == nil, gone); lost {
				fmt.Fprintf(os.Stderr, "ERROR: lost lease %s for lock %q\n", handle.UUID, handle.LockName)
				if opts.OnLostLeaseFunc != nil {
					if err := opts.OnLostLeaseFunc(handle); err != nil {
						fmt.Fprintf(os.Stderr, "ERROR: lost lease handler error: %s\n", err)
					}
				}
				return
			}

		case <-desc.DoneChan:
			debug("(leaseRenewWorker %q %q) stopped!", handle.LockName, handle.UUID)
			return
		}
	}
}

// recordRenewal returns true if the lease is lost. The worker counts as stopped from
// then on, before it exits, so that the next holder starts another one.
func (l *DistributedLocker) recordRenewal(desc *LeaseRenewWorkerDescriptor, renewed, gone bool) bool {
	l.mux.Lock()
	defer l.mux.Unlock()

	if renewed {
		desc.lastRenewAt = time.Now()
	} else if !desc.stopped && (gone || time.Since(desc.lastRenewAt) >= DistributedLockLeaseTTLSeconds*time.Second) {
		desc.stopped, desc.lost = true, true
	}
	return desc.lost
}

// renewLease gives up when the lease expires, even if the backend ignores ctx: from
// then on another process can take the lock. Until then, if only ctx is done, it waits
// for the backend, so that Release does not overlap with a renewal.
//
// After that a backend that ignores ctx may still be renewing the lease, in a goroutine
// that stays until the backend returns, while Release with a live context releases it.
// The backends of this package cancel the request with ctx and reject a late renewal of
// a released lease: it has no holders or another UUID.
func (l *DistributedLocker) renewLease(ctx context.Context, handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) error {
	l.mux.Lock()
	timeout := DistributedLockLeaseTTLSeconds*time.Second - time.Since(desc.lastRenewAt)
	l.mux.Unlock()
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

func (l *DistributedLocker) isLeaseRenewWorkerActive(handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) bool {
	debug("(isLeaseRenewWorkerActive %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	defer func() {
		debug("(isLeaseRenewWorkerActive%q %q) unlock", handle.LockName, handle.UUID)
		l.mux.Unlock()
	}()
	debug("(isLeaseRenewWorkerActive %q %q) after lock", handle.LockName, handle.UUID)

	return !desc.stopped
}

// stopLeaseRenewWorker removes one holder and returns its worker. If it was the last
// holder of that worker, it waits until the worker stops.
func (l *DistributedLocker) stopLeaseRenewWorker(ctx context.Context, handle lockgate.LockHandle) (*LeaseRenewWorkerDescriptor, error) {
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

	workers := l.leaseRenewWorkers[handle.UUID]
	if len(workers) == 0 {
		return nil, fmt.Errorf("unknown id %q for lock %q", handle.UUID, handle.LockName)
	}

	desc := workers[0]
	l.removeSharedHolder(handle, desc)
	if desc.SharedLeaseCounter == 0 {
		unlockFunc()

		debug("(stopLeaseRenewWorker %q %q) waiting for worker to stop", handle.LockName, handle.UUID)
		// The caller checks ctx: both channels may be ready.
		select {
		case <-desc.StoppedChan:
			debug("(stopLeaseRenewWorker %q %q) worker stopped", handle.LockName, handle.UUID)
		case <-ctx.Done():
		}
	}

	return desc, nil
}

// withContextError adds the error of ctx, which is done, to the error of a request. If
// ctx was cancelled with a cause, an HTTP client returns only that cause.
func withContextError(ctx context.Context, err error) error {
	if errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w (context: %w)", err, ctx.Err())
}

// sleep returns early when ctx is done: check ctx after it.
func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
