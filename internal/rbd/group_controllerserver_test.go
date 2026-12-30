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

package rbd

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ceph/ceph-csi/internal/util"
)

func TestGroupSnapshotClusterID(t *testing.T) {
	t.Parallel()

	a := testRBDCSIID(t, "cluster-a", 1)
	b := testRBDCSIID(t, "cluster-b", 1)
	otherPool := testRBDCSIID(t, "cluster-a", 2)

	clusterID, err := snapshotSourceClusterID([]string{a, otherPool})
	require.NoError(t, err)
	require.Equal(t, "cluster-a", clusterID)

	_, err = snapshotSourceClusterID(nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = snapshotSourceClusterID([]string{a, "invalid"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = snapshotSourceClusterID([]string{a, otherPool, b})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "cluster-a")
	require.ErrorContains(t, err, "cluster-b")
}

//nolint:paralleltest // setupRBDTopology changes process-wide config paths
func TestResolveGroupSnapshotRequest(t *testing.T) {
	setupRBDTopology(t)

	tests := []struct {
		name       string
		clusterID  string
		parameters map[string]string
		wantPool   string
	}{
		{
			name:       "single-cluster class",
			clusterID:  "cluster-a",
			parameters: map[string]string{"clusterID": "cluster-a", "pool": "default"},
			wantPool:   "default",
		},
		{
			name:       "pool override from group member",
			clusterID:  "cluster-a",
			parameters: map[string]string{"topologyGroup": "zones", "pool": "default"},
			wantPool:   "pool-a",
		},
		{
			name:       "class pool when member has no override",
			clusterID:  "cluster-b",
			parameters: map[string]string{"topologyGroup": "zones", "pool": "default"},
			wantPool:   "default",
		},
		{
			name:       "source cluster conflicts with class",
			clusterID:  "cluster-a",
			parameters: map[string]string{"clusterID": "cluster-b", "pool": "default"},
		},
		{
			name:       "both selectors set",
			clusterID:  "cluster-a",
			parameters: map[string]string{"topologyGroup": "zones", "clusterID": "cluster-a"},
		},
		{
			name:       "source cluster outside group",
			clusterID:  "cluster-x",
			parameters: map[string]string{"topologyGroup": "zones", "pool": "default"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ids := []string{testRBDCSIID(t, tt.clusterID, 1)}
			supplied := map[string]string{"userID": "provisioner"}
			class := maps.Clone(tt.parameters)
			params, secrets, err := resolveSnapshotParameters(t.Context(), class, supplied, ids)
			require.Equal(t, tt.parameters, class)
			if tt.wantPool == "" {
				require.Equal(t, codes.InvalidArgument, status.Code(err))

				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.clusterID, params[util.ClusterIDKey])
			require.Equal(t, tt.wantPool, params["pool"])
			require.NotContains(t, params, util.TopologyGroupKey)
			require.Equal(t, supplied, secrets)
		})
	}
}

//nolint:paralleltest // setupRBDTopology changes process-wide config paths
func TestTopologyGroupSnapshotSecrets(t *testing.T) {
	setupRBDTopology(t)
	ids := []string{testRBDCSIID(t, "cluster-a", 1), testRBDCSIID(t, "cluster-a", 2)}
	class := map[string]string{util.TopologyGroupKey: "zones"}
	params, secrets, err := resolveSnapshotParameters(t.Context(), class, nil, ids)
	require.NoError(t, err)
	require.Equal(t, "cluster-a", params[util.ClusterIDKey])
	require.Equal(t, "pool-a", params["pool"])
	require.Equal(t, "controller-a", secrets["userID"])
	require.Equal(t, map[string]string{util.TopologyGroupKey: "zones"}, class)

	// A class without topologyGroup can also resolve credentials by cluster ID.
	_, secrets, err = resolveSnapshotParameters(t.Context(), nil, nil, ids)
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])

	ids[1] = testRBDCSIID(t, "cluster-b", 1)
	_, secrets, err = resolveSnapshotParameters(t.Context(), class, nil, ids)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, secrets)
}
