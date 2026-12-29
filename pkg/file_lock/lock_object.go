package file_lock

import (
	"context"
	"time"
)

type LockObject interface {
	GetName() string
	TryLock(readOnly bool) (bool, error)
	Lock(ctx context.Context, timeout time.Duration, readOnly bool, onWait func(doWait func() error) error) error
	Unlock() error
}
