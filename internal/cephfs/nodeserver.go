/*
Copyright 2018 The Ceph-CSI Authors.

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

//nolint:funcorder // reordering causes a lot of churn in this file, needs cleanups
package cephfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/pkg/xattr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ceph/ceph-csi/internal/cephfs/core"
	cerrors "github.com/ceph/ceph-csi/internal/cephfs/errors"
	"github.com/ceph/ceph-csi/internal/cephfs/mounter"
	"github.com/ceph/ceph-csi/internal/cephfs/store"
	fsutil "github.com/ceph/ceph-csi/internal/cephfs/util"
	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	hc "github.com/ceph/ceph-csi/internal/health-checker"
	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/fscrypt"
	iolock "github.com/ceph/ceph-csi/internal/util/lock"
	"github.com/ceph/ceph-csi/internal/util/log"
)

// cephfsNodeServer implements the CSI node server for the CephFS driver.
type cephfsNodeServer struct {
	*csicommon.DefaultNodeServer
	// A map storing all volumes with ongoing operations so that additional operations
	// for that same volume (as defined by VolumeID) return an Aborted error
	VolumeLocks        *util.IDLocker
	kernelMountOptions string
	fuseMountOptions   string
	healthChecker      hc.Manager
}

// Assert required implementation of CSI interfaces.
var _ csi.NodeServer = &cephfsNodeServer{}

func refreshRStats(targetPath string) error {
	// Reading ceph.dir.rbytes forces the kernel CephFS client to refresh its
	// cached recursive statistics.
	_, err := xattr.Get(targetPath, "ceph.dir.rbytes")

	return err
}

func getCredentialsForVolume(
	volOptions *store.VolumeOptions,
	secrets map[string]string,
) (*util.Credentials, error) {
	var (
		err error
		cr  *util.Credentials
	)

	if volOptions.ProvisionVolume {
		// The volume is provisioned dynamically, use passed in admin credentials

		cr, err = util.NewAdminCredentials(secrets)
		if err != nil {
			return nil, fmt.Errorf("failed to get admin credentials from node stage secrets: %w", err)
		}
	} else {
		// The volume is pre-made, credentials are in node stage secrets

		cr, err = util.NewUserCredentials(secrets)
		if err != nil {
			return nil, fmt.Errorf("failed to get user credentials from node stage secrets: %w", err)
		}
	}

	return cr, nil
}

func (ns *cephfsNodeServer) getVolumeOptions(
	ctx context.Context,
	volID fsutil.VolumeID,
	volContext,
	volSecrets map[string]string,
) (*store.VolumeOptions, error) {
	volOptions, _, err := store.NewVolumeOptionsFromVolID(ctx, string(volID), volContext, volSecrets, "")
	if err != nil {
		if !errors.Is(err, cerrors.ErrInvalidVolID) {
			return nil, status.Error(codes.Internal, err.Error())
		}

		volOptions, _, err = store.NewVolumeOptionsFromStaticVolume(string(volID), volContext, volSecrets)
		if err != nil {
			if !errors.Is(err, cerrors.ErrNonStaticVolume) {
				return nil, status.Error(codes.Internal, err.Error())
			}

			volOptions, _, err = store.NewVolumeOptionsFromMonitorList(string(volID), volContext, volSecrets)
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}
	}

	return volOptions, nil
}

func validateSnapshotBackedVolCapability(volCap *csi.VolumeCapability) error {
	// Snapshot-backed volumes may be used with read-only volume access modes only.

	mode := volCap.GetAccessMode().GetMode()
	if mode != csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY &&
		mode != csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
		return status.Error(codes.InvalidArgument,
			"snapshot-backed volume supports only read-only access mode")
	}

	return nil
}

// maybeUnlockFileEncryption unlocks fscrypt on stagingTargetPath, if volOptions enable encryption.
func maybeUnlockFileEncryption(
	ctx context.Context,
	volOptions *store.VolumeOptions,
	stagingTargetPath string,
	volID fsutil.VolumeID,
) error {
	if !volOptions.IsEncrypted() {
		return nil
	}

	// Extract the ObjectUUID from the volume ID to use as the RADOS lock name.
	// Using the full ID would exceed Ceph's default osd_max_attr_name_len i.e. 100bytes.
	// Ceph also prefixes "lock." (5 bytes) internally to every lock name.
	volIDStr := string(volID)
	var csiID util.CSIIdentifier
	if err := csiID.DecomposeCSIID(volIDStr); err != nil {
		log.ErrorLog(ctx, "failed to decompose volume ID %s: %v", volID, err)

		return err
	}
	objectUUID := csiID.ObjectUUID
	// 5(lock.) + 36(uuid) + 10(suffix) = 51 bytes < 100 bytes limit.
	lockName := objectUUID + "-mutexLock"
	lockDesc := "Lock for " + volIDStr
	lockDuration := 150 * time.Second
	// Generate a consistent lock cookie for the client using hostname and process ID
	lockCookie := generateLockCookie()

	log.DebugLog(ctx, "Creating lock for the following volume ID %s", volID)

	releaseLegacyLock, err := acquireLegacyEncryptionLock(ctx, volOptions, objectUUID,
		lockName, lockCookie, lockDesc, lockDuration)
	if err != nil {
		log.ErrorLog(ctx, "failed to create the legacy lock for volume ID %s: %v", volID, err)

		return err
	}
	defer releaseLegacyLock()

	ioctx, err := volOptions.GetConnection().GetIoctx(volOptions.MetadataPool)
	if err != nil {
		log.ErrorLog(ctx, "Failed to create ioctx: %s", err)

		return err
	}
	defer ioctx.Destroy()

	ioctx.SetNamespace(volOptions.RadosNamespace)

	lock := iolock.NewLock(ioctx, objectUUID, lockName, lockCookie, lockDesc, lockDuration)
	err = lock.LockExclusive(ctx)
	if err != nil {
		log.ErrorLog(ctx, "failed to create lock for volume ID %s: %v", volID, err)

		return err
	}
	defer lock.Unlock(ctx)
	log.DebugLog(ctx, "Lock successfully created for volume ID %s", volID)

	log.DebugLog(ctx, "cephfs: unlocking fscrypt on volume %q path %s", volID, stagingTargetPath)
	err = fscrypt.Unlock(ctx, volOptions.Encryption, stagingTargetPath, string(volID))
	if err != nil {
		return err
	}

	return nil
}

// acquireLegacyEncryptionLock takes the fscrypt lock in the default RADOS
// namespace of the metadata pool, where releases before the lock moved to the
// volume's RADOS namespace took it.
//
// The returned function releases the lock and must always be called.
//
// TODO: remove once upgrades from releases that lock in the default RADOS
// namespace are no longer supported.
func acquireLegacyEncryptionLock(
	ctx context.Context,
	volOptions *store.VolumeOptions,
	objectUUID, lockName, lockCookie, lockDesc string,
	lockDuration time.Duration,
) (func(), error) {
	noop := func() {}

	// Skip when the volume has no RADOS namespace. In that case the caller
	// already takes its lock in the default namespace of the pool, which is
	// exactly where the legacy lock lives, and locking the same object twice
	// with the same cookie fails with EEXIST.
	if volOptions.RadosNamespace == "" {
		return noop, nil
	}

	ioctx, err := volOptions.GetConnection().GetIoctx(volOptions.MetadataPool)
	if err != nil {
		return nil, fmt.Errorf("failed to create ioctx in the default namespace of pool %q: %w",
			volOptions.MetadataPool, err)
	}

	lock := iolock.NewLock(ioctx, objectUUID, lockName, lockCookie, lockDesc, lockDuration)
	if err = lock.LockExclusive(ctx); err != nil {
		ioctx.Destroy()

		if errors.Is(err, iolock.ErrLockNotPermitted) {
			log.DebugLog(ctx, "not allowed to lock in the default namespace of pool %q, "+
				"skipping the legacy lock for object %s: %v",
				volOptions.MetadataPool, objectUUID, err)

			return noop, nil
		}

		return nil, err
	}

	return func() {
		lock.Unlock(ctx)
		ioctx.Destroy()
	}, nil
}

// generateLockCookie generates a consistent lock cookie for the client.
func generateLockCookie() string {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown-host"
	}
	pid := os.Getpid()

	return fmt.Sprintf("%s-%d", hostname, pid)
}

// maybeInitializeFileEncryption initializes KMS and node specifics, if volContext enables encryption.
func maybeInitializeFileEncryption(
	ctx context.Context,
	mnt mounter.VolumeMounter,
	volOptions *store.VolumeOptions,
) error {
	if volOptions.IsEncrypted() {
		if _, isFuse := mnt.(*mounter.FuseMounter); isFuse {
			return errors.New("FUSE mounter does not support encryption")
		}

		return fscrypt.InitializeNode(ctx)
	}

	return nil
}

// NodeStageVolume mounts the volume to a staging path on the node.
//
//nolint:gocyclo,cyclop // TODO: reduce complexity
func (ns *cephfsNodeServer) NodeStageVolume(
	ctx context.Context,
	req *csi.NodeStageVolumeRequest,
) (*csi.NodeStageVolumeResponse, error) {
	if err := util.ValidateNodeStageVolumeRequest(req); err != nil {
		return nil, err
	}

	// Configuration

	stagingTargetPath := req.GetStagingTargetPath()
	volID := fsutil.VolumeID(req.GetVolumeId())

	if acquired := ns.VolumeLocks.TryAcquire(req.GetVolumeId()); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, req.GetVolumeId())
	}
	defer ns.VolumeLocks.Release(req.GetVolumeId())

	volOptions, err := ns.getVolumeOptions(ctx, volID, req.GetVolumeContext(), req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer volOptions.Destroy()

	// Skip extracting NetNamespaceFilePath if the clusterID is empty.
	// In case of pre-provisioned volume the clusterID is not set in the
	// volume context.
	if volOptions.ClusterID != "" {
		volOptions.NetNamespaceFilePath, err = util.GetCephFSNetNamespaceFilePath(
			util.CsiConfigFile,
			volOptions.ClusterID)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if volOptions.NetNamespaceFilePath != "" {
			log.WarningLog(ctx, "netNamespaceFilePath is deprecated and will be removed in a future version. "+
				"Please migrate to using host networking for CSI plugin pods.")
		}
	}

	if volOptions.BackingSnapshot {
		if err = validateSnapshotBackedVolCapability(req.GetVolumeCapability()); err != nil {
			return nil, err
		}
	}

	mnt, err := mounter.New(volOptions)
	if err != nil {
		log.ErrorLog(ctx, "failed to create mounter for volume %s: %v", volID, err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	err = maybeInitializeFileEncryption(ctx, mnt, volOptions)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Check if the volume is already mounted

	if _, ok := mnt.(*mounter.FuseMounter); ok {
		if err = ns.tryRestoreFuseMountInNodeStage(ctx, stagingTargetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to try to restore FUSE mounts: %v", err)
		}
	}

	isMnt, err := ns.Mounter.IsMountPoint(stagingTargetPath)
	if err != nil {
		log.ErrorLog(ctx, "stat failed: %v", err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	err = ns.setUserIdMapping(ctx, req.GetSecrets(), req.GetVolumeId(), volOptions)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	err = ns.setClientAddress(ctx, req.GetVolumeId(), req.GetSecrets(), volOptions)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if isMnt {
		log.DebugLog(ctx, "cephfs: volume %s is already mounted to %s, skipping", volID, stagingTargetPath)
		if err = maybeUnlockFileEncryption(ctx, volOptions, stagingTargetPath, volID); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}

		ns.startSharedHealthChecker(ctx, req.GetVolumeId(), stagingTargetPath)

		return &csi.NodeStageVolumeResponse{}, nil
	}

	// It's not, mount now
	if err = ns.mount(
		ctx,
		mnt,
		volOptions,
		fsutil.VolumeID(req.GetVolumeId()),
		req.GetStagingTargetPath(),
		req.GetSecrets(),
		req.GetVolumeCapability(),
	); err != nil {
		return nil, err
	}

	log.DebugLog(ctx, "cephfs: successfully mounted volume %s to %s", volID, stagingTargetPath)

	if err = maybeUnlockFileEncryption(ctx, volOptions, stagingTargetPath, volID); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if _, isFuse := mnt.(*mounter.FuseMounter); isFuse {
		// FUSE mount recovery needs NodeStageMountinfo records.

		if err = fsutil.WriteNodeStageMountinfo(volID, &fsutil.NodeStageMountinfo{
			VolumeCapability: req.GetVolumeCapability(),
			Secrets:          req.GetSecrets(),
		}); err != nil {
			log.ErrorLog(ctx, "cephfs: failed to write NodeStageMountinfo for volume %s: %v", volID, err)

			// Try to clean node stage mount.
			if unmountErr := mounter.UnmountAll(ctx, stagingTargetPath); unmountErr != nil {
				log.ErrorLog(ctx, "cephfs: failed to unmount %s in WriteNodeStageMountinfo clean up: %v",
					stagingTargetPath, unmountErr)
			}

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	ns.startSharedHealthChecker(ctx, req.GetVolumeId(), stagingTargetPath)

	return &csi.NodeStageVolumeResponse{}, nil
}

// setUserIdMapping sets the user ID mapping in the CephFS subvolume metadata.
// The user ID is the ceph user used for mounting the subvolume.
// If the volume is a snapshot-backed, the user ID mapping is set on the backing snapshot metadata.
// If the volume is static it does nothing.
func (ns *cephfsNodeServer) setUserIdMapping(
	ctx context.Context, secrets map[string]string,
	volumeId string, volOptions *store.VolumeOptions,
) error {
	if !volOptions.ProvisionVolume {
		return nil
	}

	conn := volOptions.GetConnection()
	subvolumeClient := core.NewSubVolume(conn, &volOptions.SubVolume, volOptions.ClusterID, "")
	metadataKey := core.GetUserIDMappingKey(volumeId, ns.Driver.GetNodeID())
	params := map[string]string{metadataKey: conn.Creds.ID}

	if volOptions.BackingSnapshot {
		cr, err := util.NewAdminCredentials(secrets)
		if err != nil {
			return fmt.Errorf("failed to create credentials from secrets: %w", err)
		}
		defer cr.DeleteCredentials()

		volOpt, _, sid, err := store.NewSnapshotOptionsFromID(ctx, volOptions.BackingSnapshotID, cr, secrets, "")
		if err != nil {
			return err
		}
		defer volOpt.Destroy()
		snapClient := core.NewSnapshot(conn, sid.FsSnapshotName, volOpt.ClusterID, "", &volOpt.SubVolume)
		if err = snapClient.SetAllSnapshotMetadata(params); err != nil {
			return fmt.Errorf("failed to set user ID mapping metadata %s for subvolume snapshot %s: %w",
				metadataKey, sid.FsSnapshotName, err)
		}

		log.DebugLog(ctx, "userID mapping metadata %s set for subvolume snapshot %s",
			metadataKey, sid.FsSnapshotName)

		return nil
	}

	err := subvolumeClient.SetAllMetadata(params)
	if err != nil {
		return fmt.Errorf("failed to set user ID mapping %s for subvolume %s: %w",
			metadataKey, volOptions.SubVolume.VolID, err)
	}

	log.DebugLog(ctx, "userID mapping metadata %s set for subvolume %s", metadataKey, volOptions.SubVolume.VolID)

	return nil
}

// setClientAddress extracts the client IP address and stores it in the subvolume metadata.
// The connection.GetAddrs() method returns an address in the format "10.244.0.1:0/2686266785".
// We parse this to extract just the IP address portion (e.g., "10.244.0.1") and store in metadata.
// If the '--enable-fencing' flag is set to false in CSI driver configuration or if the volume is static
// this function does nothing.
func (ns *cephfsNodeServer) setClientAddress(
	ctx context.Context,
	volumeId string,
	secrets map[string]string,
	volOptions *store.VolumeOptions,
) error {
	if !ns.Driver.IsFencingEnabled() || !volOptions.ProvisionVolume {
		return nil
	}

	conn := volOptions.GetConnection()
	address, err := conn.GetAddrs()
	if err != nil {
		return fmt.Errorf("failed to get client address: %w", err)
	}

	// The address we get is 10.244.0.1:0/2686266785 from
	// which we need to extract the IP address.
	ipAddress, err := util.ParseClientIP(address)
	if err != nil {
		return fmt.Errorf("failed to parse client address: %w", err)
	}

	nodeId := ns.Driver.GetNodeID()
	metadataKey := core.GetClientAddressKey(volumeId, nodeId)
	params := map[string]string{metadataKey: ipAddress}
	if volOptions.BackingSnapshot {
		cr, err := util.NewAdminCredentials(secrets)
		if err != nil {
			return fmt.Errorf("failed to create credentials from secrets: %w", err)
		}
		defer cr.DeleteCredentials()

		volOpt, _, sid, err := store.NewSnapshotOptionsFromID(ctx, volOptions.BackingSnapshotID, cr, secrets, "")
		if err != nil {
			return err
		}
		defer volOpt.Destroy()
		snapClient := core.NewSnapshot(conn, sid.FsSnapshotName, volOpt.ClusterID, "", &volOpt.SubVolume)
		if err = snapClient.SetAllSnapshotMetadata(params); err != nil {
			return fmt.Errorf("failed to set client address metadata %s for subvolume snapshot %s/%s: %w",
				metadataKey, sid.FsSubvolName, sid.FsSnapshotName, err)
		}

		log.DebugLog(ctx, "client address %s set in metadata %s for subvolume snapshot %s/%s",
			address, metadataKey, sid.FsSubvolName, sid.FsSnapshotName)

		return nil
	}

	subvolumeClient := core.NewSubVolume(conn, &volOptions.SubVolume, volOptions.ClusterID, "")
	err = subvolumeClient.SetAllMetadata(params)
	if err != nil {
		log.ErrorLog(ctx, "failed to set client address for subvolume %s: %v", volOptions.SubVolume.VolID, err)
	}

	log.DebugLog(ctx, "client address %s set in metadata %s for subvolume %s",
		address, metadataKey, volOptions.SubVolume.VolID)

	return nil
}

// startSharedHealthChecker starts a health-checker on the stagingTargetPath.
// This checker can be shared between multiple containers.
//
// TODO: start a FileChecker for read-writable volumes that have an app-data subdir.
func (ns *cephfsNodeServer) startSharedHealthChecker(ctx context.Context, volumeID, dir string) {
	// The StatChecker works for volumes that do not have a dedicated app-data
	// subdirectory, or are read-only.
	err := ns.healthChecker.StartSharedChecker(volumeID, dir, hc.StatCheckerType)
	if err != nil {
		log.WarningLog(ctx, "failed to start healthchecker: %v", err)
	}
}

func (ns *cephfsNodeServer) mount(
	ctx context.Context,
	mnt mounter.VolumeMounter,
	volOptions *store.VolumeOptions,
	volID fsutil.VolumeID,
	stagingTargetPath string,
	secrets map[string]string,
	volCap *csi.VolumeCapability,
) error {
	cr, err := getCredentialsForVolume(volOptions, secrets)
	if err != nil {
		log.ErrorLog(ctx, "failed to get ceph credentials for volume %s: %v", volID, err)

		return status.Error(codes.Internal, err.Error())
	}
	defer cr.DeleteCredentials()

	log.DebugLog(ctx, "cephfs: mounting volume %s with %s", volID, mnt.Name())

	err = ns.setMountOptions(mnt, volOptions, volCap, util.CsiConfigFile)
	if err != nil {
		log.ErrorLog(ctx, "failed to set mount options for volume %s: %v", volID, err)

		return status.Error(codes.Internal, err.Error())
	}

	if err = mnt.Mount(ctx, stagingTargetPath, cr, volOptions); err != nil {
		log.ErrorLog(ctx,
			"failed to mount volume %s: %v Check dmesg logs if required.",
			volID,
			err)

		return status.Error(codes.Internal, err.Error())
	}

	defer func() {
		if err == nil {
			return
		}

		unmountErr := mounter.UnmountAll(ctx, stagingTargetPath)
		if unmountErr != nil {
			log.ErrorLog(ctx, "failed to clean up mounts in rollback procedure: %v", unmountErr)
		}
	}()

	if volOptions.BackingSnapshot {
		snapshotRoot, err := getBackingSnapshotRoot(ctx, volOptions, stagingTargetPath)
		if err != nil {
			return err
		}

		absoluteSnapshotRoot := path.Join(stagingTargetPath, snapshotRoot)
		err = mounter.BindMount(
			ctx,
			absoluteSnapshotRoot,
			stagingTargetPath,
			true,
			[]string{"bind", "_netdev"},
		)
		if err != nil {
			log.ErrorLog(ctx,
				"failed to bind mount snapshot root %s: %v", absoluteSnapshotRoot, err)

			return status.Error(codes.Internal, err.Error())
		}
	}

	return nil
}

func getBackingSnapshotRoot(
	ctx context.Context,
	volOptions *store.VolumeOptions,
	stagingTargetPath string,
) (string, error) {
	if volOptions.ProvisionVolume {
		// Provisioned snapshot-backed volumes should have their BackingSnapshotRoot
		// already populated.
		return volOptions.BackingSnapshotRoot, nil
	}

	// Pre-provisioned snapshot-backed volumes are more involved:
	//
	// Snapshots created with `ceph fs subvolume snapshot create` have following
	// snap directory name format inside <root path>/.snap:
	//
	//   _<snapshot>_<snapshot inode number>
	//
	// We don't know what <snapshot inode number> is, and so <root path>/.snap
	// needs to be traversed in order to determine the full snapshot directory name.

	snapshotsBase := path.Join(stagingTargetPath, ".snap")

	//nolint:gosec // intended use of a variable for the path
	dir, err := os.Open(snapshotsBase)
	if err != nil {
		log.ErrorLog(ctx, "failed to open %s when searching for snapshot root: %v", snapshotsBase, err)

		return "", status.Error(codes.Internal, err.Error())
	}
	defer dir.Close() //nolint:errcheck // other more important errors are returned

	// Read the contents of <root path>/.snap directory into a string slice.

	contents, err := dir.Readdirnames(0)
	if err != nil {
		log.ErrorLog(ctx, "failed to read %s when searching for snapshot root: %v", snapshotsBase, err)

		return "", status.Error(codes.Internal, err.Error())
	}

	var (
		found           bool
		snapshotDirName string
	)

	// Look through the directory's contents and try to find the correct snapshot
	// dir name. The search must be exhaustive to catch possible ambiguous results.

	for i := range contents {
		if !strings.Contains(contents[i], volOptions.BackingSnapshotID) {
			continue
		}

		if !found {
			found = true
			snapshotDirName = contents[i]
		} else {
			return "", status.Errorf(codes.InvalidArgument, "ambiguous backingSnapshotID %s in %s",
				volOptions.BackingSnapshotID, snapshotsBase)
		}
	}

	if !found {
		return "", status.Errorf(codes.InvalidArgument, "no snapshot with backingSnapshotID %s found in %s",
			volOptions.BackingSnapshotID, snapshotsBase)
	}

	return path.Join(".snap", snapshotDirName), nil
}

// NodePublishVolume mounts the volume mounted to the staging path to the target
// path.
func (ns *cephfsNodeServer) NodePublishVolume(
	ctx context.Context,
	req *csi.NodePublishVolumeRequest,
) (*csi.NodePublishVolumeResponse, error) {
	mountOptions := []string{"bind", "_netdev"}
	if err := util.ValidateNodePublishVolumeRequest(req); err != nil {
		return nil, err
	}

	// Validate that the pod's service account is allowed to mount this volume
	if err := util.ValidateServiceAccountRestriction(ctx,
		req.GetPublishContext()[util.PublishContextServiceAccount],
		req.GetVolumeContext()[util.VolumeContextServiceAccountKey],
		req.GetVolumeId()); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}

	stagingTargetPath := req.GetStagingTargetPath()
	targetPath := req.GetTargetPath()
	volID := fsutil.VolumeID(req.GetVolumeId())

	if acquired := ns.VolumeLocks.TryAcquire(targetPath); !acquired {
		log.ErrorLog(ctx, util.TargetPathOperationAlreadyExistsFmt, targetPath)

		return nil, status.Errorf(codes.Aborted, util.TargetPathOperationAlreadyExistsFmt, targetPath)
	}
	defer ns.VolumeLocks.Release(targetPath)

	volOptions := &store.VolumeOptions{}
	defer volOptions.Destroy()

	if err := volOptions.DetectMounter(req.GetVolumeContext()); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to detect mounter for volume %s: %v", volID, err.Error())
	}

	volMounter, err := mounter.New(volOptions)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create mounter for volume %s: %v", volID, err.Error())
	}

	if err = util.CreateMountPoint(targetPath); err != nil {
		log.ErrorLog(ctx, "failed to create mount point at %s: %v", targetPath, err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	if _, ok := volMounter.(*mounter.FuseMounter); ok {
		if err = ns.tryRestoreFuseMountsInNodePublish(
			ctx,
			volID,
			stagingTargetPath,
			targetPath,
			req.GetVolumeContext(),
		); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to try to restore FUSE mounts: %v", err)
		}
	}

	if req.GetReadonly() {
		mountOptions = append(mountOptions, "ro")
	}

	mountOptions = csicommon.ConstructMountOptions(mountOptions, req.GetVolumeCapability())

	// Ensure staging target path is a mountpoint.

	isMnt, err := ns.Mounter.IsMountPoint(stagingTargetPath)
	if err != nil {
		log.ErrorLog(ctx, "stat failed: %v", err)

		return nil, status.Error(codes.Internal, err.Error())
	} else if !isMnt {
		return nil, status.Errorf(
			codes.Internal, "staging path %s for volume %s is not a mountpoint", stagingTargetPath, volID,
		)
	}

	// Check if the volume is already mounted

	isMnt, err = ns.Mounter.IsMountPoint(targetPath)
	if err != nil {
		log.ErrorLog(ctx, "stat failed: %v", err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	if isMnt {
		log.DebugLog(ctx, "cephfs: volume %s is already bind-mounted to %s", volID, targetPath)

		return &csi.NodePublishVolumeResponse{}, nil
	}

	// It's not, mount now
	encrypted, err := store.IsEncrypted(ctx, req.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if encrypted {
		stagingTargetPath = fscrypt.AppendEncyptedSubdirectory(stagingTargetPath)
		if err = fscrypt.IsDirectoryUnlocked(stagingTargetPath, "ceph"); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	if err = mounter.BindMount(
		ctx,
		stagingTargetPath,
		targetPath,
		req.GetReadonly(),
		mountOptions); err != nil {
		log.ErrorLog(ctx, "failed to bind-mount volume %s: %v", volID, err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	log.DebugLog(ctx, "cephfs: successfully bind-mounted volume %s to %s", volID, targetPath)

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts the volume from the target path.
func (ns *cephfsNodeServer) NodeUnpublishVolume(
	ctx context.Context,
	req *csi.NodeUnpublishVolumeRequest,
) (*csi.NodeUnpublishVolumeResponse, error) {
	var err error
	if err = util.ValidateNodeUnpublishVolumeRequest(req); err != nil {
		return nil, err
	}

	targetPath := req.GetTargetPath()
	volID := req.GetVolumeId()
	if acquired := ns.VolumeLocks.TryAcquire(targetPath); !acquired {
		log.ErrorLog(ctx, util.TargetPathOperationAlreadyExistsFmt, targetPath)

		return nil, status.Errorf(codes.Aborted, util.TargetPathOperationAlreadyExistsFmt, targetPath)
	}
	defer ns.VolumeLocks.Release(targetPath)

	// stop the health-checker that may have been started in NodeGetVolumeHealth()
	ns.healthChecker.StopChecker(volID, targetPath)

	isMnt, err := ns.Mounter.IsMountPoint(targetPath)
	if err != nil {
		log.ErrorLog(ctx, "stat failed: %v", err)

		if os.IsNotExist(err) {
			// targetPath has already been deleted
			log.DebugLog(ctx, "targetPath: %s has already been deleted", targetPath)

			return &csi.NodeUnpublishVolumeResponse{}, nil
		}

		if !util.IsCorruptedMountError(err) {
			return nil, status.Error(codes.Internal, err.Error())
		}

		// Corrupted mounts need to be unmounted properly too,
		// regardless of the mounter used. Continue as normal.
		log.DebugLog(ctx, "cephfs: detected corrupted mount in publish target path %s, trying to unmount anyway", targetPath)
		isMnt = true
	}
	if !isMnt {
		if err = os.Remove(targetPath); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}

		return &csi.NodeUnpublishVolumeResponse{}, nil
	}

	// Unmount the bind-mount
	if err = mounter.UnmountVolume(ctx, targetPath); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	err = os.Remove(targetPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, status.Error(codes.Internal, err.Error())
	}

	log.DebugLog(ctx, "cephfs: successfully unbounded volume %s from %s", req.GetVolumeId(), targetPath)

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeUnstageVolume unstages the volume from the staging path.
func (ns *cephfsNodeServer) NodeUnstageVolume(
	ctx context.Context,
	req *csi.NodeUnstageVolumeRequest,
) (*csi.NodeUnstageVolumeResponse, error) {
	var err error
	if err = util.ValidateNodeUnstageVolumeRequest(req); err != nil {
		return nil, err
	}

	volID := req.GetVolumeId()

	if acquired := ns.VolumeLocks.TryAcquire(volID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volID)
	}
	defer ns.VolumeLocks.Release(volID)

	// stop the checker while holding the lock, NodeGetVolumeHealth could
	// otherwise (re)start the shared checker after it was stopped here
	ns.healthChecker.StopSharedChecker(volID)

	stagingTargetPath := req.GetStagingTargetPath()

	isMnt, err := ns.Mounter.IsMountPoint(stagingTargetPath)
	if err != nil {
		log.ErrorLog(ctx, "stat failed: %v", err)

		switch {
		case os.IsNotExist(err):
			// targetPath has already been deleted
			log.DebugLog(ctx, "targetPath: %s has already been deleted", stagingTargetPath)
		case util.IsCorruptedMountError(err):
			// Corrupted mounts need to be unmounted properly too,
			// regardless of the mounter used. Continue as normal.
			log.DebugLog(ctx,
				"cephfs: detected corrupted mount in staging target path %s, trying to unmount anyway",
				stagingTargetPath)
			isMnt = true
		default:
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	if isMnt {
		// Unmount the volume
		if err = mounter.UnmountAll(ctx, stagingTargetPath); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}

		log.DebugLog(ctx, "cephfs: successfully unmounted volume %s from %s", req.GetVolumeId(), stagingTargetPath)
	}

	// The record restores a crashed ceph-fuse mount, so it has to stay until
	// the staging path is unmounted.
	if err = fsutil.RemoveNodeStageMountinfo(fsutil.VolumeID(volID)); err != nil {
		log.ErrorLog(ctx, "cephfs: failed to remove NodeStageMountinfo for volume %s: %v", volID, err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodeGetCapabilities returns the supported capabilities of the node server.
func (ns *cephfsNodeServer) NodeGetCapabilities(
	ctx context.Context,
	req *csi.NodeGetCapabilitiesRequest,
) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_GET_VOLUME_HEALTH,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
					},
				},
			},
		},
	}, nil
}

// NodeGetVolumeStats returns volume stats.
func (ns *cephfsNodeServer) NodeGetVolumeStats(
	ctx context.Context,
	req *csi.NodeGetVolumeStatsRequest,
) (*csi.NodeGetVolumeStatsResponse, error) {
	var err error
	targetPath := req.GetVolumePath()
	if targetPath == "" {
		err = fmt.Errorf("targetpath %v is empty", targetPath)

		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	volumeID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if acquired := ns.VolumeLocks.TryAcquire(targetPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.TargetPathOperationAlreadyExistsFmt, targetPath)
	}
	defer ns.VolumeLocks.Release(targetPath)

	// health check first, return without stats if unhealthy
	healthy, msg := ns.healthChecker.IsHealthy(volumeID, targetPath)

	// If healthy and an error is returned, it either means that the checker
	// was not started or it is running but has not completed its
	// first health-check cycle yet.
	// This could happen when the node-plugin was restarted and the
	// volume is already staged and published.
	if healthy && msg != nil {
		// Start a StatChecker for the mounted targetPath, this prevents
		// writing a file in the user-visible location. Ideally a (shared)
		// FileChecker is started with the stagingTargetPath, but we can't
		// get the stagingPath from the request easily.
		// TODO: resolve the stagingPath like rbd.getStagingPath() does
		// NOTE: rbd.getStagingPath() uses os.Stat() internally which
		// if called synchronously, could block indefinitely.

		// Start the background checker but return immediately. If the mount
		// is unresponsive, os.Stat() would block, holding the VolumeLock
		// (acquired above) and preventing all future calls for this path
		// from reaching isHealthy(). The background checker will do the
		// stat(), the next periodic call will pick up the result (or detect
		// the timeout).
		err = ns.healthChecker.StartChecker(req.GetVolumeId(), targetPath, hc.StatCheckerType)
		if err != nil {
			log.WarningLog(ctx, "failed to start healthchecker: %v", err)
		}

		return nil, status.Error(codes.Unavailable, "health check not yet available, retry")
	}

	// !healthy indicates a problem with the volume
	if !healthy {
		return nil, status.Error(codes.Unavailable, msg.Error())
	}

	// warning: reaching here should mean that synchronous os.Stat()
	// call is safe and will not indefinitely block/hang
	stat, err := os.Stat(targetPath)
	if err != nil {
		if util.IsCorruptedMountError(err) {
			log.WarningLog(ctx, "corrupted mount detected in %q: %v", targetPath, err)

			return nil, status.Error(codes.Unavailable, err.Error())
		}

		return nil, status.Errorf(codes.InvalidArgument, "failed to get stat for targetpath %q: %v", targetPath, err)
	}

	if stat.Mode().IsDir() {
		err = refreshRStats(targetPath)
		if err != nil {
			log.WarningLog(ctx, "failed to refresh CephFS rstats for %q: %v", targetPath, err)
		}

		return csicommon.FilesystemNodeGetVolumeStats(ctx, ns.Mounter, targetPath, false)
	}

	return nil, status.Errorf(codes.InvalidArgument, "targetpath %q is not a directory or device", targetPath)
}

// NodeGetVolumeHealth returns the health of the volume.
func (ns *cephfsNodeServer) NodeGetVolumeHealth(
	ctx context.Context,
	req *csi.NodeGetVolumeHealthRequest,
) (*csi.NodeGetVolumeHealthResponse, error) {
	volumeID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	targetPath := req.GetVolumePublishPath()
	if targetPath != "" && !strings.HasPrefix(targetPath, "/") {
		return nil, status.Errorf(codes.InvalidArgument, "volume_publish_path %q must be an absolute path", targetPath)
	}

	stagingTargetPath := req.GetStagingTargetPath()
	if stagingTargetPath != "" && !strings.HasPrefix(stagingTargetPath, "/") {
		return nil, status.Errorf(codes.InvalidArgument, "staging_target_path %q must be an absolute path", stagingTargetPath)
	}

	// VolumePublishPath is optional; fall back to StagingTargetPath when
	// absent. The staging path is shared by all publish paths, and
	// serialized with stage/unstage by the volumeID.
	lockID := targetPath
	startChecker := ns.healthChecker.StartChecker
	if targetPath == "" && stagingTargetPath != "" {
		targetPath = stagingTargetPath
		lockID = volumeID
		startChecker = ns.healthChecker.StartSharedChecker
	}

	if lockID != "" {
		if acquired := ns.VolumeLocks.TryAcquire(lockID); !acquired {
			return nil, status.Errorf(codes.Aborted, util.TargetPathOperationAlreadyExistsFmt, lockID)
		}
		defer ns.VolumeLocks.Release(lockID)
	}

	healthy, msg := ns.healthChecker.IsHealthy(volumeID, targetPath)

	// healthy && msg != nil means the checker has not started yet.
	if healthy && msg != nil {
		if targetPath != "" {
			if err := startChecker(volumeID, targetPath, hc.StatCheckerType); err != nil {
				log.WarningLog(ctx, "failed to start healthchecker: %v", err)
			}
		}

		return &csi.NodeGetVolumeHealthResponse{
			VolumeHealth: &csi.VolumeHealth{
				VolumeId: volumeID,
			},
		}, nil
	}

	if !healthy {
		// the checker could not find the path anymore, the volume is gone
		if errors.Is(msg, os.ErrNotExist) {
			return nil, status.Error(codes.NotFound, msg.Error())
		}

		return &csi.NodeGetVolumeHealthResponse{
			VolumeHealth: &csi.VolumeHealth{
				VolumeId: volumeID,
				HealthStatuses: []*csi.VolumeHealth_VolumeHealthEntry{
					{
						Status:  csi.VolumeHealthErrorType_INACCESSIBLE,
						Reason:  "VolumeInaccessible",
						Message: msg.Error(),
					},
				},
			},
		}, nil
	}

	return &csi.NodeGetVolumeHealthResponse{
		VolumeHealth: &csi.VolumeHealth{
			VolumeId: volumeID,
		},
	}, nil
}

// setMountOptions updates the kernel/fuse mount options from CSI config file if it exists.
// If not, it falls back to returning the kernelMountOptions/fuseMountOptions from the command line.
func (ns *cephfsNodeServer) setMountOptions(
	mnt mounter.VolumeMounter,
	volOptions *store.VolumeOptions,
	volCap *csi.VolumeCapability,
	csiConfigFile string,
) error {
	var (
		configuredMountOptions   string
		readAffinityMountOptions string
		kernelMountOptions       string
		fuseMountOptions         string
		mountOptions             []string
		err                      error
	)
	if m := volCap.GetMount(); m != nil {
		mountOptions = m.GetMountFlags()
	}

	if volOptions.ClusterID != "" {
		kernelMountOptions, fuseMountOptions, err = util.GetCephFSMountOptions(csiConfigFile, volOptions.ClusterID)
		if err != nil {
			return err
		}

		// read affinity mount options
		readAffinityMountOptions, err = util.GetReadAffinityMapOptions(
			csiConfigFile, volOptions.ClusterID, ns.CLIReadAffinityOptions, ns.NodeLabels,
		)
		if err != nil {
			return err
		}
	}

	switch mnt.(type) {
	case *mounter.FuseMounter:
		configuredMountOptions = ns.fuseMountOptions
		// override if fuseMountOptions are set
		if fuseMountOptions != "" {
			configuredMountOptions = fuseMountOptions
		}
		volOptions.FuseMountOptions = util.MountOptionsAdd(volOptions.FuseMountOptions, configuredMountOptions)
		volOptions.FuseMountOptions = util.MountOptionsAdd(volOptions.FuseMountOptions, mountOptions...)
	case mounter.KernelMounter:
		configuredMountOptions = ns.kernelMountOptions
		// override of kernelMountOptions are set
		if kernelMountOptions != "" {
			configuredMountOptions = kernelMountOptions
		}
		volOptions.KernelMountOptions = util.MountOptionsAdd(volOptions.KernelMountOptions, configuredMountOptions)
		volOptions.KernelMountOptions = util.MountOptionsAdd(volOptions.KernelMountOptions, readAffinityMountOptions)
		volOptions.KernelMountOptions = util.MountOptionsAdd(volOptions.KernelMountOptions, mountOptions...)
	}

	const readOnly = "ro"
	mode := volCap.GetAccessMode().GetMode()
	if mode == csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY ||
		mode == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
		switch mnt.(type) {
		case *mounter.FuseMounter:
			if !slices.Contains(strings.Split(volOptions.FuseMountOptions, ","), readOnly) {
				volOptions.FuseMountOptions = util.MountOptionsAdd(volOptions.FuseMountOptions, readOnly)
			}
		case mounter.KernelMounter:
			if !slices.Contains(strings.Split(volOptions.KernelMountOptions, ","), readOnly) {
				volOptions.KernelMountOptions = util.MountOptionsAdd(volOptions.KernelMountOptions, readOnly)
			}
		}
	}

	return nil
}
