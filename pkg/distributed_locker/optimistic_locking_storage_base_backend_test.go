package distributed_locker

import (
	"errors"
	"testing"
	"time"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
)

const testLockName = "test-lock"

// hookStore runs afterFirstGet once, right after the first GetValue (between the read an
// acquirer judges the lease on and its takeover attempt), and beforeFirstPut
// once, right before the first PutValue (a competing write that makes it fail).
type hookStore struct {
	inner          *optimistic_locking_store.InMemoryStore
	afterFirstGet  func()
	beforeFirstPut func()
	putErr         error
}

func (s *hookStore) GetValue(key string) (*optimistic_locking_store.Value, error) {
	v, err := s.inner.GetValue(key)
	if err != nil {
		return nil, err
	}
	if hook := s.afterFirstGet; hook != nil {
		s.afterFirstGet = nil
		hook()
	}
	return v, nil
}

func (s *hookStore) PutValue(key string, value *optimistic_locking_store.Value) error {
	if hook := s.beforeFirstPut; hook != nil {
		s.beforeFirstPut = nil
		hook()
	}
	if s.putErr != nil {
		return s.putErr
	}
	return s.inner.PutValue(key, value)
}

// expireLease moves the stored lease expiry into the past, as if its holder
// had missed renewals.
func expireLease(t *testing.T, backend *OptimisticLockingStorageBasedBackend, handle lockgate.LockHandle) {
	t.Helper()
	if err := backend.changeLease(handle, func(value *optimistic_locking_store.Value, lease *LockLeaseRecord) error {
		lease.ExpireAtTimestamp = time.Now().Unix() - 5
		setLockLeaseIntoStoreValue(lease, value)
		return nil
	}); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func mustAcquire(t *testing.T, backend *OptimisticLockingStorageBasedBackend, opts AcquireOptions) lockgate.LockHandle {
	t.Helper()
	handle, err := backend.Acquire(testLockName, opts)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	return handle
}

// The holder renews its lease after a waiter has read it as expired but before
// the waiter takes it over. The waiter must not take the live lease.
func TestAcquire_DoesNotTakeOverLeaseRenewedAfterRead(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})
	expireLease(t, holder, holderHandle)

	store := &hookStore{inner: inner, afterFirstGet: func() {
		if err := holder.RenewLease(holderHandle); err != nil {
			t.Errorf("holder renew: %v", err)
		}
	}}
	waiter := NewOptimisticLockingStorageBasedBackend(store)

	handle, err := waiter.Acquire(testLockName, AcquireOptions{})
	if !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
	if err := holder.RenewLease(holderHandle); err != nil {
		t.Fatalf("holder lost its lease: %v", err)
	}
}

// Two waiters see the same expired lease; one takes it over first. The other
// must wait for the new holder instead of failing.
func TestAcquire_LoserOfTakeoverRaceWaits(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	first := NewOptimisticLockingStorageBasedBackend(inner)
	expireLease(t, first, mustAcquire(t, first, AcquireOptions{}))

	var winnerHandle lockgate.LockHandle
	store := &hookStore{inner: inner, afterFirstGet: func() {
		winnerHandle = mustAcquire(t, first, AcquireOptions{})
	}}
	loser := NewOptimisticLockingStorageBasedBackend(store)

	handle, err := loser.Acquire(testLockName, AcquireOptions{})
	if !IsErrShouldWait(err) {
		t.Fatalf("loser got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
	if err := first.RenewLease(winnerHandle); err != nil {
		t.Fatalf("winner lost its lease: %v", err)
	}
}

// An exclusive acquirer takes over an expired shared lease. A shared acquirer
// must not join the new exclusive lease.
func TestAcquire_TakeoverUsesRequestedSharedMode(t *testing.T) {
	backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	expireLease(t, backend, mustAcquire(t, backend, AcquireOptions{Shared: true}))

	mustAcquire(t, backend, AcquireOptions{})

	handle, err := backend.Acquire(testLockName, AcquireOptions{Shared: true})
	if !IsErrShouldWait(err) {
		t.Fatalf("shared acquirer got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
}

// The waiter's takeover write conflicts with another acquirer joining the
// queue; on retry that acquirer is first in line. The waiter must not report
// the lease of its failed write as acquired.
func TestAcquire_FailedTakeoverWriteIsNotReported(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})
	expireLease(t, holder, holderHandle)

	store := &hookStore{inner: inner, beforeFirstPut: func() {
		if err := holder.UpdateQueue(holderHandle, "queued"); err != nil {
			t.Errorf("queue another acquirer: %v", err)
		}
	}}
	waiter := NewOptimisticLockingStorageBasedBackend(store)

	handle, err := waiter.Acquire(testLockName, AcquireOptions{})
	if !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
}

// The lease a waiter read as expired is released before the takeover. The
// waiter must take the free lock instead of failing.
func TestAcquire_TakesLockReleasedBeforeTakeover(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})
	expireLease(t, holder, holderHandle)

	store := &hookStore{inner: inner, afterFirstGet: func() {
		if err := holder.Release(holderHandle); err != nil {
			t.Errorf("holder release: %v", err)
		}
	}}
	waiter := NewOptimisticLockingStorageBasedBackend(store)

	mustAcquire(t, waiter, AcquireOptions{})
}

// A waiter in the acquirer queue reads a live lease that is released before
// it joins the queue. The waiter must take the free lock instead of failing.
func TestAcquire_QueuedWaiterTakesLockReleasedAfterRead(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})

	store := &hookStore{inner: inner, afterFirstGet: func() {
		if err := holder.Release(holderHandle); err != nil {
			t.Errorf("holder release: %v", err)
		}
	}}
	waiter := NewOptimisticLockingStorageBasedBackend(store)

	mustAcquire(t, waiter, AcquireOptions{AcquirerId: "waiter"})
}

// A shared acquirer takes over an expired exclusive lease. Another shared
// acquirer must join it.
func TestAcquire_SharedTakeoverCanBeJoined(t *testing.T) {
	backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	expireLease(t, backend, mustAcquire(t, backend, AcquireOptions{}))

	first := mustAcquire(t, backend, AcquireOptions{Shared: true})
	second := mustAcquire(t, backend, AcquireOptions{Shared: true})
	if second.UUID != first.UUID {
		t.Fatalf("second shared acquirer got lease %s, want %s", second.UUID, first.UUID)
	}
}

// A queued waiter reads a live lease that expires and is taken over before
// it joins the queue. The waiter must wait instead of failing.
func TestAcquire_QueuedWaiterWaitsAfterLeaseTakenOver(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})

	store := &hookStore{inner: inner, afterFirstGet: func() {
		expireLease(t, holder, holderHandle)
		mustAcquire(t, holder, AcquireOptions{})
	}}
	waiter := NewOptimisticLockingStorageBasedBackend(store)

	if handle, err := waiter.Acquire(testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
}

// A takeover whose write fails with an error other than a version conflict
// reports the error and no lease.
func TestTakeIfOldest_FailedWriteReportsNoLease(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	handle := mustAcquire(t, holder, AcquireOptions{})
	expireLease(t, holder, handle)

	putErr := errors.New("store unavailable")
	taker := NewOptimisticLockingStorageBasedBackend(&hookStore{inner: inner, putErr: putErr})
	if lease, err := taker.TakeIfOldest(handle, "", false); !errors.Is(err, putErr) || lease != nil {
		t.Fatalf("got lease %+v, err %v; want no lease and %q", lease, err, putErr)
	}
}
