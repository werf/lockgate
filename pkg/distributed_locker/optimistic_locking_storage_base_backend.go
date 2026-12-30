package distributed_locker

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/werf/lockgate"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
	"github.com/werf/lockgate/pkg/util"
)

type OptimisticLockingStorageBasedBackend struct {
	Store optimistic_locking_store.OptimisticLockingStore
}

func NewOptimisticLockingStorageBasedBackend(store optimistic_locking_store.OptimisticLockingStore) *OptimisticLockingStorageBasedBackend {
	return &OptimisticLockingStorageBasedBackend{
		Store: store,
	}
}

func (handler *OptimisticLockingStorageBasedBackend) keyName(lockName string) string {
	return fmt.Sprintf("lockgate.io/%s", util.Sha3_224Hash(lockName))
}

// getValue and putValue check ctx before the store is accessed: a store may ignore it.
func (backend *OptimisticLockingStorageBasedBackend) getValue(ctx context.Context, key string) (*optimistic_locking_store.Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return backend.Store.GetValue(ctx, key)
}

func (backend *OptimisticLockingStorageBasedBackend) putValue(ctx context.Context, key string, value *optimistic_locking_store.Value) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return backend.Store.PutValue(ctx, key, value)
}

func (backend *OptimisticLockingStorageBasedBackend) Acquire(ctx context.Context, lockName string, opts AcquireOptions) (lockgate.LockHandle, error) {
	storeKeyName := backend.keyName(lockName)
	// A lease that changed between two reads is read once more; if it changes again, wait.
	reread := false

RETRY_ACQUIRE:
	if value, err := backend.getValue(ctx, storeKeyName); err != nil {
		return lockgate.LockHandle{}, fmt.Errorf("unable to get store value by name %s: %w", storeKeyName, err)
	} else {
		debug("(acquire lock %q) got record by key %s: %#v", lockName, storeKeyName, value)

		if oldLease, err := extractLockLeaseFromStoreValue(value); err != nil {
			return lockgate.LockHandle{}, fmt.Errorf("unable to extract lock lease record from data record by key %s: %s", storeKeyName, err)
		} else if oldLease != nil {
			debug("(acquire lock %q) oldLease -> %#v", lockName, oldLease)

			// If the lease is expired, create a new lease for the caller if
			// nobody else is waiting for they're first in line
			if time.Now().After(time.Unix(oldLease.ExpireAtTimestamp, 0)) {
				debug("(acquire lock %q) old lease expired, try to take over!", lockName)

				if newLease, err := backend.TakeIfOldest(ctx, oldLease.LockHandle, opts.AcquirerId, opts.Shared); IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err) {
					if reread {
						return lockgate.LockHandle{}, ErrShouldWait
					}
					reread = true
					debug("(acquire lock %q) lease changed since read, retry acquire ...", lockName)
					goto RETRY_ACQUIRE
				} else if err != nil {
					debug("(acquire lock %q) failed %s", lockName, err.Error())
					return lockgate.LockHandle{}, err
				} else {
					debug("(acquire lock %q) new lease: %#v", lockName, newLease)
					return newLease.LockHandle, nil
				}
			}

			// If caller wants a shared lease, and the existing lease is shared, give it to them.
			// A lease without holders was released and waits for the queued acquirers.
			if opts.Shared && oldLease.IsShared && oldLease.SharedHoldersCount > 0 {
				oldLease.SharedHoldersCount++
				oldLease.ExpireAtTimestamp = time.Now().Unix() + DistributedLockLeaseTTLSeconds
				delete(oldLease.QueueMembers, opts.AcquirerId)
				debug("(acquire lock %q) incremented shared holders counter for existing lease: %#v", lockName, oldLease)

				setLockLeaseIntoStoreValue(oldLease, value)
				if err := backend.putValue(ctx, storeKeyName, value); optimistic_locking_store.IsErrRecordVersionChanged(err) {
					debug("(acquire lock %q) update key %s optimistic locking error! Will retry acquire ...", lockName, storeKeyName)
					sleep(ctx, DistributedOptimisticLockingRetryPeriodSeconds*time.Second)
					goto RETRY_ACQUIRE
				} else if err != nil {
					return lockgate.LockHandle{}, fmt.Errorf("unable to put store value by key %s: %w", storeKeyName, err)
				}

				return oldLease.LockHandle, nil
			}
			// Keep acquirer's place in line by updating the expiration date
			if err := backend.UpdateQueue(ctx, oldLease.LockHandle, opts.AcquirerId); IsErrLockAlreadyLeased(err) || IsErrNoExistingLockLeaseFound(err) {
				if reread {
					return lockgate.LockHandle{}, ErrShouldWait
				}
				reread = true
				debug("(acquire lock %q) lease changed since read, retry acquire ...", lockName)
				goto RETRY_ACQUIRE
			} else if err != nil {
				return lockgate.LockHandle{}, err
			}

			return lockgate.LockHandle{}, ErrShouldWait
		}

		// No existing lease; create a new one
		newLease := NewLockLeaseRecord(lockName, opts.Shared)
		debug("(acquire lock %q) new lease: %#v", lockName, newLease)

		setLockLeaseIntoStoreValue(newLease, value)
		if err := backend.putValue(ctx, storeKeyName, value); optimistic_locking_store.IsErrRecordVersionChanged(err) {
			debug("(acquire lock %q update key %s optimistic locking error! Will retry acquire ...", lockName, storeKeyName)
			sleep(ctx, DistributedOptimisticLockingRetryPeriodSeconds*time.Second)
			goto RETRY_ACQUIRE
		} else if err != nil {
			return lockgate.LockHandle{}, fmt.Errorf("unable to put store value by key %s: %w", storeKeyName, err)
		}

		return newLease.LockHandle, nil
	}
}

