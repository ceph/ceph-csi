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
package rbd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	osdAdmin "github.com/ceph/go-ceph/common/admin/osd"
	librbd "github.com/ceph/go-ceph/rbd"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	rbderrors "github.com/ceph/ceph-csi/internal/rbd/errors"
	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/k8s"
	"github.com/ceph/ceph-csi/internal/util/log"
)

const (
	oneGB = 1073741824
)

// ControllerServer struct of rbd CSI driver with supported methods of CSI
// controller server spec.
type ControllerServer struct {
	*csicommon.DefaultControllerServer
	// A map storing all volumes with ongoing operations so that additional operations
	// for that same volume (as defined by VolumeID/volume name) return an Aborted error
	VolumeLocks *util.IDLocker

	// A map storing all volumes with ongoing operations so that additional operations
	// for that same snapshot (as defined by SnapshotID/snapshot name) return an Aborted error
	SnapshotLocks *util.IDLocker

	// A map storing all volumes/snapshots with ongoing operations.
	OperationLocks *util.OperationLock

	// A map storing all volumes with ongoing operations so that additional operations
	// for that same volume (as defined by volumegroup ID/volumegroup name) return an Aborted error
	VolumeGroupLocks *util.IDLocker

	// Cluster name
	ClusterName string
}

func (cs *ControllerServer) validateVolumeReq(ctx context.Context, req *csi.CreateVolumeRequest) error {
	if err := cs.Driver.ValidateControllerServiceRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME); err != nil {
		log.ErrorLog(ctx, "invalid create volume req: %v", protosanitizer.StripSecrets(req))

		return err
	}
	// Check sanity of request Name, Volume Capabilities
	if req.GetName() == "" {
		return status.Error(codes.InvalidArgument, "volume Name cannot be empty")
	}
	if req.GetVolumeCapabilities() == nil {
		return status.Error(codes.InvalidArgument, "volume Capabilities cannot be empty")
	}
	options := req.GetParameters()
	if err := validateVolumePlacement(options); err != nil {
		return err
	}
	if value, ok := options["dataPool"]; ok && value == "" {
		return status.Error(codes.InvalidArgument, "empty datapool name to provision volume from")
	}
	if value, ok := options["radosNamespace"]; ok && value == "" {
		return status.Error(codes.InvalidArgument, "empty namespace name to provision volume from")
	}
	if value, ok := options["volumeNamePrefix"]; ok && value == "" {
		return status.Error(codes.InvalidArgument, "empty volume name prefix to provision volume from")
	}

	// Allow readonly access mode for volume with content source
	err := util.CheckReadOnlyManyIsSupported(req)
	if err != nil {
		return err
	}

	err = validateStriping(req.GetParameters())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	return nil
}

func validateVolumePlacement(options map[string]string) error {
	_, hasGroup := options[util.TopologyGroupKey]
	if hasGroup {
		if err := validateTopologyGroup(options); err != nil {
			return err
		}
	} else if options[util.ClusterIDKey] == "" {
		return status.Error(codes.InvalidArgument, "empty cluster ID to provision volume from")
	}
	poolValue, poolOK := options["pool"]
	topologyConstrainedPoolsValue, topologyOK := options["topologyConstrainedPools"]
	if !poolOK {
		if topologyOK && topologyConstrainedPoolsValue == "" {
			return status.Error(codes.InvalidArgument, "empty pool name or topologyConstrainedPools to provision volume")
		} else if !topologyOK && !hasGroup {
			return status.Error(codes.InvalidArgument, "missing or empty pool name to provision volume from")
		}
	} else if poolValue == "" {
		return status.Error(codes.InvalidArgument, "missing or empty pool name to provision volume from")
	}

	return nil
}

func validateStriping(parameters map[string]string) error {
	stripeUnit := parameters["stripeUnit"]
	stripeCount := parameters["stripeCount"]
	if stripeUnit != "" && stripeCount == "" {
		return errors.New("stripeCount must be specified when stripeUnit is specified")
	}

	if stripeUnit == "" && stripeCount != "" {
		return errors.New("stripeUnit must be specified when stripeCount is specified")
	}

	objectSize := parameters["objectSize"]
	if objectSize != "" {
		objSize, err := strconv.ParseUint(objectSize, 10, 64)
		if err != nil {
			return fmt.Errorf("failed to parse objectSize %s: %w", objectSize, err)
		}
		// check objectSize is power of 2
		/*
			Take 2^3=8 for example.
			x & (x-1)
			8 & 7
			1000 & 0111 = 0000
		*/
		if objSize == 0 || (objSize&(objSize-1)) != 0 {
			return fmt.Errorf("objectSize %s is not power of 2", objectSize)
		}
	}

	return nil
}

// validateQoSParameters validates QoS parameters from VolumeAttributesClass
// based on the configured mounter type. The cgroup QoS params (maxReadIops,
// maxWriteIops, maxReadBps, maxWriteBps) overlap with NBD max-limit params,
// so disambiguation must be mounter-based.
func validateQoSParameters(mutableParams map[string]string, mounter string) error {
	if mounter == rbdNbdMounter {
		// NBD mounter: only NBD QoS params are valid.
		// The shared keys (maxReadIops, etc.) serve as NBD max limits here.
		if HasQoSParams(mutableParams) {
			if unknown := unrecognizedKeys(mutableParams, nbdQoSKnownKeys); len(unknown) > 0 {
				return fmt.Errorf("mutable parameters %v are not recognized QoS parameters for %q mounter",
					unknown, mounter)
			}

			return validateNBDQoSParams(mutableParams)
		}

		keys := slices.Sorted(maps.Keys(mutableParams))

		return fmt.Errorf("mutable parameters %v for %q mounter are missing required base QoS parameters",
			keys, mounter)
	}

	// krbd mounter: only cgroup v2 QoS params are supported.
	// Reject any NBD-specific params that won't be applied via cgroup.
	if HasQoSParams(mutableParams) {
		keys := slices.Sorted(maps.Keys(mutableParams))

		return fmt.Errorf("mutable parameters %v contain NBD-specific QoS parameters not supported with %q mounter",
			keys, mounter)
	}

	if hasCgroupQoSParams(mutableParams) {
		if unknown := unrecognizedKeys(mutableParams, cgroupQoSKnownKeys()); len(unknown) > 0 {
			return fmt.Errorf("mutable parameters %v are not recognized QoS parameters for %q mounter",
				unknown, mounter)
		}

		if err := validateCgroupQoSParams(mutableParams); err != nil {
			return fmt.Errorf("invalid cgroup QoS parameters: %w", err)
		}

		return nil
	}

	keys := slices.Sorted(maps.Keys(mutableParams))

	return fmt.Errorf("mutable parameters %v for %q mounter are missing required cgroup QoS parameters",
		keys, mounter)
}

// unrecognizedKeys returns parameter keys not present in the known set.
func unrecognizedKeys(params map[string]string, known []string) []string {
	knownSet := make(map[string]struct{}, len(known))
	for _, k := range known {
		knownSet[k] = struct{}{}
	}

	var unknown []string
	for k := range params {
		if _, ok := knownSet[k]; !ok {
			unknown = append(unknown, k)
		}
	}

	slices.Sort(unknown)

	return unknown
}

