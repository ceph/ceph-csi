/*
Copyright 2022 The Ceph-CSI Authors.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ceph/ceph-csi/internal/cephfs"
	"github.com/ceph/ceph-csi/internal/cephfs/store"
	fsutil "github.com/ceph/ceph-csi/internal/cephfs/util"
	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	"github.com/ceph/ceph-csi/internal/journal"
	nfs "github.com/ceph/ceph-csi/internal/nfs/types"
	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/k8s"
	"github.com/ceph/ceph-csi/internal/util/log"
)

// nfsControllerServer struct of CEPH CSI driver with supported methods of CSI
// controller server spec.
type nfsControllerServer struct {
	csi.UnimplementedControllerServer
	csi.UnimplementedGroupControllerServer

	// backendServer handles the CephFS requests
	backendServer csi.ControllerServer

	// backendGroupServer handles the CephFS group controller requests
	backendGroupServer csi.GroupControllerServer
}

// nfsParameters contains the list of parameters for NFS volumes. These
// parameters should not be passed to the CephFS backend.
var nfsParameters = []string{
	nfs.ParameterCluster,
	nfs.ParameterSecTypes,
	nfs.ParameterFriendlyExportNames,
}

// nfsMutableParameters contains the list of mutable parameters for NFS
// volumes. These parameters are handled separately through
// ControllerModifyVolume and should not be passed to the CephFS backend.
var nfsMutableParameters = []string{
	nfs.ParameterServer,
	nfs.ParameterClients,
}

// Assert required implementation of CSI interfaces.
var (
	_ csi.ControllerServer      = &nfsControllerServer{}
	_ csi.GroupControllerServer = &nfsControllerServer{}
)

// NewControllerServer initialize a controller server for ceph CSI driver.
func NewControllerServer(d *csicommon.CSIDriver) csi.ControllerServer {
	// global instance of the volume journal, yuck
	store.VolJournal = journal.NewCSIVolumeJournalWithNamespace(d.GetInstanceID(), fsutil.RadosNamespace)
	store.SnapJournal = journal.NewCSISnapshotJournalWithNamespace(d.GetInstanceID(), fsutil.RadosNamespace)
	store.VolumeGroupJournal = journal.NewCSIVolumeGroupJournalWithNamespace(
		d.GetInstanceID(), fsutil.RadosNamespace)

	backendServer := cephfs.NewControllerServer(d, "")

	return &nfsControllerServer{
		backendServer:      backendServer,
		backendGroupServer: csicommon.ToGroupControllerServer(backendServer),
	}
}

// ControllerGetCapabilities uses the CephFS backendServer to return the
// capabilities that were set in the Driver.Run() function.
func (cs *nfsControllerServer) ControllerGetCapabilities(
	ctx context.Context,
	req *csi.ControllerGetCapabilitiesRequest,
) (*csi.ControllerGetCapabilitiesResponse, error) {
	return cs.backendServer.ControllerGetCapabilities(ctx, req)
}

// ValidateVolumeCapabilities checks whether the volume capabilities requested
// are supported.
func (cs *nfsControllerServer) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	return cs.backendServer.ValidateVolumeCapabilities(ctx, req)
}

// friendlyExportName returns the "<namespace>/<pvc-name>" export name to
// use, or "" if ParameterFriendlyExportNames is unset or "false".
func friendlyExportName(nfsParams, csiParams map[string]string) (string, error) {
	friendlyExportNames := false
	if v, ok := nfsParams[nfs.ParameterFriendlyExportNames]; ok {
		parsed, err := strconv.ParseBool(v)
		if err != nil {
			return "", fmt.Errorf("invalid value for %s:  %s, (should be a \"true\" or \"false\"): %w",
				nfs.ParameterFriendlyExportNames, v, err)
		}
		friendlyExportNames = parsed
	}

	if !friendlyExportNames {
		return "", nil
	}

	pvcNamespace := k8s.GetOwner(csiParams)
	pvcName := k8s.GetPVCName(csiParams)
	if pvcNamespace == "" || pvcName == "" {
		return "", fmt.Errorf("%s requires the external-provisioner to run with --extra-create-metadata=true",
			nfs.ParameterFriendlyExportNames)
	}

	return pvcNamespace + "/" + pvcName, nil
}

// CreateVolume creates the backing subvolume and on any error cleans up any
// created entities.
func (cs *nfsControllerServer) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {
	// split NFS and CephFS parameters, the CephFS controller does not
	// accept the NFS parameters and would report an error. The nfsParams
	// need to be added to the VolumeContext for further consumption.
	nfsParams := make(map[string]string)
	cephfsParams := make(map[string]string)
	for key, value := range req.GetParameters() {
		if slices.Contains(nfsParameters, key) {
			nfsParams[key] = value
		} else {
			cephfsParams[key] = value
		}
	}

	// nfs does not supports shallow snapshots
	cephfsParams["backingSnapshot"] = "false"

	// Filter out NFS-specific mutable parameters before passing to CephFS
	// NFS handles mutable parameters separately through ControllerModifyVolume
	nfsMutableParams := make(map[string]string)
	cephfsMutableParams := make(map[string]string)
	for key, value := range req.GetMutableParameters() {
		if slices.Contains(nfsMutableParameters, key) {
			nfsMutableParams[key] = value
		} else {
			cephfsMutableParams[key] = value
		}
	}

	// Validate friendlyExportNames before creating the backend volume: on
	// error there is nothing to clean up yet, whereas validating after
	// backendServer.CreateVolume would orphan the just-created subvolume.
	exportName, err := friendlyExportName(nfsParams, req.GetParameters())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Create a modified request without mutable parameters for CephFS
	cephfsReq := &csi.CreateVolumeRequest{
		Name:                      req.GetName(),
		CapacityRange:             req.GetCapacityRange(),
		VolumeCapabilities:        req.GetVolumeCapabilities(),
		Parameters:                cephfsParams,
		Secrets:                   req.GetSecrets(),
		VolumeContentSource:       req.GetVolumeContentSource(),
		AccessibilityRequirements: req.GetAccessibilityRequirements(),
		MutableParameters:         cephfsMutableParams,
	}

	res, err := cs.backendServer.CreateVolume(ctx, cephfsReq)
	if err != nil {
		return nil, err
	}

	backend := res.GetVolume()

	log.DebugLog(ctx, "CephFS volume created: %s", backend.GetVolumeId())

	secret := req.GetSecrets()
	cr, err := util.NewAdminCredentials(secret)
	if err != nil {
		log.ErrorLog(ctx, "failed to retrieve admin credentials: %v", err)

		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()

	nfsVolume, err := nfs.NewNFSVolume(ctx, backend.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	err = nfsVolume.Connect(cr)
	if err != nil {
		return nil, util.StatusFromCephError(fmt.Errorf("failed to connect: %w", err), codes.InvalidArgument)
	}
	defer nfsVolume.Destroy()

	// re-add the NFS parameters to the volume
	vc := backend.GetVolumeContext()
	maps.Copy(vc, nfsParams)
	backend.VolumeContext = vc

	if exportName != "" {
		err = nfsVolume.SetExportName(exportName)
		if err != nil {
			return nil, util.StatusFromCephError(fmt.Errorf("failed to set export name: %w", err), codes.Internal)
		}
	}

	err = nfsVolume.CreateExport(backend)
	if err != nil {
		if errors.Is(err, nfs.ErrExportNameConflict) {
			return nil, status.Errorf(codes.AlreadyExists, "failed to create export: %v", err)
		}

		return nil, util.StatusFromCephError(fmt.Errorf("failed to create export: %w", err), codes.InvalidArgument)
	}

	log.DebugLog(ctx, "published NFS-export: %s", nfsVolume)

	// volume has been exported over NFS, set the "share" parameter to
	// allow mounting
	backend.VolumeContext["share"] = nfsVolume.GetExportPath()

	// apply MutableParameters through ControllerModifyVolume()
	if req.GetMutableParameters() != nil {
		log.DebugLog(ctx, "modifying parameters: %v", req.GetMutableParameters())

		_, err = cs.ControllerModifyVolume(ctx,
			&csi.ControllerModifyVolumeRequest{
				VolumeId:          backend.GetVolumeId(),
				Secrets:           req.GetSecrets(),
				MutableParameters: nfsMutableParams,
			})
		if err != nil {
			return nil, err
		}
	}

	return &csi.CreateVolumeResponse{Volume: backend}, nil
}

// DeleteVolume deletes the volume in backend and its reservation.
func (cs *nfsControllerServer) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest,
) (*csi.DeleteVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	secret := req.GetSecrets()
	cr, err := util.NewAdminCredentials(secret)
	if err != nil {
		log.ErrorLog(ctx, "failed to retrieve admin credentials: %v", err)

		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()

	nfsVolume, err := nfs.NewNFSVolume(ctx, volumeID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	err = nfsVolume.Connect(cr)
	if err != nil {
		return nil, util.StatusFromCephError(fmt.Errorf("failed to connect: %w", err), codes.InvalidArgument)
	}
	defer nfsVolume.Destroy()

	err = nfsVolume.DeleteExport()
	// if the export does not exist, continue with deleting the backend volume
	if err != nil && !errors.Is(err, nfs.ErrNotFound) {
		return nil, util.StatusFromCephError(fmt.Errorf("failed to delete export: %w", err), codes.InvalidArgument)
	}

	log.DebugLog(ctx, "NFS-export %q has been deleted", nfsVolume)

	return cs.backendServer.DeleteVolume(ctx, req)
}

// ControllerPublishVolume delegates to the CephFS backend to read the service
// account restriction metadata from the backing CephFS subvolume and pass it
// to the node via publish context.
func (cs *nfsControllerServer) ControllerPublishVolume(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (*csi.ControllerPublishVolumeResponse, error) {
	return cs.backendServer.ControllerPublishVolume(ctx, req)
}

// ControllerUnpublishVolume is a no-op for the NFS CSI driver.
func (cs *nfsControllerServer) ControllerUnpublishVolume(
	ctx context.Context,
	req *csi.ControllerUnpublishVolumeRequest,
) (*csi.ControllerUnpublishVolumeResponse, error) {
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ControllerExpandVolume calls the backend (CephFS) procedure to expand the
// volume. There is no interaction with the NFS-server needed to publish the
// new size.
func (cs *nfsControllerServer) ControllerExpandVolume(
	ctx context.Context,
	req *csi.ControllerExpandVolumeRequest,
) (*csi.ControllerExpandVolumeResponse, error) {
	return cs.backendServer.ControllerExpandVolume(ctx, req)
}

// CreateSnapshot calls the backend (CephFS) procedure to create snapshot.
// There is no interaction with the NFS-server needed for snapshot creation.
func (cs *nfsControllerServer) CreateSnapshot(
	ctx context.Context,
	req *csi.CreateSnapshotRequest,
) (*csi.CreateSnapshotResponse, error) {
	return cs.backendServer.CreateSnapshot(ctx, req)
}

// DeleteSnapshot calls the backend (CephFS) procedure to delete snapshot.
// There is no interaction with the NFS-server needed for snapshot creation.
func (cs *nfsControllerServer) DeleteSnapshot(
	ctx context.Context,
	req *csi.DeleteSnapshotRequest,
) (*csi.DeleteSnapshotResponse, error) {
	return cs.backendServer.DeleteSnapshot(ctx, req)
}

// GroupControllerGetCapabilities calls the backend (CephFS) procedure to get
// the group controller capabilities.
func (cs *nfsControllerServer) GroupControllerGetCapabilities(
	ctx context.Context,
	req *csi.GroupControllerGetCapabilitiesRequest,
) (*csi.GroupControllerGetCapabilitiesResponse, error) {
	return cs.backendGroupServer.GroupControllerGetCapabilities(ctx, req)
}

// CreateVolumeGroupSnapshot calls the backend (CephFS) procedure to create a
// volume group snapshot. There is no interaction with the NFS-server needed for
// volume group snapshot creation.
func (cs *nfsControllerServer) CreateVolumeGroupSnapshot(
	ctx context.Context,
	req *csi.CreateVolumeGroupSnapshotRequest,
) (*csi.CreateVolumeGroupSnapshotResponse, error) {
	return cs.backendGroupServer.CreateVolumeGroupSnapshot(ctx, req)
}

// DeleteVolumeGroupSnapshot calls the backend (CephFS) procedure to delete a
// volume group snapshot. There is no interaction with the NFS-server needed for
// volume group snapshot deletion.
func (cs *nfsControllerServer) DeleteVolumeGroupSnapshot(
	ctx context.Context,
	req *csi.DeleteVolumeGroupSnapshotRequest,
) (*csi.DeleteVolumeGroupSnapshotResponse, error) {
	return cs.backendGroupServer.DeleteVolumeGroupSnapshot(ctx, req)
}

// ControllerModifyVolume adjusts parameters after a volume has been created.
// The new parameters from the [mutable_parameters] attribute are stored in
// the [NFSVolume] object (which stores the parameters in the volumes OMAP).
func (cs *nfsControllerServer) ControllerModifyVolume(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
) (*csi.ControllerModifyVolumeResponse, error) {
	// Validate that only known parameters are provided (before any I/O)
	for param := range req.GetMutableParameters() {
		if !slices.Contains(nfsMutableParameters, param) {
			return nil, status.Errorf(codes.InvalidArgument,
				"unknown mutable parameter: %s", param)
		}
	}

	secret := req.GetSecrets()
	cr, err := util.NewAdminCredentials(secret)
	if err != nil {
		log.ErrorLog(ctx, "failed to retrieve admin credentials: %v", err)

		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	defer cr.DeleteCredentials()

	nfsVolume, err := nfs.NewNFSVolume(ctx, req.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	err = nfsVolume.Connect(cr)
	if err != nil {
		return nil, util.StatusFromCephError(fmt.Errorf("failed to connect: %w", err), codes.InvalidArgument)
	}
	defer nfsVolume.Destroy()

	if servername, ok := req.GetMutableParameters()[nfs.ParameterServer]; ok {
		err := nfsVolume.SetServer(servername)
		if err != nil {
			return nil, util.StatusFromCephError(err, codes.Internal)
		}
	}

	if clients, ok := req.GetMutableParameters()[nfs.ParameterClients]; ok {
		err := nfsVolume.SetClients(clients)
		if err != nil {
			return nil, util.StatusFromCephError(err, codes.Internal)
		}
	}

	return &csi.ControllerModifyVolumeResponse{}, nil
}