func (backend *OptimisticLockingStorageBasedBackend) RenewLease(ctx context.Context, handle lockgate.LockHandle) error {
	return backend.changeLease(ctx, handle, func(value *optimistic_locking_store.Value, lease *LockLeaseRecord) error {
		// Release keeps a lease without holders in the store for queued acquirers.
		if lease.SharedHoldersCount <= 0 {
			return ErrNoExistingLockLeaseFound
		}
		lease.ExpireAtTimestamp = time.Now().Unix() + DistributedLockLeaseTTLSeconds
		setLockLeaseIntoStoreValue(lease, value)
		return nil
	})
}

// If the acquirer is first in line or nobody else is waiting, update the lease with a new UUID.
// If the acquirer is not first in line, they need to wait.
func (backend *OptimisticLockingStorageBasedBackend) TakeIfOldest(ctx context.Context, handle lockgate.LockHandle, acquirerId string, shared bool) (*LockLeaseRecord, error) {
	var newLease *LockLeaseRecord
	err := backend.changeLease(ctx, handle, func(value *optimistic_locking_store.Value, currentLease *LockLeaseRecord) error {
		// changeLease retries on a write conflict: forget the lease of a failed attempt.
		newLease = nil

		// The caller judged expiry on an earlier read: the holder may have renewed the lease since.
		// Then only keep the acquirer's place in line.
		live := !time.Now().After(time.Unix(currentLease.ExpireAtTimestamp, 0))
		if live && acquirerId == "" {
			return ErrShouldWait
		}

		nextUp := &QueueMember{}
		now := time.Now().Unix()
		var expired []string
		for k, l := range currentLease.QueueMembers {
			if l.ExpireAtTimestamp < now {
				expired = append(expired, l.AcquirerId)
				continue
			}
			if k == acquirerId {
				// Update expiration to hold acquirer's place in line
				l.ExpireAtTimestamp = time.Now().Unix() + DistributedLockLeaseTTLSeconds
			}
			if nextUp.AcquiredAtTimestamp == 0 || l.AcquiredAtTimestamp < nextUp.AcquiredAtTimestamp {
				nextUp = l
			}
		}
		// An acquirer without an AcquirerId has no place in line to keep: it waits without writing.
		if acquirerId == "" && nextUp.AcquirerId != "" {
			return ErrShouldWait
		}
		// Remove expired QueueMembers
		for _, key := range expired {
			delete(currentLease.QueueMembers, key)
		}

		if acquirerId != "" {
			if _, ok := currentLease.QueueMembers[acquirerId]; !ok {
				// Add new queue member
				currentLease.QueueMembers[acquirerId] = &QueueMember{
					AcquirerId:          acquirerId,
					AcquiredAtTimestamp: time.Now().Unix(),
					ExpireAtTimestamp:   time.Now().Unix() + DistributedLockLeaseTTLSeconds,
				}
			}
		}

		if !live && (nextUp.AcquirerId == "" || nextUp.AcquirerId == acquirerId) {
			// Generate a new UUID for the new acquirer
			currentLease.UUID = uuid.New().String()
			currentLease.ExpireAtTimestamp = time.Now().Unix() + DistributedLockLeaseTTLSeconds
			currentLease.SharedHoldersCount = 1
			currentLease.IsShared = shared
			delete(currentLease.QueueMembers, acquirerId)
			newLease = currentLease
		}
		setLockLeaseIntoStoreValue(currentLease, value)

		return nil
	})
	if err != nil {
		return nil, err
	}
	if newLease == nil {
		return nil, ErrShouldWait
	}
	return newLease, nil
}

