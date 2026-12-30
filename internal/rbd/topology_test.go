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

func TestValidateTopologyVolume(t *testing.T) {
	t.Parallel()
	driver := csicommon.NewCSIDriver("rbd.csi.ceph.com", "v1", "node", "default", false)
	driver.AddControllerServiceCapabilities([]csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	})
	cs := &ControllerServer{DefaultControllerServer: csicommon.NewDefaultControllerServer(driver)}
	req := &csi.CreateVolumeRequest{
		Name:               "pvc-1",
		VolumeCapabilities: []*csi.VolumeCapability{{}},
	}
	for _, params := range []map[string]string{
		{"pool": "default"},
		{"topologyGroup": ""},
		{"topologyGroup": "zones", "clusterID": "a", "pool": "default"},
		{"topologyGroup": "zones", "topologyConstrainedPools": "[]"},
	} {
		req.Parameters = params
		require.Equal(t, codes.InvalidArgument, status.Code(cs.validateVolumeReq(t.Context(), req)))
	}
	// A member can supply the pool after selection.
	req.Parameters = map[string]string{"topologyGroup": "zones"}
	require.NoError(t, cs.validateVolumeReq(t.Context(), req))
	_, err := cs.CreateVolume(t.Context(), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.ErrorContains(t, err, "WaitForFirstConsumer")

	req.Parameters = map[string]string{"clusterID": "legacy", "pool": "pool"}
	require.NoError(t, cs.validateVolumeReq(t.Context(), req))
	resolved, accessible, err := resolveVolumeTopology(req, driver.GetName())
	require.NoError(t, err)
	require.Same(t, req, resolved)
	require.Nil(t, accessible)
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestRBDTopologyPlacement(t *testing.T) {
	setupRBDTopology(t)
	const driver = "custom.rbd.csi.ceph.com"
	const zoneKey = "topology." + driver + "/zone"
	target := &csi.Topology{Segments: map[string]string{zoneKey: "zone-a"}}
	req := &csi.CreateVolumeRequest{
		Parameters:                map[string]string{"topologyGroup": "zones", "pool": "default", "dataPool": "data"},
		AccessibilityRequirements: &csi.TopologyRequirement{Preferred: []*csi.Topology{target}},
	}

	resolved, accessible, err := resolveVolumeTopology(req, driver)
	require.NoError(t, err)
	require.NotContains(t, req.GetParameters(), "clusterID")
	require.Empty(t, req.GetSecrets())
	require.Equal(t, "cluster-a", resolved.GetParameters()["clusterID"])
	require.Equal(t, "pool-a", resolved.GetParameters()["pool"])
	require.Equal(t, "data-a", resolved.GetParameters()["dataPool"])
	require.Equal(t, "controller-a", resolved.GetSecrets()["userID"])
	require.Len(t, accessible, 1)

	req.Secrets = map[string]string{"userID": "supplied"}
	resolved, _, err = resolveVolumeTopology(req, driver)
	require.NoError(t, err)
	require.Equal(t, "supplied", resolved.GetSecrets()["userID"])
	require.Equal(t, "pool-a", resolved.GetParameters()["pool"])
	require.Equal(t, "default", req.GetParameters()["pool"])
	require.NotContains(t, req.GetParameters(), util.ClusterIDKey)
	req.Secrets = nil

	target.Segments[zoneKey] = "zone-c"
	resolved, accessible, err = resolveVolumeTopology(req, driver)
	require.NoError(t, err)
	require.Equal(t, "controller-b", resolved.GetSecrets()["userID"])
	require.Equal(t, "default", resolved.GetParameters()["pool"])
	require.Equal(t, "data", resolved.GetParameters()["dataPool"])

	id := testRBDCSIID(t, "cluster-b", 1)
	vol := &rbdVolume{
		rbdImage:             rbdImage{VolID: id, Pool: "default", JournalPool: "default", RbdImageName: "image"},
		AccessibleTopologies: accessible,
	}
	resp, err := buildCreateVolumeResponse(t.Context(), resolved, vol)
	require.NoError(t, err)
	attrs := resp.GetVolume().GetVolumeContext()
	require.Equal(t, "cluster-b", attrs["clusterID"])
	require.NotContains(t, attrs, "userKey")
	zones := resp.GetVolume().GetAccessibleTopology()
	require.Len(t, zones, 2)
	require.Equal(t, "zone-b", zones[0].GetSegments()[zoneKey])
	require.Equal(t, "zone-c", zones[1].GetSegments()[zoneKey])

	stage := &csi.NodeStageVolumeRequest{VolumeId: id, VolumeContext: attrs}
	staged, err := resolveNodeStageRequest(stage)
	require.NoError(t, err)
	require.Equal(t, "node-b", staged.GetSecrets()["userID"])
	require.Empty(t, stage.GetSecrets())
	attrs["topologyGroup"] = "retired-group"
	staged, err = resolveNodeStageRequest(stage)
	require.NoError(t, err)
	require.Equal(t, "node-b", staged.GetSecrets()["userID"])
	attrs["clusterID"] = "cluster-a"
	_, err = resolveNodeStageRequest(stage)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	delete(req.GetParameters(), "pool")
	_, _, err = resolveVolumeTopology(req, driver)
	require.ErrorContains(t, err, "missing pool")
}

func TestValidateSourceCluster(t *testing.T) {
	t.Parallel()
	id := testRBDCSIID(t, "cluster-a", 1)
	for _, source := range []*csi.VolumeContentSource{
		{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: id}}},
		{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: id}}},
	} {
		require.NoError(t, validateSourceCluster(source, "cluster-a"))
		err := validateSourceCluster(source, "cluster-b")
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "cluster-a")
		require.ErrorContains(t, err, "cluster-b")
	}
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestRBDTopologyCredentials(t *testing.T) {
	setupRBDTopology(t)
	id := testRBDCSIID(t, "cluster-a", 1)
	secrets, err := resolveSecretsForID(nil, id)
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])

	params, snapSecrets, err := resolveSnapshotParameters(t.Context(), nil, nil, []string{id})
	require.NoError(t, err)
	require.Equal(t, "cluster-a", params["clusterID"])
	require.Equal(t, secrets, snapSecrets)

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
	_, snapSecrets, err = resolveSnapshotParameters(t.Context(), params, supplied, []string{id})
	require.NoError(t, err)
	require.Equal(t, supplied, snapSecrets)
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
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
	})
	cs := &ControllerServer{DefaultControllerServer: csicommon.NewDefaultControllerServer(driver)}
	id := testRBDCSIID(t, "cluster-a", 1)

	del := &csi.DeleteVolumeRequest{VolumeId: id}
	_, err := cs.DeleteVolume(t.Context(), del)
	require.ErrorContains(t, err, "missing key field 'userKey'")
	require.Nil(t, del.GetSecrets())

	snap := &csi.CreateSnapshotRequest{
		Name:           "snapshot",
		SourceVolumeId: id,
		Parameters:     map[string]string{util.TopologyGroupKey: "zones"},
	}
	_, err = cs.CreateSnapshot(t.Context(), snap)
	require.ErrorContains(t, err, "missing key field 'userKey'")
	require.Nil(t, snap.GetSecrets())
	require.Equal(t, map[string]string{util.TopologyGroupKey: "zones"}, snap.GetParameters())

	// With supplied credentials only the parameters need to change.
	snap.Secrets = map[string]string{"userID": "supplied"}
	_, err = cs.CreateSnapshot(t.Context(), snap)
	require.ErrorContains(t, err, "missing key field 'userKey'")
	require.Equal(t, "supplied", snap.GetSecrets()["userID"])
	require.Equal(t, map[string]string{util.TopologyGroupKey: "zones"}, snap.GetParameters())
}

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestLegacyVolumeSharingTopologyCluster(t *testing.T) {
	setupRBDTopology(t)
	const cluster = "cluster-a"
	id := testRBDCSIID(t, cluster, 1)
	class := map[string]string{util.ClusterIDKey: cluster, "pool": "default"}
	supplied := map[string]string{"userID": "legacy"}

	// With no request credentials, ID-only operations use the cluster reference.
	secrets, err := resolveSecretsForID(map[string]string{}, id)
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])
	_, secrets, err = resolveSnapshotParameters(t.Context(), class, nil, []string{id})
	require.NoError(t, err)
	require.Equal(t, "controller-a", secrets["userID"])

	getTopologySecret = func(_, _ string) (map[string]string, error) {
		t.Fatal("unexpected lookup of cluster credentials")

		return nil, nil
	}
	secrets, err = resolveSecretsForID(supplied, id)
	require.NoError(t, err)
	require.Equal(t, supplied, secrets)
	params, secrets, err := resolveSnapshotParameters(t.Context(), class, supplied, []string{id})
	require.NoError(t, err)
	require.Equal(t, class, params)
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

