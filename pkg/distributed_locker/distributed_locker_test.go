package distributed_locker

import (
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
}

func (b *blockingRenewBackend) Acquire(lockName string, _ AcquireOptions) (lockgate.LockHandle, error) {
	return lockgate.LockHandle{UUID: "uuid", LockName: lockName}, nil
}

func (b *blockingRenewBackend) RenewLease(lockgate.LockHandle) error {
	close(b.renewing)
	<-b.unblock
	return nil
}

func (b *blockingRenewBackend) Release(lockgate.LockHandle) error {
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
}
