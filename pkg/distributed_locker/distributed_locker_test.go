package distributed_locker

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
)

// After the renew worker has stopped on a lost lease, Release must return
// instead of blocking forever.
func TestDistributedLocker_ReleaseAfterLostLeaseReturns(t *testing.T) {
	backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	locker := NewDistributedLocker(backend)

	lost := make(chan struct{})
	_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{
		OnLostLeaseFunc: func(lockgate.LockHandle) error {
			close(lost)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	expireLease(t, backend, handle)
	mustAcquire(t, backend, AcquireOptions{})

	select {
	case <-lost:
	case <-time.After(3 * DistributedLockLeaseRenewPeriodSeconds * time.Second):
		t.Fatal("renew worker did not report the lost lease")
	}

	released := make(chan error, 1)
	go func() { released <- locker.Release(t.Context(), handle) }()

	select {
	case err := <-released:
		if !IsErrLockAlreadyLeased(err) {
			t.Fatalf("release: %v; want %q", err, ErrLockAlreadyLeased)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release blocked after lost lease")
	}
}

// blockingRenewBackend blocks RenewLease until unblock is closed.
type blockingRenewBackend struct {
	renewing chan struct{}
	unblock  chan struct{}
	renewed  atomic.Bool
	// releasedInRenewal records a Release before the renewal finished.
	releasedInRenewal atomic.Bool
}

func (b *blockingRenewBackend) Acquire(_ context.Context, lockName string, _ AcquireOptions) (lockgate.LockHandle, error) {
	return lockgate.LockHandle{UUID: "uuid", LockName: lockName}, nil
}

func (b *blockingRenewBackend) RenewLease(context.Context, lockgate.LockHandle) error {
	close(b.renewing)
	<-b.unblock
	b.renewed.Store(true)
	return nil
}

func (b *blockingRenewBackend) Release(context.Context, lockgate.LockHandle) error {
	if !b.renewed.Load() {
		b.releasedInRenewal.Store(true)
	}
	return nil
}

// Release must not return while a renewal is in flight: the renewal could
// otherwise extend the lease after it was released.
func TestDistributedLocker_ReleaseWaitsForInFlightRenewal(t *testing.T) {
	backend := &blockingRenewBackend{renewing: make(chan struct{}), unblock: make(chan struct{})}
	locker := NewDistributedLocker(backend)

	_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	select {
	case <-backend.renewing:
	case <-time.After(3 * DistributedLockLeaseRenewPeriodSeconds * time.Second):
		t.Fatal("renew worker did not renew the lease")
	}

	released := make(chan error, 1)
	go func() { released <- locker.Release(t.Context(), handle) }()

	select {
	case err := <-released:
		t.Fatalf("release returned during renewal: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(backend.unblock)
	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release blocked after renewal finished")
	}
	if backend.releasedInRenewal.Load() {
		t.Fatal("lease released in the backend while a renewal was in flight")
	}
}

// A non-blocking acquire does not take a lock held by another locker until it
// is released.
func TestDistributedLocker_NonBlockingAcquireOfHeldLock(t *testing.T) {
	backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	holder, other := NewDistributedLocker(backend), NewDistributedLocker(backend)

	_, handle, err := holder.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	type result struct {
		acquired bool
		err      error
	}
	results := make(chan result, 1)
	go func() {
		acquired, _, err := other.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{NonBlocking: true})
		results <- result{acquired, err}
	}()
	select {
	case r := <-results:
		if r.acquired || r.err != nil {
			t.Fatalf("got acquired %t, err %v; want the held lock not taken", r.acquired, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("non-blocking acquire of a held lock did not return")
	}

	if err := holder.Release(t.Context(), handle); err != nil {
		t.Fatalf("release: %v", err)
	}
	acquired, handle, err := other.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{NonBlocking: true})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the released lock taken", acquired, err)
	}
	if err := other.Release(t.Context(), handle); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// HoldLease renews a lease acquired by another process until that process
// releases it. With an acquirer queued, the released lease stays in the store;
// HoldLease must then return and stop renewing it, so the queued acquirer gets
// the lock.
func TestDistributedLocker_HoldLeaseRenewsUntilRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
		holder := mustAcquire(t, backend, AcquireOptions{})

		held := make(chan struct{})
		go func() {
			defer close(held)
			NewDistributedLocker(backend).HoldLease(t.Context(), testLockName, holder.UUID)
		}()

		// Past several TTLs, between two renewals.
		time.Sleep((3*DistributedLockLeaseTTLSeconds + 1) * time.Second)
		select {
		case <-held:
			t.Fatal("HoldLease returned before the lease was released")
		default:
		}
		if handle, err := backend.Acquire(t.Context(), testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
			t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
		}

		if err := backend.Release(t.Context(), holder); err != nil {
			t.Fatalf("release: %v", err)
		}
		time.Sleep(DistributedLockLeaseRenewPeriodSeconds * time.Second)
		synctest.Wait()
		select {
		case <-held:
		default:
			t.Fatal("HoldLease kept renewing the released lease")
		}
		mustAcquire(t, backend, AcquireOptions{AcquirerId: "waiter"})
	})
}

// HoldLease returns when its context is done and stops renewing the lease, so
// that the lease expires.
func TestDistributedLocker_HoldLeaseStopsWhenContextIsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
		holder := mustAcquire(t, backend, AcquireOptions{})

		const holdFor = 2 * DistributedLockLeaseTTLSeconds * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), holdFor)
		defer cancel()
		started := time.Now()
		NewDistributedLocker(backend).HoldLease(ctx, testLockName, holder.UUID)
		if held := time.Since(started); held != holdFor {
			t.Fatalf("HoldLease returned after %s, want %s", held, holdFor)
		}
		mustWait(t, backend, AcquireOptions{})

		time.Sleep((DistributedLockLeaseTTLSeconds + 1) * time.Second)
		mustAcquire(t, backend, AcquireOptions{})
	})
}

