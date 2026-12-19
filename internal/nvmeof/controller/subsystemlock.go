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
	"time"

	"github.com/ceph/ceph-csi/internal/util/lock"
)

// subsystemLocker is a group lock per subsystem NQN that callers wait for,
// unlike util.IDLocker.
//
// Creates run together, and so do deletes, but never a create and a delete: a
// delete may remove a subsystem that looks empty, and it checks the owner of a
// namespace ID before deleting by that ID, which a create could reuse.
type subsystemLocker struct {
	locks *lock.KeyedGroupLock
}

func newSubsystemLocker() *subsystemLocker {
	return &subsystemLocker{locks: lock.NewKeyedGroupLock()}
}

// acquireCreate waits for a create hold of nqn for at most half of the time
// that ctx has left, so that the caller keeps enough of it for the gateway
// requests. Calling the returned function more than once is safe.
func (s *subsystemLocker) acquireCreate(ctx context.Context, nqn string) (func(), error) {
	waitCtx, cancel := waitContext(ctx)
	defer cancel()

	return s.locks.AcquireGroupA(waitCtx, nqn)
}

// acquireDelete is acquireCreate for a delete hold.
func (s *subsystemLocker) acquireDelete(ctx context.Context, nqn string) (func(), error) {
	waitCtx, cancel := waitContext(ctx)
	defer cancel()

	return s.locks.AcquireGroupB(waitCtx, nqn)
}

// waitContext limits how long a request waits for a lock to half of its time.
func waitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithTimeout(ctx, time.Until(deadline)/2)
	}

	return ctx, func() {}
}
