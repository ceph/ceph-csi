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

package e2e

import (
	"context"
	"fmt"
	"time"

	snapapi "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
)

// flattenObserveTimeout is in minutes and gives the test time to observe
// whether the snapshot backing image loses its parent after a later snapshot
// is created.
const flattenObserveTimeout = 2

// trashPurgeTimeout is in minutes and gives the trashed source image time to
// be removed after a flatten, the trash removal task retries with backoff.
const trashPurgeTimeout = 5

// flatBlockSizeMB and flatBlockOffsets describe the blocks written to the raw
// block device and read back after the restore. The offsets helper seeks in
// units of the block size, so the offsets are plain MiB here.
const flatBlockSizeMB = 1

var flatBlockOffsets = []int{64, 128, 256, 512} // MiB

// imageLostParent polls for up to flattenObserveTimeout minutes whether the
// given image lost its parent. A timeout means the parent was retained; any
// other error fails the test, so failed observations never count as intact.
func imageLostParent(f *framework.Framework, imageName string) bool {
	lost := false
	timeout := time.Duration(flattenObserveTimeout) * time.Minute
	err := wait.PollUntilContextTimeout(context.TODO(), poll, timeout, true, func(_ context.Context) (bool, error) {
		_, hasParent, err := getRBDImageParent(f, defaultRBDPool, imageName)
		if err != nil {
			return false, err
		}
		lost = !hasParent

		return lost, nil
	})
	if err != nil && !wait.Interrupted(err) {
		logAndFail("failed to get parent of image %s: %v", imageName, err)
	}

	return lost
}

func snapshotBlockChecksums(
	f *framework.Framework,
	podName, namespace, devicePath string,
) map[int]string {
	checksums := map[int]string{}
	for _, offset := range flatBlockOffsets {
		sum, err := blockChecksum(f, podName, namespace, devicePath, flatBlockSizeMB, offset)
		if err != nil {
			logAndFail("failed to read block at offset %d MiB in pod %s: %v", offset, podName, err)
		}
		checksums[offset] = sum
	}

	return checksums
}

func validateRestoredBlockDataWithTrashedParent(f *framework.Framework) {
	scName := "csi-rbd-sc-flatten-gate"
	err := createRBDStorageClass(f.ClientSet, f, scName, nil,
		map[string]string{"imageFeatures": "layering,deep-flatten,exclusive-lock,object-map,fast-diff"}, deletePolicy)
	if err != nil {
		logAndFail("failed to create StorageClass %s: %v", scName, err)
	}
	defer func() {
		err = f.ClientSet.StorageV1().StorageClasses().Delete(context.TODO(), scName, metav1.DeleteOptions{})
		if err != nil {
			logAndFail("failed to delete StorageClass %s: %v", scName, err)
		}
	}()
	err = createRBDSnapshotClass(f)
	if err != nil {
		logAndFail("failed to create VolumeSnapshotClass: %v", err)
	}
	defer func() {
		err = deleteRBDSnapshotClass()
		if err != nil {
			logAndFail("failed to delete VolumeSnapshotClass: %v", err)
		}
	}()

	snapA, snapAImageName, wantChecksums := createTrashedSourceSnapshot(f, scName)
	pvcC, appC, snapC := restoreAndSnapshotBlockPVC(f, scName, &snapA)

	flattened := imageLostParent(f, snapAImageName)
	if flattened {
		// the data loss shows once the trashed PVC A image is removed too
		err = waitToRemoveImagesFromTrash(f, defaultRBDPool, trashPurgeTimeout)
		if err != nil {
			framework.Logf("trashed images were not removed: %v", err)
		}
	}

	// the data check must come before the parent check so that a build
	// without the DisableRBDFlatten gate fails on the data mismatch
	devicePathC := appC.Spec.Containers[0].VolumeDevices[0].DevicePath
	gotChecksums := snapshotBlockChecksums(f, appC.Name, f.UniqueName, devicePathC)
	for _, offset := range flatBlockOffsets {
		if gotChecksums[offset] != wantChecksums[offset] {
			logAndFail("data mismatch on restored Block PVC at offset %d MiB, flattened=%v", offset, flattened)
		}
	}
	if flattened {
		logAndFail("image %s was flattened with DisableRBDFlatten enabled", snapAImageName)
	}

	err = deleteSnapshot(&snapC, deployTimeout)
	if err != nil {
		logAndFail("failed to delete snapshot of the restored PVC: %v", err)
	}
	err = deletePVCAndApp("", f, pvcC, appC)
	if err != nil {
		logAndFail("failed to delete restored PVC and application: %v", err)
	}
	err = deleteSnapshot(&snapA, deployTimeout)
	if err != nil {
		logAndFail("failed to delete source snapshot: %v", err)
	}
	validateRBDImageCount(f, 0, defaultRBDPool)
	validateOmapCount(f, 0, rbdType, defaultRBDPool, volumesType)
	validateOmapCount(f, 0, rbdType, defaultRBDPool, snapsType)
}