// stubBackend answers a call with the function set for it (renew also gets the number
// of the renewal) and succeeds without one.
type stubBackend struct {
	acquire func(ctx context.Context) error
	renew   func(ctx context.Context, n int32) error
	release func(ctx context.Context) error

	acquires atomic.Int32
	renewals atomic.Int32
	releases atomic.Int32
}

func (b *stubBackend) Acquire(ctx context.Context, lockName string, _ AcquireOptions) (lockgate.LockHandle, error) {
	b.acquires.Add(1)
	if b.acquire != nil {
		if err := b.acquire(ctx); err != nil {
			return lockgate.LockHandle{}, err
		}
	}
	return lockgate.LockHandle{UUID: "uuid", LockName: lockName}, nil
}

func (b *stubBackend) RenewLease(ctx context.Context, _ lockgate.LockHandle) error {
	n := b.renewals.Add(1)
	if b.renew != nil {
		return b.renew(ctx, n)
	}
	return nil
}

func (b *stubBackend) Release(ctx context.Context, _ lockgate.LockHandle) error {
	b.releases.Add(1)
	if b.release != nil {
		return b.release(ctx)
	}
	return nil
}

// Acquire with a context that is already done does not reach the backend.
func TestDistributedLocker_AcquireWithCancelledContext(t *testing.T) {
	backend := &stubBackend{acquire: func(context.Context) error { return ErrShouldWait }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	acquired, _, err := NewDistributedLocker(backend).Acquire(ctx, testLockName, lockgate.AcquireOptions{})
	if acquired || !errors.Is(err, context.Canceled) {
		t.Fatalf("got acquired %t, err %v; want %v", acquired, err, context.Canceled)
	}
	if n := backend.acquires.Load(); n != 0 {
		t.Fatalf("Acquire reached the backend %d times, want 0", n)
	}
}

// Acquire of a held lock waits until the lock is released or the context is
// done, whichever comes first. The acquired lock outlives the context.
func TestDistributedLocker_AcquireWaitsUntilContextIsDone(t *testing.T) {
	const never = time.Minute
	for _, tc := range []struct {
		name                      string
		cancel, deadline, release time.Duration
		wantWait                  time.Duration
		wantErr                   error
	}{
		{name: "cancelled", cancel: time.Second, deadline: never, release: never, wantWait: time.Second, wantErr: context.Canceled},
		{name: "deadline before the release", cancel: never, deadline: 3 * time.Second, release: 5 * time.Second, wantWait: 3 * time.Second, wantErr: context.DeadlineExceeded},
		{name: "release before the deadline", cancel: never, deadline: 5 * time.Second, release: 3 * time.Second, wantWait: 2 * DistributedLockPollRetryPeriodSeconds * time.Second},
	} {
		for _, onWait := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, OnWaitFunc %t", tc.name, onWait), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
					holder := mustAcquire(t, backend, AcquireOptions{})
					time.AfterFunc(tc.release, func() {
						if err := backend.Release(t.Context(), holder); err != nil {
							t.Errorf("release by the holder: %v", err)
						}
					})
					ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
					defer cancel()
					time.AfterFunc(tc.cancel, cancel)
					var opts lockgate.AcquireOptions
					if onWait {
						opts.OnWaitFunc = func(_ string, doWait func() error) error { return doWait() }
					}

					locker := NewDistributedLocker(backend)
					started := time.Now()
					acquired, handle, err := locker.Acquire(ctx, testLockName, opts)
					if waited := time.Since(started); waited != tc.wantWait {
						t.Errorf("Acquire returned after %s, want %s", waited, tc.wantWait)
					}
					if acquired != (tc.wantErr == nil) || !errors.Is(err, tc.wantErr) {
						t.Fatalf("got acquired %t, err %v; want err %v", acquired, err, tc.wantErr)
					}
					if !acquired {
						return
					}

					cancel()
					time.Sleep(2 * DistributedLockLeaseTTLSeconds * time.Second)
					mustWait(t, backend, AcquireOptions{})
					if err := locker.Release(t.Context(), handle); err != nil {
						t.Fatalf("release: %v", err)
					}
				})
			})
		}
	}
}

