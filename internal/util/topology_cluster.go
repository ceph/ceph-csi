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

package util

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"github.com/ceph/ceph-csi/api/deploy/kubernetes"
)

// TopologyGroupKey is the StorageClass parameter that selects a group of Ceph clusters.
const TopologyGroupKey = "topologyGroup"

// TopologyConfigFile is the path to the topology ConfigMap mounted by the driver.
var TopologyConfigFile = "/etc/ceph-csi-topology/topology.json"

func readTopologyFile(path string, dest any) error {
	// #nosec G304 -- both paths come from driver flags.
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read configuration: %w", err)
	}
	if err = json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("failed to parse %q: %w", path, err)
	}

	return nil
}

// Decode placement only for the requested group. A volume ID remains usable
// even if the group's placement rules have changed since provisioning.
type topologyConfig struct {
	Groups []json.RawMessage `json:"topologyGroups"`
}

// Keep the credential fields separate so a bad reference for an unrelated
// role cannot block access to an existing volume.
type topologySecretRefs struct {
	ClusterID   string          `json:"clusterID"`
	Provisioner json.RawMessage `json:"provisionerSecretRef"`
	NodeStage   json.RawMessage `json:"nodeStageSecretRef"`
}

func readTopologyConfig() (*topologyConfig, error) {
	var config topologyConfig
	if err := readTopologyFile(TopologyConfigFile, &config); err != nil {
		return nil, err
	}
	if len(config.Groups) == 0 {
		return nil, errors.New("topology configuration contains no groups")
	}

	return &config, nil
}

func (config *topologyConfig) members(group string) ([]kubernetes.TopologyMember, error) {
	if group == "" {
		return nil, errors.New("missing topologyGroup")
	}

	var clusters []kubernetes.ClusterInfo
	if err := readTopologyFile(CsiConfigFile, &clusters); err != nil {
		return nil, err
	}
	clusterIDs := sets.New[string]()
	for i := range clusters {
		clusterIDs.Insert(clusters[i].ClusterID)
	}

	var members []kubernetes.TopologyMember
	for _, raw := range config.Groups {
		var header struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &header); err != nil || header.Name != group {
			continue
		}
		if members != nil {
			return nil, fmt.Errorf("duplicate topologyGroup name %q", group)
		}
		var g kubernetes.TopologyGroup
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, fmt.Errorf("failed to parse topologyGroup %q: %w", group, err)
		}
		if len(g.Members) == 0 {
			return nil, fmt.Errorf("topologyGroup %q has no members", g.Name)
		}
		members = g.Members
		seen := sets.New[string]()
		for i := range members {
			member := &members[i]
			if seen.Has(member.ClusterID) {
				return nil, fmt.Errorf("duplicate clusterID %q in topologyGroup %q", member.ClusterID, g.Name)
			}
			seen.Insert(member.ClusterID)
			if err := validateTopologyMember(member, clusterIDs); err != nil {
				return nil, fmt.Errorf("topologyGroup %q, clusterID %q: %w", g.Name, member.ClusterID, err)
			}
		}
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("topologyGroup %q not found in %q", group, TopologyConfigFile)
	}

	return members, nil
}

func validateTopologyMember(member *kubernetes.TopologyMember, clusterIDs sets.Set[string]) error {
	if member.ClusterID == "" {
		return errors.New("missing clusterID")
	}
	if !clusterIDs.Has(member.ClusterID) {
		return fmt.Errorf("%w in %q", ErrConfigNotFound, CsiConfigFile)
	}
	if len(member.TopologyDomainLabels) == 0 {
		return errors.New("missing topologyDomainLabels")
	}
	for _, labels := range member.TopologyDomainLabels {
		if len(labels) == 0 {
			return errors.New("empty topology domain")
		}
		for key, value := range labels {
			if strings.ContainsRune(key, keySeparator) || len(content.IsLabelKey(key)) != 0 {
				return fmt.Errorf("expected an unprefixed topology label name, got %q", key)
			}
			if value == "" || len(content.IsLabelValue(value)) != 0 {
				return fmt.Errorf("invalid value %q for topology label %q", value, key)
			}
		}
	}

	return nil
}

// GetTopologySecretRef looks up the credentials for an existing volume or
// snapshot by its encoded cluster ID, independent of current placement rules.
func GetTopologySecretRef(clusterID string, nodeStage bool) (*corev1.SecretReference, error) {
	if clusterID == "" {
		return nil, errors.New("missing clusterID")
	}
	config, err := readTopologyConfig()
	if err != nil {
		return nil, err
	}

	ref, err := config.secretRef(clusterID, nodeStage)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		role := "provisioner"
		if nodeStage {
			role = "node-stage"
		}

		return nil, fmt.Errorf("missing %s secret reference for cluster %q", role, clusterID)
	}

	return ref, nil
}

