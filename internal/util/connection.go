/*
Copyright 2020 The Ceph-CSI Authors.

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

package util

import (
	"errors"
	"fmt"
	"time"

	ca "github.com/ceph/go-ceph/cephfs/admin"
	"github.com/ceph/go-ceph/common/admin/nfs"
	osd "github.com/ceph/go-ceph/common/admin/osd"
	"github.com/ceph/go-ceph/rados"
	ra "github.com/ceph/go-ceph/rbd/admin"
)

// ClusterAdmins provides the go-ceph admin interfaces of a connected Ceph cluster.
type ClusterAdmins interface {
	// GetFSAdmin returns FSAdmin to administrate CephFS volumes.
	GetFSAdmin() (*ca.FSAdmin, error)

	// GetOSDAdmin returns an osd Admin to administrate OSDs (e.g. blocklisting).
	GetOSDAdmin() (*osd.Admin, error)

	// GetRBDAdmin get RBDAdmin to administrate rbd volumes.
	GetRBDAdmin() (*ra.RBDAdmin, error)

	// GetTaskAdmin returns TaskAdmin to add tasks on rbd images.
	GetTaskAdmin() (*ra.TaskAdmin, error)

	// GetNFSAdmin returns an Admin type that can be used to interact with the
	// NFS-cluster that is managed by Ceph.
	GetNFSAdmin() (*nfs.Admin, error)
}

// ClusterConnection represents a connection to a Ceph cluster.
type ClusterConnection interface {
	ClusterAdmins

	// Connect connects to the Ceph cluster, it is a no-op when already connected.
	Connect(monitors string, cr Credentials) error

	// Destroy returns the connection to the pool.
	Destroy()

	// Copy creates a copy of the ClusterConnection. This is needed when an
	// other object needs to use the existing connection. It is required to
	// call Destroy() once the (copied) connection is not used anymore.
	// Returns nil when not connected.
	Copy() ClusterConnection

	// Creds returns the Credentials that were used to connect.
	//
	// Deprecated: temporary reference for credentials, it will be removed
	// when go-ceph is used for all operations.
	Creds() Credentials

	GetIoctx(pool string) (*rados.IOContext, error)
	GetFSID() (string, error)

	// GetAddrs returns the addresses of the RADOS session, suitable for
	// blocklisting.
	GetAddrs() (string, error)
}

// clusterConnection is the ClusterConnection implementation based on a pooled
// rados connection.
type clusterConnection struct {
	// connection
	conn *rados.Conn

	// FIXME: temporary reference for credentials. Remove this when go-ceph
	// is used for operations.
	creds Credentials

	discardOnZeroedWriteSameDisabled bool
}

// NewClusterConnection returns a new, not yet connected, ClusterConnection.
func NewClusterConnection() ClusterConnection {
	return &clusterConnection{}
}

var (
	// large interval and timeout, it should be longer than the maximum
	// time an operation can take (until refcounting of the connections is
	// available).
	cpInterval = 15 * time.Minute
	cpExpiry   = 10 * time.Minute
	connPool   = NewConnPool(cpInterval, cpExpiry)

	// cpCleanupTimeout bounds CleanupConnections so a wedged rados_shutdown
	// on an unresponsive connection cannot block the caller's process exit.
	cpCleanupTimeout = 30 * time.Second
)

// rbdVol.Connect() connects to the Ceph cluster and sets rbdVol.conn for further usage.
func (cc *clusterConnection) Connect(monitors string, cr Credentials) error {
	if cc.conn == nil {
		conn, err := connPool.Get(monitors, cr.ID(), cr.KeyFile())
		if err != nil {
			return fmt.Errorf("failed to get connection: %w", err)
		}

		cc.conn = conn

		// FIXME: remove .Creds from ClusterConnection
		cc.creds = cr
	}

	return nil
}

func (cc *clusterConnection) Destroy() {
	if cc.conn != nil {
		connPool.Put(cc.conn)
	}
}

// Copy creates a copy of the ClusterConnection. This is needed when an other
// object needs to use the existing connection.
// It is required to call Destroy() once the (copied) connection is not used
// anymore.
func (cc *clusterConnection) Copy() ClusterConnection {
	if cc.conn == nil {
		return nil
	}

	c := clusterConnection{}
	c.discardOnZeroedWriteSameDisabled = cc.discardOnZeroedWriteSameDisabled
	c.conn = connPool.Copy(cc.conn)
	c.creds = cc.creds

	return &c
}

// Creds returns the Credentials that were used to connect.
//
// Deprecated: temporary reference for credentials, it will be removed
// when go-ceph is used for all operations.
func (cc *clusterConnection) Creds() Credentials {
	return cc.creds
}

func (cc *clusterConnection) GetIoctx(pool string) (*rados.IOContext, error) {
	if cc.conn == nil {
		return nil, errors.New("cluster is not connected yet")
	}

	ioctx, err := cc.conn.OpenIOContext(pool)
	if err != nil {
		// ErrNotFound indicates the Pool was not found
		if errors.Is(err, rados.ErrNotFound) {
			err = fmt.Errorf("Failed as %w (internal %w)", ErrPoolNotFound, err)
		} else {
			err = fmt.Errorf("failed to open IOContext for pool %s: %w", pool, err)
		}

		return nil, err
	}

	return ioctx, nil
}

func (cc *clusterConnection) GetFSAdmin() (*ca.FSAdmin, error) {
	if cc.conn == nil {
		return nil, errors.New("cluster is not connected yet")
	}

	return ca.NewFromConn(cc.conn), nil
}

func (cc *clusterConnection) GetOSDAdmin() (*osd.Admin, error) {
	if cc.conn == nil {
		return nil, errors.New("cluster is not connected yet")
	}

	return osd.NewFromConn(cc.conn), nil
}

func (cc *clusterConnection) GetFSID() (string, error) {
	if cc.conn == nil {
		return "", errors.New("cluster is not connected yet")
	}

	return cc.conn.GetFSID()
}

// GetRBDAdmin get RBDAdmin to administrate rbd volumes.
func (cc *clusterConnection) GetRBDAdmin() (*ra.RBDAdmin, error) {
	if cc.conn == nil {
		return nil, errors.New("cluster is not connected yet")
	}

	return ra.NewFromConn(cc.conn), nil
}

// GetTaskAdmin returns TaskAdmin to add tasks on rbd images.
func (cc *clusterConnection) GetTaskAdmin() (*ra.TaskAdmin, error) {
	rbdAdmin, err := cc.GetRBDAdmin()
	if err != nil {
		return nil, err
	}

	return rbdAdmin.Task(), nil
}

// GetNFSAdmin returns an Admin type that can be used to interact with the
// NFS-cluster that is managed by Ceph.
func (cc *clusterConnection) GetNFSAdmin() (*nfs.Admin, error) {
	if cc.conn == nil {
		return nil, errors.New("cluster is not connected yet")
	}

	return nfs.NewFromConn(cc.conn), nil
}

// CleanupConnections stops the garbage collector and forcefully closes all
// pooled Ceph connections, regardless of whether they still have active
// users. It is meant for unclean shutdown paths (e.g. stuck gRPC restart)
// where the process is about to exit, in-flight operations cannot complete
// anyway, and lingering RADOS sessions would cause the cluster to blocklist
// the client IP.
//
// The cleanup runs in a separate goroutine bounded by cpCleanupTimeout:
// rados_shutdown can block indefinitely on the very unresponsive connection
// that triggered this call, and the caller is about to exit the process, so
// closing sessions is best-effort and must never wedge. It returns true when
// all connections were closed within the timeout, false otherwise.
func CleanupConnections() bool {
	done := make(chan struct{})
	go func() {
		defer close(done)

		connPool.timer.Stop()
		connPool.lock.Lock()
		defer connPool.lock.Unlock()

		for key, ce := range connPool.conns {
			ce.destroy()
			delete(connPool.conns, key)
		}
	}()

	select {
	case <-done:
		return true
	case <-time.After(cpCleanupTimeout):
		return false
	}
}

// GetAddrs returns the addresses of the RADOS session,
// suitable for blocklisting.
func (cc *clusterConnection) GetAddrs() (string, error) {
	if cc.conn == nil {
		return "", errors.New("cluster is not connected yet")
	}

	return cc.conn.GetAddrs()
}