// Release returns when its context is done although the renewal in flight does
// not stop. It must not release the lease during that renewal.
func TestDistributedLocker_ReleaseReturnsWhenContextIsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &blockingRenewBackend{renewing: make(chan struct{}), unblock: make(chan struct{})}
		defer close(backend.unblock)
		locker := NewDistributedLocker(backend)
		_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		<-backend.renewing

		const deadline = time.Second
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		defer cancel()
		started := time.Now()
		if err := locker.Release(ctx, handle); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("release: %v; want %v", err, context.DeadlineExceeded)
		}
		if waited := time.Since(started); waited != deadline {
			t.Errorf("Release returned after %s, want %s", waited, deadline)
		}
		if backend.releasedInRenewal.Load() {
			t.Fatal("lease released in the backend while a renewal was in flight")
		}
	})
}

// Release with a context that is already done does not reach the backend. The holder
// keeps its share and releases it with the next call.
func TestDistributedLocker_ReleaseWithCancelledContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		backend := &stubBackend{renew: func(context.Context, int32) error { return ErrLockAlreadyLeased }}
		locker := NewDistributedLocker(backend)
		wantErr := fmt.Sprintf("release lock %q: %s", testLockName, context.Canceled)

		// The worker has already stopped on the lost lease: the result must not depend on
		// which of the two Release notices first.
		for range 50 {
			_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			time.Sleep((DistributedLockLeaseRenewPeriodSeconds + 1) * time.Second)

			if err := locker.Release(ctx, handle); !errors.Is(err, context.Canceled) || err.Error() != wantErr {
				t.Fatalf("release: %v; want %q", err, wantErr)
			}
			if n := backend.releases.Swap(0); n != 0 {
				t.Fatalf("Release reached the backend %d times, want 0", n)
			}
			if err := locker.Release(t.Context(), handle); err != nil {
				t.Fatalf("release with a live context: %v", err)
			}
			if n := backend.releases.Swap(0); n != 1 {
				t.Fatalf("Release with a live context reached the backend %d times, want 1", n)
			}
			if err := locker.Release(t.Context(), handle); err == nil {
				t.Fatal("released once more")
			}
		}
	})
}