// parseVolCreateRequest take create volume `request` argument and make use of the
// request arguments for subsequent calls.
func (cs *ControllerServer) parseVolCreateRequest(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	cr *util.Credentials,
) (*rbdVolume, error) {
	// TODO (sbezverk) Last check for not exceeding total storage capacity

	// below capability check indicates that we support both {SINGLE_NODE or MULTI_NODE} WRITERs and the `isMultiWriter`
	// flag has been set accordingly.
	isMultiWriter, isBlock := csicommon.IsBlockMultiWriter(req.GetVolumeCapabilities())

	// below return value has set, if it is RWO mode File PVC.
	isRWOFile := csicommon.IsFileRWO(req.GetVolumeCapabilities())

	// below return value has set, if it is ReadOnly capability.
	isROOnly := csicommon.IsReaderOnly(req.GetVolumeCapabilities())
	// We want to fail early if the user is trying to create a RWX on a non-block type device
	if !isRWOFile && !isBlock && !isROOnly {
		return nil, status.Error(
			codes.InvalidArgument,
			"multi node access modes are only supported on rbd `block` type volumes")
	}

	if imageFeatures, ok := req.GetParameters()["imageFeatures"]; !checkValidImageFeatures(imageFeatures, ok) {
		return nil, status.Error(codes.InvalidArgument, "empty imageFeatures parameter")
	}

	// if it's NOT SINGLE_NODE_WRITER, and it's BLOCK we'll set the parameter to ignore the in-use checks
	rbdVol, err := genVolFromVolumeOptions(
		ctx,
		req.GetParameters(),
		isMultiWriter && isBlock,
		false)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// set cluster name on volume
	rbdVol.ClusterName = cs.ClusterName

	// if the KMS is of type VaultToken, additional metadata is needed
	// depending on the tenant, the KMS can be configured with other
	// options
	// FIXME: this works only on Kubernetes, how do other CO supply metadata?
	// namespace is derived from the `csi.storage.k8s.io/pvc/namespace`
	// parameter.

	// get the owner of the PVC which is required for few encryption related operations
	rbdVol.Owner = k8s.GetOwner(req.GetParameters())

	err = rbdVol.initKMS(ctx, req.GetParameters(), req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	rbdVol.RequestName = req.GetName()

	// Volume Size - Default is 1 GiB
	volSizeBytes := int64(oneGB)
	if req.GetCapacityRange() != nil {
		volSizeBytes = req.GetCapacityRange().GetRequiredBytes()
	}

	// always round up the request size in bytes to the nearest MiB/GiB
	rbdVol.VolSize = util.RoundOffBytes(volSizeBytes)
	// RequestedVolSize has the size of the volume requested by the user.
	rbdVol.RequestedVolSize = rbdVol.VolSize

	// start with pool the same as journal pool, in case there is a topology
	// based split, pool for the image will be updated subsequently
	rbdVol.JournalPool = rbdVol.Pool

	// store topology information from the request
	rbdVol.TopologyPools, rbdVol.TopologyRequirement, err = util.GetTopologyFromRequest(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Validate QoS parameters from VolumeAttributesClass before creating the image.
	// This ensures we fail early if parameters are invalid, avoiding orphaned resources.
	mutableParams := req.GetMutableParameters()
	if len(mutableParams) > 0 {
		err = validateQoSParameters(mutableParams, rbdVol.Mounter)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		// Store BaseVolSize for capacity-based QoS calculations.
		if v, ok := mutableParams[baseVolSizeBytes]; ok && v != "" {
			rbdVol.BaseVolSize = v
		}
	}

	err = rbdVol.Connect(cr)
	if err != nil {
		log.ErrorLog(ctx, "failed to connect to volume %v: %v", rbdVol.RbdImageName, err)

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	// NOTE: rbdVol does not contain VolID and RbdImageName populated, everything
	// else is populated post create request parsing
	return rbdVol, nil
}

func (rbdVol *rbdVolume) ToCSI(ctx context.Context) (*csi.Volume, error) {
	switch {
	case rbdVol.VolID == "":
		return nil, fmt.Errorf("%q does not have a volume-id set", rbdVol)
	case rbdVol.Pool == "":
		return nil, fmt.Errorf("%q does not have a pool set", rbdVol)
	case rbdVol.JournalPool == "":
		return nil, fmt.Errorf("%q does not have a journal-pool set", rbdVol)
	case rbdVol.RbdImageName == "":
		return nil, fmt.Errorf("%q does not have an image-name set", rbdVol)
	}

	vol := &csi.Volume{
		VolumeId:      rbdVol.VolID,
		CapacityBytes: rbdVol.VolSize,
		VolumeContext: map[string]string{
			"pool":        rbdVol.Pool,
			"journalPool": rbdVol.JournalPool,
			"imageName":   rbdVol.RbdImageName,
		},
	}

	if rbdVol.RadosNamespace != "" {
		vol.VolumeContext["radosNamespace"] = rbdVol.RadosNamespace
	}

	if rbdVol.DataPool != "" {
		vol.VolumeContext["dataPool"] = rbdVol.DataPool
	}

	if len(rbdVol.AccessibleTopologies) > 0 {
		vol.AccessibleTopology = rbdVol.AccessibleTopologies
	} else if rbdVol.Topology != nil {
		vol.AccessibleTopology = []*csi.Topology{
			{
				Segments: rbdVol.Topology,
			},
		}
	}

	return vol, nil
}

func buildCreateVolumeResponse(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	rbdVol *rbdVolume,
) (*csi.CreateVolumeResponse, error) {
	volume, err := rbdVol.ToCSI(ctx)
	if err != nil {
		return nil, status.Errorf(
			codes.Internal,
			"BUG, can not happen: failed to convert volume %q to CSI type: %v",
			rbdVol, err)
	}

	volume.ContentSource = req.GetVolumeContentSource()

	maps.Copy(volume.GetVolumeContext(), util.GetVolumeContext(req.GetParameters()))

	return &csi.CreateVolumeResponse{Volume: volume}, nil
}

// getGRPCErrorForCreateVolume converts the returns the GRPC errors based on
// the input error types it expected to use only for CreateVolume as we need to
// return different GRPC codes for different functions based on the input.
func getGRPCErrorForCreateVolume(err error) error {
	if errors.Is(err, rbderrors.ErrVolNameConflict) {
		return status.Error(codes.AlreadyExists, err.Error())
	}
	if errors.Is(err, rbderrors.ErrFlattenInProgress) {
		return status.Error(codes.Aborted, err.Error())
	}
	if errors.Is(err, rbderrors.ErrFlattenDisabled) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}

	return util.StatusFromCephError(err, codes.Internal)
}

func checkValidCreateVolumeRequest(rbdVol, parentVol *rbdVolume, rbdSnap *rbdSnapshot) error {
	var err error
	switch {
	case rbdSnap != nil:
		err = rbdSnap.isCompatibleEncryption(&rbdVol.rbdImage)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "cannot restore from snapshot %s: %s", rbdSnap, err.Error())
		}

		err = rbdSnap.isCompabitableClone(&rbdVol.rbdImage)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "cannot restore from snapshot %s: %s", rbdSnap, err.Error())
		}

	case parentVol != nil:
		err = parentVol.isCompatibleEncryption(&rbdVol.rbdImage)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "cannot clone from volume %s: %s", parentVol, err.Error())
		}

		err = parentVol.isCompabitableClone(&rbdVol.rbdImage)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "cannot clone from volume %s: %s", parentVol, err.Error())
		}
	}

	return nil
}

