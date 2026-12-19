/*
Copyright 2026 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package lock

import (
	"context"
	"sync"
)

// GroupLock implements a simplified version of Group Mutual Exclusion
// for exactly 2 groups. For the general N-group case see:
//
// - Keane, P. and Moir, M. - "A simple local-spin group mutual exclusion algorithm"
// - Link: https://dl.acm.org/doi/epdf/10.1145/301308.301319
//
// GroupLock implements mutual exclusion between two groups of operations.
// Operations within the same group can run concurrently, but operations
// from different groups cannot run simultaneously.
//
// Example use cases:
// - Allowing multiple Stage operations OR multiple Unstage operations, but not both
// - Allowing multiple Read operations OR multiple Write operations, but not both
// - Allowing multiple Connect operations OR multiple Disconnect operations, but not both
//
// This is sometimes called "symmetric reader-writer lock" or "group mutual exclusion".
//
// NOTE:
// A GroupLock from NewGroupLock does not guarantee fairness. Under heavy load
// from one group, the other group may experience temporary delays!!
// With NewFairGroupLock a new arrival waits once the other group is waiting,
// so that the groups take turns.
type GroupLock struct {
	mutex   sync.Mutex
	fair    bool
	active  [2]int           // Number of active operations per group
	waiting [2]*groupWaiters // Operations waiting per group, nil if none
}

// groupWaiters are the waiting operations of one group, which get in together.
type groupWaiters struct {
	admitted chan struct{} // closed when they hold the lock
	count    int
}

const (
	groupA = 0
	groupB = 1
)

// NewGroupLock creates a new GroupLock without fairness.
func NewGroupLock() *GroupLock {
	return &GroupLock{}
}

// NewFairGroupLock creates a new GroupLock in which neither group can starve the other.
func NewFairGroupLock() *GroupLock {
	return &GroupLock{fair: true}
}

// AcquireGroupA acquires the lock for a Group A operation.
// Multiple Group A operations can proceed concurrently, but they will block
// if any Group B operations are active.
func (gl *GroupLock) AcquireGroupA() {
	//nolint:errcheck // cannot fail without a deadline
	_ = gl.acquire(context.Background(), groupA)
}

// AcquireGroupAContext is AcquireGroupA which gives up when ctx ends. The lock
// is not held if an error is returned.
func (gl *GroupLock) AcquireGroupAContext(ctx context.Context) error {
	return gl.acquire(ctx, groupA)
}

// ReleaseGroupA releases the lock for a Group A operation.
func (gl *GroupLock) ReleaseGroupA() {
	gl.release(groupA)
}

// AcquireGroupB acquires the lock for a Group B operation.
// Multiple Group B operations can proceed concurrently, but they will block
// if any Group A operations are active.
func (gl *GroupLock) AcquireGroupB() {
	//nolint:errcheck // cannot fail without a deadline
	_ = gl.acquire(context.Background(), groupB)
}

// AcquireGroupBContext is AcquireGroupB which gives up when ctx ends. The lock
// is not held if an error is returned.
func (gl *GroupLock) AcquireGroupBContext(ctx context.Context) error {
	return gl.acquire(ctx, groupB)
}

// ReleaseGroupB releases the lock for a Group B operation.
func (gl *GroupLock) ReleaseGroupB() {
	gl.release(groupB)
}

func (gl *GroupLock) acquire(ctx context.Context, group int) error {
	other := 1 - group

	gl.mutex.Lock()
	if err := ctx.Err(); err != nil {
		gl.mutex.Unlock()

		return err
	}
	if gl.active[other] == 0 && (!gl.fair || gl.waiting[other] == nil) {
		gl.active[group]++
		gl.mutex.Unlock()

		return nil
	}
	if gl.waiting[group] == nil {
		gl.waiting[group] = &groupWaiters{admitted: make(chan struct{})}
	}
	waiters := gl.waiting[group]
	waiters.count++
	gl.mutex.Unlock()

	select {
	case <-waiters.admitted:
	case <-ctx.Done():
	}

	gl.mutex.Lock()
	defer gl.mutex.Unlock()

	err := ctx.Err()
	select {
	case <-waiters.admitted:
		if err != nil { // admitted and canceled at the same time: give it back
			gl.active[group]--
			gl.admit(group)
		}
	default:
		waiters.count--
		if waiters.count == 0 {
			gl.waiting[group] = nil
		}
		// the other group may have been waiting only because of this one
		gl.admit(group)
	}

	return err
}

func (gl *GroupLock) release(group int) {
	gl.mutex.Lock()
	defer gl.mutex.Unlock()

	gl.active[group]--
	gl.admit(group)
}

// admit lets waiting operations in, those of the group other than last first.
// gl.mutex must be held.
func (gl *GroupLock) admit(last int) {
	for _, group := range [2]int{1 - last, last} {
		other := 1 - group
		waiters := gl.waiting[group]
		if waiters == nil || gl.active[other] > 0 {
			continue
		}
		if gl.fair && gl.active[group] > 0 && gl.waiting[other] != nil {
			continue
		}
		gl.active[group] += waiters.count
		gl.waiting[group] = nil
		close(waiters.admitted)
	}
}

// KeyedGroupLock is a fair GroupLock per key. Entries are removed when the last
// holder or waiter of a key is gone.
type KeyedGroupLock struct {
	mutex   sync.Mutex
	entries map[string]*keyedGroupEntry
}

type keyedGroupEntry struct {
	lock  *GroupLock
	users int // holders and waiters
}

// NewKeyedGroupLock creates a new KeyedGroupLock.
func NewKeyedGroupLock() *KeyedGroupLock {
	return &KeyedGroupLock{entries: map[string]*keyedGroupEntry{}}
}

// AcquireGroupA waits until ctx ends for a Group A hold of key. The returned
// function releases it, and may be called more than once.
func (k *KeyedGroupLock) AcquireGroupA(ctx context.Context, key string) (func(), error) {
	return k.acquire(ctx, key, groupA)
}

// AcquireGroupB is AcquireGroupA for Group B.
func (k *KeyedGroupLock) AcquireGroupB(ctx context.Context, key string) (func(), error) {
	return k.acquire(ctx, key, groupB)
}

// Len returns the number of keys that are held or waited for.
func (k *KeyedGroupLock) Len() int {
	k.mutex.Lock()
	defer k.mutex.Unlock()

	return len(k.entries)
}

func (k *KeyedGroupLock) acquire(ctx context.Context, key string, group int) (func(), error) {
	k.mutex.Lock()
	entry := k.entries[key]
	if entry == nil {
		entry = &keyedGroupEntry{lock: NewFairGroupLock()}
		k.entries[key] = entry
	}
	entry.users++
	k.mutex.Unlock()

	if err := entry.lock.acquire(ctx, group); err != nil {
		k.forget(key, entry)

		return nil, err
	}

	var once sync.Once

	return func() {
		once.Do(func() {
			entry.lock.release(group)
			k.forget(key, entry)
		})
	}, nil
}

func (k *KeyedGroupLock) forget(key string, entry *keyedGroupEntry) {
	k.mutex.Lock()
	defer k.mutex.Unlock()

	entry.users--
	if entry.users == 0 {
		delete(k.entries, key)
	}
}
