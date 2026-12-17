package distributed_locker

import (
	"errors"
	"fmt"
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
	afterEachGet   func()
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
	if s.afterEachGet != nil {
		s.afterEachGet()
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

// storedLease returns the lease of testLockName as stored.
func storedLease(t *testing.T, store *optimistic_locking_store.InMemoryStore) *LockLeaseRecord {
	t.Helper()
	value, err := store.GetValue((&OptimisticLockingStorageBasedBackend{}).keyName(testLockName))
	if err != nil {
		t.Fatalf("get stored lease: %v", err)
	}
	lease, err := extractLockLeaseFromStoreValue(value)
	if err != nil || lease == nil {
		t.Fatalf("stored lease %+v, err %v", lease, err)
	}
	return lease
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
// the waiter takes it over. The waiter must not take the live lease, nor write
// it (a failing or conflicting write would fail or delay the waiter).
func TestAcquire_DoesNotTakeOverLeaseRenewedAfterRead(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	holder := NewOptimisticLockingStorageBasedBackend(inner)
	holderHandle := mustAcquire(t, holder, AcquireOptions{})
	expireLease(t, holder, holderHandle)

	store := &hookStore{inner: inner, putErr: errors.New("unexpected write"), afterFirstGet: func() {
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

	handle := mustAcquire(t, waiter, AcquireOptions{})
	if stored := storedLease(t, inner); stored.UUID != handle.UUID {
		t.Fatalf("waiter got lease %s, stored %s", handle.UUID, stored.UUID)
	}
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

	handle := mustAcquire(t, waiter, AcquireOptions{AcquirerId: "waiter"})
	if stored := storedLease(t, inner); stored.UUID != handle.UUID {
		t.Fatalf("waiter got lease %s, stored %s", handle.UUID, stored.UUID)
	}
}

// A shared acquirer takes over an expired exclusive lease. Another shared
// acquirer must join it.
func TestAcquire_SharedTakeoverCanBeJoined(t *testing.T) {
	backend := NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	expired := mustAcquire(t, backend, AcquireOptions{})
	expireLease(t, backend, expired)

	first := mustAcquire(t, backend, AcquireOptions{Shared: true})
	if first.UUID == expired.UUID {
		t.Fatalf("shared takeover kept the expired lease %s", expired.UUID)
	}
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
	if _, ok := storedLease(t, inner).QueueMembers["waiter"]; !ok {
		t.Fatal("waiter is not in the queue of the new lease")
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

// The lease changes between every two reads of a waiter. The waiter must read
// it once more and then wait, not retry for as long as the lease keeps changing.
func TestAcquire_WaitsWhenLeaseKeepsChanging(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired bool
		opts    AcquireOptions
	}{
		{name: "takeover of an expired lease", expired: true},
		{name: "queue behind a live lease", opts: AcquireOptions{AcquirerId: "waiter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := optimistic_locking_store.NewInMemoryStore()
			holder := NewOptimisticLockingStorageBasedBackend(inner)
			// Another acquirer takes the lease over (missing its renewals if the waiter is to see it expired).
			takeOver := func() {
				expireLease(t, holder, storedLease(t, inner).LockHandle)
				if handle := mustAcquire(t, holder, AcquireOptions{}); tc.expired {
					expireLease(t, holder, handle)
				}
			}
			mustAcquire(t, holder, AcquireOptions{})
			if tc.expired {
				takeOver()
			}

			reads := 0
			store := &hookStore{inner: inner, afterEachGet: func() {
				if reads++; reads > 10 {
					t.Fatalf("waiter read the lease %d times", reads)
				}
				takeOver()
			}}
			waiter := NewOptimisticLockingStorageBasedBackend(store)

			if handle, err := waiter.Acquire(testLockName, tc.opts); !IsErrShouldWait(err) {
				t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
			}
			// Two rounds of a read and a re-read in TakeIfOldest or UpdateQueue.
			if reads != 4 {
				t.Fatalf("waiter read the lease %d times, want 4", reads)
			}
		})
	}
}

// A waiter with an AcquirerId reads an expired lease that its holder renews
// before the takeover. The waiter must wait and join the queue, or keep its
// place there if it queued earlier.
func TestAcquire_QueuedWaiterKeepsPlaceWhenLeaseRenewed(t *testing.T) {
	for _, queuedEarlier := range []bool{false, true} {
		t.Run(fmt.Sprintf("queued earlier %t", queuedEarlier), func(t *testing.T) {
			inner := optimistic_locking_store.NewInMemoryStore()
			holder := NewOptimisticLockingStorageBasedBackend(inner)
			holderHandle := mustAcquire(t, holder, AcquireOptions{})
			// An earlier entry is half-way to expiry.
			queuedAt := time.Now().Unix() - 100
			if queuedEarlier {
				if err := holder.changeLease(holderHandle, func(value *optimistic_locking_store.Value, l *LockLeaseRecord) error {
					l.QueueMembers["waiter"] = &QueueMember{AcquirerId: "waiter", AcquiredAtTimestamp: queuedAt, ExpireAtTimestamp: time.Now().Unix() + DistributedLockLeaseTTLSeconds/2}
					setLockLeaseIntoStoreValue(l, value)
					return nil
				}); err != nil {
					t.Fatalf("queue waiter: %v", err)
				}
			}
			expireLease(t, holder, holderHandle)

			store := &hookStore{inner: inner, afterFirstGet: func() {
				if err := holder.RenewLease(holderHandle); err != nil {
					t.Errorf("holder renew: %v", err)
				}
			}}
			waiter := NewOptimisticLockingStorageBasedBackend(store)

			if handle, err := waiter.Acquire(testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
				t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
			}
			stored := storedLease(t, inner)
			if stored.UUID != holderHandle.UUID {
				t.Fatalf("lease %s taken over, want %s", stored.UUID, holderHandle.UUID)
			}
			entry, ok := stored.QueueMembers["waiter"]
			if !ok {
				t.Fatal("waiter is not in the queue")
			}
			if entry.ExpireAtTimestamp < time.Now().Unix()+DistributedLockLeaseTTLSeconds-1 {
				t.Fatalf("waiter entry %+v has no refreshed expiry", entry)
			}
			if queuedEarlier && entry.AcquiredAtTimestamp != queuedAt {
				t.Fatalf("waiter entry %+v lost its place queued at %d", entry, queuedAt)
			}
		})
	}
}

// A queued waiter takes over an expired lease with two holders. The new lease
// must have a new UUID and one holder, and the waiter must leave the queue.
func TestAcquire_TakeoverStartsNewLease(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	backend := NewOptimisticLockingStorageBasedBackend(inner)
	old := mustAcquire(t, backend, AcquireOptions{Shared: true})
	mustAcquire(t, backend, AcquireOptions{Shared: true})
	if handle, err := backend.Acquire(testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
	expireLease(t, backend, old)

	handle := mustAcquire(t, backend, AcquireOptions{AcquirerId: "waiter"})
	stored := storedLease(t, inner)
	if handle.UUID == old.UUID || stored.UUID != handle.UUID || stored.SharedHoldersCount != 1 || stored.IsShared {
		t.Fatalf("waiter got lease %s, stored %+v; want a new exclusive lease with one holder", handle.UUID, stored)
	}
	if _, ok := stored.QueueMembers["waiter"]; ok {
		t.Fatal("waiter stayed in the queue after taking the lock")
	}
}

// A queued shared acquirer joins a shared lease. It must leave the queue, or
// after the lease is released its entry would block the next waiter.
func TestAcquire_SharedJoinLeavesQueue(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	backend := NewOptimisticLockingStorageBasedBackend(inner)
	lease := mustAcquire(t, backend, AcquireOptions{Shared: true})
	// The reader and a writer queued earlier, while the lock was exclusive.
	if err := backend.changeLease(lease, func(value *optimistic_locking_store.Value, l *LockLeaseRecord) error {
		now := time.Now().Unix()
		for _, id := range []string{"reader", "writer"} {
			l.QueueMembers[id] = &QueueMember{AcquirerId: id, AcquiredAtTimestamp: now, ExpireAtTimestamp: now + DistributedLockLeaseTTLSeconds}
		}
		setLockLeaseIntoStoreValue(l, value)
		return nil
	}); err != nil {
		t.Fatalf("queue reader and writer: %v", err)
	}

	mustAcquire(t, backend, AcquireOptions{Shared: true, AcquirerId: "reader"})
	queue := storedLease(t, inner).QueueMembers
	if _, ok := queue["reader"]; ok {
		t.Fatal("reader joined the lease but stayed in the queue")
	}
	if _, ok := queue["writer"]; !ok {
		t.Fatal("writer left the queue when the reader joined")
	}
}

// A lease written before the acquirer queue (lockgate v0.1.1) has no queue.
// A queued acquirer must wait behind it, not panic.
func TestAcquire_QueuesBehindLeaseWithoutQueue(t *testing.T) {
	inner := optimistic_locking_store.NewInMemoryStore()
	backend := NewOptimisticLockingStorageBasedBackend(inner)
	handle := mustAcquire(t, backend, AcquireOptions{})
	if err := backend.changeLease(handle, func(value *optimistic_locking_store.Value, l *LockLeaseRecord) error {
		l.QueueMembers = nil
		setLockLeaseIntoStoreValue(l, value)
		return nil
	}); err != nil {
		t.Fatalf("drop queue: %v", err)
	}

	if handle, err := backend.Acquire(testLockName, AcquireOptions{AcquirerId: "waiter"}); !IsErrShouldWait(err) {
		t.Fatalf("waiter got handle %+v, err %v; want %q", handle, err, ErrShouldWait)
	}
	expireLease(t, backend, handle)
	mustAcquire(t, backend, AcquireOptions{AcquirerId: "waiter"})
}