// CreateVolume creates the volume in backend.
func (cs *ControllerServer) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {
	err := cs.validateVolumeReq(ctx, req)
	if err != nil {
		return nil, err
	}

	req, accessible, err := resolveVolumeTopology(req, cs.Driver.GetName())
	if err != nil {
		return nil, err
	}

	// TODO: create/get a connection from the ConnPool, and do not pass the
	// credentials to any of the utility functions.

	cr, err := util.NewUserCredentialsWithMigration(req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()
	rbdVol, err := cs.parseVolCreateRequest(ctx, req, cr)
	if err != nil {
		return nil, err
	}
	defer rbdVol.Destroy(ctx)
	rbdVol.AccessibleTopologies = accessible
	// Existence and conflict checks
	if acquired := cs.VolumeLocks.TryAcquire(req.GetName()); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, req.GetName())

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, req.GetName())
	}
	defer cs.VolumeLocks.Release(req.GetName())

	parentVol, rbdSnap, err := checkContentSource(ctx, req, cr)
	if err != nil {
		return nil, err
	}
	defer parentVol.Destroy(ctx)
	defer rbdSnap.Destroy(ctx)

	err = updateTopologyConstraints(rbdVol, rbdSnap)
	if err != nil {
		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	found, err := rbdVol.Exists(ctx, parentVol)
	if err != nil {
		return nil, getGRPCErrorForCreateVolume(err)
	} else if found {
		resp, repairErr := cs.repairExistingVolume(ctx, req, rbdVol, rbdSnap)

		return resp, util.StatusFromCephError(repairErr, codes.Internal)
	}

	err = checkValidCreateVolumeRequest(rbdVol, parentVol, rbdSnap)
	if err != nil {
		return nil, err
	}

	// Pass the reader-only state so snapshot restores can preserve their parent
	// chain for rbd diff changed-block tracking during incremental backups.
	isReaderOnly := csicommon.AreAllCapabilitiesReaderOnly(req.GetVolumeCapabilities())
	err = flattenParentImage(ctx, parentVol, rbdSnap, cr, isReaderOnly)
	if err != nil {
		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	err = reserveVol(ctx, rbdVol, cr)
	if err != nil {
		return nil, util.StatusFromCephError(err, codes.Internal)
	}
	defer func() {
		if err != nil {
			errDefer := undoVolReservation(ctx, rbdVol, cr)
			if errDefer != nil {
				log.WarningLog(ctx, "failed undoing reservation of volume: %s (%s)", req.GetName(), errDefer)
			}
		}
	}()

	err = cs.createBackingImage(ctx, cr, req.GetSecrets(), rbdVol, parentVol, rbdSnap, req.GetMutableParameters())
	if err != nil {
		if errors.Is(err, rbderrors.ErrFlattenInProgress) {
			return nil, status.Error(codes.Aborted, err.Error())
		}

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	// Set Metadata on PV Create
	metadata := k8s.GetVolumeMetadata(req.GetParameters())
	err = rbdVol.setAllMetadata(metadata)
	if err != nil {
		if deleteErr := rbdVol.Delete(ctx); deleteErr != nil {
			log.ErrorLog(ctx, "failed to delete rbd image: %s with error: %v", rbdVol, deleteErr)
		}

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	return buildCreateVolumeResponse(ctx, req, rbdVol)
}

// flattenParentImage is to be called before proceeding with creating volume,
// with datasource. This function flattens the parent image accordingly to
// make sure no flattening is required during or after the new volume creation.
// For parent volume, it's parent(temp clone or snapshot) is flattened.
// For parent snapshot, the snapshot itself is flattened.
func flattenParentImage(
	ctx context.Context,
	rbdVol *rbdVolume,
	rbdSnap *rbdSnapshot,
	cr *util.Credentials,
	isReaderOnly bool,
) error {
	// flatten the image's parent before the reservation to avoid
	// stale entries in post creation if we return ABORT error and the
	// DeleteVolume RPC is not called.
	// reducing the limit for cloned images to make sure the limit is in range,
	// If the intermediate clone reaches the depth we may need to return ABORT
	// error message as it need to be flatten before continuing, this may leak
	// omap entries and stale temporary snapshots in corner cases, if we reduce
	// the limit and check for the depth of the parent image clain itself we
	// can flatten the parent images before used to avoid the stale omap entries.
	hardLimit := rbdHardMaxCloneDepth
	softLimit := rbdSoftMaxCloneDepth
	if rbdVol != nil {
		// choosing 3, since cloning image creates a temp clone and a final clone which
		// will add a total depth of 2 and the parent image itself adds one depth.
		const depthToAvoidFlatten = 3
		if rbdHardMaxCloneDepth > depthToAvoidFlatten {
			hardLimit = rbdHardMaxCloneDepth - depthToAvoidFlatten
		}
		if rbdSoftMaxCloneDepth > depthToAvoidFlatten {
			softLimit = rbdSoftMaxCloneDepth - depthToAvoidFlatten
		}
		err := rbdVol.flattenParent(ctx, hardLimit, softLimit)
		if err != nil {
			return getGRPCErrorForCreateVolume(err)
		}

		// flatten cloned images if the snapshot count on the parent image
		// exceeds maxSnapshotsOnImage
		err = flattenTemporaryClonedImages(ctx, rbdVol, cr)
		if err != nil {
			return err
		}
	}
	if rbdSnap != nil {
		err := rbdSnap.Connect(cr)
		if err != nil {
			return getGRPCErrorForCreateVolume(err)
		}
		// in case of any error call Destroy for cleanup.
		defer func() {
			if err != nil {
				rbdSnap.Destroy(ctx)
			}
		}()
		// Avoid flattening ROX snapshot restores so rbd diff can use the parent
		// chain to track changed blocks for incremental backups.
		if isReaderOnly {
			log.DebugLog(ctx,
				"rbd: skipping flatten for read-only snapshot restore %q to preserve the parent chain "+
					"for incremental backup changed-block tracking",
				rbdSnap.RbdSnapName,
			)

			return nil
		}

		// choosing 1, since restore from snapshot adds one depth.
		const depthToAvoidFlatten = 1
		if rbdHardMaxCloneDepth > depthToAvoidFlatten {
			hardLimit = rbdHardMaxCloneDepth - depthToAvoidFlatten
		}
		if rbdSoftMaxCloneDepth > depthToAvoidFlatten {
			softLimit = rbdSoftMaxCloneDepth - depthToAvoidFlatten
		}

		snapVol := rbdSnap.toVolume()
		snapVol.conn = rbdSnap.conn.Copy()
		defer snapVol.Destroy(ctx)

		err = snapVol.flattenRbdImage(ctx, false, hardLimit, softLimit)
		if err != nil {
			return getGRPCErrorForCreateVolume(err)
		}
	}

	return nil
}

// repairExistingVolume checks the existing volume or snapshot and makes sure
// that the state is corrected to what was requested. It is needed to call this
// when the process of creating a volume was interrupted.
func (cs *ControllerServer) repairExistingVolume(ctx context.Context, req *csi.CreateVolumeRequest,
	rbdVol *rbdVolume, rbdSnap *rbdSnapshot,
) (*csi.CreateVolumeResponse, error) {
	vcs := req.GetVolumeContentSource()

	switch {
	// rbdVol is a restore from snapshot, rbdSnap is passed
	case vcs.GetSnapshot() != nil:
		err := rbdSnap.repairEncryptionConfig(ctx, &rbdVol.rbdImage)
		if err != nil {
			return nil, err
		}

		// If the controller restarted after cloning the snapshot but before the
		// normal restore path cleared the inherited NBD QoS image-meta (for
		// example restoring a snapshot created before clones stopped inheriting
		// QoS), that metadata is still on the image. A partial
		// VolumeAttributesClass applied below only overwrites the supplied keys
		// and would leave the inherited write/total limits and per-GiB metadata
		// behind, so clear it here as createVolumeFromSnapshot does.
		err = rbdVol.unsetAllMetadata(nbdQoSMetadataKeys())
		if err != nil {
			log.ErrorLog(ctx, "failed to unset QoS metadata on rbd image %q: %v", rbdVol, err)

			return nil, err
		}

		// expand the image if the requested size is greater than the current size
		err = rbdVol.expand()
		if err != nil {
			log.ErrorLog(ctx, "failed to resize volume %s: %v", rbdVol, err)

			return nil, err
		}

	// rbdVol is a clone from parentVol
	case vcs.GetVolume() != nil:
		// If the controller restarted after cloning but before the normal clone
		// path cleared the inherited NBD QoS image-meta (for example a clone of a
		// parent created before clones stopped inheriting QoS), that metadata is
		// still on the image. A partial VolumeAttributesClass applied below only
		// overwrites the supplied keys and would leave the inherited write/total
		// limits and per-GiB metadata behind, so clear it here as the clone path does.
		err := rbdVol.unsetAllMetadata(nbdQoSMetadataKeys())
		if err != nil {
			log.ErrorLog(ctx, "failed to unset QoS metadata on rbd image %q: %v", rbdVol, err)

			return nil, err
		}

		// expand the image if the requested size is greater than the current size
		err = rbdVol.expand()
		if err != nil {
			log.ErrorLog(ctx, "failed to resize volume %s: %v", rbdVol, err)

			return nil, err
		}

	default:
		// setup encryption again to make sure everything is in place.
		if rbdVol.isBlockEncrypted() {
			err := rbdVol.setupBlockEncryption(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to setup encryption for image %s: %w", rbdVol, err)
			}
		}
	}

	// Set metadata on restart of provisioner pod when image exist
	metadata := k8s.GetVolumeMetadata(req.GetParameters())
	err := rbdVol.setAllMetadata(metadata)
	if err != nil {
		return nil, err
	}

	// Apply QoS parameters from the VolumeAttributesClass when present. When no
	// QoS parameters are supplied, any existing QoS on the image is left
	// unchanged (QoS is never cleared based on the absence of keys).
	// This handles both traditional NBD QoS and cgroup v2 QoS.
	// Use the existing image size (refreshed by Exists) for capacity-based QoS,
	// so replaying CreateVolume with the original request size does not shrink an
	// already expanded volume's limits.
	if mutableParameters := req.GetMutableParameters(); len(mutableParameters) > 0 {
		rbdVol.RequestedVolSize = rbdVol.VolSize
		err = rbdVol.modifyVolumeAttributes(ctx, mutableParameters)
		if err != nil {
			log.ErrorLog(ctx, "failed to apply QoS for rbd image: %s with error: %v", rbdVol, err)

			return nil, err
		}
	}

	return buildCreateVolumeResponse(ctx, req, rbdVol)
}

// check snapshots on the rbd image, as we have limit from krbd that an image
// cannot have more than 510 snapshot at a given point of time. If the
// snapshots are more than the `maxSnapshotsOnImage` Add a task to flatten all
// the temporary cloned images and return ABORT error message. If the snapshots
// are more than the `minSnapshotOnImage` Add a task to flatten all the
// temporary cloned images.
func flattenTemporaryClonedImages(ctx context.Context, rbdVol *rbdVolume, cr *util.Credentials) error {
	snapAndChildrenInfo, err := rbdVol.listSnapAndChildren()
	if err != nil {
		if errors.Is(err, rbderrors.ErrImageNotFound) {
			return status.Error(codes.InvalidArgument, err.Error())
		}

		return util.StatusFromCephError(err, codes.Internal)
	}
	children := make([]string, 0)
	// order the temp clone images first followed by the volume snapshot
	// images so that the temp clone images are flattened first.
	// This is done in order to:
	// - increase number of snapshots which can be supported for
	// changed block tracking(rbd snap diff).
	// - favor scalability since multiple PVCs can be restored from same
	// volumesnapshot versus just one PVC-PVC clone.
	children = append(children, snapAndChildrenInfo.TempCloneChildren...)
	children = append(children, snapAndChildrenInfo.VolumeSnapshotChildren...)
	snaps := snapAndChildrenInfo.SnapInfoList

	if len(snaps) > int(maxSnapshotsOnImage) {
		log.DebugLog(
			ctx,
			"snapshots count %d on image: %s reached configured hard limit %d",
			len(snaps),
			rbdVol,
			maxSnapshotsOnImage)

		if len(children) == 0 {
			// if none of the child images(are in trash) exist, we can't flatten them.
			// return ResourceExhausted error message as we have reached the hard limit.
			log.ErrorLog(ctx, "child images of image %q cannot be flatten", rbdVol)

			return status.Errorf(codes.ResourceExhausted,
				"rbd image %q has %d snapshots but child images cannot be flattened",
				rbdVol, len(snaps))
		}
		if flattenDisabled() {
			// flattening is disabled, still report ResourceExhausted at the hard limit.
			log.DebugLog(ctx, "flattening disabled by feature gate %s, not flattening cloned images", util.DisableRBDFlatten)

			return status.Errorf(codes.ResourceExhausted, "rbd image %s has %d snapshots", rbdVol, len(snaps))
		}
		err = flattenClonedRbdImages(
			ctx,
			children,
			rbdVol.Pool,
			rbdVol.Monitors,
			rbdVol.RadosNamespace,
			rbdVol.RbdImageName,
			cr)
		if err != nil {
			return util.StatusFromCephError(err, codes.Internal)
		}

		return status.Errorf(codes.ResourceExhausted, "rbd image %s has %d snapshots", rbdVol, len(snaps))
	}

	if len(snaps) > int(minSnapshotsOnImageToStartFlatten) {
		log.DebugLog(
			ctx,
			"snapshots count %d on image: %s reached configured soft limit %d",
			len(snaps),
			rbdVol,
			minSnapshotsOnImageToStartFlatten)
		if len(children) == 0 {
			// if none of the child images(are in trash) exist, we can't flatten them.
			// return nil since we have only reach the soft limit.
			log.DebugLog(ctx, "child images of image %q cannot be flatten", rbdVol)

			return nil
		}
		if flattenDisabled() {
			// flattening is disabled, skip flattening at the soft limit.
			log.DebugLog(ctx, "flattening disabled by feature gate %s, not flattening cloned images", util.DisableRBDFlatten)

			return nil
		}
		// If we start flattening all the snapshots at one shot the volume
		// creation time will be affected,so we will flatten only the extra
		// snapshots. Use the min of the extra snapshots and the number of children
		// to avoid scenario where number of children are less than the extra snapshots.
		// This occurs when the child images are in trash and not yet deleted.
		extraSnapshots := min((len(snaps) - int(minSnapshotsOnImageToStartFlatten)), len(children))
		children = children[:extraSnapshots]
		err = flattenClonedRbdImages(
			ctx,
			children,
			rbdVol.Pool,
			rbdVol.Monitors,
			rbdVol.RadosNamespace,
			rbdVol.RbdImageName,
			cr)
		if err != nil {
			return util.StatusFromCephError(err, codes.Internal)
		}
	}

	return nil
}

func (cs *ControllerServer) createVolumeFromSnapshot(
	ctx context.Context,
	cr *util.Credentials,
	secrets map[string]string,
	rbdVol *rbdVolume,
	snapshotID string,
) error {
	rbdSnap, err := genSnapFromSnapID(ctx, snapshotID, cr, secrets)
	if err != nil {
		if errors.Is(err, util.ErrPoolNotFound) {
			log.ErrorLog(ctx, "failed to get backend snapshot for %s: %v", snapshotID, err)

			return status.Error(codes.InvalidArgument, err.Error())
		}

		return util.StatusFromCephError(err, codes.Internal)
	}
	defer rbdSnap.Destroy(ctx)

	// update parent name(rbd image name in snapshot)
	rbdSnap.RbdImageName = rbdSnap.RbdSnapName
	parentVol := rbdSnap.toVolume()
	// as we are operating on single cluster reuse the connection
	parentVol.conn = rbdVol.conn.Copy()
	defer parentVol.Destroy(ctx)

	// create clone image and delete snapshot
	err = rbdVol.cloneRbdImageFromSnapshot(ctx, rbdSnap, parentVol)
	if err != nil {
		log.ErrorLog(ctx, "failed to clone rbd image %s from snapshot %s: %v", rbdVol, rbdSnap, err)

		return err
	}

	defer func() {
		if err != nil {
			log.DebugLog(ctx, "Removing clone image %q", rbdVol)
			errDefer := rbdVol.Delete(ctx)
			if errDefer != nil {
				log.ErrorLog(ctx, "failed to delete clone image %q: %v", rbdVol, errDefer)
			}
		}
	}()

	err = rbdVol.unsetAllMetadata(k8s.GetSnapshotMetadataKeys())
	if err != nil {
		log.ErrorLog(ctx, "failed to unset snapshot metadata on rbd image %q: %v", rbdVol, err)

		return err
	}

	// A volume restored from a snapshot whose backing image still carries the
	// parent's NBD QoS image-meta (for example a snapshot created before clones
	// stopped inheriting QoS) would inherit it through the clone. Clear it so the
	// restored volume starts clean; its own VolumeAttributesClass is applied later
	// by modifyVolumeAttributes.
	err = rbdVol.unsetAllMetadata(nbdQoSMetadataKeys())
	if err != nil {
		log.ErrorLog(ctx, "failed to unset QoS metadata on rbd image %q: %v", rbdVol, err)

		return err
	}

	log.DebugLog(ctx, "create volume %s from snapshot %s", rbdVol, rbdSnap)

	err = parentVol.copyEncryptionConfig(ctx, &rbdVol.rbdImage, true)
	if err != nil {
		return fmt.Errorf("failed to copy encryption config for %q: %w", rbdVol, err)
	}

	// resize the volume if the size is different
	// expand the image if the requested size is greater than the current size
	err = rbdVol.expand()
	if err != nil {
		log.ErrorLog(ctx, "failed to resize volume %s: %v", rbdVol, err)

		return err
	}

	return nil
}

func (cs *ControllerServer) createBackingImage(
	ctx context.Context,
	cr *util.Credentials,
	secrets map[string]string,
	rbdVol, parentVol *rbdVolume,
	rbdSnap *rbdSnapshot,
	mutableParameters map[string]string,
) error {
	var err error

	j, err := volJournal.Connect(rbdVol.Monitors, rbdVol.RadosNamespace, cr)
	if err != nil {
		return util.StatusFromCephError(err, codes.Internal)
	}
	defer j.Destroy()

	switch {
	case rbdSnap != nil:
		if err = cs.OperationLocks.GetRestoreLock(rbdSnap.VolID); err != nil {
			log.ErrorLog(ctx, err.Error())

			return status.Error(codes.Aborted, err.Error())
		}
		defer cs.OperationLocks.ReleaseRestoreLock(rbdSnap.VolID)

		err = cs.createVolumeFromSnapshot(ctx, cr, secrets, rbdVol, rbdSnap.VolID)
		if err != nil {
			return err
		}
	case parentVol != nil:
		if err = cs.OperationLocks.GetCloneLock(parentVol.VolID); err != nil {
			log.ErrorLog(ctx, err.Error())

			return status.Error(codes.Aborted, err.Error())
		}
		defer cs.OperationLocks.ReleaseCloneLock(parentVol.VolID)

		err = rbdVol.createCloneFromImage(ctx, parentVol)
		if err != nil {
			return err
		}
	default:
		err = createImage(ctx, rbdVol, cr)
		if err != nil {
			log.ErrorLog(ctx, "failed to create volume: %v", err)

			return util.StatusFromCephError(err, codes.Internal)
		}
	}

	log.DebugLog(ctx, "created image %s backed for request name %s", rbdVol, rbdVol.RequestName)

	defer func() {
		if err != nil {
			if deleteErr := rbdVol.Delete(ctx); deleteErr != nil {
				log.ErrorLog(ctx, "failed to delete rbd image: %s with error: %v", rbdVol, deleteErr)
			}
		}
	}()
	err = rbdVol.storeImageID(ctx, j)
	if err != nil {
		return util.StatusFromCephError(err, codes.Internal)
	}

	if len(mutableParameters) == 0 {
		return nil
	}

	// Apply QoS parameters from the VolumeAttributesClass when present. When no
	// QoS parameters are supplied, any existing QoS on the image is left
	// unchanged (QoS is never cleared based on the absence of keys).
	// This handles both traditional NBD QoS and cgroup v2 QoS.
	// Set RequestedVolSize for QoS capacity-based calculations.
	rbdVol.RequestedVolSize = rbdVol.VolSize

	err = rbdVol.modifyVolumeAttributes(ctx, mutableParameters)
	if err != nil {
		log.ErrorLog(ctx, "failed to apply QoS for rbd image: %s with error: %v", rbdVol, err)

		return util.StatusFromCephError(err, codes.Internal)
	}

	return nil
}

func checkContentSource(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	cr *util.Credentials,
) (*rbdVolume, *rbdSnapshot, error) {
	if req.GetVolumeContentSource() == nil {
		return nil, nil, nil
	}
	volumeSource := req.GetVolumeContentSource()
	switch volumeSource.GetType().(type) {
	case *csi.VolumeContentSource_Snapshot:
		snapshot := req.GetVolumeContentSource().GetSnapshot()
		if snapshot == nil {
			return nil, nil, status.Error(codes.NotFound, "volume Snapshot cannot be empty")
		}
		snapshotID := snapshot.GetSnapshotId()
		if snapshotID == "" {
			return nil, nil, status.Errorf(codes.NotFound, "volume Snapshot ID cannot be empty")
		}
		rbdSnap, err := genSnapFromSnapID(ctx, snapshotID, cr, req.GetSecrets())
		if err != nil {
			rbdSnap.Destroy(ctx)
			log.ErrorLog(ctx, "failed to get backend snapshot for %s: %v", snapshotID, err)
			if errors.Is(err, rbderrors.ErrInvalidVolID) {
				return nil, nil, status.Error(codes.InvalidArgument, err.Error())
			}
			if !errors.Is(err, rbderrors.ErrSnapNotFound) {
				return nil, nil, util.StatusFromCephError(err, codes.Internal)
			}

			return nil, nil, status.Errorf(codes.NotFound, "%s snapshot does not exist", snapshotID)
		}

		return nil, rbdSnap, nil
	case *csi.VolumeContentSource_Volume:
		vol := req.GetVolumeContentSource().GetVolume()
		if vol == nil {
			return nil, nil, status.Error(codes.NotFound, "volume cannot be empty")
		}
		volID := vol.GetVolumeId()
		if err := util.ValidateVolumeID(volID, true); err != nil {
			return nil, nil, status.Error(codes.InvalidArgument, err.Error())
		}
		rbdvol, err := GenVolFromVolID(ctx, volID, cr, req.GetSecrets())
		if err != nil {
			rbdvol.Destroy(ctx)
			log.ErrorLog(ctx, "failed to get backend image for %s: %v", volID, err)
			if errors.Is(err, rbderrors.ErrInvalidVolID) {
				return nil, nil, status.Error(codes.InvalidArgument, err.Error())
			}
			if !errors.Is(err, rbderrors.ErrImageNotFound) {
				return nil, nil, util.StatusFromCephError(err, codes.Internal)
			}

			return nil, nil, status.Errorf(codes.NotFound, "%s image does not exist", volID)
		}

		return rbdvol, nil, nil
	}

	return nil, nil, status.Errorf(codes.InvalidArgument, "not a proper volume source")
}

// checkErrAndUndoReserve work on error from GenVolFromVolID() and undo omap reserve.
// Even-though volumeID is part of rbdVolume struct we take it as an arg here, the main reason
// being, the volume id is getting filled from `GenVolFromVolID->generateVolumeFromVolumeID` call path,
// and this function is operating on the error case/scenario of above call chain, so we can not rely
// on the 'rbdvol->rbdimage->voldID' field.

func (cs *ControllerServer) checkErrAndUndoReserve(
	ctx context.Context,
	err error,
	volumeID string,
	rbdVol *rbdVolume, cr *util.Credentials,
) (*csi.DeleteVolumeResponse, error) {
	if errors.Is(err, util.ErrPoolNotFound) {
		log.WarningLog(ctx, "failed to get backend volume for %s: %v", volumeID, err)

		return &csi.DeleteVolumeResponse{}, nil
	}

	// if error is ErrKeyNotFound, then a previous attempt at deletion was complete
	// or partially complete (image and imageOMap are garbage collected already), hence return
	// success as deletion is complete
	if errors.Is(err, util.ErrKeyNotFound) {
		log.WarningLog(ctx, "failed to volume options for %s: %v", volumeID, err)

		return &csi.DeleteVolumeResponse{}, nil
	}

	if errors.Is(err, rbderrors.ErrInvalidVolID) {
		// likely a static provisioned volume with a volume handle that was
		// never encoded by ceph-csi; retrying will never succeed, so return
		// a terminal error instead of codes.Internal.
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if errors.Is(err, rbderrors.ErrImageNotFound) {
		// The image is already gone from the pool. Removing it from trash
		// requires its ID, which is only recorded in the journal; without it
		// there is nothing actionable left to do and retrying can never
		// recover the ID, so treat the volume as deleted instead of failing
		// the request forever.
		if rbdVol.ImageID == "" {
			log.WarningLog(ctx, "image %q not found and no image ID recorded, assuming it is already deleted", rbdVol)
		} else if notFoundErr := rbdVol.removeImageFromTrash(ctx); notFoundErr != nil {
			return nil, util.StatusFromCephError(
				fmt.Errorf("failed to cleanup image %q: %w", rbdVol, notFoundErr), codes.Internal)
		}
	} else {
		// All errors other than ErrImageNotFound should return an error back to the caller
		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	// If error is ErrImageNotFound then we failed to find the image, but found the imageOMap
	// to lead us to the image, hence the imageOMap needs to be garbage collected, by calling
	// unreserve for the same
	if rbdVol.RequestName == "" {
		// nothing was read from the journal, so there is no reservation to undo
		return &csi.DeleteVolumeResponse{}, nil
	}

	if acquired := cs.VolumeLocks.TryAcquire(rbdVol.RequestName); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, rbdVol.RequestName)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, rbdVol.RequestName)
	}
	defer cs.VolumeLocks.Release(rbdVol.RequestName)

	if err = undoVolReservation(ctx, rbdVol, cr); err != nil {
		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	return &csi.DeleteVolumeResponse{}, nil
}

// DeleteVolume deletes the volume in backend and removes the volume metadata
// from store.
func (cs *ControllerServer) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest,
) (*csi.DeleteVolumeResponse, error) {
	var err error
	if err = cs.Driver.ValidateControllerServiceRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME); err != nil {
		log.ErrorLog(ctx, "invalid delete volume req: %v", protosanitizer.StripSecrets(req))

		return nil, err
	}

	// For now the image get unconditionally deleted, but here retention policy can be checked
	volumeID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	secrets, err := resolveSecretsForID(req.GetSecrets(), volumeID)
	if err != nil {
		return nil, err
	}
	cr, err := util.NewUserCredentialsWithMigration(secrets)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()

	if acquired := cs.VolumeLocks.TryAcquire(volumeID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volumeID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.VolumeLocks.Release(volumeID)

	// lock out volumeID for clone and expand operation
	if err = cs.OperationLocks.GetDeleteLock(volumeID); err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.OperationLocks.ReleaseDeleteLock(volumeID)

	// if this is a migration request volID, delete the volume in backend
	if isMigrationVolID(volumeID) {
		pmVolID, pErr := parseMigrationVolID(volumeID)
		if pErr != nil {
			return nil, status.Error(codes.InvalidArgument, pErr.Error())
		}
		pErr = deleteMigratedVolume(ctx, pmVolID, cr)
		if pErr != nil && !errors.Is(pErr, rbderrors.ErrImageNotFound) {
			return nil, util.StatusFromCephError(pErr, codes.Internal)
		}

		return &csi.DeleteVolumeResponse{}, nil
	}

	rbdVol, err := GenVolFromVolID(ctx, volumeID, cr, secrets)
	defer rbdVol.Destroy(ctx)
	if err != nil {
		return cs.checkErrAndUndoReserve(ctx, err, volumeID, rbdVol, cr)
	}

	// lock out parallel create requests against the same volume name as we
	// clean up the image and associated omaps for the same
	if acquired := cs.VolumeLocks.TryAcquire(rbdVol.RequestName); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, rbdVol.RequestName)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, rbdVol.RequestName)
	}
	defer cs.VolumeLocks.Release(rbdVol.RequestName)

	return cleanupRBDImage(ctx, rbdVol, cr)
}

