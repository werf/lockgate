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
	// stopped is set before the worker exits, unlike StoppedChan.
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
	case <-ctx.Done():
	}
	debug("(hold %q) uuid=%s done holding lease", lockName, uuid)

	l.mux.Lock()
	defer l.mux.Unlock()
	// If Release has stopped the worker, it has already taken the place of HoldLease.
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
	} else if err != nil && ctx.Err() != nil {
		return false, lockgate.LockHandle{}, fmt.Errorf("acquire lock %q: %w", lockName, withContextError(ctx, err))
	} else if err != nil {
		return false, lockgate.LockHandle{}, err
	} else {
		l.runLeaseRenewWorker(lockHandle, opts, true)
		return true, lockHandle, nil
	}
}

func (l *DistributedLocker) Release(ctx context.Context, handle lockgate.LockHandle) error {
	debug("(release lock %q) %#v", handle.LockName, handle)
	return l.release(ctx, handle)
}

func (l *DistributedLocker) release(ctx context.Context, handle lockgate.LockHandle) error {
	desc, err := l.stopLeaseRenewWorker(ctx, handle)
	if err != nil {
		return err
	}

	if err = ctx.Err(); err == nil {
		err = l.Backend.Release(ctx, handle)
	}
	if IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err) {
		// TODO: maybe should call OnLostLease handler func
		// TODO: which should be saved
		return err
	}
	if err == nil || ctx.Err() == nil {
		return err
	}

	// The backend may not know about this release: the holder keeps its share. If it was the
	// last one, its worker has stopped, and the lease is left to expire.
	l.mux.Lock()
	defer l.mux.Unlock()
	if desc.SharedLeaseCounter == 0 {
		l.leaseRenewWorkers[handle.UUID] = slices.Insert(l.leaseRenewWorkers[handle.UUID], 0, desc)
	}
	desc.SharedLeaseCounter++
	return fmt.Errorf("release lock %q: %w", handle.LockName, withContextError(ctx, err))
}

// removeSharedHolder must be called with the mutex locked.
func (l *DistributedLocker) removeSharedHolder(handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) {
	desc.SharedLeaseCounter--
	if desc.SharedLeaseCounter > 0 {
		return
	}

	workers := slices.DeleteFunc(l.leaseRenewWorkers[handle.UUID], func(d *LeaseRenewWorkerDescriptor) bool { return d == desc })
	l.leaseRenewWorkers[handle.UUID] = workers
	if len(workers) == 0 {
		delete(l.leaseRenewWorkers, handle.UUID)
	}

	if !desc.stopped {
		desc.stopped = true
		close(desc.DoneChan)
		desc.cancel()
	}
}

func (l *DistributedLocker) runLeaseRenewWorker(handle lockgate.LockHandle, opts lockgate.AcquireOptions, leaseExtended bool) *LeaseRenewWorkerDescriptor {
	debug("(runLeaseRenewWorker %q %q) before lock", handle.LockName, handle.UUID)
	l.mux.Lock()
	defer func() {
		debug("(runLeaseRenewWorker %q %q) unlock", handle.LockName, handle.UUID)
		l.mux.Unlock()
	}()
	debug("(runLeaseRenewWorker %q %q) after lock", handle.LockName, handle.UUID)

	workers := l.leaseRenewWorkers[handle.UUID]
	if n := len(workers); n > 0 && !workers[n-1].stopped {
		desc := workers[n-1]
		desc.SharedLeaseCounter++
		if leaseExtended {
			desc.lastRenewAt = time.Now()
		}
		return desc
	}

	// Not the context of the acquirer: the lease is renewed until Release.
	ctx, cancel := context.WithCancel(context.Background())
	desc := &LeaseRenewWorkerDescriptor{
		DoneChan:           make(chan struct{}),
		StoppedChan:        make(chan struct{}),
		SharedLeaseCounter: 1,
		cancel:             cancel,
		lastRenewAt:        time.Now(),
	}
	l.leaseRenewWorkers[handle.UUID] = append(workers, desc)
	go func() {
		defer cancel()
		defer close(desc.StoppedChan)
		l.leaseRenewWorker(ctx, handle, opts, desc)
	}()
	return desc
}

