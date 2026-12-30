package file_locker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/werf/lockgate"
)

const testLockName = "test-lock"

func newLocker(t *testing.T, dir string) *FileLocker {
	t.Helper()
	locker, err := NewFileLocker(dir)
	if err != nil {
		t.Fatalf("create locker: %v", err)
	}
	return locker
}

func mustAcquire(t *testing.T, locker *FileLocker) lockgate.LockHandle {
	t.Helper()
	acquired, handle, err := locker.Acquire(t.Context(), testLockName, lockgate.AcquireOptions{NonBlocking: true})
	if !acquired || err != nil {
		t.Fatalf("got acquired %t, err %v; want the lock taken", acquired, err)
	}
	return handle
}

func mustNotHold(t *testing.T, locker *FileLocker, acquired bool, handle lockgate.LockHandle) {
	t.Helper()
	if acquired {
		t.Error("the lock is reported as acquired")
	}
	if err := locker.Release(t.Context(), handle); err == nil {
		t.Error("released a lock that was not acquired")
	}
}

func TestFileLocker_NotAcquiredLockIsForgotten(t *testing.T) {
	dir := t.TempDir()
	holder := newLocker(t, dir)
	defer holder.Release(t.Context(), mustAcquire(t, holder))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		opts    lockgate.AcquireOptions
		wantErr error
	}{
		{name: "context done", ctx: ctx, wantErr: context.DeadlineExceeded},
		{name: "non-blocking", ctx: t.Context(), opts: lockgate.AcquireOptions{NonBlocking: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waiter := newLocker(t, dir)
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
	dir := t.TempDir()
	holder, waiter := newLocker(t, dir), newLocker(t, dir)
	held := mustAcquire(t, holder)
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