// cleanupRBDImage removes the rbd image and OMAP metadata associated with it.
func cleanupRBDImage(ctx context.Context,
	rbdVol *rbdVolume, cr *util.Credentials,
) (*csi.DeleteVolumeResponse, error) {
	rm, err := rbdVol.ToMirror()
	if err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	info, err := rm.GetMirroringInfo(ctx)
	if err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, util.StatusFromCephError(err, codes.Internal)
	}
	// Cleanup only omap data if the following condition is met
	// Mirroring is enabled on the image
	// Local image is secondary
	// Local image is in up+replaying state
	if info.GetState() == librbd.MirrorImageEnabled.String() && !info.IsPrimary() {
		// If the image is in a secondary state and its up+replaying means its
		// an healthy secondary and the image is primary somewhere in the
		// remote cluster and the local image is getting replayed. Delete the
		// OMAP data generated as we cannot delete the secondary image. When
		// the image on the primary cluster gets deleted/mirroring disabled,
		// the image on all the remote (secondary) clusters will get
		// auto-deleted. This helps in garbage collecting the OMAP, PVC and PV
		// objects after failback operation.
		sts, rErr := rm.GetGlobalMirroringStatus(ctx)
		if rErr != nil {
			return nil, util.StatusFromCephError(rErr, codes.Internal)
		}

		localStatus, rErr := sts.GetLocalSiteStatus()
		if rErr != nil {
			log.ErrorLog(ctx, "failed to get local status for volume %s: %w", rbdVol.RbdImageName, rErr)

			return nil, util.StatusFromCephError(rErr, codes.Internal)
		}
		if localStatus.IsUP() && localStatus.GetState() == librbd.MirrorImageStatusStateReplaying.String() {
			if err = undoVolReservation(ctx, rbdVol, cr); err != nil {
				log.ErrorLog(ctx, "failed to remove reservation for volume (%s) with backing image (%s) (%s)",
					rbdVol.RequestName, rbdVol.RbdImageName, err)

				return nil, util.StatusFromCephError(err, codes.Internal)
			}

			return &csi.DeleteVolumeResponse{}, nil
		}
		log.ErrorLog(ctx,
			"secondary image status is up=%t and state=%s",
			localStatus.IsUP(),
			localStatus.GetState())
	}

	inUse, err := rbdVol.isInUse()
	if err != nil {
		log.ErrorLog(ctx, "failed getting information for image (%s): (%s)", rbdVol, err)

		return nil, util.StatusFromCephError(err, codes.Internal)
	}
	if inUse {
		log.ErrorLog(ctx, "rbd %s is still being used", rbdVol)

		return nil, status.Errorf(codes.Aborted, "rbd %s is still being used", rbdVol.RbdImageName)
	}

	// Deleting rbd image
	log.DebugLog(ctx, "deleting image %s", rbdVol.RbdImageName)
	if err = rbdVol.Delete(ctx); err != nil {
		log.ErrorLog(ctx, "failed to delete rbd image: %s with error: %v",
			rbdVol, err)

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	if err = undoVolReservation(ctx, rbdVol, cr); err != nil {
		log.ErrorLog(ctx, "failed to remove reservation for volume (%s) with backing image (%s) (%s)",
			rbdVol.RequestName, rbdVol.RbdImageName, err)

		return nil, util.StatusFromCephError(err, codes.Internal)
	}

	return &csi.DeleteVolumeResponse{}, nil
}

