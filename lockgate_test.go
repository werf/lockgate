package lockgate_test

import (
	"context"
	"testing"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
)

// WithAcquire releases the lock although its context is cancelled while the lock is held.
func TestWithAcquire_ReleasesLockAfterCancel(t *testing.T) {
	const lockName = "test-lock"
	backend := distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	locker := distributed_locker.NewDistributedLocker(backend)

	ctx, cancel := context.WithCancel(t.Context())
	if err := lockgate.WithAcquire(ctx, locker, lockName, lockgate.AcquireOptions{}, func(bool) error {
		cancel()
		return nil
	}); err != nil {
		t.Errorf("WithAcquire: %v", err)
	}

	acquired, lock, err := locker.Acquire(t.Context(), lockName, lockgate.AcquireOptions{NonBlocking: true})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the released lock taken", acquired, err)
	}
	if err := locker.Release(t.Context(), lock); err != nil {
		t.Fatalf("release: %v", err)
	}
}
