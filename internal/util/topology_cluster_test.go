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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/require"
)

const testTopologyConfig = `{
  "topologyGroups": [
    {"name": "zones", "members": [
      {"clusterID": "a", "topologyDomainLabels": [{"region": "east", "zone": "a"}, {"zone": "c"}],
       "pool": "images", "dataPool": "data",
       "provisionerSecretRef": {"name": "controller-a", "namespace": "csi"},
       "nodeStageSecretRef": {"name": "node-a", "namespace": "csi"}},
      {"clusterID": "b", "topologyDomainLabels": [{"zone": "b"}]}
    ]},
    {"name": "other", "members": [
      {"clusterID": "b", "topologyDomainLabels": [{"zone": "a"}]}
    ]}
  ]
}`

func setupTopologyConfig(t *testing.T) {
	t.Helper()
	oldConfig, oldTopology := CsiConfigFile, TopologyConfigFile
	t.Cleanup(func() {
		CsiConfigFile, TopologyConfigFile = oldConfig, oldTopology
	})

	dir := t.TempDir()
	CsiConfigFile = filepath.Join(dir, "config.json")
	TopologyConfigFile = filepath.Join(dir, "topology.json")
	clusters := `[{"clusterID":"a","monitors":["mon-a"]},{"clusterID":"b","monitors":["mon-b"]}]`
	require.NoError(t, os.WriteFile(CsiConfigFile, []byte(clusters), 0o600))
}

//nolint:paralleltest // changes the package-level config paths
func TestSelectClusterByTopology(t *testing.T) {
	setupTopologyConfig(t)
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(testTopologyConfig), 0o600))
	const (
		driver = "rook-ceph.rbd.csi.ceph.com"
		prefix = "topology." + driver + "/"
	)
	a := &csi.Topology{Segments: map[string]string{prefix + "region": "east", prefix + "zone": "a"}}
	b := &csi.Topology{Segments: map[string]string{prefix + "zone": "b"}}
	c := &csi.Topology{Segments: map[string]string{prefix + "zone": "c"}}

	req := &csi.TopologyRequirement{Preferred: []*csi.Topology{a, b}}
	member, accessible, err := SelectClusterByTopology("zones", driver, req)
	require.NoError(t, err)
	require.Equal(t, "a", member.ClusterID)
	require.Equal(t, "images", member.Pool)
	require.Equal(t, "data", member.DataPool)
	require.Equal(t, "controller-a", member.ProvisionerSecretRef.Name)
	require.Equal(t, "node-a", member.NodeStageSecretRef.Name)
	require.Len(t, accessible, 2)
	require.Equal(t, a.GetSegments(), accessible[0].GetSegments())
	require.Equal(t, c.GetSegments(), accessible[1].GetSegments())

	// The same node belongs to a different cluster in another group.
	member, _, err = SelectClusterByTopology("other", driver, req)
	require.NoError(t, err)
	require.Equal(t, "b", member.ClusterID)

	// A single requisite can select the second alternative without a preferred entry.
	req = &csi.TopologyRequirement{Requisite: []*csi.Topology{c}}
	member, accessible, err = SelectClusterByTopology("zones", "rbd.csi.ceph.com", req)
	require.NoError(t, err)
	require.Equal(t, "a", member.ClusterID)
	require.Equal(t, "c", accessible[1].GetSegments()["topology.rbd.csi.ceph.com/zone"])

	_, _, err = SelectClusterByTopology("unknown", driver, req)
	require.ErrorContains(t, err, `topologyGroup "unknown" not found`)
	_, _, err = SelectClusterByTopology("", driver, req)
	require.ErrorContains(t, err, "missing topologyGroup")
}

//nolint:paralleltest // changes the package-level config paths
func TestSelectClusterByTopologyNoFallback(t *testing.T) {
	setupTopologyConfig(t)
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(testTopologyConfig), 0o600))
	available := &csi.Topology{Segments: map[string]string{"zone": "b"}}
	missing := &csi.Topology{Segments: map[string]string{"zone": "d"}}
	wrongRegion := &csi.Topology{Segments: map[string]string{"zone": "a", "region": "west"}}

	for _, req := range []*csi.TopologyRequirement{
		nil,
		{},
		{Requisite: []*csi.Topology{missing, available}},
		{Preferred: []*csi.Topology{{}}, Requisite: []*csi.Topology{available}},
	} {
		_, _, err := SelectClusterByTopology("zones", "rbd.csi.ceph.com", req)
		require.ErrorContains(t, err, "WaitForFirstConsumer")
	}

	// TC-11: the first preference has no matching cluster, but another zone does.
	for _, first := range []*csi.Topology{missing, wrongRegion} {
		req := &csi.TopologyRequirement{
			Preferred: []*csi.Topology{first, available},
			Requisite: []*csi.Topology{available},
		}
		_, _, err := SelectClusterByTopology("zones", "rbd.csi.ceph.com", req)
		require.ErrorContains(t, err, `no Ceph cluster with topologyGroup "zones"`)
		require.ErrorContains(t, err, "zone:"+first.GetSegments()["zone"])
	}
}