// ValidateVolumeCapabilities checks whether the volume capabilities requested
// are supported.
func (cs *ControllerServer) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if err := util.ValidateVolumeID(req.GetVolumeId(), util.IsPreProvisionedVol(req.GetVolumeContext())); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty volume capabilities in request")
	}

	for _, capability := range req.GetVolumeCapabilities() {
		if capability.GetAccessMode().GetMode() != csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER {
			return &csi.ValidateVolumeCapabilitiesResponse{Message: ""}, nil
		}
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: req.GetVolumeCapabilities(),
		},
	}, nil
}

// CreateSnapshot creates the snapshot in backend and stores metadata in store.
//
//nolint:gocyclo,cyclop // TODO: reduce complexity.
func (cs *ControllerServer) CreateSnapshot(
	ctx context.Context,
	req *csi.CreateSnapshotRequest,
) (*csi.CreateSnapshotResponse, error) {
	if err := cs.validateSnapshotReq(ctx, req); err != nil {
		return nil, err
	}

	params, secrets, err := resolveSnapshotParameters(
		ctx, req.GetParameters(), req.GetSecrets(), []string{req.GetSourceVolumeId()})
	if err != nil {
		return nil, err
	}

	cr, err := util.NewUserCredentials(secrets)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer cr.DeleteCredentials()

	// Fetch source volume information
	rbdVol, err := GenVolFromVolID(ctx, req.GetSourceVolumeId(), cr, secrets)
	defer rbdVol.Destroy(ctx)
	if err != nil {
		switch {
		case errors.Is(err, rbderrors.ErrImageNotFound):
			err = status.Errorf(codes.NotFound, "source Volume ID %s not found", req.GetSourceVolumeId())
		case errors.Is(err, util.ErrPoolNotFound):
			log.ErrorLog(ctx, "failed to get backend volume for %s: %v", req.GetSourceVolumeId(), err)
			err = status.Error(codes.NotFound, err.Error())
		case errors.Is(err, rbderrors.ErrInvalidVolID):
			err = status.Error(codes.InvalidArgument, err.Error())
		default:
			err = status.Error(codes.Internal, err.Error())
		}

		return nil, err
	}
	// Check if source volume was created with required image features for snaps
	if !rbdVol.hasSnapshotFeature() {
		return nil, status.Errorf(
			codes.InvalidArgument,
			"volume(%s) has not snapshot feature(layering)",
			req.GetSourceVolumeId())
	}

	rbdSnap, err := genSnapFromOptions(ctx, rbdVol, params)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	rbdSnap.RbdImageName = rbdVol.RbdImageName
	rbdSnap.VolSize = rbdVol.VolSize
	rbdSnap.SourceVolumeID = req.GetSourceVolumeId()
	rbdSnap.RequestName = req.GetName()

	if acquired := cs.SnapshotLocks.TryAcquire(req.GetName()); !acquired {
		log.ErrorLog(ctx, util.SnapshotOperationAlreadyExistsFmt, req.GetName())

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, req.GetName())
	}
	defer cs.SnapshotLocks.Release(req.GetName())

	// Take lock on parent rbd image
	if err = cs.OperationLocks.GetSnapshotCreateLock(rbdSnap.SourceVolumeID); err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.OperationLocks.ReleaseSnapshotCreateLock(rbdSnap.SourceVolumeID)

	// Need to check for already existing snapshot name, and if found
	// check for the requested source volume id and already allocated source volume id
	found, err := checkSnapCloneExists(ctx, rbdVol, rbdSnap, cr)
	if err != nil {
		if errors.Is(err, util.ErrSnapNameConflict) {
			return nil, status.Error(codes.AlreadyExists, err.Error())
		}

		return nil, status.Error(codes.Internal, err.Error())
	}
	if found {
		return cloneFromSnapshot(ctx, rbdVol, rbdSnap, cr, params)
	}

	err = rbdVol.PrepareVolumeForSnapshot(ctx, cr)
	if err != nil {
		return nil, err
	}

	err = reserveSnap(ctx, rbdSnap, rbdVol, cr)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer func() {
		if err != nil && !errors.Is(err, rbderrors.ErrFlattenInProgress) {
			errDefer := undoSnapReservation(ctx, rbdSnap, cr)
			if errDefer != nil {
				log.WarningLog(ctx, "failed undoing reservation of snapshot: %s %v", req.GetName(), errDefer)
			}
		}
	}()

	vol, err := cs.doSnapshotClone(ctx, rbdVol, rbdSnap, cr)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// Update the metadata on snapshot not on the original image
	rbdVol.RbdImageName = rbdSnap.RbdSnapName
	rbdVol.ClusterName = cs.ClusterName

	defer func() {
		if err != nil {
			log.DebugLog(ctx, "Removing clone image %q", rbdVol)
			errDefer := rbdVol.Delete(ctx)
			if errDefer != nil {
				log.ErrorLog(ctx, "failed to delete clone image %q: %v", rbdVol, errDefer)
			}
		}
	}()

	err = rbdVol.unsetAllMetadata(k8s.GetVolumeMetadataKeys())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// The snapshot backing image is cloned from the parent and inherits its NBD
	// QoS image-meta. Clear it so volumes restored from this snapshot do not
	// inherit the parent's QoS; the restored volume's own VolumeAttributesClass
	// is applied later by modifyVolumeAttributes.
	err = rbdVol.removeQOS(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// Set snapshot-name/snapshot-namespace/snapshotcontent-name details
	// on RBD backend image as metadata on create
	metadata := k8s.GetSnapshotMetadata(params)
	err = rbdVol.setAllMetadata(metadata)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// FIXME: doSnapshotClone() returns a rbdVolume, some attributes may be missing?
	snap := vol.toSnapshot()
	snap.SourceVolumeID = rbdSnap.SourceVolumeID

	csiSnap, err := snap.ToCSI(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.CreateSnapshotResponse{
		Snapshot: csiSnap,
	}, nil
}

// cloneFromSnapshot is a helper for CreateSnapshot that continues creating an
// RBD image from an RBD snapshot if the process was interrupted at one point.
func cloneFromSnapshot(
	ctx context.Context,
	rbdVol *rbdVolume,
	rbdSnap *rbdSnapshot,
	cr *util.Credentials,
	parameters map[string]string,
) (*csi.CreateSnapshotResponse, error) {
	vol := rbdSnap.toVolume()
	err := vol.Connect(cr)
	if err != nil {
		uErr := undoSnapshotCloning(ctx, rbdVol, rbdSnap, vol, cr)
		if uErr != nil {
			log.WarningLog(ctx, "failed undoing reservation of snapshot: %s %v", rbdSnap.RequestName, uErr)
		}

		return nil, status.Error(codes.Internal, err.Error())
	}
	defer vol.Destroy(ctx)

	err = rbdVol.copyEncryptionConfig(ctx, &vol.rbdImage, false)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// skip the flatten entirely when disabled, an error here would trigger
	// undoSnapshotCloning and delete an already-created snapshot.
	if !flattenDisabled() {
		err = vol.flattenRbdImage(ctx, false, rbdHardMaxCloneDepth, rbdSoftMaxCloneDepth)
		if errors.Is(err, rbderrors.ErrFlattenInProgress) {
			// if flattening is in progress, return error and do not cleanup
			return nil, status.Error(codes.Internal, err.Error())
		} else if err != nil {
			uErr := undoSnapshotCloning(ctx, rbdVol, rbdSnap, vol, cr)
			if uErr != nil {
				log.WarningLog(ctx, "failed undoing reservation of snapshot: %s %v", rbdSnap.RequestName, uErr)
			}

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	// Update snapshot-name/snapshot-namespace/snapshotcontent-name details on
	// RBD backend image as metadata on restart of provisioner pod when image exist
	if len(parameters) != 0 {
		metadata := k8s.GetSnapshotMetadata(parameters)
		err = rbdVol.setAllMetadata(metadata)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	csiSnap, err := rbdSnap.ToCSI(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.CreateSnapshotResponse{
		Snapshot: csiSnap,
	}, nil
}

func (cs *ControllerServer) validateSnapshotReq(ctx context.Context, req *csi.CreateSnapshotRequest) error {
	if err := cs.Driver.ValidateControllerServiceRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT); err != nil {
		log.ErrorLog(ctx, "invalid create snapshot req: %v", protosanitizer.StripSecrets(req))

		return err
	}

	// Check sanity of request Snapshot Name, Source Volume Id
	if req.GetName() == "" {
		return status.Error(codes.InvalidArgument, "snapshot Name cannot be empty")
	}
	if req.GetSourceVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "source Volume ID cannot be empty")
	}

	options := req.GetParameters()
	if value, ok := options["snapshotNamePrefix"]; ok && value == "" {
		return status.Error(codes.InvalidArgument, "empty snapshot name prefix to provision snapshot from")
	}
	if value, ok := options["pool"]; ok && value == "" {
		return status.Error(codes.InvalidArgument, "empty pool name in which rbd image will be created")
	}

	return nil
}

func (cs *ControllerServer) doSnapshotClone(
	ctx context.Context,
	parentVol *rbdVolume,
	rbdSnap *rbdSnapshot,
	cr *util.Credentials,
) (*rbdVolume, error) {
	// generate cloned volume details from snapshot
	cloneRbd := rbdSnap.toVolume()
	defer cloneRbd.Destroy(ctx)
	// Use the parent volume's image features and ensure that layering and
	// deep-flatten are always enabled for the snapshot backing image.
	f := []string{librbd.FeatureNameLayering, librbd.FeatureNameDeepFlatten}
	cloneRbd.ImageFeatureSet = parentVol.ImageFeatureSet | librbd.FeatureSetFromNames(f)

	// For snapshot creation, the temporary clone must use the same data pool as the parent
	// volume to ensure correct storage placement for erasure-coded pools.
	cloneRbd.DataPool = parentVol.DataPool

	err := cloneRbd.Connect(cr)
	if err != nil {
		return cloneRbd, err
	}

	// create snapshot, clone and delete snapshot
	err = createRBDClone(ctx, parentVol, cloneRbd, rbdSnap, true)
	if err != nil {
		log.ErrorLog(ctx, "failed to create snapshot: %v", err)

		return cloneRbd, err
	}

	defer func() {
		if err != nil {
			if !errors.Is(err, rbderrors.ErrFlattenInProgress) {
				// cleanup clone and snapshot
				errCleanUp := cleanUpSnapshot(ctx, cloneRbd, rbdSnap, cloneRbd)
				if errCleanUp != nil {
					log.ErrorLog(ctx, "failed to cleanup snapshot and clone: %v", errCleanUp)
				}
			}
		}
	}()

	err = parentVol.copyEncryptionConfig(ctx, &cloneRbd.rbdImage, false)
	if err != nil {
		log.ErrorLog(ctx, "failed to copy encryption "+
			"config for %q: %v", cloneRbd, err)

		return nil, err
	}

	err = cloneRbd.createSnapshot(ctx, rbdSnap)
	if err != nil {
		log.ErrorLog(ctx, "failed to create snapshot %s: %v", rbdSnap, err)

		return cloneRbd, err
	}

	err = cloneRbd.getImageID()
	if err != nil {
		log.ErrorLog(ctx, "failed to get image id: %v", err)

		return cloneRbd, err
	}
	// save image ID
	j, err := snapJournal.Connect(rbdSnap.Monitors, rbdSnap.RadosNamespace, cr)
	if err != nil {
		log.ErrorLog(ctx, "failed to connect to cluster: %v", err)

		return cloneRbd, err
	}
	defer j.Destroy()

	err = j.StoreImageID(ctx, rbdSnap.JournalPool, rbdSnap.ReservedID, cloneRbd.ImageID)
	if err != nil {
		log.ErrorLog(ctx, "failed to reserve volume id: %v", err)

		return cloneRbd, err
	}

	return cloneRbd, nil
}

// DeleteSnapshot deletes the snapshot in backend and removes the
// snapshot metadata from store.
func (cs *ControllerServer) DeleteSnapshot(
	ctx context.Context,
	req *csi.DeleteSnapshotRequest,
) (*csi.DeleteSnapshotResponse, error) {
	if err := cs.Driver.ValidateControllerServiceRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT); err != nil {
		log.ErrorLog(ctx, "invalid delete snapshot req: %v", protosanitizer.StripSecrets(req))

		return nil, err
	}

	snapshotID := req.GetSnapshotId()
	if snapshotID == "" {
		return nil, status.Error(codes.InvalidArgument, "snapshot ID cannot be empty")
	}

	secrets, err := resolveSecretsForID(req.GetSecrets(), snapshotID)
	if err != nil {
		return nil, err
	}
	cr, err := util.NewUserCredentials(secrets)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer cr.DeleteCredentials()

	if acquired := cs.SnapshotLocks.TryAcquire(snapshotID); !acquired {
		log.ErrorLog(ctx, util.SnapshotOperationAlreadyExistsFmt, snapshotID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, snapshotID)
	}
	defer cs.SnapshotLocks.Release(snapshotID)

	// lock out snapshotID for restore operation
	if err = cs.OperationLocks.GetDeleteLock(snapshotID); err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.OperationLocks.ReleaseDeleteLock(snapshotID)

	rbdSnap, err := genSnapFromSnapID(ctx, snapshotID, cr, secrets)
	if err != nil {
		rbdSnap.Destroy(ctx)

		if errors.Is(err, rbderrors.ErrInvalidVolID) {
			// likely a static provisioned snapshot with a snapshot handle
			// that was never encoded by ceph-csi; retrying will never
			// succeed, so return a terminal error instead of codes.Internal.
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		// if error is ErrPoolNotFound, the pool is already deleted we don't
		// need to worry about deleting snapshot or omap data, return success
		if errors.Is(err, util.ErrPoolNotFound) {
			log.WarningLog(ctx, "failed to get backend snapshot for %s: %v", snapshotID, err)

			return &csi.DeleteSnapshotResponse{}, nil
		}

		// if error is ErrKeyNotFound, then a previous attempt at deletion was complete
		// or partially complete (snap and snapOMap are garbage collected already), hence return
		// success as deletion is complete
		if errors.Is(err, util.ErrKeyNotFound) {
			log.UsefulLog(ctx, "snapshot %s was been deleted already: %v", snapshotID, err)

			return &csi.DeleteSnapshotResponse{}, nil
		}

		// if the error is ErrImageNotFound, We need to cleanup the image from
		// trash and remove the metadata in OMAP.
		if errors.Is(err, rbderrors.ErrImageNotFound) {
			log.UsefulLog(ctx, "cleaning up leftovers of snapshot %s: %v", snapshotID, err)

			err = cleanUpImageAndSnapReservation(ctx, rbdSnap, cr)
			if err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}

			return &csi.DeleteSnapshotResponse{}, nil
		}

		return nil, status.Error(codes.Internal, err.Error())
	}
	defer rbdSnap.Destroy(ctx)

	// safeguard against parallel create or delete requests against the same
	// name
	if acquired := cs.SnapshotLocks.TryAcquire(rbdSnap.RequestName); !acquired {
		log.ErrorLog(ctx, util.SnapshotOperationAlreadyExistsFmt, rbdSnap.RequestName)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, rbdSnap.RequestName)
	}
	defer cs.SnapshotLocks.Release(rbdSnap.RequestName)

	// Deleting snapshot and cloned volume
	log.DebugLog(ctx, "deleting cloned rbd volume %s", rbdSnap.RbdSnapName)

	err = rbdSnap.Delete(ctx)
	if err != nil {
		log.ErrorLog(ctx, "failed to delete rbd snapshot: %s with error: %v", rbdSnap, err)

		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.DeleteSnapshotResponse{}, nil
}

// cleanUpImageAndSnapReservation cleans up the image from the trash and
// snapshot reservation in rados OMAP.
func cleanUpImageAndSnapReservation(ctx context.Context, rbdSnap *rbdSnapshot, cr *util.Credentials) error {
	rbdVol := rbdSnap.toVolume()
	err := rbdVol.Connect(cr)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	defer rbdVol.Destroy(ctx)

	// cleanup the image from trash if the error is image not found.
	err = rbdVol.removeImageFromTrash(ctx)
	if err != nil {
		log.ErrorLog(ctx, "failed to delete rbd image %q: %v", rbdVol, err)

		return status.Error(codes.Internal, err.Error())
	}
	err = undoSnapReservation(ctx, rbdSnap, cr)
	if err != nil {
		log.ErrorLog(ctx, "failed to remove reservation for snapname (%s) with backing snap %q",
			rbdSnap.RequestName, rbdSnap, err)

		return status.Error(codes.Internal, err.Error())
	}

	return nil
}

// ControllerExpandVolume expand RBD Volumes on demand based on resizer request.
func (cs *ControllerServer) ControllerExpandVolume(
	ctx context.Context,
	req *csi.ControllerExpandVolumeRequest,
) (*csi.ControllerExpandVolumeResponse, error) {
	err := cs.Driver.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_EXPAND_VOLUME)
	if err != nil {
		log.ErrorLog(ctx, "invalid expand volume req: %v", protosanitizer.StripSecrets(req))

		return nil, err
	}

	volID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	capRange := req.GetCapacityRange()
	if capRange == nil {
		return nil, status.Error(codes.InvalidArgument, "capacityRange cannot be empty")
	}

	// lock out parallel requests against the same volume ID
	if acquired := cs.VolumeLocks.TryAcquire(volID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volID)
	}
	defer cs.VolumeLocks.Release(volID)

	secrets, err := resolveSecretsForID(req.GetSecrets(), volID)
	if err != nil {
		return nil, err
	}
	cr, err := util.NewUserCredentialsWithMigration(secrets)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()
	rbdVol, err := genVolFromVolIDWithMigration(ctx, volID, cr, secrets)
	if err != nil {
		switch {
		case errors.Is(err, rbderrors.ErrImageNotFound):
			err = status.Errorf(codes.NotFound, "volume ID %s not found", volID)
		case errors.Is(err, util.ErrPoolNotFound):
			log.ErrorLog(ctx, "failed to get backend volume for %s: %v", volID, err)
			err = status.Error(codes.NotFound, err.Error())
		case errors.Is(err, rbderrors.ErrInvalidVolID):
			// likely a static provisioned volume
			// InvalidArgument indicates that the CO has specified capabilities not supported by the volume
			err = status.Errorf(codes.InvalidArgument, "volume ID %s does not support expansion", volID)
		default:
			err = status.Error(codes.Internal, err.Error())
		}

		return nil, err
	}
	defer rbdVol.Destroy(ctx)

	// NodeExpansion is needed for PersistentVolumes with,
	// 1. Filesystem VolumeMode with & without Encryption and
	// 2. Block VolumeMode with Encryption
	// Hence set nodeExpansion flag based on VolumeMode and Encryption status
	nodeExpansion := true
	if req.GetVolumeCapability().GetBlock() != nil && !rbdVol.isBlockEncrypted() {
		nodeExpansion = false
	}

	// lock out volumeID for clone and delete operation
	if err = cs.OperationLocks.GetExpandLock(volID); err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.OperationLocks.ReleaseExpandLock(volID)

	// always round up the request size in bytes to the nearest MiB/GiB
	volSize := util.RoundOffBytes(req.GetCapacityRange().GetRequiredBytes())

	// resize volume if required
	if rbdVol.VolSize < volSize {
		// need update RequestedVolSize, because calcQosBasedOnCapacity use it.
		rbdVol.RequestedVolSize = volSize
		// try adjust qos before resize volume.
		err = rbdVol.AdjustQOS(ctx)
		if err != nil {
			log.ErrorLog(ctx, "failed to adjust QOS for rbd image: %s with error: %v", rbdVol, err)

			return nil, status.Error(codes.Internal, err.Error())
		}

		log.DebugLog(ctx, "rbd volume %s size is %v,resizing to %v", rbdVol, rbdVol.VolSize, volSize)
		err = rbdVol.resize(volSize)
		if err != nil {
			log.ErrorLog(ctx, "failed to resize rbd image: %s with error: %v", rbdVol, err)

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         rbdVol.VolSize,
		NodeExpansionRequired: nodeExpansion,
	}, nil
}

