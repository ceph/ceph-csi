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
