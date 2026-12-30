package file_locker

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/google/uuid"

	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/file_lock"
)

type FileLocker struct {
	LocksDir string

	mux   sync.Mutex
	locks map[string]file_lock.LockObject
}

func NewFileLocker(locksDir string) (*FileLocker, error) {
	if err := os.MkdirAll(locksDir, 0o755); err != nil {
		return nil, fmt.Errorf("cannot create dir %s: %s", locksDir, err)
	}

	return &FileLocker{
		LocksDir: locksDir,
		locks:    make(map[string]file_lock.LockObject),
	}, nil
}

func (l *FileLocker) getAndRemoveLock(lockHandle lockgate.LockHandle) file_lock.LockObject {
	l.mux.Lock()
	defer l.mux.Unlock()

	if lock, hasKey := l.locks[lockHandle.UUID]; hasKey {
		delete(l.locks, lockHandle.UUID)
		return lock
	}

	return nil
}

func (l *FileLocker) Acquire(ctx context.Context, lockName string, opts lockgate.AcquireOptions) (bool, lockgate.LockHandle, error) {
	lockHandle := lockgate.LockHandle{
		UUID:     uuid.New().String(),
		LockName: lockName,
	}

	lock := file_lock.NewFileLock(lockName, l.LocksDir)

	var wrappedOnWaitFunc func(doWait func() error) error
	if opts.OnWaitFunc != nil {
		wrappedOnWaitFunc = func(doWait func() error) error {
			return opts.OnWaitFunc(lockName, doWait)
		}
	}

	if opts.NonBlocking {
		if acquired, err := lock.TryLock(opts.Shared); !acquired {
			return false, lockHandle, err
		}
	} else if err := lock.Lock(ctx, opts.Timeout, opts.Shared, wrappedOnWaitFunc); err != nil {
		return false, lockHandle, err
	}

	l.mux.Lock()
	defer l.mux.Unlock()
	l.locks[lockHandle.UUID] = lock
	return true, lockHandle, nil
}

func (l *FileLocker) Release(_ context.Context, lockHandle lockgate.LockHandle) error {
	if lock := l.getAndRemoveLock(lockHandle); lock == nil {
		return fmt.Errorf("unknown id %q for lock %q", lockHandle.UUID, lockHandle.LockName)
	} else {
		return lock.Unlock()
	}
}
