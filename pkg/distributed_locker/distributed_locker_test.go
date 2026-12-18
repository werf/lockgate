package distributed_locker

import (
	"sync/atomic"
	"testing"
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
	_, handle, err := locker.Acquire(testLockName, lockgate.AcquireOptions{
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
	go func() { released <- locker.Release(handle) }()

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

func (b *blockingRenewBackend) Acquire(lockName string, _ AcquireOptions) (lockgate.LockHandle, error) {
	return lockgate.LockHandle{UUID: "uuid", LockName: lockName}, nil
}

func (b *blockingRenewBackend) RenewLease(lockgate.LockHandle) error {
	close(b.renewing)
	<-b.unblock
	b.renewed.Store(true)
	return nil
}

func (b *blockingRenewBackend) Release(lockgate.LockHandle) error {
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

	_, handle, err := locker.Acquire(testLockName, lockgate.AcquireOptions{})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	select {
	case <-backend.renewing:
	case <-time.After(3 * DistributedLockLeaseRenewPeriodSeconds * time.Second):
		t.Fatal("renew worker did not renew the lease")
	}

	released := make(chan error, 1)
	go func() { released <- locker.Release(handle) }()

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

	_, handle, err := holder.Acquire(testLockName, lockgate.AcquireOptions{})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	type result struct {
		acquired bool
		err      error
	}
	results := make(chan result, 1)
	go func() {
		acquired, _, err := other.Acquire(testLockName, lockgate.AcquireOptions{NonBlocking: true})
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

	if err := holder.Release(handle); err != nil {
		t.Fatalf("release: %v", err)
	}
	acquired, handle, err := other.Acquire(testLockName, lockgate.AcquireOptions{NonBlocking: true})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the released lock taken", acquired, err)
	}
	if err := other.Release(handle); err != nil {
		t.Fatalf("release: %v", err)
	}
}

// HoldLease renews a lease acquired by another process until that process
// releases it. With an acquirer queued, the released lease stays in the store;
// HoldLease must then return and stop renewing it, so the queued acquirer gets
// the lock.
func TestDistributedLocker_HoldLeaseRenewsUntilRelease(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	backend := NewOptimisticLockingStorageBasedBackend(inner)
	holder := mustAcquire(t, backend, AcquireOptions{})
	if handle, err := backend.Acquire(testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
	expireLease(t, backend, holder)

	held := make(chan struct{})
	go func() {
		defer close(held)
		NewDistributedLocker(backend).HoldLease(testLockName, holder.UUID)
	}()

	renewDeadline := time.Now().Add(3 * DistributedLockLeaseRenewPeriodSeconds * time.Second)
	for storedLease(t, inner).ExpireAtTimestamp < time.Now().Unix() {
		select {
		case <-held:
			t.Fatal("HoldLease returned before the lease was released")
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(renewDeadline) {
			t.Fatal("HoldLease did not renew the lease")
		}
	}

	if err := backend.Release(holder); err != nil {
		t.Fatalf("release: %v", err)
	}
	select {
	case <-held:
	case <-time.After(3 * DistributedLockLeaseRenewPeriodSeconds * time.Second):
		t.Fatal("HoldLease kept renewing the released lease")
	}
	mustAcquire(t, backend, AcquireOptions{AcquirerId: "waiter"})
}
