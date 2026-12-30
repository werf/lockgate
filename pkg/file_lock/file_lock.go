package file_lock

import (
	"context"
	"path/filepath"
	"time"

	"github.com/werf/lockgate/pkg/util"
)

var LegacyHashFunction = false

func NewFileLock(name, locksDir string) LockObject {
	return &FileLock{BaseLock: BaseLock{Name: name}, LocksDir: locksDir}
}

type FileLock struct {
	BaseLock
	LocksDir string
	locker   *fileLocker
}

func (lock *FileLock) newLocker(ctx context.Context, timeout time.Duration, readOnly bool, onWaitFunc func(doWait func() error) error) *fileLocker {
	return &fileLocker{
		baseLocker: baseLocker{
			Ctx:        ctx,
			Timeout:    timeout,
			ReadOnly:   readOnly,
			OnWaitFunc: onWaitFunc,
		},
		FileLock: lock,
	}
}

func (lock *FileLock) TryLock(readOnly bool) (bool, error) {
	lock.locker = lock.newLocker(context.Background(), 0, readOnly, nil)
	return lock.BaseLock.TryLock(lock.locker)
}

func (lock *FileLock) Lock(ctx context.Context, timeout time.Duration, readOnly bool, onWait func(doWait func() error) error) error {
	lock.locker = lock.newLocker(ctx, timeout, readOnly, onWait)
	return lock.BaseLock.Lock(lock.locker)
}

func (lock *FileLock) Unlock() error {
	if lock.locker == nil {
		return nil
	}

	err := lock.BaseLock.Unlock(lock.locker)
	if err != nil {
		return err
	}

	lock.locker = nil

	return nil
}

func (lock *FileLock) LockFilePath() string {
	// TODO: change to sha256 in the next major version
	// TODO: cannot change for now without breaking backward compatibility
	var fileName string
	if LegacyHashFunction {
		fileName = util.MurmurHash(lock.GetName())
	} else {
		fileName = util.Sha256Hash(lock.GetName())
	}

	return filepath.Join(lock.LocksDir, fileName)
}
