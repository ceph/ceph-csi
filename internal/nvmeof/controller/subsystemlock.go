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

package controller

import (
	"context"
	"sync"
	"time"
)

// subsystemLocker is a lock per subsystem NQN that callers wait for, unlike
// util.IDLocker. Waiters get the lock roughly in the order they arrived.
type subsystemLocker struct {
	mu    sync.Mutex
	locks map[string]*subsystemLock
}

type subsystemLock struct {
	held  chan struct{} // capacity 1, full while the lock is held
	users int           // holder and waiters, the entry is removed at 0
}

func newSubsystemLocker() *subsystemLocker {
	return &subsystemLocker{locks: map[string]*subsystemLock{}}
}

// acquire waits for the lock of nqn for at most half of the time that ctx has
// left, so that the caller keeps enough of it for the gateway requests. The
// returned function releases the lock and must be called once.
func (s *subsystemLocker) acquire(ctx context.Context, nqn string) (func(), error) {
	s.mu.Lock()
	l, ok := s.locks[nqn]
	if !ok {
		l = &subsystemLock{held: make(chan struct{}, 1)}
		s.locks[nqn] = l
	}
	l.users++
	s.mu.Unlock()

	leave := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		l.users--
		if l.users == 0 {
			delete(s.locks, nqn)
		}
	}

	release := func() {
		<-l.held
		leave()
	}

	waitCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}

	select {
	case l.held <- struct{}{}:
		// select picks either case when both are ready
		if err := waitCtx.Err(); err != nil {
			release()

			return nil, err
		}

		return release, nil
	case <-waitCtx.Done():
		leave()

		return nil, waitCtx.Err()
	}
}

// cleanupTimeout bounds the rollback of a failed CreateVolume.
const cleanupTimeout = time.Minute

// cleanupContext returns a context for rolling back a failed request. It keeps
// the values of ctx but not its cancellation: a request that ran out of time
// must still remove what it created, or the RBD image and the gateway
// namespace are leaked.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}
