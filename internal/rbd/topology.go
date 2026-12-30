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
	"context"
	"maps"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/k8s"
)

// validateTopologyGroup checks the mutually exclusive placement options when
// the class specifies topologyGroup.
func validateTopologyGroup(parameters map[string]string) error {
	if parameters[util.TopologyGroupKey] == "" {
		return status.Error(codes.InvalidArgument, "topologyGroup cannot be empty")
	}
	if _, ok := parameters[util.ClusterIDKey]; ok {
		return status.Error(codes.InvalidArgument, "cannot specify both clusterID and topologyGroup")
	}
	if _, ok := parameters["topologyConstrainedPools"]; ok {
		return status.Error(codes.InvalidArgument, "cannot combine topologyGroup with topologyConstrainedPools")
	}

	return nil
}

func sourceClusterID(id string) (string, error) {
	var vi util.CSIIdentifier
	if err := vi.DecomposeCSIID(id); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "failed to decode CSI ID: %v", err)
	}
	if vi.ClusterID == "" {
		return "", status.Error(codes.InvalidArgument, "missing clusterID in CSI ID")
	}

	return vi.ClusterID, nil
}

// Check the source before opening a connection with the target cluster's credentials.
func validateSourceCluster(source *csi.VolumeContentSource, clusterID string) error {
	if source == nil {
		return nil
	}
	id := source.GetVolume().GetVolumeId()
	if source.GetSnapshot() != nil {
		id = source.GetSnapshot().GetSnapshotId()
	}
	sourceCluster, err := sourceClusterID(id)
	if err != nil {
		return err
	}
	if sourceCluster != clusterID {
		return status.Errorf(codes.InvalidArgument,
			"source is in cluster %q, requested topology selects cluster %q", sourceCluster, clusterID)
	}

	return nil
}