//nolint:paralleltest // changes the package-level config paths
func TestSelectClusterByTopologyAmbiguous(t *testing.T) {
	setupTopologyConfig(t)
	config := `{"topologyGroups":[{"name":"zones","members":[
		{"clusterID":"a","topologyDomainLabels":[{"zone":"a"}]},
		{"clusterID":"b","topologyDomainLabels":[{"region":"east"}]}
	]}]}`
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(config), 0o600))
	req := &csi.TopologyRequirement{
		Preferred: []*csi.Topology{{Segments: map[string]string{"zone": "a", "region": "east"}}},
	}
	_, _, err := SelectClusterByTopology("zones", "rbd.csi.ceph.com", req)
	require.ErrorContains(t, err, `multiple clusters "a" and "b"`)
}

//nolint:paralleltest // changes the package-level config paths
func TestGetTopologyMember(t *testing.T) {
	setupTopologyConfig(t)
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(testTopologyConfig), 0o600))
	member, err := GetTopologyMember("zones", "a")
	require.NoError(t, err)
	require.Equal(t, "images", member.Pool)
	require.Equal(t, "csi", member.ProvisionerSecretRef.Namespace)
	_, err = GetTopologyMember("other", "a")
	require.ErrorIs(t, err, ErrConfigNotFound)
	_, err = GetTopologyMember("", "a")
	require.ErrorContains(t, err, "missing topologyGroup")
}

//nolint:paralleltest // changes the package-level config paths
func TestGetTopologySecretRef(t *testing.T) {
	setupTopologyConfig(t)
	_, err := GetTopologySecretRef("a", false)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(testTopologyConfig), 0o600))
	_, err = GetTopologySecretRef("", false)
	require.ErrorContains(t, err, "missing clusterID")
	_, err = GetTopologySecretRef("missing", true)
	require.ErrorIs(t, err, ErrConfigNotFound)
	_, err = GetTopologySecretRef("b", false)
	require.ErrorContains(t, err, "missing provisioner secret reference")
	_, err = GetTopologySecretRef("b", true)
	require.ErrorContains(t, err, "missing node-stage secret reference")

	// Retiring a group may change placement without changing credentials.
	// A separate cluster may not have reached the main ConfigMap yet.
	config := `{"topologyGroups":[
		{"name":"new","members":[{"clusterID":"a","topologyDomainLabels":"invalid",
			"provisionerSecretRef":{"name":"controller-a","namespace":"csi"},
			"nodeStageSecretRef":{"name":"node-a","namespace":"csi"}}]},
		{"name":"unrelated","members":[{"clusterID":"unknown","provisionerSecretRef":42}]},
		{"name":"malformed","members":{}},
		{"name":"empty","members":[]}
	]}`
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(config), 0o600))
	ref, err := GetTopologySecretRef("a", false)
	require.NoError(t, err)
	require.Equal(t, "controller-a", ref.Name)
	require.Equal(t, "csi", ref.Namespace)
	ref, err = GetTopologySecretRef("a", true)
	require.NoError(t, err)
	require.Equal(t, "node-a", ref.Name)
}

//nolint:paralleltest // changes the package-level config paths
func TestTopologySecretRefRoles(t *testing.T) {
	setupTopologyConfig(t)
	const config = `{"topologyGroups":[{"name":"zones","members":[{"clusterID":"a",
		"provisionerSecretRef":{"name":"controller","namespace":"csi"},"nodeStageSecretRef":NODE}]}]}`
	for _, node := range []string{`null`, `false`, `{"namespace":"csi"}`, `{"name":"node"}`} {
		data := strings.Replace(config, "NODE", node, 1)
		require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(data), 0o600))
		ref, err := GetTopologySecretRef("a", false)
		require.NoError(t, err)
		require.Equal(t, "controller", ref.Name)
		ref, err = GetTopologySecretRef("a", true)
		require.Error(t, err)
		require.Nil(t, ref)
	}
}