// ControllerPublishVolume implements the CSI ControllerPublishVolume RPC.
// It reads the service account restriction metadata from the backing RBD image
// and passes it to the node via publish context.
func (cs *ControllerServer) ControllerPublishVolume(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (*csi.ControllerPublishVolumeResponse, error) {
	publishContext := map[string]string{}

	// Read service account restriction from RBD image metadata, if set.
	serviceAccount, err := cs.getServiceAccountRestriction(ctx, req)
	if err != nil {
		return nil, err
	}
	if serviceAccount != "" {
		publishContext[util.PublishContextServiceAccount] = serviceAccount
	}

	return &csi.ControllerPublishVolumeResponse{
		PublishContext: publishContext,
	}, nil
}

// getServiceAccountRestriction reads the service account restriction metadata
// from the RBD image backing the volume. Returns empty string if no restriction
// is set.
func (cs *ControllerServer) getServiceAccountRestriction(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (string, error) {
	volumeID := req.GetVolumeId()
	secrets, skip, err := util.GetControllerPublishSecrets(ctx, req.GetSecrets(), volumeID, util.RBDType)
	if skip {
		return "", nil
	}
	if err != nil {
		return "", status.Error(codes.Internal, err.Error())
	}

	cr, err := util.NewUserCredentials(secrets)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument,
			"failed to create credentials for volume %s: %v", volumeID, err)
	}
	defer cr.DeleteCredentials()

	rv, err := GenVolFromVolID(ctx, volumeID, cr, secrets)
	if err != nil {
		rv.Destroy(ctx)

		if errors.Is(err, rbderrors.ErrInvalidVolID) {
			return "", status.Errorf(codes.InvalidArgument, "volume ID %s does not support publish: %v", volumeID, err)
		}

		return "", status.Errorf(codes.Internal,
			"failed to find volume %q for service account check: %v", volumeID, err)
	}
	defer rv.Destroy(ctx)

	serviceAccount, err := rv.GetMetadata(serviceAccountKey)
	if err != nil {
		if !errors.Is(err, librbd.ErrNotFound) {
			return "", status.Errorf(codes.Internal,
				"failed to get service account metadata for volume %s: %v", volumeID, err)
		}
		// No service account restriction set on this image
		return "", nil
	}

	log.DebugLog(ctx, "volume %s has service account restriction: %q", volumeID, serviceAccount)

	return serviceAccount, nil
}

