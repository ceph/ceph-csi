/*
Copyright 2024 The Ceph-CSI Authors.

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

package e2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	groupsnapapi "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snapapi "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
)

type cephFSVolumeGroupSnapshot struct {
	*volumeGroupSnapshotterBase
}

var _ VolumeGroupSnapshotter = &cephFSVolumeGroupSnapshot{}

func newCephFSVolumeGroupSnapshot(f *framework.Framework, namespace,
	storageClass string,
	blockPVC bool,
	timeout, totalPVCCount, additionalVGSnapshotCount int,
) (VolumeGroupSnapshotter, error) {
	base, err := newVolumeGroupSnapshotBase(f, namespace, storageClass, blockPVC,
		timeout, totalPVCCount, additionalVGSnapshotCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create volumeGroupSnapshotterBase: %w", err)
	}

	return &cephFSVolumeGroupSnapshot{
		volumeGroupSnapshotterBase: base,
	}, nil
}

func (c *cephFSVolumeGroupSnapshot) TestVolumeGroupSnapshot() error {
	return c.volumeGroupSnapshotterBase.testVolumeGroupSnapshot(c)
}

func (c *cephFSVolumeGroupSnapshot) GetVolumeGroupSnapshotClass() (*groupsnapapi.VolumeGroupSnapshotClass, error) {
	vgscPath := fmt.Sprintf("%s/%s", cephFSExamplePath, "groupsnapshotclass.yaml")
	vgsc := &groupsnapapi.VolumeGroupSnapshotClass{}
	err := unmarshal(vgscPath, vgsc)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal VolumeGroupSnapshotClass: %w", err)
	}

	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-namespace"] = cephCSINamespace
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-name"] = cephFSProvisionerSecretName
	vgsc.Parameters["fsName"] = fileSystemName

	fsID, err := getClusterID(c.framework)
	if err != nil {
		return nil, fmt.Errorf("failed to get clusterID: %w", err)
	}
	vgsc.Parameters["clusterID"] = fsID

	return vgsc, nil
}

func (c *cephFSVolumeGroupSnapshot) ValidateResourcesForCreate(vgs *groupsnapapi.VolumeGroupSnapshot) error {
	ctx := context.TODO()
	metadataPool, err := getCephFSMetadataPoolName(c.framework, fileSystemName)
	if err != nil {
		return fmt.Errorf("failed getting cephFS metadata pool name: %w", err)
	}

	vgsc, err := c.groupclient.VolumeGroupSnapshotContents().Get(
		ctx,
		*vgs.Status.BoundVolumeGroupSnapshotContentName,
		metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get VolumeGroupSnapshotContent: %w", err)
	}

	sourcePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	// we are creating clones for each source PVC
	clonePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	totalPVCCount := sourcePVCCount + clonePVCCount
	validateSubvolumeCount(c.framework, totalPVCCount, fileSystemName, subvolumegroup)

	// we are creating 1 snapshot for each source PVC, validate the snapshot count
	for _, snapshot := range vgsc.Status.VolumeSnapshotInfoList {
		volumeHandle := snapshot.VolumeHandle
		volumeSnapshotName := fmt.Sprintf("snapshot-%x", sha256.Sum256([]byte(
			string(vgs.UID)+volumeHandle)))
		volumeSnapshot, err := c.snapClient.VolumeSnapshots(vgs.Namespace).Get(ctx, volumeSnapshotName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get VolumeSnapshot: %w", err)
		}
		pvcName := *volumeSnapshot.Spec.Source.PersistentVolumeClaimName
		pvc, err := c.framework.ClientSet.CoreV1().PersistentVolumeClaims(vgs.Namespace).Get(ctx,
			pvcName,
			metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get PVC: %w", err)
		}
		pv := pvc.Spec.VolumeName
		pvObj, err := c.framework.ClientSet.CoreV1().PersistentVolumes().Get(ctx, pv, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get PV: %w", err)
		}
		validateCephFSSnapshotCount(c.framework, 1, subvolumegroup, pvObj)
	}
	validateOmapCount(c.framework, totalPVCCount, cephfsType, metadataPool, volumesType)
	validateOmapCount(c.framework, sourcePVCCount, cephfsType, metadataPool, snapsType)
	validateOmapCount(c.framework, 1, cephfsType, metadataPool, groupSnapsType)

	return nil
}

func (c *cephFSVolumeGroupSnapshot) ValidateResourcesForDelete() error {
	metadataPool, err := getCephFSMetadataPoolName(c.framework, fileSystemName)
	if err != nil {
		return fmt.Errorf("failed getting cephFS metadata pool name: %w", err)
	}
	validateOmapCount(c.framework, 0, cephfsType, metadataPool, volumesType)
	validateOmapCount(c.framework, 0, cephfsType, metadataPool, snapsType)
	validateOmapCount(c.framework, 0, cephfsType, metadataPool, groupSnapsType)

	return nil
}

type nfsVolumeGroupSnapshot struct {
	*volumeGroupSnapshotterBase
}

var _ VolumeGroupSnapshotter = &nfsVolumeGroupSnapshot{}

func newNFSVolumeGroupSnapshot(f *framework.Framework, namespace,
	storageClass string,
	blockPVC bool,
	timeout, totalPVCCount, additionalVGSnapshotCount int,
) (VolumeGroupSnapshotter, error) {
	base, err := newVolumeGroupSnapshotBase(f, namespace, storageClass, blockPVC,
		timeout, totalPVCCount, additionalVGSnapshotCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create volumeGroupSnapshotterBase: %w", err)
	}

	return &nfsVolumeGroupSnapshot{
		volumeGroupSnapshotterBase: base,
	}, nil
}

func (nvgs *nfsVolumeGroupSnapshot) TestVolumeGroupSnapshot() error {
	return nvgs.volumeGroupSnapshotterBase.testVolumeGroupSnapshot(nvgs)
}

func (nvgs *nfsVolumeGroupSnapshot) GetVolumeGroupSnapshotClass() (*groupsnapapi.VolumeGroupSnapshotClass, error) {
	vgscPath := fmt.Sprintf("%s/%s", nfsExamplePath, "groupsnapshotclass.yaml")
	vgsc := &groupsnapapi.VolumeGroupSnapshotClass{}
	err := unmarshal(vgscPath, vgsc)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal VolumeGroupSnapshotClass: %w", err)
	}

	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-namespace"] = cephCSINamespace
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-name"] = cephFSProvisionerSecretName
	vgsc.Parameters["fsName"] = fileSystemName

	fsID, err := getClusterID(nvgs.framework)
	if err != nil {
		return nil, fmt.Errorf("failed to get clusterID: %w", err)
	}
	vgsc.Parameters["clusterID"] = fsID

	return vgsc, nil
}

func (nvgs *nfsVolumeGroupSnapshot) ValidateResourcesForCreate(vgs *groupsnapapi.VolumeGroupSnapshot) error {
	ctx := context.TODO()
	metadataPool, err := getCephFSMetadataPoolName(nvgs.framework, fileSystemName)
	if err != nil {
		return fmt.Errorf("failed getting cephFS metadata pool name: %w", err)
	}

	vgsc, err := nvgs.groupclient.VolumeGroupSnapshotContents().Get(
		ctx,
		*vgs.Status.BoundVolumeGroupSnapshotContentName,
		metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get VolumeGroupSnapshotContent: %w", err)
	}

	sourcePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	clonePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	totalPVCCount := sourcePVCCount + clonePVCCount
	validateSubvolumeCount(nvgs.framework, totalPVCCount, fileSystemName, subvolumegroup)

	for _, snapshot := range vgsc.Status.VolumeSnapshotInfoList {
		volumeHandle := snapshot.VolumeHandle
		volumeSnapshotName := fmt.Sprintf("snapshot-%x", sha256.Sum256([]byte(
			string(vgs.UID)+volumeHandle)))
		volumeSnapshot, err := nvgs.snapClient.VolumeSnapshots(vgs.Namespace).Get(ctx, volumeSnapshotName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get VolumeSnapshot: %w", err)
		}
		pvcName := *volumeSnapshot.Spec.Source.PersistentVolumeClaimName
		pvc, err := nvgs.framework.ClientSet.CoreV1().PersistentVolumeClaims(vgs.Namespace).Get(ctx,
			pvcName,
			metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get PVC: %w", err)
		}
		pv := pvc.Spec.VolumeName
		pvObj, err := nvgs.framework.ClientSet.CoreV1().PersistentVolumes().Get(ctx, pv, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get PV: %w", err)
		}
		validateCephFSSnapshotCount(nvgs.framework, 1, subvolumegroup, pvObj)
	}
	validateOmapCount(nvgs.framework, totalPVCCount, cephfsType, metadataPool, volumesType)
	validateOmapCount(nvgs.framework, sourcePVCCount, cephfsType, metadataPool, snapsType)
	validateOmapCount(nvgs.framework, 1, cephfsType, metadataPool, groupSnapsType)

	return nil
}

func (nvgs *nfsVolumeGroupSnapshot) ValidateResourcesForDelete() error {
	metadataPool, err := getCephFSMetadataPoolName(nvgs.framework, fileSystemName)
	if err != nil {
		return fmt.Errorf("failed getting cephFS metadata pool name: %w", err)
	}
	validateOmapCount(nvgs.framework, 0, cephfsType, metadataPool, volumesType)
	validateOmapCount(nvgs.framework, 0, cephfsType, metadataPool, snapsType)
	validateOmapCount(nvgs.framework, 0, cephfsType, metadataPool, groupSnapsType)

	return nil
}

type rbdVolumeGroupSnapshot struct {
	*volumeGroupSnapshotterBase
}

var _ VolumeGroupSnapshotter = &rbdVolumeGroupSnapshot{}

func newRBDVolumeGroupSnapshot(f *framework.Framework, namespace,
	storageClass string,
	blockPVC bool,
	timeout, totalPVCCount, additionalVGSnapshotCount int,
) (*rbdVolumeGroupSnapshot, error) {
	base, err := newVolumeGroupSnapshotBase(f, namespace, storageClass, blockPVC,
		timeout, totalPVCCount, additionalVGSnapshotCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create volumeGroupSnapshotterBase: %w", err)
	}

	return &rbdVolumeGroupSnapshot{
		volumeGroupSnapshotterBase: base,
	}, nil
}

func (rvgs *rbdVolumeGroupSnapshot) TestVolumeGroupSnapshot() error {
	return rvgs.volumeGroupSnapshotterBase.testVolumeGroupSnapshot(rvgs)
}

func (rvgs *rbdVolumeGroupSnapshot) GetVolumeGroupSnapshotClass() (*groupsnapapi.VolumeGroupSnapshotClass, error) {
	vgscPath := fmt.Sprintf("%s/%s", rbdExamplePath, "groupsnapshotclass.yaml")
	vgsc := &groupsnapapi.VolumeGroupSnapshotClass{}
	err := unmarshal(vgscPath, vgsc)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal VolumeGroupSnapshotClass: %w", err)
	}

	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-namespace"] = cephCSINamespace
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-name"] = rbdProvisionerSecretName
	vgsc.Parameters["pool"] = defaultRBDPool

	fsID, err := getClusterID(rvgs.framework)
	if err != nil {
		return nil, fmt.Errorf("failed to get clusterID: %w", err)
	}
	vgsc.Parameters["clusterID"] = fsID

	return vgsc, nil
}

func (rvgs *rbdVolumeGroupSnapshot) ValidateResourcesForCreate(vgs *groupsnapapi.VolumeGroupSnapshot) error {
	vgsc, err := rvgs.groupclient.VolumeGroupSnapshotContents().Get(
		context.TODO(),
		*vgs.Status.BoundVolumeGroupSnapshotContentName,
		metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get VolumeGroupSnapshotContent: %w", err)
	}

	sourcePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	clonePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	totalPVCCount := sourcePVCCount + clonePVCCount

	validateOmapCount(rvgs.framework, totalPVCCount, rbdType, defaultRBDPool, volumesType)

	return nil
}

func (rvgs *rbdVolumeGroupSnapshot) ValidateResourcesForDelete() error {
	validateOmapCount(rvgs.framework, 0, rbdType, defaultRBDPool, volumesType)
	validateOmapCount(rvgs.framework, 0, rbdType, defaultRBDPool, snapsType)
	validateOmapCount(rvgs.framework, 0, rbdType, defaultRBDPool, groupSnapsType)
	validateRBDImageCount(rvgs.framework, 0, defaultRBDPool)

	err := waitToRemoveImagesFromTrash(rvgs.framework, defaultRBDPool, deployTimeout)
	if err != nil {
		return err
	}

	return nil
}

// csiUUIDLength is the length of the UUID that ceph-csi uses in object names.
const csiUUIDLength = 36

// rbdSnapshotJournalObject returns the name of the journal object of the member
// snapshot with the given CSI snapshot handle.
func rbdSnapshotJournalObject(snapshotHandle string) (string, error) {
	if len(snapshotHandle) < csiUUIDLength {
		return "", fmt.Errorf("snapshot handle %q is too short", snapshotHandle)
	}

	return "csi.snap." + snapshotHandle[len(snapshotHandle)-csiUUIDLength:], nil
}

// validateSnapshotSourceVolumeID checks that the journal of a member snapshot
// of the group snapshot has the csi.sourcevolumeid key, and that it contains the
// CSI volume handle of the source volume.
func (rvgs *rbdVolumeGroupSnapshot) validateSnapshotSourceVolumeID(
	volumeHandle, snapshotHandle string,
) error {
	object, err := rbdSnapshotJournalObject(snapshotHandle)
	if err != nil {
		return err
	}

	// "rados getomapval" can only dump the value to a file, read it back to
	// compare it with the expected source volume handle
	valueFile := "/tmp/" + object
	cmd := fmt.Sprintf(
		"rados getomapval %s csi.sourcevolumeid %s %s 2>/dev/null && cat %s",
		object, valueFile, rbdOptions(defaultRBDPool), valueFile)
	stdOut, stdErr, err := execCommandInToolBoxPod(rvgs.framework, cmd, rookNamespace)
	if err != nil {
		return fmt.Errorf("failed to get csi.sourcevolumeid from %q: %w (stderr: %s)",
			object, err, stdErr)
	}
	if stdErr != "" {
		return fmt.Errorf("failed to get csi.sourcevolumeid from %q: %s", object, stdErr)
	}

	got := strings.TrimSpace(stdOut)
	if got != volumeHandle {
		return fmt.Errorf("csi.sourcevolumeid of %q is %q, expected %q", object, got, volumeHandle)
	}

	return nil
}

// removeSnapshotSourceVolumeID removes the csi.sourcevolumeid key from the
// journal of a member snapshot, to simulate an entry that was created by an
// older ceph-csi version.
func (rvgs *rbdVolumeGroupSnapshot) removeSnapshotSourceVolumeID(snapshotHandle string) error {
	object, err := rbdSnapshotJournalObject(snapshotHandle)
	if err != nil {
		return err
	}

	cmd := fmt.Sprintf("rados rmomapkey %s csi.sourcevolumeid %s", object, rbdOptions(defaultRBDPool))
	_, stdErr, err := execCommandInToolBoxPod(rvgs.framework, cmd, rookNamespace)
	if err != nil {
		return fmt.Errorf("failed to remove csi.sourcevolumeid from %q: %w", object, err)
	}
	if stdErr != "" {
		return fmt.Errorf("failed to remove csi.sourcevolumeid from %q: %s", object, stdErr)
	}

	return nil
}

// TestPreProvisionedVolumeGroupSnapshot verifies that an existing group snapshot
// can be represented by a pre-provisioned VolumeGroupSnapshotContent. The CSI
// snapshotter calls GetVolumeGroupSnapshot() for such a content, which requires
// the source volume handle of every member snapshot to be restored from the
// journal. When the handle is not stored, GetVolumeGroupSnapshot() fails and
// the VolumeGroupSnapshot never becomes ready.
func (rvgs *rbdVolumeGroupSnapshot) TestPreProvisionedVolumeGroupSnapshot() error {
	ctx := context.TODO()
	namespace := rvgs.namespace
	pvcLabels := map[string]string{"pvc": "vgsc-pre"}
	pvcs, err := rvgs.CreatePVCs(namespace, pvcLabels)
	if err != nil {
		return fmt.Errorf("failed to create PVCs: %w", err)
	}

	vgsc, err := rvgs.GetVolumeGroupSnapshotClass()
	if err != nil {
		return fmt.Errorf("failed to get volume group snapshot class: %w", err)
	}
	vgscName := rvgs.framework.Namespace.Name + "-vgsc-pre"
	vgsc.Name = vgscName
	// GetVolumeGroupSnapshot() for pre-provisioned content is called with the
	// "get" secrets, not with the secrets that created the group snapshot
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-get-secret-namespace"] =
		vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-namespace"]
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-get-secret-name"] =
		vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-name"]
	if err = rvgs.CreateVolumeGroupSnapshotClass(vgsc); err != nil {
		return fmt.Errorf("failed to create volume group snapshot class: %w", err)
	}

	// create a group snapshot that serves as the pre-existing group snapshot
	vgsName := rvgs.framework.Namespace.Name + "-vgs-pre"
	vgs, err := rvgs.CreateVolumeGroupSnapshot(vgsName, vgscName, pvcLabels)
	if err != nil {
		return fmt.Errorf("failed to create volume group snapshot: %w", err)
	}

	handles, err := rvgs.getGroupSnapshotHandles(vgs)
	if err != nil {
		return err
	}
	if len(handles.snapshotHandles) != len(pvcs) {
		return fmt.Errorf("expected %d snapshots in the group snapshot, got %d",
			len(pvcs), len(handles.snapshotHandles))
	}
	// every member snapshot must have its source volume handle in the journal
	for i, snapshotHandle := range handles.snapshotHandles {
		if err = rvgs.validateSnapshotSourceVolumeID(handles.volumeHandles[i], snapshotHandle); err != nil {
			return err
		}
	}

	// represent the existing group snapshot with a pre-provisioned content
	preContentName := rvgs.framework.Namespace.Name + "-vgs-pre-content"
	preVGSName := rvgs.framework.Namespace.Name + "-vgs-pre-bound"
	preContent := &groupsnapapi.VolumeGroupSnapshotContent{
		ObjectMeta: metav1.ObjectMeta{Name: preContentName},
		Spec: groupsnapapi.VolumeGroupSnapshotContentSpec{
			VolumeGroupSnapshotRef: v1.ObjectReference{
				Name:      preVGSName,
				Namespace: namespace,
			},
			DeletionPolicy:               snapapi.VolumeSnapshotContentRetain,
			Driver:                       vgsc.Driver,
			VolumeGroupSnapshotClassName: &vgscName,
			Source: groupsnapapi.VolumeGroupSnapshotContentSource{
				GroupSnapshotHandles: &groupsnapapi.GroupSnapshotHandles{
					VolumeGroupSnapshotHandle: handles.groupSnapshotHandle,
					VolumeSnapshotHandles:     handles.snapshotHandles,
				},
			},
		},
	}
	if err = rvgs.CreateVolumeGroupSnapshotContent(preContent); err != nil {
		return err
	}

	preVGS := &groupsnapapi.VolumeGroupSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      preVGSName,
			Namespace: namespace,
		},
		Spec: groupsnapapi.VolumeGroupSnapshotSpec{
			Source: groupsnapapi.VolumeGroupSnapshotSource{
				VolumeGroupSnapshotContentName: &preContentName,
			},
		},
	}
	_, err = rvgs.groupclient.VolumeGroupSnapshots(namespace).Create(ctx, preVGS, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create pre-provisioned VolumeGroupSnapshot %q: %w", preVGSName, err)
	}

	// The CSI snapshotter fetches the group snapshot of this content through
	// GetVolumeGroupSnapshot(). Without the source volume handle in the
	// journal that call returns Aborted, and the VolumeGroupSnapshot does not
	// become ready.
	_, err = rvgs.waitForVolumeGroupSnapshotReady(preVGSName)
	if err != nil {
		return fmt.Errorf("pre-provisioned VolumeGroupSnapshot %q did not become ready: %w",
			preVGSName, err)
	}

	// delete the pre-provisioned VolumeGroupSnapshot, the retained content
	// keeps the group snapshot on the backend
	if err = rvgs.DeleteVolumeGroupSnapshot(preVGSName); err != nil {
		return fmt.Errorf("failed to delete pre-provisioned VolumeGroupSnapshot: %w", err)
	}
	if err = rvgs.DeleteVolumeGroupSnapshotContent(preContentName); err != nil {
		return fmt.Errorf("failed to delete pre-provisioned VolumeGroupSnapshotContent: %w", err)
	}

	// the content of the created group snapshot has deletion policy Delete,
	// which removes the group snapshot from the backend
	if err = rvgs.DeleteVolumeGroupSnapshot(vgsName); err != nil {
		return fmt.Errorf("failed to delete volume group snapshot: %w", err)
	}

	if err = rvgs.DeletePVCs(pvcs); err != nil {
		return fmt.Errorf("failed to delete PVCs: %w", err)
	}
	if err = rvgs.ValidateResourcesForDelete(); err != nil {
		return fmt.Errorf("failed to validate resources for delete: %w", err)
	}
	if err = rvgs.DeleteVolumeGroupSnapshotClass(vgscName); err != nil {
		return fmt.Errorf("failed to delete volume group snapshot class: %w", err)
	}

	return nil
}

// TestLegacyJournalVolumeGroupSnapshot verifies that member snapshots of a group
// snapshot without a csi.sourcevolumeid key in the journal, as created by older
// ceph-csi versions, can still be deleted.
func (rvgs *rbdVolumeGroupSnapshot) TestLegacyJournalVolumeGroupSnapshot() error {
	namespace := rvgs.namespace
	pvcLabels := map[string]string{"pvc": "vgsc-legacy"}
	pvcs, err := rvgs.CreatePVCs(namespace, pvcLabels)
	if err != nil {
		return fmt.Errorf("failed to create PVCs: %w", err)
	}

	vgsc, err := rvgs.GetVolumeGroupSnapshotClass()
	if err != nil {
		return fmt.Errorf("failed to get volume group snapshot class: %w", err)
	}
	vgscName := rvgs.framework.Namespace.Name + "-vgsc-legacy"
	vgsc.Name = vgscName
	if err = rvgs.CreateVolumeGroupSnapshotClass(vgsc); err != nil {
		return fmt.Errorf("failed to create volume group snapshot class: %w", err)
	}

	vgsName := rvgs.framework.Namespace.Name + "-vgs-legacy"
	vgs, err := rvgs.CreateVolumeGroupSnapshot(vgsName, vgscName, pvcLabels)
	if err != nil {
		return fmt.Errorf("failed to create volume group snapshot: %w", err)
	}

	handles, err := rvgs.getGroupSnapshotHandles(vgs)
	if err != nil {
		return err
	}
	// all source volumes need to have a member snapshot in the group snapshot
	if len(handles.snapshotHandles) != len(pvcs) {
		return fmt.Errorf("expected %d snapshots in the group snapshot, got %d",
			len(pvcs), len(handles.snapshotHandles))
	}
	// simulate journal entries that were created before csi.sourcevolumeid
	// was stored for snapshots
	for _, snapshotHandle := range handles.snapshotHandles {
		if err = rvgs.removeSnapshotSourceVolumeID(snapshotHandle); err != nil {
			return err
		}
	}

	// the snapshots should still be deletable without the key
	if err = rvgs.DeleteVolumeGroupSnapshot(vgsName); err != nil {
		return fmt.Errorf("failed to delete volume group snapshot with legacy journal entries: %w", err)
	}

	if err = rvgs.DeletePVCs(pvcs); err != nil {
		return fmt.Errorf("failed to delete PVCs: %w", err)
	}
	if err = rvgs.ValidateResourcesForDelete(); err != nil {
		return fmt.Errorf("failed to validate resources for delete: %w", err)
	}
	if err = rvgs.DeleteVolumeGroupSnapshotClass(vgscName); err != nil {
		return fmt.Errorf("failed to delete volume group snapshot class: %w", err)
	}

	return nil
}

type nvmeofVolumeGroupSnapshot struct {
	*volumeGroupSnapshotterBase
}

var _ VolumeGroupSnapshotter = &nvmeofVolumeGroupSnapshot{}

func newNVMeOFVolumeGroupSnapshot(f *framework.Framework, namespace,
	storageClass string,
	blockPVC bool,
	timeout, totalPVCCount, additionalVGSnapshotCount int,
) (VolumeGroupSnapshotter, error) {
	base, err := newVolumeGroupSnapshotBase(f, namespace, storageClass, blockPVC,
		timeout, totalPVCCount, additionalVGSnapshotCount)
	if err != nil {
		return nil, fmt.Errorf("failed to create volumeGroupSnapshotterBase: %w", err)
	}

	return &nvmeofVolumeGroupSnapshot{
		volumeGroupSnapshotterBase: base,
	}, nil
}

func (nvgs *nvmeofVolumeGroupSnapshot) TestVolumeGroupSnapshot() error {
	return nvgs.volumeGroupSnapshotterBase.testVolumeGroupSnapshot(nvgs)
}

func (nvgs *nvmeofVolumeGroupSnapshot) GetVolumeGroupSnapshotClass() (
	*groupsnapapi.VolumeGroupSnapshotClass, error,
) {
	vgscPath := fmt.Sprintf("%s/%s", nvmeofExamplePath, "groupsnapshotclass.yaml")
	vgsc := &groupsnapapi.VolumeGroupSnapshotClass{}
	err := unmarshal(vgscPath, vgsc)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal VolumeGroupSnapshotClass: %w", err)
	}

	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-namespace"] = cephCSINamespace
	vgsc.Parameters["csi.storage.k8s.io/group-snapshotter-secret-name"] = nvmeofProvisionerSecretName
	vgsc.Parameters["pool"] = nvmeofPool

	fsID, err := getClusterID(nvgs.framework)
	if err != nil {
		return nil, fmt.Errorf("failed to get clusterID: %w", err)
	}
	vgsc.Parameters["clusterID"] = fsID

	return vgsc, nil
}

func (nvgs *nvmeofVolumeGroupSnapshot) ValidateResourcesForCreate(
	vgs *groupsnapapi.VolumeGroupSnapshot,
) error {
	vgsc, err := nvgs.groupclient.VolumeGroupSnapshotContents().Get(
		context.TODO(),
		*vgs.Status.BoundVolumeGroupSnapshotContentName,
		metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get VolumeGroupSnapshotContent: %w", err)
	}

	sourcePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	clonePVCCount := len(vgsc.Status.VolumeSnapshotInfoList)
	totalPVCCount := sourcePVCCount + clonePVCCount

	validateOmapCount(nvgs.framework, totalPVCCount, rbdType, nvmeofPool, volumesType)

	return nil
}

func (nvgs *nvmeofVolumeGroupSnapshot) ValidateResourcesForDelete() error {
	validateOmapCount(nvgs.framework, 0, rbdType, nvmeofPool, volumesType)
	validateOmapCount(nvgs.framework, 0, rbdType, nvmeofPool, snapsType)
	validateOmapCount(nvgs.framework, 0, rbdType, nvmeofPool, groupSnapsType)
	validateRBDImageCount(nvgs.framework, 0, nvmeofPool)

	err := waitToRemoveImagesFromTrash(nvgs.framework, nvmeofPool, deployTimeout)
	if err != nil {
		return err
	}

	return nil
}