//nolint:paralleltest // changes the package-level config paths
func TestTopologySecretRefConflicts(t *testing.T) {
	setupTopologyConfig(t)
	config := `{"topologyGroups":[
		{"name":"one","members":[{"clusterID":"a","topologyDomainLabels":[{"zone":"a"}],
			"provisionerSecretRef":{"name":"first","namespace":"csi"},
			"nodeStageSecretRef":{"name":"stage","namespace":"csi"}},
			{"clusterID":"b","topologyDomainLabels":[{"zone":"b"}]}]},
		{"name":"two","members":[{"clusterID":"a","topologyDomainLabels":[{"zone":"b"}],
			"provisionerSecretRef":{"name":"second","namespace":"csi"},
			"nodeStageSecretRef":{"name":"stage","namespace":"csi"}}]}
	]}`
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(config), 0o600))
	req := &csi.TopologyRequirement{Preferred: []*csi.Topology{{Segments: map[string]string{"zone": "a"}}}}
	_, err := GetTopologySecretRef("a", false)
	require.ErrorContains(t, err, "ambiguous provisionerSecretRef")
	_, err = GetTopologyMember("one", "a")
	require.ErrorContains(t, err, "ambiguous provisionerSecretRef")
	_, _, err = SelectClusterByTopology("one", "rbd.csi.ceph.com", req)
	require.ErrorContains(t, err, "ambiguous provisionerSecretRef")
	ref, err := GetTopologySecretRef("a", true)
	require.NoError(t, err)
	require.Equal(t, "stage", ref.Name)

	config = strings.Replace(config, "second", "first", 1)
	require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(config), 0o600))
	_, _, err = SelectClusterByTopology("one", "rbd.csi.ceph.com", req)
	require.NoError(t, err)
	for _, node := range []string{`null`, `{"name":"stage","namespace":"other"}`} {
		data := strings.Replace(config, `{"name":"stage","namespace":"csi"}`, node, 1)
		require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(data), 0o600))
		_, err = GetTopologySecretRef("a", true)
		require.ErrorContains(t, err, "ambiguous nodeStageSecretRef")
		_, _, err = SelectClusterByTopology("one", "rbd.csi.ceph.com", req)
		require.ErrorContains(t, err, "ambiguous nodeStageSecretRef")
		ref, err = GetTopologySecretRef("a", false)
		require.NoError(t, err)
		require.Equal(t, "first", ref.Name)
		_, err = GetTopologyMember("one", "a")
		require.NoError(t, err)
	}

	// Conflicting references for "a" must not prevent provisioning on "b".
	req.Preferred[0].Segments["zone"] = "b"
	member, _, err := SelectClusterByTopology("one", "rbd.csi.ceph.com", req)
	require.NoError(t, err)
	require.Equal(t, "b", member.ClusterID)
}

//nolint:paralleltest // changes the package-level config paths
func TestTopologyConfigValidation(t *testing.T) {
	setupTopologyConfig(t)
	_, err := GetTopologyMember("zones", "a")
	require.ErrorIs(t, err, os.ErrNotExist)
	mons, err := Mons(CsiConfigFile, "a")
	require.NoError(t, err)
	require.Equal(t, "mon-a", mons)

	const (
		start  = `{"topologyGroups":[{"name":"zones","members":[`
		end    = `]}]}`
		member = `{"clusterID":"a","topologyDomainLabels":[{"zone":"a"}]}`
	)
	req := &csi.TopologyRequirement{Preferred: []*csi.Topology{{Segments: map[string]string{"zone": "a"}}}}
	for _, tc := range []struct {
		config string
		want   string
	}{
		{"{", "failed to parse"},
		{"{}", "no groups"},
		{start + member + `]}, {"name":"zones","members":[` + member + end, "duplicate topologyGroup"},
		{start + end, "no members"},
		{start + member + "," + member + end, "duplicate clusterID"},
		{start + `{}` + end, "missing clusterID"},
		{start + `{"clusterID":"unknown"}` + end, "missing configuration for cluster ID"},
		{start + `{"clusterID":"a"}` + end, "missing topologyDomainLabels"},
		{start + `{"clusterID":"a","topologyDomainLabels":[{}]}` + end, "empty topology domain"},
		{start + `{"clusterID":"a","topologyDomainLabels":[{"p/zone":"a"}]}` + end, "unprefixed"},
		{start + `{"clusterID":"a","topologyDomainLabels":[{"zone":""}]}` + end, "invalid value"},
		{start + `{"clusterID":"a","topologyDomainLabels":[{"zone":"a"}],
			"provisionerSecretRef":{"name":"s"}}` + end, "provisionerSecretRef"},
		{start + `{"clusterID":"a","topologyDomainLabels":[{"zone":"a"}],
			"nodeStageSecretRef":{"namespace":"csi"}}` + end, "nodeStageSecretRef"},
	} {
		require.NoError(t, os.WriteFile(TopologyConfigFile, []byte(tc.config), 0o600))
		_, _, err = SelectClusterByTopology("zones", "rbd.csi.ceph.com", req)
		require.ErrorContains(t, err, tc.want)
	}
}