// ControllerUnpublishVolume implements the CSI ControllerUnpublishVolume RPC.
// This function is responsible for fencing a node when a volume is unpublished.
func (cs *ControllerServer) ControllerUnpublishVolume(
	ctx context.Context,
	req *csi.ControllerUnpublishVolumeRequest,
) (*csi.ControllerUnpublishVolumeResponse, error) {
	// If the CSI driver is not running on Kubernetes, we do not need to
	// fence the node, so we return immediately.
	// This is because the fencing logic is specific to Kubernetes environments.
	if !k8s.RunsOnKubernetes() {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	if err := util.ValidateVolumeID(req.GetVolumeId(), true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	volumeId := req.GetVolumeId()
	if acquired := cs.VolumeLocks.TryAcquire(volumeId); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeId)
	}
	defer cs.VolumeLocks.Release(volumeId)

	secrets, skip, err := util.GetControllerPublishSecrets(ctx, req.GetSecrets(), volumeId, util.RBDType)
	if skip {
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	credentials, err := util.NewAdminCredentials(secrets)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create credentials from secrets: %v", err)
	}
	defer credentials.DeleteCredentials()

	rv, err := GenVolFromVolID(ctx, volumeId, credentials, secrets)
	if err != nil {
		rv.Destroy(ctx)

		if errors.Is(err, rbderrors.ErrInvalidVolID) {
			return nil, status.Errorf(codes.InvalidArgument, "volume ID %s does not support unpublish: %v",
				volumeId, err)
		}
		if errors.Is(err, rbderrors.ErrImageNotFound) ||
			errors.Is(err, util.ErrKeyNotFound) ||
			errors.Is(err, util.ErrPoolNotFound) {
			log.WarningLog(ctx, "volume %s no longer exists, skipping unpublish: %v", volumeId, err)

			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}

		return nil, status.Errorf(codes.Internal, "failed to generate volume from volume ID %s: %v",
			volumeId, err)
	}
	defer rv.Destroy(ctx)

	err = cs.removeUserIdMapping(ctx, req.GetNodeId(), rv)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to remove user ID mapping for node %s: %v", req.GetNodeId(), err)
	}

	err = cs.fenceNode(ctx, req.GetNodeId(), rv)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to fence node %s: %v", req.GetNodeId(), err)
	}

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// removeUserIdMapping attempts to remove nodeId:userId mapping in metadata the RBD volume.
//
// Parameters:
//   - nodeId: The ID of the node that we want to remove the user ID mapping for.
//   - rbdVolume: The rbdVolume object representing the RBD image.
//
// Behavior:
//   - Removes the user ID mapping metadata for the specified nodeId from the RBD image.
func (cs *ControllerServer) removeUserIdMapping(
	ctx context.Context,
	nodeId string,
	rv *rbdVolume,
) error {
	if nodeId == "" {
		return errors.New("nodeId cannot be empty")
	}

	metadataKey := GetUserIDMappingKey(rv.VolID, nodeId)
	err := rv.RemoveMetadata(metadataKey)
	if err != nil && !errors.Is(err, librbd.ErrNotExist) {
		return fmt.Errorf("failed to remove user ID mapping for node %s on image %s: %w", nodeId, rv, err)
	}

	log.DebugLog(ctx, "successfully removed user ID mapping for nodeId %s", nodeId)

	return nil
}

