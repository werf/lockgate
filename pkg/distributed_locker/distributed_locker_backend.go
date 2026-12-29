package distributed_locker

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/werf/lockgate"
)

const (
	DistributedLockLeaseTTLSeconds                 = 10
	DistributedLockPollRetryPeriodSeconds          = 2
	DistributedOptimisticLockingRetryPeriodSeconds = 1
	DistributedLockLeaseRenewPeriodSeconds         = 3
)

var (
	ErrShouldWait               = errors.New("should wait")
	ErrLockAlreadyLeased        = errors.New("lock already leased")
	ErrNoExistingLockLeaseFound = errors.New("no existing lock lease found")
)

func IsErrShouldWait(err error) bool {
	if err == nil {
		return false
	}
	return err.Error() == ErrShouldWait.Error()
}

func IsErrLockAlreadyLeased(err error) bool {
	if err == nil {
		return false
	}
	return err.Error() == ErrLockAlreadyLeased.Error()
}

func IsErrNoExistingLockLeaseFound(err error) bool {
	if err == nil {
		return false
	}
	return err.Error() == ErrNoExistingLockLeaseFound.Error()
}

// DistributedLockerBackend keeps the leases of locks.
//
// DistributedLocker bounds every RenewLease by a deadline in its ctx. If the backend
// ignores ctx, every call that hangs keeps one goroutine until it returns. After the
// deadline, Release with a live context may release the lease while such a call is still
// in progress. So RenewLease must reject a late renewal of a released lease: the
// backends of this package check the UUID and the number of holders for that.
type DistributedLockerBackend interface {
	Acquire(ctx context.Context, lockName string, opts AcquireOptions) (lockgate.LockHandle, error)
	RenewLease(ctx context.Context, handle lockgate.LockHandle) error
	Release(ctx context.Context, handle lockgate.LockHandle) error
}

type AcquireOptions struct {
	Shared     bool   `json:"shared"`
	AcquirerId string `json:"acquirerId"`
}

type LockLeaseRecord struct {
	lockgate.LockHandle
	ExpireAtTimestamp  int64
	SharedHoldersCount int64
	IsShared           bool
	QueueMembers       map[string]*QueueMember
}

type QueueMember struct {
	AcquirerId          string
	AcquiredAtTimestamp int64
	ExpireAtTimestamp   int64
}

func NewLockLeaseRecord(lockName string, isShared bool) *LockLeaseRecord {
	return &LockLeaseRecord{
		LockHandle:         lockgate.LockHandle{UUID: uuid.New().String(), LockName: lockName},
		ExpireAtTimestamp:  time.Now().Unix() + DistributedLockLeaseTTLSeconds,
		SharedHoldersCount: 1,
		IsShared:           isShared,
		QueueMembers:       make(map[string]*QueueMember),
	}
}