// resolveVolumeTopology converts the selected member into a concrete RBD
// request so that KMS, journaling and the PV all use the same cluster and pools.
func resolveVolumeTopology(
	req *csi.CreateVolumeRequest,
	driverName string,
) (*csi.CreateVolumeRequest, []*csi.Topology, error) {
	group, ok := req.GetParameters()[util.TopologyGroupKey]
	if !ok {
		return req, nil, nil
	}

	member, accessible, err := util.SelectClusterByTopology(group, driverName, req.GetAccessibilityRequirements())
	if err != nil {
		return nil, nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err = validateSourceCluster(req.GetVolumeContentSource(), member.ClusterID); err != nil {
		return nil, nil, err
	}

	resolved := proto.CloneOf(req)
	resolved.Parameters[util.ClusterIDKey] = member.ClusterID
	if member.Pool != "" {
		resolved.Parameters["pool"] = member.Pool
	}
	if member.DataPool != "" {
		resolved.Parameters["dataPool"] = member.DataPool
	}
	if resolved.GetParameters()["pool"] == "" {
		return nil, nil, status.Errorf(codes.InvalidArgument, "missing pool for cluster %q", member.ClusterID)
	}

	// Credentials supplied for CreateVolume do not cover NodeStageVolume.
	// Only the node plugin reads the node-stage Secret.
	if member.NodeStageSecretRef == nil {
		return nil, nil, status.Errorf(codes.FailedPrecondition,
			"missing node-stage secret reference for cluster %q", member.ClusterID)
	}
	if len(req.GetSecrets()) == 0 {
		resolved.Secrets, err = readTopologySecret(member.ProvisionerSecretRef, member.ClusterID, false)
		if err != nil {
			return nil, nil, err
		}
	}

	return resolved, accessible, nil
}

// snapshotSourceClusterID checks all sources before using any credentials or
// opening a connection. A single RBD group cannot span Ceph clusters.
func snapshotSourceClusterID(sourceIDs []string) (string, error) {
	if len(sourceIDs) == 0 {
		return "", status.Error(codes.InvalidArgument, "volume group snapshot requires at least one source volume")
	}

	var clusterID string
	for i, id := range sourceIDs {
		sourceCluster, err := sourceClusterID(id)
		if err != nil {
			return "", err
		}
		if i > 0 && sourceCluster != clusterID {
			return "", status.Errorf(codes.InvalidArgument,
				"volume group snapshot sources must belong to one cluster, got %q and %q",
				clusterID, sourceCluster)
		}
		clusterID = sourceCluster
	}

	return clusterID, nil
}

// resolveSnapshotTopology returns the pool override and credentials for the source cluster.
func resolveSnapshotTopology(
	params, secrets map[string]string,
	clusterID string,
) (string, map[string]string, error) {
	if err := validateTopologyGroup(params); err != nil {
		return "", nil, err
	}
	member, err := util.GetTopologyMember(params[util.TopologyGroupKey], clusterID)
	if err != nil {
		return "", nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(secrets) == 0 {
		secrets, err = readTopologySecret(member.ProvisionerSecretRef, clusterID, false)
		if err != nil {
			return "", nil, err
		}
	}

	return member.Pool, secrets, nil
}

// resolveSnapshotParameters validates the source cluster against the snapshot
// class and resolves credentials without modifying the request.
func resolveSnapshotParameters(
	ctx context.Context,
	params, secrets map[string]string,
	sourceIDs []string,
) (map[string]string, map[string]string, error) {
	clusterID, err := snapshotSourceClusterID(sourceIDs)
	if err != nil {
		return nil, nil, err
	}
	_, hasGroup := params[util.TopologyGroupKey]
	var pool string
	if hasGroup {
		pool, secrets, err = resolveSnapshotTopology(params, secrets, clusterID)
		if err != nil {
			return nil, nil, err
		}
	} else if id, ok := params[util.ClusterIDKey]; ok && id != clusterID {
		// A single-cluster class can point to the local cluster after a
		// failover, while the source ID still names the original cluster.
		mapped, err := util.GetMappedClusterID(ctx, clusterID)
		if err != nil {
			return nil, nil, status.Error(codes.Internal, err.Error())
		}
		if id != mapped {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"snapshot class clusterID %q does not match source cluster %q", id, clusterID)
		}
		clusterID = mapped
	}

	if !hasGroup && len(secrets) == 0 {
		secrets, err = topologySecretsForCluster(clusterID, false)
		if err != nil {
			return nil, nil, err
		}
	}
	if params[util.ClusterIDKey] == clusterID {
		return params, secrets, nil
	}

	resolved := make(map[string]string, len(params)+1)
	maps.Copy(resolved, params)
	delete(resolved, util.TopologyGroupKey)
	resolved[util.ClusterIDKey] = clusterID
	if pool != "" {
		resolved["pool"] = pool
	}

	return resolved, secrets, nil
}

// resolveSecretsForID uses request credentials first so legacy IDs can bypass
// CSI ID decoding. ID-only controller requests carry no StorageClass information.
func resolveSecretsForID(secrets map[string]string, id string) (map[string]string, error) {
	if len(secrets) != 0 {
		return secrets, nil
	}
	clusterID, err := sourceClusterID(id)
	if err != nil {
		return nil, err
	}

	return topologySecretsForCluster(clusterID, false)
}

// resolveNodeStageRequest fills in the node credentials before the common
// stage validator checks them. The volume ID is authoritative for placement.
func resolveNodeStageRequest(req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeRequest, error) {
	attributes := req.GetVolumeContext()
	if len(req.GetSecrets()) != 0 || attributes[util.TopologyGroupKey] == "" {
		return req, nil
	}

	clusterID, err := sourceClusterID(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if clusterID != attributes[util.ClusterIDKey] {
		return nil, status.Error(codes.InvalidArgument, "volume context clusterID does not match volume ID")
	}
	resolved := proto.CloneOf(req)
	resolved.Secrets, err = topologySecretsForCluster(clusterID, true)
	if err != nil {
		return nil, err
	}

	return resolved, nil
}

// getTopologySecret is replaced by unit tests to avoid a Kubernetes dependency.
var getTopologySecret = k8s.GetSecret

func topologySecretsForCluster(clusterID string, nodeStage bool) (map[string]string, error) {
	ref, err := util.GetTopologySecretRef(clusterID, nodeStage)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}

	return readTopologySecret(ref, clusterID, nodeStage)
}

func readTopologySecret(
	ref *corev1.SecretReference, clusterID string, nodeStage bool,
) (map[string]string, error) {
	role := "provisioner"
	if nodeStage {
		role = "node-stage"
	}
	if ref == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"missing %s secret reference for cluster %q", role, clusterID)
	}

	secrets, err := getTopologySecret(ref.Name, ref.Namespace)
	if err != nil {
		code := codes.Internal
		switch {
		case apierrors.IsForbidden(err):
			code = codes.PermissionDenied
		case apierrors.IsNotFound(err):
			// NotFound on a delete RPC would imply the volume itself was gone.
			code = codes.FailedPrecondition
		}

		return nil, status.Errorf(code, "failed to read %s secret for cluster %q: %v", role, clusterID, err)
	}
	if len(secrets) == 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "empty %s secret for cluster %q", role, clusterID)
	}

	return secrets, nil
}