// Two holders share a lock. The context of the first Release is done before the
// backend has released the lock: that holder still counts and releases again, whether
// the other one releases the lock after that or in the meantime.
func TestDistributedLocker_SharedHolderReleasesAgainAfterCancelledRelease(t *testing.T) {
	slowRelease := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return nil
		}
	}
	for _, tc := range []struct {
		name                    string
		cancelAfter, otherAfter time.Duration
		release                 func(ctx context.Context) error
		wantReleases            int32
	}{
		{name: "cancelled before the call", wantReleases: 2},
		{name: "cancelled during the call", wantReleases: 3, cancelAfter: time.Second, release: slowRelease},
		{name: "cancelled during the call, after the other release", wantReleases: 3, cancelAfter: time.Second, otherAfter: time.Second / 2, release: slowRelease},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &stubBackend{release: tc.release}
				locker := NewDistributedLocker(backend)
				var handle lockgate.LockHandle
				for range 2 {
					handle = mustAcquireShared(t, locker, nil)
				}

				ctx, cancel := context.WithCancel(t.Context())
				if tc.cancelAfter == 0 {
					cancel()
				} else {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				other := make(chan error, 1)
				releaseOther := func() { other <- locker.Release(t.Context(), handle) }
				if tc.otherAfter != 0 {
					time.AfterFunc(tc.otherAfter, releaseOther)
				}
				if err := locker.Release(ctx, handle); !errors.Is(err, context.Canceled) {
					t.Fatalf("release: %v; want %v", err, context.Canceled)
				}
				if tc.otherAfter == 0 {
					releaseOther()
				}
				if err := <-other; err != nil {
					t.Fatalf("release by the other holder: %v", err)
				}
				if err := locker.Release(t.Context(), handle); err != nil {
					t.Fatalf("release with a live context: %v", err)
				}
				if n := backend.releases.Load(); n != tc.wantReleases {
					t.Fatalf("Release reached the backend %d times, want %d", n, tc.wantReleases)
				}
			})
		})
	}
}

func mustAcquireShared(t *testing.T, locker *DistributedLocker, onLostLease func(lockgate.LockHandle) error) lockgate.LockHandle {
	t.Helper()
	acquired, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{Shared: true, OnLostLeaseFunc: onLostLease})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the shared lock taken", acquired, err)
	}
	return handle
}

func mustRelease(t *testing.T, locker *DistributedLocker, handle lockgate.LockHandle) {
	t.Helper()
	if err := locker.Release(t.Context(), handle); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// The last holder of a shared lock calls Release with a cancelled context, and another
// one acquires the lock before the first releases it again. Each release gives up one
// share: the lease is renewed until the second one, whoever calls it.
func TestDistributedLocker_RepeatedReleaseKeepsLeaseOfNewHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
		locker := NewDistributedLocker(backend)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		handle := mustAcquireShared(t, locker, nil)
		if err := locker.Release(ctx, handle); !errors.Is(err, context.Canceled) {
			t.Fatalf("release: %v; want %v", err, context.Canceled)
		}
		if newHandle := mustAcquireShared(t, locker, nil); newHandle != handle {
			t.Fatalf("the new holder got lease %+v, want %+v, which is still alive", newHandle, handle)
		}

		mustRelease(t, locker, handle)
		time.Sleep(3 * DistributedLockLeaseTTLSeconds * time.Second)
		mustWait(t, backend, AcquireOptions{})
		mustRelease(t, locker, handle)
		mustAcquire(t, backend, AcquireOptions{})
	})
}

// The only holder calls Release with a cancelled context: the lease expires. The next
// release comes too late and does not affect the process that has taken the lock.
func TestDistributedLocker_AbandonedLeaseExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
		locker := NewDistributedLocker(backend)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		handle := mustAcquireShared(t, locker, nil)
		if err := locker.Release(ctx, handle); !errors.Is(err, context.Canceled) {
			t.Fatalf("release: %v; want %v", err, context.Canceled)
		}
		time.Sleep((DistributedLockLeaseTTLSeconds + 1) * time.Second)
		newHolder := mustAcquire(t, backend, AcquireOptions{})
		if err := locker.Release(t.Context(), handle); !IsErrLockAlreadyLeased(err) {
			t.Errorf("late release: %v; want %v", err, ErrLockAlreadyLeased)
		}
		if err := backend.RenewLease(t.Context(), newHolder); err != nil {
			t.Errorf("the new holder lost its lease: %v", err)
		}
	})
}

// unstableStore fails while it is down.
type unstableStore struct {
	*optimistic_locking_store.InMemoryStore
	down atomic.Bool
}

func (s *unstableStore) GetValue(ctx context.Context, key string) (*optimistic_locking_store.Value, error) {
	if s.down.Load() {
		return nil, errors.New("store unavailable")
	}
	return s.InMemoryStore.GetValue(ctx, key)
}

func (s *unstableStore) failFor(d time.Duration) {
	s.down.Store(true)
	defer s.down.Store(false)
	time.Sleep(d)
}

