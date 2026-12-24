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
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/ceph/ceph-nvmeof/lib/go/nvmeof"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	"github.com/ceph/ceph-csi/internal/nvmeof"
)

const testNQN = "nqn.2016-06.io.ceph:subsystem.shared"

// fakeGateway keeps subsystems and namespaces in memory, with the same answers
// as the real gateway for a missing or a busy subsystem.
type fakeGateway struct {
	pb.UnimplementedGatewayServer

	mu         sync.Mutex
	subsystems map[string]map[uint32]string // nqn -> nsid -> image
	nextNSID   uint32
	delay      time.Duration
	failQoS    bool
	onAdd      func()        // when set, runs inside NamespaceAdd
	onDelete   func()        // when set, runs inside NamespaceDelete
	hold       chan struct{} // when set, NamespaceAdd for image "held" waits for it
	held       chan struct{} // receives once that NamespaceAdd is waiting
}

func (f *fakeGateway) ListSubsystems(context.Context, *pb.ListSubsystemsReq) (*pb.SubsystemsInfoCli, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &pb.SubsystemsInfoCli{}
	for nqn := range f.subsystems {
		res.Subsystems = append(res.Subsystems, &pb.SubsystemCli{Nqn: nqn})
	}

	return res, nil
}

func (f *fakeGateway) CreateSubsystem(_ context.Context, r *pb.CreateSubsystemReq) (*pb.SubsysStatus, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.subsystems[r.GetSubsystemNqn()]; ok {
		return &pb.SubsysStatus{Status: int32(syscall.EEXIST)}, nil
	}
	f.subsystems[r.GetSubsystemNqn()] = map[uint32]string{}

	return &pb.SubsysStatus{Nqn: r.GetSubsystemNqn()}, nil
}

func (f *fakeGateway) NamespaceAdd(_ context.Context, r *pb.NamespaceAddReq) (*pb.NsidStatus, error) {
	if f.onAdd != nil {
		f.onAdd()
	}
	if f.hold != nil && r.GetRbdImageName() == "held" {
		f.held <- struct{}{}
		<-f.hold
	}
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	ns, ok := f.subsystems[r.GetSubsystemNqn()]
	if !ok {
		return &pb.NsidStatus{Status: int32(syscall.ENOENT), ErrorMessage: "no such subsystem"}, nil
	}
	f.nextNSID++
	ns[f.nextNSID] = r.GetRbdImageName()

	return &pb.NsidStatus{Nsid: f.nextNSID}, nil
}

func (f *fakeGateway) ListNamespaces(_ context.Context, r *pb.ListNamespacesReq) (*pb.NamespacesInfo, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	res := &pb.NamespacesInfo{}
	for nsid, image := range f.subsystems[r.GetSubsystem()] {
		res.Namespaces = append(res.Namespaces,
			&pb.NamespaceCli{Nsid: nsid, RbdImageName: image, Uuid: "uuid-" + image})
	}

	return res, nil
}

func (f *fakeGateway) NamespaceSetQosLimits(context.Context, *pb.NamespaceSetQosReq) (*pb.ReqStatus, error) {
	if f.failQoS {
		return &pb.ReqStatus{Status: int32(syscall.EINVAL), ErrorMessage: "injected"}, nil
	}

	return &pb.ReqStatus{}, nil
}

func (f *fakeGateway) NamespaceDelete(_ context.Context, r *pb.NamespaceDeleteReq) (*pb.ReqStatus, error) {
	if f.onDelete != nil {
		f.onDelete()
	}
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.subsystems[r.GetSubsystemNqn()], r.GetNsid())

	return &pb.ReqStatus{}, nil
}

func (f *fakeGateway) DeleteSubsystem(_ context.Context, r *pb.DeleteSubsystemReq) (*pb.ReqStatus, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	ns, ok := f.subsystems[r.GetSubsystemNqn()]
	if !ok {
		return &pb.ReqStatus{Status: int32(syscall.ENOENT)}, nil
	}
	if len(ns) != 0 {
		return &pb.ReqStatus{Status: int32(syscall.EBUSY)}, nil
	}
	delete(f.subsystems, r.GetSubsystemNqn())

	return &pb.ReqStatus{}, nil
}

