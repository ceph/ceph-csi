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
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	"github.com/ceph/ceph-csi/internal/util"
)

func testRBDCSIID(t *testing.T, clusterID string, poolID int64) string {
	t.Helper()

	id, err := (util.CSIIdentifier{
		ClusterID:  clusterID,
		LocationID: poolID,
		ObjectUUID: uuid.NewString(),
	}).ComposeCSIID()
	require.NoError(t, err)

	return id
}

func setupRBDTopology(t *testing.T) {
	t.Helper()
	cfg, topology, get := util.CsiConfigFile, util.TopologyConfigFile, getTopologySecret
	t.Cleanup(func() {
		util.CsiConfigFile, util.TopologyConfigFile, getTopologySecret = cfg, topology, get
	})

	dir := t.TempDir()
	util.CsiConfigFile = filepath.Join(dir, "config.json")
	util.TopologyConfigFile = filepath.Join(dir, "topology.json")
	const clusters = `[{"clusterID":"cluster-a","monitors":["mon-a"]},{"clusterID":"cluster-b","monitors":["mon-b"]}]`
	const groups = `{"topologyGroups":[{"name":"zones","members":[
		{"clusterID":"cluster-a","pool":"pool-a","dataPool":"data-a","topologyDomainLabels":[{"zone":"zone-a"}],
		 "provisionerSecretRef":{"name":"controller-a","namespace":"csi"},
		 "nodeStageSecretRef":{"name":"node-a","namespace":"csi"}},
		{"clusterID":"cluster-b","topologyDomainLabels":[{"zone":"zone-b"},{"zone":"zone-c"}],
		 "provisionerSecretRef":{"name":"controller-b","namespace":"csi"},
		 "nodeStageSecretRef":{"name":"node-b","namespace":"csi"}}
	]}]}`
	require.NoError(t, os.WriteFile(util.CsiConfigFile, []byte(clusters), 0o600))
	require.NoError(t, os.WriteFile(util.TopologyConfigFile, []byte(groups), 0o600))
	getTopologySecret = func(name, namespace string) (map[string]string, error) {
		require.Equal(t, "csi", namespace)

		return map[string]string{"userID": name, "userKey": "key"}, nil
	}
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestRBDTopologyCredentials(t *testing.T) {
	setupRBDTopology(t)
	id := testRBDCSIID(t, "cluster-a", 1)
	secrets, err := resolveSecretsForID(nil, id)
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])

	// Never fall back to the controller's credentials on the node.
	_, err = readTopologySecret(nil, "cluster-a", true)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	getTopologySecret = func(name, namespace string) (map[string]string, error) {
		return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, name, errors.New("denied"))
	}
	secrets, err = resolveSecretsForID(nil, id)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.ErrorContains(t, err, "denied")
	require.Nil(t, secrets)

	// Sidecar secrets do not depend on the topology ConfigMap or CSI ID format.
	supplied := map[string]string{"userID": "legacy"}
	util.TopologyConfigFile = filepath.Join(t.TempDir(), "missing")
	secrets, err = resolveSecretsForID(supplied, "legacy-id")
	require.NoError(t, err)
	require.Equal(t, supplied, secrets)
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestTopologyCredentialsLeaveRequestUnchanged(t *testing.T) {
	setupRBDTopology(t)
	// Stop at credential validation, before opening a Ceph connection.
	getTopologySecret = func(name, _ string) (map[string]string, error) {
		return map[string]string{"userID": name}, nil
	}
	driver := csicommon.NewCSIDriver("rbd.csi.ceph.com", "v1", "node", "default", false)
	driver.AddControllerServiceCapabilities([]csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	})
	cs := &ControllerServer{DefaultControllerServer: csicommon.NewDefaultControllerServer(driver)}
	id := testRBDCSIID(t, "cluster-a", 1)

	del := &csi.DeleteVolumeRequest{VolumeId: id}
	_, err := cs.DeleteVolume(t.Context(), del)
	require.ErrorContains(t, err, "missing key field 'userKey'")
	require.Nil(t, del.GetSecrets())
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestLegacyVolumeSharingTopologyCluster(t *testing.T) {
	setupRBDTopology(t)
	const cluster = "cluster-a"
	id := testRBDCSIID(t, cluster, 1)
	supplied := map[string]string{"userID": "legacy"}

	// With no request credentials, ID-only operations use the cluster reference.
	secrets, err := resolveSecretsForID(map[string]string{}, id)
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])

	getTopologySecret = func(_, _ string) (map[string]string, error) {
		t.Fatal("unexpected lookup of cluster credentials")

		return nil, nil
	}
	secrets, err = resolveSecretsForID(supplied, id)
	require.NoError(t, err)
	require.Equal(t, supplied, secrets)

	// NodeStage has the volume context, so only topology classes opt in.
	stage := &csi.NodeStageVolumeRequest{
		VolumeId: id, VolumeContext: map[string]string{util.ClusterIDKey: cluster},
	}
	unchanged, err := resolveNodeStageRequest(stage)
	require.NoError(t, err)
	require.Same(t, stage, unchanged)
	stage.VolumeContext[util.TopologyGroupKey] = "zones"
	stage.Secrets = supplied
	unchanged, err = resolveNodeStageRequest(stage)
	require.NoError(t, err)
	require.Same(t, stage, unchanged)
}
