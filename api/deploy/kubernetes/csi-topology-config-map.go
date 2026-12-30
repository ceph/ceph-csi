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

package kubernetes

import (
	corev1 "k8s.io/api/core/v1"
)

// TopologyConfig is the content of topology.json in the topology ConfigMap.
type TopologyConfig struct {
	TopologyGroups []TopologyGroup `json:"topologyGroups"`
}

// TopologyGroup lists the candidate clusters for a StorageClass.
type TopologyGroup struct {
	Name    string           `json:"name"`
	Members []TopologyMember `json:"members"`
}

// TopologyMember references a cluster in the CSI configuration.
type TopologyMember struct {
	ClusterID string `json:"clusterID"`
	// Each map describes one accessible topology. All labels within a map
	// must match. Keys omit the driver's topology prefix.
	TopologyDomainLabels []map[string]string `json:"topologyDomainLabels"`
	// Pool and DataPool override the StorageClass defaults for this cluster.
	Pool     string `json:"pool,omitempty"`
	DataPool string `json:"dataPool,omitempty"`
	// Controller and node credentials are separate, namespaced references.
	ProvisionerSecretRef *corev1.SecretReference `json:"provisionerSecretRef,omitempty"`
	NodeStageSecretRef   *corev1.SecretReference `json:"nodeStageSecretRef,omitempty"`
}