func (f *fakeGateway) images() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var images []string
	for _, image := range f.subsystems[testNQN] {
		images = append(images, image)
	}

	return images
}

func startFakeGateway(t *testing.T, f *fakeGateway) (*Server, map[string]string) {
	t.Helper()
	f.subsystems = map[string]map[uint32]string{}
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	pb.RegisterGatewayServer(srv, f)
	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil {
			t.Log(serveErr)
		}
	}()
	t.Cleanup(srv.Stop)

	_, port, err := net.SplitHostPort(lis.Addr().String())
	require.NoError(t, err)

	cs, err := NewControllerServer(csicommon.NewCSIDriver("nvmeof.csi.ceph.com", "test", "node", "default", false))
	require.NoError(t, err)

	return cs, map[string]string{
		"subsystemNQN":         testNQN,
		"nvmeofGatewayAddress": "127.0.0.1",
		"nvmeofGatewayPort":    port,
		"networkMask":          "127.0.0.0/8",
	}
}

func createReq(params, mutable map[string]string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{Parameters: params, MutableParameters: mutable}
}

// Concurrent creates on one subsystem must all succeed without a retry.
func TestSubsystemLockConcurrentCreate(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{delay: 5 * time.Millisecond}
	cs, params := startFakeGateway(t, f)

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []error
	)
	for i := range 20 {
		wg.Go(func() {
			image := fmt.Sprintf("img%d", i)
			_, err := cs.createNVMeoFResources(context.Background(), createReq(params, nil), "pool", "", image, image)
			if err != nil {
				mu.Lock()
				defer mu.Unlock()
				failed = append(failed, err)
			}
		})
	}
	wg.Wait()

	if len(failed) != 0 {
		t.Errorf("%d of 20 creates failed, first: %v", len(failed), failed[0])
	}
}

// meet returns a hook that blocks each caller until n of them are inside it, so
// that requests which are serialized fail the test.
func meet(t *testing.T, n int32) func() {
	t.Helper()
	var arrived atomic.Int32
	all := make(chan struct{})

	return func() {
		if arrived.Add(1) == n {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(10 * time.Second):
			t.Error("the requests did not run together")
		}
	}
}

// Creates must not wait for each other.
func TestSubsystemLockCreatesRunTogether(t *testing.T) {
	t.Parallel()
	const creates = 5
	f := &fakeGateway{onAdd: meet(t, creates)}
	cs, params := startFakeGateway(t, f)

	var wg sync.WaitGroup
	for i := range creates {
		wg.Go(func() {
			img := fmt.Sprintf("together-%d", i)
			_, err := cs.createNVMeoFResources(context.Background(), createReq(params, nil), "pool", "", img, img)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
}

// A create that fails after adding its namespace must be able to remove it even
// if another create is running on the same subsystem: the cleanup waits for it.
func TestSubsystemLockCleanupWhileBusy(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{failQoS: true, hold: make(chan struct{}), held: make(chan struct{})}
	cs, params := startFakeGateway(t, f)
	ctx := context.Background()

	data, err := cs.createNVMeoFResources(ctx,
		createReq(params, map[string]string{"rwIosPerSecond": "1"}), "pool", "", "failed", "failed")
	require.Error(t, err)
	require.NotNil(t, data)

	done := make(chan error)
	go func() {
		_, createErr := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", "held", "held")
		done <- createErr
	}()
	<-f.held
	time.AfterFunc(200*time.Millisecond, func() { close(f.hold) })

	// the same call CreateVolume makes in its deferred cleanup
	cleanupErr := cs.cleanupNVMeoFResources(ctx, data)
	require.NoError(t, <-done, "the cleanup removed the subsystem under another create")

	if cleanupErr != nil {
		t.Errorf("cleanup failed: %v", cleanupErr)
	}
	require.Equal(t, []string{"held"}, f.images(), "namespace of the failed create was left on the gateway")
}

// A request that is already canceled must not get an idle lock.
func TestSubsystemLockCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	s := newSubsystemLocker()
	for range 100 {
		release, err := s.acquireCreate(ctx, "nqn")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, release)

		release, err = s.acquireDelete(ctx, "nqn")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, release)
	}
	require.Zero(t, s.locks.Len())
}