// newSharedLock returns two lockers, as if of two processes, that hold the same shared
// lock. The store can be down for the first one only.
func newSharedLock(t *testing.T, onLostLease func(lockgate.LockHandle) error) (locker, other *DistributedLocker, store *unstableStore, handle lockgate.LockHandle) {
	t.Helper()
	store = &unstableStore{InMemoryStore: optimistic_locking_store.NewInMemoryStore()}
	locker = NewDistributedLocker(NewOptimisticLockingStorageBasedBackend(store))
	other = NewDistributedLocker(NewOptimisticLockingStorageBasedBackend(store.InMemoryStore))
	handle = mustAcquireShared(t, locker, onLostLease)
	if otherHandle := mustAcquireShared(t, other, nil); otherHandle != handle {
		t.Fatalf("the lockers got different leases: %+v and %+v", handle, otherHandle)
	}
	return locker, other, store, handle
}

// lossAfter is enough for a locker without its store to report the lease as lost.
const lossAfter = (DistributedLockLeaseTTLSeconds + DistributedLockLeaseRenewPeriodSeconds + 1) * time.Second

// A locker loses the lease of a shared lock, which another process keeps alive, and
// acquires the lock again. The new holder outlives the old ones: its lease is renewed,
// and the loss of that lease is reported to it.
func TestDistributedLocker_AcquireAfterLostLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lost, lostAgain atomic.Int32
		locker, other, store, handle := newSharedLock(t, func(lockgate.LockHandle) error {
			lost.Add(1)
			return nil
		})
		store.failFor(lossAfter)

		if newHandle := mustAcquireShared(t, locker, func(lockgate.LockHandle) error {
			lostAgain.Add(1)
			return nil
		}); newHandle != handle {
			t.Fatalf("the new holder got lease %+v, want %+v, which is still alive", newHandle, handle)
		}
		mustRelease(t, locker, handle)
		mustRelease(t, other, handle)
		time.Sleep(3 * DistributedLockLeaseTTLSeconds * time.Second)
		backend := NewOptimisticLockingStorageBasedBackend(store.InMemoryStore)
		mustWait(t, backend, AcquireOptions{})

		store.failFor(lossAfter)
		mustRelease(t, locker, handle)
		if old, new := lost.Load(), lostAgain.Load(); old != 1 || new != 1 {
			t.Errorf("lease reported as lost to the old holder %d times and to the new one %d times, want 1 and 1", old, new)
		}
		mustAcquire(t, backend, AcquireOptions{})
	})
}

// A holder joins a worker whose renewals fail. Its Acquire has extended the lease, so
// the next failure does not lose it, although no renewal has succeeded for the TTL.
func TestDistributedLocker_AcquireDuringFailingRenewals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		onLostLease := func(lockgate.LockHandle) error {
			t.Error("lease reported as lost")
			return nil
		}
		locker, other, store, handle := newSharedLock(t, onLostLease)
		store.failFor((DistributedLockLeaseTTLSeconds + 1) * time.Second)
		mustAcquireShared(t, locker, onLostLease)
		store.failFor((DistributedLockLeaseRenewPeriodSeconds - 1) * time.Second)

		mustRelease(t, locker, handle)
		mustRelease(t, other, handle)
		time.Sleep(3 * DistributedLockLeaseTTLSeconds * time.Second)
		backend := NewOptimisticLockingStorageBasedBackend(store.InMemoryStore)
		mustWait(t, backend, AcquireOptions{})
		mustRelease(t, locker, handle)
		mustAcquire(t, backend, AcquireOptions{})
	})
}

// HoldLease of a lease that the same locker has lost renews it again, until its own
// context is done. The old holder has not released the lock by then.
func TestDistributedLocker_HoldLeaseAfterLostLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locker, other, store, handle := newSharedLock(t, nil)
		store.failFor(lossAfter)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		held := make(chan struct{})
		go func() {
			defer close(held)
			locker.HoldLease(ctx, testLockName, handle.UUID)
		}()
		mustRelease(t, other, handle)
		time.Sleep(3 * DistributedLockLeaseTTLSeconds * time.Second)
		backend := NewOptimisticLockingStorageBasedBackend(store.InMemoryStore)
		mustWait(t, backend, AcquireOptions{})

		cancel()
		<-held
		time.Sleep((DistributedLockLeaseTTLSeconds + 1) * time.Second)
		mustAcquire(t, backend, AcquireOptions{})
	})
}