// createTrashedSourceSnapshot creates Block PVC A, writes data at known
// offsets, snapshots it and deletes PVC A so that its image moves to trash.
// It returns the snapshot, its backing image name and the data checksums.
func createTrashedSourceSnapshot(
	f *framework.Framework,
	scName string,
) (snapapi.VolumeSnapshot, string, map[int]string) {
	pvcA, err := loadPVC(rawPvcPath)
	if err != nil {
		logAndFail("failed to load PVC: %v", err)
	}
	pvcA.Namespace = f.UniqueName
	pvcA.Spec.StorageClassName = &scName
	appA, err := loadApp(rawAppPath)
	if err != nil {
		logAndFail("failed to load application: %v", err)
	}
	appA.Namespace = f.UniqueName
	err = createPVCAndApp("", f, pvcA, appA, deployTimeout)
	if err != nil {
		logAndFail("failed to create PVC and application: %v", err)
	}
	devicePath := appA.Spec.Containers[0].VolumeDevices[0].DevicePath
	err = writeBlocksAtOffsets(f, appA.Name, f.UniqueName, devicePath, flatBlockSizeMB, flatBlockOffsets)
	if err != nil {
		logAndFail("failed to write blocks: %v", err)
	}
	checksums := snapshotBlockChecksums(f, appA.Name, f.UniqueName, devicePath)
	err = deletePod(appA.Name, appA.Namespace, f.ClientSet, deployTimeout)
	if err != nil {
		logAndFail("failed to delete application: %v", err)
	}

	snapA := getSnapshot(snapshotPath)
	snapA.Name = fmt.Sprintf("%s-flatten-a", snapA.Name)
	snapA.Namespace = f.UniqueName
	snapA.Spec.Source.PersistentVolumeClaimName = &pvcA.Name
	err = createSnapshot(&snapA, deployTimeout)
	if err != nil {
		logAndFail("failed to create snapshot: %v", err)
	}
	imageName, err := getRBDSnapshotImageName(snapA.Namespace, snapA.Name)
	if err != nil {
		logAndFail("failed to get snapshot backing image name: %v", err)
	}
	err = deletePVCAndValidatePV(f.ClientSet, pvcA, deployTimeout)
	if err != nil {
		logAndFail("failed to delete source PVC: %v", err)
	}

	return snapA, imageName, checksums
}

// restoreAndSnapshotBlockPVC restores snapA into Block PVC C, starts pod C
// without reading from it and then snapshots PVC C, which makes the snapA
// backing image a candidate for flattening.
func restoreAndSnapshotBlockPVC(
	f *framework.Framework,
	scName string,
	snapA *snapapi.VolumeSnapshot,
) (*v1.PersistentVolumeClaim, *v1.Pod, snapapi.VolumeSnapshot) {
	pvcC, err := loadPVC(pvcBlockRestorePath)
	if err != nil {
		logAndFail("failed to load PVC: %v", err)
	}
	pvcC.Namespace = f.UniqueName
	pvcC.Spec.StorageClassName = &scName
	pvcC.Spec.DataSource.Name = snapA.Name
	appC, err := loadApp(appBlockRestorePath)
	if err != nil {
		logAndFail("failed to load application: %v", err)
	}
	appC.Namespace = f.UniqueName
	err = createPVCAndApp("", f, pvcC, appC, deployTimeout)
	if err != nil {
		logAndFail("failed to create restored PVC and application: %v", err)
	}

	snapC := getSnapshot(snapshotPath)
	snapC.Name = fmt.Sprintf("%s-flatten-c", snapC.Name)
	snapC.Namespace = f.UniqueName
	snapC.Spec.Source.PersistentVolumeClaimName = &pvcC.Name
	err = createSnapshot(&snapC, deployTimeout)
	if err != nil {
		logAndFail("failed to create snapshot of the restored PVC: %v", err)
	}

	return pvcC, appC, snapC
}
