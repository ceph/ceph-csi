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

package journal

import (
	"errors"
	"testing"

	"github.com/ceph/go-ceph/rados"
)

type fakeClusterConnection struct {
	destroyCalls int
}

func (c *fakeClusterConnection) GetIoctx(string) (*rados.IOContext, error) {
	return nil, errors.New("unexpected GetIoctx call")
}

func (c *fakeClusterConnection) Destroy() {
	c.destroyCalls++
}

func TestConnectionDestroy(t *testing.T) {
	clusterConn := &fakeClusterConnection{}

	conn := &Connection{
		monitors: "127.0.0.1",
		conn:     clusterConn,
	}

	conn.Destroy()

	if clusterConn.destroyCalls != 1 {
		t.Fatalf("expected Destroy to be called once, got %d", clusterConn.destroyCalls)
	}

	if conn.conn != nil {
		t.Fatal("expected cluster connection to be nil after Destroy")
	}

	if conn.monitors != "" {
		t.Fatal("expected monitors to be cleared after Destroy")
	}

	conn.Destroy()

	if clusterConn.destroyCalls != 1 {
		t.Errorf("expected repeated Destroy not to release connection again, got %d calls",
			clusterConn.destroyCalls)
	}
}
