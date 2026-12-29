package file_locker

import (
	"context"
	"errors"
	"testing"

	"github.com/werf/lockgate"
)

const testLockName = "test-lock"

// newHeldLock returns a locker that holds testLockName, the handle of that lock and
// another locker over the same files.
func newHeldLock(t *testing.T) (holder *FileLocker, held lockgate.LockHandle, waiter *FileLocker) {
	t.Helper()
	dir := t.TempDir()
	lockers := make([]*FileLocker, 2)
	for i := range lockers {
		var err error
		if lockers[i], err = NewFileLocker(dir); err != nil {
			t.Fatalf("create locker: %v", err)
		}
	}
	return lockers[0], mustAcquire(t, lockers[0]), lockers[1]
}

func mustAcquire(t *testing.T, locker *FileLocker) lockgate.LockHandle {
	t.Helper()
	acquired, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{NonBlocking: true})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the lock taken", acquired, err)
	}
	return handle
}

// mustNotHold checks the result of an acquire that has not taken the lock.
func mustNotHold(t *testing.T, locker *FileLocker, acquired bool, handle lockgate.LockHandle) {
	t.Helper()
	if acquired {
		t.Error("the lock is reported as acquired")
	}
	if n := len(locker.locks); n != 0 {
		t.Errorf("the locker keeps %d locks, want 0", n)
	}
	if err := locker.Release(t.Context(), handle); err == nil {
		t.Error("released a lock that was not acquired")
	}
}

func TestFileLocker_NotAcquiredLockIsForgotten(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		opts    lockgate.AcquireOptions
		wantErr error
	}{
		{name: "cancelled", ctx: cancelled, wantErr: context.Canceled},
		{name: "non-blocking", ctx: t.Context(), opts: lockgate.AcquireOptions{NonBlocking: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, waiter := newHeldLock(t)
			acquired, handle, err := waiter.Acquire(tc.ctx, testLockName, tc.opts)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("acquire: %v; want %v", err, tc.wantErr)
			}
			mustNotHold(t, waiter, acquired, handle)
		})
	}
}

// The wait callback fails after its doWait has taken the lock.
func TestFileLocker_FailedWaitCallbackReleasesLock(t *testing.T) {
	holder, held, waiter := newHeldLock(t)
	errCallback := errors.New("callback failed")
	acquired, handle, err := waiter.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{
		OnWaitFunc: func(_ string, doWait func() error) error {
			if err := holder.Release(t.Context(), held); err != nil {
				t.Errorf("release: %v", err)
			}
			if err := doWait(); err != nil {
				t.Errorf("wait: %v", err)
			}
			return errCallback
		},
	})
	if !errors.Is(err, errCallback) {
		t.Errorf("acquire: %v; want %v", err, errCallback)
	}
	mustNotHold(t, waiter, acquired, handle)
	mustAcquire(t, holder)
}