// HoldLease that has joined the worker of a holder returns when that worker loses the
// lease. Only the holder has to release the lock after that.
func TestDistributedLocker_HoldLeaseReturnsWhenJoinedWorkerLosesLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locker, other, store, handle := newSharedLock(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		held := make(chan struct{})
		go func() {
			defer close(held)
			locker.HoldLease(ctx, testLockName, handle.UUID)
		}()

		store.failFor(lossAfter)
		select {
		case <-held:
		default:
			t.Fatal("HoldLease has not returned after the lease was lost")
		}
		mustRelease(t, locker, handle)
		if n := len(locker.leaseRenewWorkers); n != 0 {
			t.Errorf("the locker keeps holders of %d leases, want 0", n)
		}
		mustRelease(t, other, handle)
	})
}

// The second holder of a shared lock joins the worker of the first one: the lease is
// renewed once in a period until both release the lock.
func TestDistributedLocker_SharedHoldersHaveOneWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const period = DistributedLockLeaseRenewPeriodSeconds * time.Second
		backend := &stubBackend{}
		locker := NewDistributedLocker(backend)
		mustAcquireShared(t, locker, nil)
		handle := mustAcquireShared(t, locker, nil)

		time.Sleep(period / 2)
		for released, want := range []int32{10, 20, 20} {
			time.Sleep(10 * period)
			if n := backend.renewals.Load(); n != want {
				t.Errorf("after %d releases the lease was renewed %d times, want %d", released, n, want)
			}
			if released < 2 {
				mustRelease(t, locker, handle)
			}
		}
	})
}

// The context is cancelled with a cause during a request. The backend returns only the
// cause, as net/http does; the error of the locker has the error of the context too.
func TestDistributedLocker_CancelWithCause(t *testing.T) {
	errCause := errors.New("the caller has given up")
	abort := func(ctx context.Context) error {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	for _, tc := range []struct {
		name       string
		newContext func(parent context.Context) (context.Context, context.CancelFunc)
		wantErr    error
	}{
		{name: "cancelled", wantErr: context.Canceled, newContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(parent)
			time.AfterFunc(time.Second, func() { cancel(errCause) })
			return ctx, func() { cancel(nil) }
		}},
		{name: "deadline", wantErr: context.DeadlineExceeded, newContext: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(parent, time.Second, errCause)
		}},
	} {
		for call, do := range map[string]func(ctx context.Context) error{
			"acquire": func(ctx context.Context) error {
				_, _, err := NewDistributedLocker(&stubBackend{acquire: abort}).Acquire(ctx, testLockName, lockgate.AcquireOptions{})
				return err
			},
			"release": func(ctx context.Context) error {
				locker := NewDistributedLocker(&stubBackend{release: abort})
				_, handle, err := locker.Acquire(ctx, testLockName, lockgate.AcquireOptions{})
				if err != nil {
					return err
				}
				return locker.Release(ctx, handle)
			},
		} {
			t.Run(call+" "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := tc.newContext(t.Context())
					defer cancel()
					if err := do(ctx); !errors.Is(err, tc.wantErr) || !errors.Is(err, errCause) {
						t.Fatalf("%s: %v; want both %v and %v", call, err, tc.wantErr, errCause)
					}
				})
			})
		}
	}
}

