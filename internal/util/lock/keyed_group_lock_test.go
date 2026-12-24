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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type take func(context.Context, string) (func(), error)

// waiting starts an acquire of key "a" and returns once it is queued behind a holder.
func waiting(t *testing.T, k *KeyedGroupLock, group int, acquire take) <-chan func() {
	t.Helper()
	got := make(chan func(), 1)
	before := queued(k, group)
	go func() {
		release, err := acquire(context.Background(), "a")
		if err == nil {
			got <- release
		}
	}()
	require.Eventually(t, func() bool { return queued(k, group) > before },
		time.Second, time.Millisecond, "the call did not wait")

	return got
}

func queued(k *KeyedGroupLock, group int) int {
	k.mutex.Lock()
	defer k.mutex.Unlock()
	entry := k.entries["a"]
	if entry == nil {
		return 0
	}
	entry.lock.mutex.Lock()
	defer entry.lock.mutex.Unlock()
	if entry.lock.waiting[group] == nil {
		return 0
	}

	return entry.lock.waiting[group].count
}

func receive(t *testing.T, got <-chan func()) func() {
	t.Helper()
	select {
	case release := <-got:
		return release
	case <-time.After(time.Second):
		t.Fatal("the lock was not given")

		return nil
	}
}

// held reports whether a call for the lock would have to wait.
func held(t *testing.T, acquire take, key string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	release, err := acquire(ctx, key)
	if err != nil {
		require.ErrorIs(t, err, context.DeadlineExceeded)

		return true
	}
	release()

	return false
}

func TestKeyedGroupLockSameGroupRunsTogether(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	for _, acquire := range []take{k.AcquireGroupA, k.AcquireGroupB} {
		first, err := acquire(context.Background(), "a")
		require.NoError(t, err)
		require.False(t, held(t, acquire, "a"))
		first()
	}
	require.Zero(t, k.Len())
}

func TestKeyedGroupLockGroupsExcludeEachOther(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	a, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)
	require.True(t, held(t, k.AcquireGroupB, "a"))
	require.False(t, held(t, k.AcquireGroupB, "other"), "keys are not independent")
	a()
	require.False(t, held(t, k.AcquireGroupB, "a"))
	require.Zero(t, k.Len())
}

// The groups take turns: neither a new A nor a new B gets past the other group.
func TestKeyedGroupLockIsFair(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	a1, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)
	b1 := waiting(t, k, groupB, k.AcquireGroupB)
	b2 := waiting(t, k, groupB, k.AcquireGroupB)
	a2 := waiting(t, k, groupA, k.AcquireGroupA)

	a1()
	releaseB1, releaseB2 := receive(t, b1), receive(t, b2) // all waiting B get in together
	b3 := waiting(t, k, groupB, k.AcquireGroupB)           // A is waiting now
	releaseB1()
	releaseB2()
	releaseA2 := receive(t, a2)
	releaseA2()
	receive(t, b3)()
	require.Zero(t, k.Len())
}

// A waiter that gives up must not keep the other group out.
func TestKeyedGroupLockCanceledWaiterLetsOthersIn(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	a1, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		_, waitErr := k.AcquireGroupB(ctx, "a")
		done <- waitErr
	}()
	require.Eventually(t, func() bool { return queued(k, groupB) == 1 }, time.Second, time.Millisecond)
	a2 := waiting(t, k, groupA, k.AcquireGroupA)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	receive(t, a2)()
	a1()
	require.Zero(t, k.Len())
}

func TestKeyedGroupLockCanceledContextNeverGetsIdleLock(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		for _, acquire := range []take{k.AcquireGroupA, k.AcquireGroupB} {
			release, err := acquire(ctx, "a")
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, release)
		}
	}
	require.Zero(t, k.Len())
}

func TestKeyedGroupLockReleaseTwiceIsHarmless(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	r1, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)
	r2, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)

	r1()
	r1() // must not give away the hold of r2
	require.True(t, held(t, k.AcquireGroupB, "a"), "group B got in while r2 was still held")
	r2()
	require.Zero(t, k.Len())
}

// Both groups with random deadlines: never together, nothing left behind.
func TestKeyedGroupLockStress(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	var (
		wg      sync.WaitGroup
		holders [2]atomic.Int32
	)
	for i := range 200 {
		wg.Go(func() {
			group := i % 2
			acquire := []take{k.AcquireGroupA, k.AcquireGroupB}[group]
			for j := range 50 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(j%5)*time.Millisecond)
				release, err := acquire(ctx, "a")
				cancel()
				if err != nil {
					continue
				}
				holders[group].Add(1)
				if holders[1-group].Load() != 0 {
					t.Error("both groups hold the lock")
				}
				holders[group].Add(-1)
				release()
			}
		})
	}
	wg.Wait()
	require.Zero(t, k.Len())
}

// Canceling one of several waiters must leave the others queued.
func TestKeyedGroupLockCancelKeepsOtherWaiters(t *testing.T) {
	t.Parallel()
	k := NewKeyedGroupLock()
	a, err := k.AcquireGroupA(context.Background(), "a")
	require.NoError(t, err)

	stays := waiting(t, k, groupB, k.AcquireGroupB)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		_, waitErr := k.AcquireGroupB(ctx, "a")
		done <- waitErr
	}()
	require.Eventually(t, func() bool { return queued(k, groupB) == 2 }, time.Second, time.Millisecond)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	a()
	receive(t, stays)()
	require.Zero(t, k.Len())
}

// A waiter that is canceled just as it is admitted must give the hold back.
func TestGroupLockAdmittedAndCanceled(t *testing.T) {
	t.Parallel()
	gl := NewFairGroupLock()
	gl.AcquireGroupA()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- gl.AcquireGroupBContext(ctx) }()
	require.Eventually(t, func() bool {
		gl.mutex.Lock()
		defer gl.mutex.Unlock()

		return gl.waiting[groupB] != nil
	}, time.Second, time.Millisecond)

	// cancel and release while the waiter cannot take the mutex
	gl.mutex.Lock()
	cancel()
	gl.active[groupA]--
	gl.admit(groupA)
	gl.mutex.Unlock()

	require.ErrorIs(t, <-done, context.Canceled)
	short, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	require.NoError(t, gl.AcquireGroupAContext(short), "the canceled waiter kept its hold")
}