// fenceNode attempts to fence a client node from accessing the RBD volume.
//
// Parameters:
//   - nodeId: The ID of the node that may be fenced.
//   - rbdVolume: The rbdVolume object representing the RBD image.
//   - credentials: The credentials to access the Ceph cluster.
//
// Behavior:
//   - If `IsFencingEnabled` is false, the function returns immediately
//   - If the node is not tainted with `out-of-service`, the function removes the
//     client address metadata from the image.
//   - If the node is tainted with `out-of-service`, it retrieves the client address
//     from the image metadata, adds it to the Ceph blocklist and removes client address
//     metadata.
//   - Handles missing or empty metadata gracefully and logs appropriate warnings.
//
// Returns an error if any step in the fencing process fails.
func (cs *ControllerServer) fenceNode(
	ctx context.Context,
	nodeId string,
	rv *rbdVolume,
) error {
	if !cs.Driver.IsFencingEnabled() {
		return nil
	}
	if nodeId == "" {
		return errors.New("nodeId cannot be empty")
	}

	metadataKey := GetClientAddressKey(rv.VolID, nodeId)
	isOutOfService, err := k8s.IsNodeOutOfService(nodeId)
	if err != nil {
		return fmt.Errorf("failed to check if node %s is out of service: %w", nodeId, err)
	}

	if !isOutOfService {
		// If the node is not tainted with `out-of-service`,
		// we remove the client address metadata from the volume metadata.
		err = rv.RemoveMetadata(metadataKey)
		if err != nil && !errors.Is(err, librbd.ErrNotExist) {
			return fmt.Errorf("failed to remove image metadata %s from image %s: %w", metadataKey, rv, err)
		}
		log.DebugLog(ctx, "node is not marked as out-of-service, removed metadata %s from image %s if it existed",
			metadataKey, rv)

		return nil
	}

	clientAddress, err := rv.GetMetadata(metadataKey)
	if err != nil {
		if errors.Is(err, librbd.ErrNotFound) {
			log.WarningLog(ctx, "metadata %s is not set for image %s", metadataKey, rv)

			return nil
		}

		return fmt.Errorf("failed to get metadata %s for image %s: %w", metadataKey, rv, err)
	}

	if clientAddress == "" {
		// If the metadata is empty, we do not need to add it to the blocklist
		// as it does not contain any client address to block.
		log.DebugLog(ctx, "metadata %s for image %s is empty, skipping fencing for nodeId", metadataKey, rv, nodeId)

		return nil
	}

	clientCIDR, err := util.ConvertIPToCIDR(clientAddress)
	if err != nil {
		return fmt.Errorf("failed to convert client address %s to CIDR: %w", clientAddress, err)
	}

	blocklistAdmin, err := rv.conn.GetOSDAdmin()
	if err != nil {
		return fmt.Errorf("failed to get osd admin for fencing: %w", err)
	}

	entry := osdAdmin.AddressEntry{
		Addr:   clientCIDR,
		Expire: util.AutoBlocklistTime.Seconds(),
	}

	err = blocklistAdmin.OSDBlocklistAdd(entry)
	if err != nil {
		return fmt.Errorf("failed to add client address %s to Ceph blocklist: %w", clientAddress, err)
	}

	if err = rv.RemoveMetadata(metadataKey); err != nil {
		return fmt.Errorf("failed to remove metadata %s from image %s: %w", metadataKey, rv, err)
	}

	return nil
}

// ControllerModifyVolume modify the QoS of rbd based on of ControllerModifyVolumeRequest.
//
// Parameters:
//   - csi.ControllerModifyVolumeRequest: Passing a list of mutable parameters from csi-resizer.
//
// Return an error if any step in the ControllerModifyVolume process fails.
func (cs *ControllerServer) ControllerModifyVolume(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
) (*csi.ControllerModifyVolumeResponse, error) {
	err := cs.Driver.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_MODIFY_VOLUME)
	if err != nil {
		log.ErrorLog(ctx, "invalid modify volume req: %v", protosanitizer.StripSecrets(req))

		return nil, err
	}

	volID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	mutableParameters := req.GetMutableParameters()
	if mutableParameters == nil {
		log.ErrorLog(ctx, "invalid modify volume req: %v", protosanitizer.StripSecrets(req))

		return nil, status.Error(codes.InvalidArgument, "mutable parameters cannot be empty")
	}

	// lock out parallel requests against the same volume ID
	if acquired := cs.VolumeLocks.TryAcquire(volID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volID)
	}
	defer cs.VolumeLocks.Release(volID)

	secrets, err := resolveSecretsForID(req.GetSecrets(), volID)
	if err != nil {
		return nil, err
	}
	cr, err := util.NewUserCredentialsWithMigration(secrets)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()
	rbdVol, err := genVolFromVolIDWithMigration(ctx, volID, cr, secrets)
	if err != nil {
		switch {
		case errors.Is(err, rbderrors.ErrImageNotFound):
			err = status.Errorf(codes.NotFound, "volume ID %s not found", volID)
		case errors.Is(err, util.ErrPoolNotFound):
			log.ErrorLog(ctx, "failed to get backend volume for %s: %v", volID, err)
			err = status.Error(codes.NotFound, err.Error())
		case errors.Is(err, rbderrors.ErrInvalidVolID):
			// likely a static provisioned volume
			// InvalidArgument indicates that the CO has specified capabilities not supported by the volume
			err = status.Errorf(codes.InvalidArgument, "volume ID %s does not support modify", volID)
		default:
			err = status.Error(codes.Internal, err.Error())
		}

		return nil, err
	}
	defer rbdVol.Destroy(ctx)

	// lock out volumeID for create, clone, expand and delete operation
	if err = cs.OperationLocks.GetModifyLock(volID); err != nil {
		log.ErrorLog(ctx, err.Error())

		return nil, status.Error(codes.Aborted, err.Error())
	}
	defer cs.OperationLocks.ReleaseModifyLock(volID)

	// Resolve the mounter from image metadata since generateVolumeFromVolumeID
	// does not populate it. This must happen before QoS parameter validation
	// so the correct mounter-specific rules are applied.
	_, err = rbdVol.UsesNBDMounter(ctx)
	switch {
	case errors.Is(err, rbderrors.ErrMounterUnknown):
		log.WarningLog(ctx, "volume %s has unknown mounter type (created before mounter tracking), "+
			"proceeding with modification but QoS will work only if volume uses krbd", volID)
	case err != nil:
		log.ErrorLog(ctx, "failed to check mounter type for volume %s: %v", volID, err)

		return nil, status.Errorf(codes.Internal, "failed to determine volume mounter type: %v", err)
	}

	if len(mutableParameters) > 0 {
		if err = validateQoSParameters(mutableParameters, rbdVol.Mounter); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	// set RequestedVolSize, because calcQosBasedOnCapacity use it.
	rbdVol.RequestedVolSize = rbdVol.VolSize

	err = rbdVol.modifyVolumeAttributes(ctx, mutableParameters)
	if err != nil {
		log.ErrorLog(ctx, "failed to modify volume: %s with error: %v", rbdVol, err)

		if errors.Is(err, rbderrors.ErrInvalidArgument) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.ControllerModifyVolumeResponse{}, nil
}