// The lease is lost when no renewal has succeeded by the time it expires. The loss
// is reported once, within a renewal period, and stops the worker. Release returns
// in any case.
func TestDistributedLocker_LeaseLostWithoutRenewals(t *testing.T) {
	const (
		ttl    = DistributedLockLeaseTTLSeconds * time.Second
		period = DistributedLockLeaseRenewPeriodSeconds * time.Second
	)
	errUnavailable := errors.New("store unavailable")
	for _, tc := range []struct {
		name         string
		renew        func(ctx context.Context, n int32) error
		wantRenewals int32
		wantLost     int
	}{
		{name: "slow responses before the TTL ends", wantRenewals: 8, renew: func(context.Context, int32) error {
			time.Sleep(2 * period)
			return nil
		}},
		{name: "success right after the TTL", wantRenewals: 16, renew: func(_ context.Context, n int32) error {
			// The lease expires between the third error and the success. Nobody else takes it.
			if n%4 != 0 {
				return errUnavailable
			}
			time.Sleep(period / 6)
			return nil
		}},
		{name: "errors past the TTL", wantRenewals: 4, wantLost: 1, renew: func(context.Context, int32) error {
			return errUnavailable
		}},
		{name: "no response", wantRenewals: 1, wantLost: 1, renew: func(ctx context.Context, _ int32) error {
			<-ctx.Done()
			return ctx.Err()
		}},
		{name: "no response, context ignored", wantRenewals: 1, wantLost: 1, renew: func(context.Context, int32) error {
			time.Sleep(time.Hour)
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Outlast the renewal that ignores its context: time stops when the test returns.
				defer time.Sleep(time.Hour)
				var lostAfter []time.Duration
				backend := &stubBackend{renew: tc.renew}
				locker := NewDistributedLocker(backend)
				acquiredAt := time.Now()
				_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{
					OnLostLeaseFunc: func(lockgate.LockHandle) error {
						lostAfter = append(lostAfter, time.Since(acquiredAt))
						return nil
					},
				})
				if err != nil {
					t.Fatalf("acquire: %v", err)
				}

				time.Sleep(5 * ttl)
				if err := locker.Release(t.Context(), handle); err != nil {
					t.Fatalf("release: %v", err)
				}
				if n := backend.renewals.Load(); n != tc.wantRenewals {
					t.Errorf("worker renewed the lease %d times, want %d", n, tc.wantRenewals)
				}
				if len(lostAfter) != tc.wantLost {
					t.Errorf("lease reported as lost %d times, want %d", len(lostAfter), tc.wantLost)
				}
				for _, after := range lostAfter {
					if after < ttl || after > ttl+period {
						t.Errorf("lease reported as lost after %s, want from %s to %s", after, ttl, ttl+period)
					}
				}
			})
		})
	}
}

// The process is paused for longer than the lease TTL and a renewal period. The next
// tick reports the lease as lost without asking the backend to renew it.
func TestDistributedLocker_LeaseLostAfterPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lost int
		backend := &stubBackend{renew: func(context.Context, int32) error { return nil }}
		locker := NewDistributedLocker(backend)
		_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{
			OnLostLeaseFunc: func(lockgate.LockHandle) error {
				lost++
				return nil
			},
		})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		// A worker ignores its ticks while it is marked as stopped.
		locker.mux.Lock()
		worker := locker.leaseRenewWorkers[handle.UUID][0]
		worker.stopped = true
		locker.mux.Unlock()
		time.Sleep((DistributedLockLeaseTTLSeconds + DistributedLockLeaseRenewPeriodSeconds) * time.Second)
		locker.mux.Lock()
		worker.stopped = false
		locker.mux.Unlock()

		time.Sleep(DistributedLockLeaseRenewPeriodSeconds * time.Second)
		if err := locker.Release(t.Context(), handle); err != nil {
			t.Fatalf("release: %v", err)
		}
		if n := backend.renewals.Load(); n != 0 {
			t.Errorf("worker renewed the lease %d times, want 0", n)
		}
		if lost != 1 {
			t.Errorf("lease reported as lost %d times, want 1", lost)
		}
	})
}

// A renewal aborted by Release does not report the lease as lost, whatever the
// backend returns.
func TestDistributedLocker_RenewalAbortedByRelease(t *testing.T) {
	for _, renewErr := range []error{context.Canceled, ErrLockAlreadyLeased, ErrNoExistingLockLeaseFound} {
		t.Run(renewErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &stubBackend{renew: func(ctx context.Context, _ int32) error {
					<-ctx.Done()
					return renewErr
				}}
				locker := NewDistributedLocker(backend)
				_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{
					OnLostLeaseFunc: func(lockgate.LockHandle) error {
						t.Error("lease reported as lost")
						return nil
					},
				})
				if err != nil {
					t.Fatalf("acquire: %v", err)
				}

				time.Sleep((DistributedLockLeaseRenewPeriodSeconds + 1) * time.Second)
				if err := locker.Release(t.Context(), handle); err != nil {
					t.Fatalf("release: %v", err)
				}
				if n := backend.renewals.Load(); n != 1 {
					t.Fatalf("worker renewed the lease %d times, want 1", n)
				}
			})
		})
	}
}