// Deleting the subsystem has to wait for a create that is working on it, and
// the create must still succeed.
func TestSubsystemLockDeleteWaitsForRunningCreate(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{hold: make(chan struct{}), held: make(chan struct{})}
	cs, params := startFakeGateway(t, f)
	ctx := context.Background()

	// a volume whose delete will find the subsystem empty
	first, err := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", "first", "first")
	require.NoError(t, err)

	created := make(chan error, 1)
	go func() {
		_, createErr := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", "held", "held")
		created <- createErr
	}()
	<-f.held // the create is on the gateway, inside the lock

	deleted := make(chan error, 1)
	go func() { deleted <- cs.cleanupNVMeoFResources(ctx, first) }()
	select {
	case err := <-deleted:
		t.Fatalf("the subsystem was deleted while a create was working on it (err: %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.Contains(t, f.images(), "first", "the namespace was deleted while a create was running")

	close(f.hold)
	require.NoError(t, <-created)
	require.NoError(t, <-deleted)
	require.Equal(t, []string{"held"}, f.images())
}

// Deletes must not wait for each other: each one stays on the gateway until
// all of them have arrived there.
func TestSubsystemLockDeletesRunTogether(t *testing.T) {
	t.Parallel()
	const deletes = 5
	f := &fakeGateway{}
	cs, params := startFakeGateway(t, f)
	ctx := context.Background()

	var data []*nvmeof.NVMeoFVolumeData
	for i := range deletes {
		img := fmt.Sprintf("del-%d", i)
		d, err := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", img, img)
		require.NoError(t, err)
		data = append(data, d)
	}
	f.onDelete = meet(t, deletes)

	short, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, d := range data {
		wg.Go(func() { assert.NoError(t, cs.cleanupNVMeoFResources(short, d)) })
	}
	wg.Wait()

	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(t, f.subsystems)
}

// Every way a create can fail gives its lock back.
func TestSubsystemLockFreedWhenCreateFails(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{failQoS: true}
	cs, params := startFakeGateway(t, f)

	_, err := cs.createNVMeoFResources(context.Background(),
		createReq(params, map[string]string{"rwIosPerSecond": "1"}), "pool", "", "fail", "fail")
	require.Error(t, err)
	require.Zero(t, cs.subsystemLocks.locks.Len(), "a lock entry was not given back")
}

// A delete that cannot get the lock in time gives up with Aborted, and
// nothing is deleted. The retry finishes the job and the lock entry does not leak.
func TestSubsystemLockDeleteGivesUpThenRetrySucceeds(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{}
	cs, params := startFakeGateway(t, f)
	ctx := context.Background()

	data, err := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", "only", "only")
	require.NoError(t, err)

	inFlight, err := cs.subsystemLocks.locks.AcquireGroupA(ctx, testNQN)
	require.NoError(t, err)
	short, cancel := context.WithTimeout(ctx, 2*time.Second) // the lock wait gets half of what is left
	defer cancel()
	err = cs.cleanupNVMeoFResources(short, data)
	require.Equal(t, codes.Aborted, status.Code(err), "got %v", err)
	require.Equal(t, []string{"only"}, f.images(), "the namespace was deleted without the lock")
	inFlight()
	require.Zero(t, cs.subsystemLocks.locks.Len(), "lock entry leaked")

	require.NoError(t, cs.cleanupNVMeoFResources(ctx, data))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(t, f.subsystems)
}

// A lock wait gets half of the time that is left, no more and no less.
func TestWaitContextIsHalfTheRemainingTime(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx, stop := waitContext(parent)
	defer stop()
	d, ok := ctx.Deadline()
	require.True(t, ok)
	left := time.Until(d)
	require.Greater(t, left, 4*time.Second)
	require.LessOrEqual(t, left, 5*time.Second)

	open, stopOpen := waitContext(context.Background())
	defer stopOpen()
	_, ok = open.Deadline()
	require.False(t, ok, "no deadline in, no deadline out")
}

// The last delete must remove the subsystem, however the deletes interleave.
func TestSubsystemLockLastDeleteRemovesSubsystem(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{delay: time.Millisecond}
	cs, params := startFakeGateway(t, f)
	ctx := context.Background()

	for round := range 20 {
		var data []*nvmeof.NVMeoFVolumeData
		for i := range 6 {
			image := fmt.Sprintf("r%d-%d", round, i)
			d, err := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", image, image)
			require.NoError(t, err)
			data = append(data, d)
		}

		var wg sync.WaitGroup
		for _, d := range data {
			wg.Go(func() { assert.NoError(t, cs.cleanupNVMeoFResources(ctx, d)) })
		}
		wg.Wait()

		f.mu.Lock()
		left := len(f.subsystems)
		f.mu.Unlock()
		require.Zero(t, left, "round %d: the subsystem was left behind", round)
	}
}

// Create and delete loops on a subsystem that keeps becoming empty: a delete
// must never remove the subsystem under a running create, and the subsystem
// must be gone at the end.
func TestSubsystemLockCreateDeleteStress(t *testing.T) {
	t.Parallel()
	f := &fakeGateway{delay: time.Millisecond}
	cs, params := startFakeGateway(t, f)
	// bounds the lock waits and the delete retries: fail instead of hanging
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var (
		wg                        sync.WaitGroup
		mu                        sync.Mutex
		busy, broken, deleteFails int
		sample                    error
	)
	for w := range 8 {
		wg.Go(func() {
			for i := range 30 {
				image := fmt.Sprintf("w%d-%d", w, i)
				data, err := cs.createNVMeoFResources(ctx, createReq(params, nil), "pool", "", image, image)
				if err != nil {
					mu.Lock()
					if data == nil { // rejected before touching the gateway
						busy++
					} else {
						broken++
						sample = err
					}
					mu.Unlock()
				}
				if data == nil {
					continue
				}
				for cs.cleanupNVMeoFResources(ctx, data) != nil && ctx.Err() == nil {
					mu.Lock()
					deleteFails++
					mu.Unlock()
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	wg.Wait()

	t.Logf("rejected creates=%d, rejected deletes=%d, creates broken by a delete=%d", busy, deleteFails, broken)
	require.Zero(t, busy+deleteFails, "nothing may be rejected: no request runs out of time here")
	if broken != 0 {
		t.Errorf("%d creates broke because the subsystem changed under them, e.g. %v", broken, sample)
	}
	require.Empty(t, f.images(), "namespaces left on the gateway")
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(t, f.subsystems, "the subsystem was left behind")
}

// A waiter gives up while its request still has time left, and entries are freed.
func TestSubsystemLockWaiterTimeout(t *testing.T) {
	t.Parallel()
	l := newSubsystemLocker()
	for holder, waiter := range map[string]func(context.Context, string) (func(), error){
		"create": l.acquireDelete,
		"delete": l.acquireCreate,
	} {
		hold := l.acquireCreate
		if holder == "delete" {
			hold = l.acquireDelete
		}
		release, err := hold(context.Background(), testNQN)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err = waiter(ctx, testNQN)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, ctx.Err(), "the whole request time was spent waiting")
		cancel()
		release()
	}
	require.Zero(t, l.locks.Len())
}

// The rollback of a request that ran out of time must not inherit its expired context.
func TestCleanupContextSurvivesCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cleanupCtx, done := cleanupContext(ctx)
	defer done()
	require.NoError(t, cleanupCtx.Err())
	_, ok := cleanupCtx.Deadline()
	require.True(t, ok, "the rollback needs its own deadline")
}