// Renew queue member's expiration
func (backend *OptimisticLockingStorageBasedBackend) UpdateQueue(ctx context.Context, handle lockgate.LockHandle, acquirerId string) error {
	if acquirerId == "" {
		return nil
	}
	return backend.changeLease(ctx, handle, func(value *optimistic_locking_store.Value, currentLease *LockLeaseRecord) error {
		// An expired entry has lost its place in line: the acquirer queues anew.
		if member, ok := currentLease.QueueMembers[acquirerId]; ok && member.ExpireAtTimestamp >= time.Now().Unix() {
			member.ExpireAtTimestamp = time.Now().Unix() + DistributedLockLeaseTTLSeconds
		} else {
			currentLease.QueueMembers[acquirerId] = &QueueMember{
				AcquirerId:          acquirerId,
				AcquiredAtTimestamp: time.Now().Unix(),
				ExpireAtTimestamp:   time.Now().Unix() + DistributedLockLeaseTTLSeconds,
			}
		}

		setLockLeaseIntoStoreValue(currentLease, value)

		return nil
	})
}

func (backend *OptimisticLockingStorageBasedBackend) Release(ctx context.Context, handle lockgate.LockHandle) error {
	return backend.changeLease(ctx, handle, func(value *optimistic_locking_store.Value, currentLease *LockLeaseRecord) error {
		// Release keeps a lease without holders in the store for queued acquirers.
		if currentLease.SharedHoldersCount <= 0 {
			return ErrNoExistingLockLeaseFound
		}
		currentLease.SharedHoldersCount--
		now := time.Now().Unix()
		var expired []string
		for _, l := range currentLease.QueueMembers {
			if l.ExpireAtTimestamp < now {
				expired = append(expired, l.AcquirerId)
			}
		}
		for _, key := range expired {
			delete(currentLease.QueueMembers, key)
		}

		if currentLease.SharedHoldersCount == 0 {
			if len(currentLease.QueueMembers) == 0 {
				unsetLockLeaseFromStoreValue(value)
				return nil
			}
			// Expire the lease, by any clock, so the waiting QueueMembers can acquire it
			currentLease.ExpireAtTimestamp = 0
		}
		setLockLeaseIntoStoreValue(currentLease, value)

		return nil
	})
}

func (backend *OptimisticLockingStorageBasedBackend) changeLease(ctx context.Context, lockHandle lockgate.LockHandle, changeFunc func(value *optimistic_locking_store.Value, currentLease *LockLeaseRecord) error) error {
	storeKeyName := backend.keyName(lockHandle.LockName)

RETRY_CHANGE:
	if value, err := backend.getValue(ctx, storeKeyName); err != nil {
		return fmt.Errorf("change lock %q lease: %w", lockHandle.LockName, err)
	} else {
		debug("(change lock %q lease) get store value by key %s -> %#v", lockHandle.LockName, storeKeyName, value)

		if currentLease, err := extractLockLeaseFromStoreValue(value); err != nil {
			return err
		} else if currentLease == nil {
			return ErrNoExistingLockLeaseFound
		} else if currentLease.UUID != lockHandle.UUID {
			return ErrLockAlreadyLeased
		} else {
			if err := changeFunc(value, currentLease); err != nil {
				return err
			}
		}

		if err := backend.putValue(ctx, storeKeyName, value); optimistic_locking_store.IsErrRecordVersionChanged(err) {
			debug("(change lock %q lease) update store value by key %s optimistic locking error! Will retry change...", lockHandle.LockName, storeKeyName)
			sleep(ctx, DistributedOptimisticLockingRetryPeriodSeconds*time.Second)
			goto RETRY_CHANGE
		} else if err != nil {
			return fmt.Errorf("change lock %q lease: %w", lockHandle.LockName, err)
		}

		return nil
	}
}

func extractLockLeaseFromStoreValue(value *optimistic_locking_store.Value) (*LockLeaseRecord, error) {
	if value.Data == "" {
		return nil, nil
	}

	var lease *LockLeaseRecord
	if err := json.Unmarshal([]byte(value.Data), &lease); err != nil {
		return nil, err
	}
	// Records written before the acquirer queue have none.
	if lease != nil && lease.QueueMembers == nil {
		lease.QueueMembers = make(map[string]*QueueMember)
	}
	return lease, nil
}

func setLockLeaseIntoStoreValue(lease *LockLeaseRecord, value *optimistic_locking_store.Value) {
	if data, err := json.Marshal(lease); err != nil {
		panic(fmt.Sprintf("json marshal %#v failed: %s", lease, err))
	} else {
		value.Data = string(data)
	}
}

func unsetLockLeaseFromStoreValue(value *optimistic_locking_store.Value) {
	value.Data = ""
}