func (l *DistributedLocker) leaseRenewWorker(ctx context.Context, handle lockgate.LockHandle, opts lockgate.AcquireOptions, desc *LeaseRenewWorkerDescriptor) {
	ticker := time.NewTicker(DistributedLockLeaseRenewPeriodSeconds * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			debug("(leaseRenewWorker %q %q) tick!", handle.LockName, handle.UUID)

			// A tick that has waited for a slow renewal must not be followed by another at once.
			ticker.Reset(DistributedLockLeaseRenewPeriodSeconds * time.Second)

			debug("(leaseRenewWorker %q %q) do lease renew", handle.LockName, handle.UUID)

			err := l.renewLease(ctx, handle, desc)
			if ctx.Err() != nil {
				// Told to stop: neither a lock server error nor a lost lease.
				return
			}

			gone := IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err)
			if err != nil && !gone {
				fmt.Fprintf(os.Stderr, "ERROR: lock server respond with an error: %s\n", err)
			}

			l.mux.Lock()
			if err == nil {
				desc.lastRenewAt = time.Now()
			}
			lost := !desc.stopped && (gone || time.Since(desc.lastRenewAt) >= DistributedLockLeaseTTLSeconds*time.Second)
			if lost {
				desc.stopped, desc.lost = true, true
			}
			l.mux.Unlock()
			if !lost {
				continue
			}

			fmt.Fprintf(os.Stderr, "ERROR: lost lease %s for lock %q\n", handle.UUID, handle.LockName)
			if opts.OnLostLeaseFunc != nil {
				if err := opts.OnLostLeaseFunc(handle); err != nil {
					fmt.Fprintf(os.Stderr, "ERROR: lost lease handler error: %s\n", err)
				}
			}
			return

		case <-desc.DoneChan:
			debug("(leaseRenewWorker %q %q) stopped!", handle.LockName, handle.UUID)
			return
		}
	}
}

// renewLease gives up when the lease expires, even if the backend ignores ctx. Cancellation
// alone does not end the wait: Release must not overlap with a renewal.
func (l *DistributedLocker) renewLease(ctx context.Context, handle lockgate.LockHandle, desc *LeaseRenewWorkerDescriptor) error {
	l.mux.Lock()
	deadline := desc.lastRenewAt.Add(DistributedLockLeaseTTLSeconds * time.Second)
	l.mux.Unlock()
	if time.Until(deadline) <= 0 {
		// An expired lease can still be renewed if nobody has taken it.
		deadline = deadline.Add(DistributedLockLeaseRenewPeriodSeconds * time.Second)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// Told to stop, or no time is left after a pause of the process.
	if err := ctx.Err(); err != nil {
		return err
	}

	renewed := make(chan error, 1)
	go func() { renewed <- l.Backend.RenewLease(ctx, handle) }()
	select {
	case err := <-renewed:
		return err
	case <-time.After(time.Until(deadline)):
	}

	// Both channels may be ready: the result of the backend wins.
	select {
	case err := <-renewed:
		return err
	default:
		return context.DeadlineExceeded
	}
}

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

	// The holders of a shared lock have equal handles: start with a share that is no longer
	// renewed, so as not to stop the renewals of another holder.
	desc := workers[0]
	l.removeSharedHolder(handle, desc)
	if desc.SharedLeaseCounter > 0 {
		return desc, nil
	}
	unlockFunc()

	debug("(stopLeaseRenewWorker %q %q) waiting for worker to stop", handle.LockName, handle.UUID)
	// The caller checks ctx: both channels may be ready.
	select {
	case <-desc.StoppedChan:
		debug("(stopLeaseRenewWorker %q %q) worker stopped", handle.LockName, handle.UUID)
	case <-ctx.Done():
	}
	return desc, nil
}

// withContextError adds the error of a done ctx: an HTTP client returns only its cause.
func withContextError(ctx context.Context, err error) error {
	if errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w (context: %w)", err, ctx.Err())
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