// Release gives up on a renewal that does not respond and ignores its context. The
// renewal reaches the store after the release: it must not bring the lease back.
func TestDistributedLocker_LateRenewalDoesNotRestoreLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := optimistic_locking_store.NewInMemoryStore()
		backend := NewOptimisticLockingStorageBasedBackend(store)
		holder := mustAcquire(t, backend, AcquireOptions{})

		// The renewal has read the lease and hangs while writing it.
		unblock, renewed := make(chan struct{}), make(chan error, 1)
		renewer := NewOptimisticLockingStorageBasedBackend(&hookStore{inner: store, beforeFirstPut: func() { <-unblock }})
		locker := NewDistributedLocker(&stubBackend{
			renew: func(ctx context.Context, _ int32) error {
				err := renewer.RenewLease(context.WithoutCancel(ctx), holder)
				renewed <- err
				return err
			},
			release: func(ctx context.Context) error { return backend.Release(ctx, holder) },
		})
		acquiredAt := time.Now()
		_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		// An acquirer queued before the renewal keeps the released lease in the store.
		time.Sleep((DistributedLockLeaseRenewPeriodSeconds - 1) * time.Second)
		mustWait(t, backend, AcquireOptions{AcquirerId: "waiter"})
		time.Sleep(2 * time.Second)

		if err := locker.Release(t.Context(), handle); err != nil {
			t.Fatalf("release: %v", err)
		}
		if after, want := time.Since(acquiredAt), DistributedLockLeaseTTLSeconds*time.Second; after != want {
			t.Errorf("Release returned %s after the acquire, want %s", after, want)
		}
		if lease := storedLease(t, store); lease.SharedHoldersCount != 0 {
			t.Errorf("the released lease has a holder in the store: %+v", lease)
		}

		close(unblock)
		if err := <-renewed; !IsErrNoExistingLockLeaseFound(err) {
			t.Errorf("late renewal: %v; want %v", err, ErrNoExistingLockLeaseFound)
		}
		mustAcquire(t, backend, AcquireOptions{AcquirerId: "waiter"})
	})
}

// Renewals start once in a period although each of them takes some time. The one
// after a slow renewal, which has missed its tick, is not followed by another at once.
func TestDistributedLocker_RenewalPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts []time.Duration
		acquiredAt := time.Now()
		backend := &stubBackend{renew: func(_ context.Context, n int32) error {
			starts = append(starts, time.Since(acquiredAt))
			if n == 1 {
				// Ends right before a tick.
				time.Sleep(5900 * time.Millisecond)
			} else {
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		}}
		locker := NewDistributedLocker(backend)
		_, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		time.Sleep(20 * time.Second)
		if err := locker.Release(t.Context(), handle); err != nil {
			t.Fatalf("release: %v", err)
		}
		want := []time.Duration{3000 * time.Millisecond, 8900 * time.Millisecond, 11900 * time.Millisecond, 14900 * time.Millisecond, 17900 * time.Millisecond}
		if !slices.Equal(starts, want) {
			t.Fatalf("renewals started after %s, want %s", starts, want)
		}
	})
}

// A client that gives up on a request gets the error of its context, and the
// backend of the lock server sees the request cancelled.
func TestHttpBackend_ContextReachesServerBackend(t *testing.T) {
	for name, call := range map[string]func(ctx context.Context, backend *HttpBackend) error{
		"renew": func(ctx context.Context, backend *HttpBackend) error {
			return backend.RenewLease(ctx, lockgate.LockHandle{})
		},
		"release": func(ctx context.Context, backend *HttpBackend) error {
			return backend.Release(ctx, lockgate.LockHandle{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancelled := make(chan struct{})
			giveUp := func(requestCtx context.Context) error {
				cancel()
				select {
				case <-requestCtx.Done():
					close(cancelled)
				case <-t.Context().Done():
				}
				return requestCtx.Err()
			}
			server := httptest.NewServer(NewHttpBackendHandler(&stubBackend{
				renew:   func(requestCtx context.Context, _ int32) error { return giveUp(requestCtx) },
				release: giveUp,
			}))
			t.Cleanup(server.Close)

			if err := call(ctx, NewHttpBackend(server.URL)); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: %v; want %v", name, err, context.Canceled)
			}
			select {
			case <-cancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("the server backend did not see the request cancelled")
			}
		})
	}
}