// secretRef checks one role across all memberships. A nil reference lets a
// caller with its own credentials proceed if every membership omits the role.
func (config *topologyConfig) secretRef(clusterID string, nodeStage bool) (*corev1.SecretReference, error) {
	var selected *corev1.SecretReference
	found := false
	for _, rawGroup := range config.Groups {
		var group struct {
			Members []json.RawMessage `json:"members"`
		}
		if err := json.Unmarshal(rawGroup, &group); err != nil {
			continue
		}
		for _, raw := range group.Members {
			var member topologySecretRefs
			// Only members with a matching string ID can authorize a reference.
			if err := json.Unmarshal(raw, &member); err != nil || member.ClusterID != clusterID {
				continue
			}

			data, role := member.Provisioner, "provisionerSecretRef"
			if nodeStage {
				data, role = member.NodeStage, "nodeStageSecretRef"
			}
			ref, err := decodeTopologySecretRef(data)
			if err != nil {
				return nil, fmt.Errorf("invalid %s for cluster %q: %w", role, clusterID, err)
			}
			if found && !ptr.Equal(selected, ref) {
				return nil, fmt.Errorf("ambiguous %s for cluster %q across topology groups", role, clusterID)
			}
			selected, found = ref, true
		}
	}
	if !found {
		return nil, fmt.Errorf("%w %q in topology configuration", ErrConfigNotFound, clusterID)
	}

	return selected, nil
}

func decodeTopologySecretRef(data json.RawMessage) (*corev1.SecretReference, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var ref *corev1.SecretReference
	if err := json.Unmarshal(data, &ref); err != nil {
		return nil, err
	}
	if ref != nil && (ref.Name == "" || ref.Namespace == "") {
		return nil, errors.New("both name and namespace are required")
	}

	return ref, nil
}

// GetTopologyMember checks snapshot group membership and resolves the pool.
// Only the provisioner reference is needed for snapshot operations.
func GetTopologyMember(group, clusterID string) (*kubernetes.TopologyMember, error) {
	config, err := readTopologyConfig()
	if err != nil {
		return nil, err
	}
	members, err := config.members(group)
	if err != nil {
		return nil, err
	}

	for i := range members {
		if members[i].ClusterID == clusterID {
			if _, err = config.secretRef(clusterID, false); err != nil {
				return nil, err
			}

			return &members[i], nil
		}
	}

	return nil, fmt.Errorf("%w %q in topology configuration (group %q)", ErrConfigNotFound, clusterID, group)
}

// SelectClusterByTopology selects a unique member and returns every topology
// that can access it, using the same driver prefix as NodeGetInfo.
func SelectClusterByTopology(
	group, driverName string,
	req *csi.TopologyRequirement,
) (*kubernetes.TopologyMember, []*csi.Topology, error) {
	if group == "" {
		return nil, nil, errors.New("missing topologyGroup")
	}

	// With delayed binding only the first preference identifies the selected
	// node. Falling through to a later one could strand the Pod in another zone.
	var target *csi.Topology
	switch {
	case len(req.GetPreferred()) > 0:
		target = req.GetPreferred()[0]
	case len(req.GetRequisite()) == 1:
		target = req.GetRequisite()[0]
	}
	if len(target.GetSegments()) == 0 {
		return nil, nil, errors.New("topologyGroup requires volumeBindingMode WaitForFirstConsumer and a selected topology")
	}

	config, err := readTopologyConfig()
	if err != nil {
		return nil, nil, err
	}
	members, err := config.members(group)
	if err != nil {
		return nil, nil, err
	}
	domains := extractDomainsFromlabels(target)
	if len(domains) != len(target.GetSegments()) {
		return nil, nil, fmt.Errorf("duplicate topology domain in %v", target.GetSegments())
	}
	var selected *kubernetes.TopologyMember
	for i := range members {
		if !matchesClusterTopology(members[i].TopologyDomainLabels, domains) {
			continue
		}
		if selected != nil {
			return nil, nil, fmt.Errorf("topologyGroup %q matches multiple clusters %q and %q for topology %v",
				group, selected.ClusterID, members[i].ClusterID, domains)
		}
		selected = &members[i]
	}
	if selected == nil {
		return nil, nil, fmt.Errorf("no Ceph cluster with topologyGroup %q serves topology %v", group, domains)
	}
	// Reject conflicts before creating a volume that subsequent ID-only
	// operations could not access. Use the same configuration snapshot.
	for _, nodeStage := range []bool{false, true} {
		if _, err = config.secretRef(selected.ClusterID, nodeStage); err != nil {
			return nil, nil, err
		}
	}

	prefix := strings.ToLower("topology."+driverName) + "/"
	accessible := make([]*csi.Topology, 0, len(selected.TopologyDomainLabels))
	for _, labels := range selected.TopologyDomainLabels {
		segments := make(map[string]string, len(labels))
		for key, value := range labels {
			segments[prefix+key] = value
		}
		accessible = append(accessible, &csi.Topology{Segments: segments})
	}

	return selected, accessible, nil
}

func matchesClusterTopology(alternatives []map[string]string, domains map[string]string) bool {
	for _, labels := range alternatives {
		match := true
		for key, value := range labels {
			if domains[key] != value {
				match = false

				break
			}
		}
		if match {
			return true
		}
	}

	return false
}