//nolint:paralleltest // setupRBDTopology replaces config paths and the Secret reader
func TestTopologyCreateRequiresStageReference(t *testing.T) {
	setupRBDTopology(t)
	const config = `{"topologyGroups":[{"name":"zones","members":[{
		"clusterID":"cluster-a","topologyDomainLabels":[{"zone":"a"}],
		"provisionerSecretRef":{"name":"controller-a","namespace":"csi"}
	}]}]}`
	require.NoError(t, os.WriteFile(util.TopologyConfigFile, []byte(config), 0o600))
	getTopologySecret = func(_, _ string) (map[string]string, error) {
		t.Fatal("check references before reading any credentials")

		return nil, nil
	}
	req := &csi.CreateVolumeRequest{
		Parameters: map[string]string{util.TopologyGroupKey: "zones", "pool": "pool-a"},
		AccessibilityRequirements: &csi.TopologyRequirement{
			Preferred: []*csi.Topology{{Segments: map[string]string{"zone": "a"}}},
		},
	}
	_, _, err := resolveVolumeTopology(req, "rbd.csi.ceph.com")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "node-stage")

	req.Secrets = map[string]string{"userID": "sidecar"}
	_, _, err = resolveVolumeTopology(req, "rbd.csi.ceph.com")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "node-stage")
}
