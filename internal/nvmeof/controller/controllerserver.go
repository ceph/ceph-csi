/*
Copyright 2025 The Ceph-CSI Authors.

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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	"github.com/ceph/ceph-csi/internal/nvmeof"
	nvmeoferrors "github.com/ceph/ceph-csi/internal/nvmeof/errors"
	"github.com/ceph/ceph-csi/internal/rbd"
	rbdutil "github.com/ceph/ceph-csi/internal/rbd"
	rbddriver "github.com/ceph/ceph-csi/internal/rbd/driver"
	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/k8s"
	"github.com/ceph/ceph-csi/internal/util/log"
)

// nvmeofMutableParams lists all NVMe-oF specific mutable parameters.
var nvmeofMutableParams = []string{
	nvmeof.RwIosPerSecond,
	nvmeof.RwMbytesPerSecond,
	nvmeof.RMbytesPerSecond,
	nvmeof.WMbytesPerSecond,
	nvmeof.AllowHostNQNs,
}

type Server struct {
	csi.UnimplementedControllerServer
	csi.UnimplementedGroupControllerServer

	// A map storing all volumes with ongoing operations so that additional operations
	// for that same volume (as defined by VolumeID/volume name) return an Aborted error
	volumeLocks *util.IDLocker

	// hostLocks protects against concurrently adding hosts to, and removing hosts from
	// the gateway during ControllerPublishVolume and ControllerUnpublishVolume.
	hostLocks *util.IDLocker

	// subsystemLocks prevents concurrent calls from deleting an "empty but not empty
	// anymore" subsystem (and listeners), and keeps creates and deletes apart.
	subsystemLocks *subsystemLocker

	// securityKeys manages DH-CHAP and PSK\TLS keys
	securityKeys nvmeof.SecurityKeyManager

	// backendServer handles the RBD requests
	backendServer *rbd.ControllerServer

	// backendGroupServer handles the RBD group controller requests
	backendGroupServer csi.GroupControllerServer
}

var _ csi.GroupControllerServer = &Server{}

// NewControllerServer initialize a controller server for nvmeof CSI driver.
func NewControllerServer(d *csicommon.CSIDriver) (*Server, error) {
	backendServer := rbddriver.NewControllerServer(d)

	return &Server{
		volumeLocks:        util.NewIDLocker(),
		hostLocks:          util.NewIDLocker(),
		subsystemLocks:     newSubsystemLocker(),
		backendServer:      backendServer,
		backendGroupServer: csicommon.ToGroupControllerServer(backendServer),
		securityKeys:       nil, // Initialize lazily when needed
	}, nil
}

// ControllerGetCapabilities uses the RBD backendServer to return the
// capabilities that were set in the Driver.Run() function.
func (cs *Server) ControllerGetCapabilities(
	ctx context.Context,
	req *csi.ControllerGetCapabilitiesRequest,
) (*csi.ControllerGetCapabilitiesResponse, error) {
	return cs.backendServer.ControllerGetCapabilities(ctx, req)
}

// ValidateControllerServiceRequest uses the RBD backendServer driver field.
// It checks whether the controller service request is valid.
func (cs *Server) ValidateControllerServiceRequest(capability csi.ControllerServiceCapability_RPC_Type) error {
	return cs.backendServer.Driver.ValidateControllerServiceRequest(capability)
}

// ValidateVolumeCapabilities checks whether the volume capabilities requested
// are supported.
func (cs *Server) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	return cs.backendServer.ValidateVolumeCapabilities(ctx, req)
}

// cleanupTimeout bounds the rollback of a failed CreateVolume. The rollback
// waits up to half of it for the subsystem lock, which covers the 150s
// --timeout of the provisioner, so that a running create cannot make it give up.
const cleanupTimeout = 5 * time.Minute

// cleanupContext returns a context for rolling back a failed request. It keeps
// the values of ctx but not its cancellation: a request that ran out of time
// must still remove what it created, or the RBD image and the gateway
// namespace are leaked.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// CreateVolume creates a new RBD volume and exposes it through NVMe-oF Gateway.
func (cs *Server) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {
	// TODO - need to check and modify the request to ensure it has the required fields NvmeOF supports (like nfs does)
	// TODO - move all hardcoded strings to constants

	// Step 0: Validate request
	if err := validateCreateVolumeRequest(req); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request validation failed: %v", err)
	}

	// prevent concurrent requests for the same volume
	if acquired := cs.volumeLocks.TryAcquire(req.GetName()); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, req.GetName())

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, req.GetName())
	}
	defer cs.volumeLocks.Release(req.GetName())

	// Extract clone source if present (for locking)
	// Note- there is no need for snapshot source locking because snapshots are not
	// used in the NVMe-oF gateway and do not affect the NVMe-oF resources.
	var sourceVolumeID, sourceSnapshotID string
	if contentSource := req.GetVolumeContentSource(); contentSource != nil {
		switch contentSource.GetType().(type) {
		case *csi.VolumeContentSource_Snapshot:
			if snapshot := contentSource.GetSnapshot(); snapshot != nil {
				sourceSnapshotID = snapshot.GetSnapshotId()
				log.DebugLog(ctx, "Creating volume from snapshot: %s", sourceSnapshotID)
			}
		case *csi.VolumeContentSource_Volume:
			if vol := contentSource.GetVolume(); vol != nil {
				sourceVolumeID = vol.GetVolumeId()
				log.DebugLog(ctx, "Creating volume clone from volume: %s", sourceVolumeID)
			}
		}
	}

	// Lock source volume to prevent concurrent deletion
	if sourceVolumeID != "" {
		if acquired := cs.volumeLocks.TryAcquire(sourceVolumeID); !acquired {
			log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, sourceVolumeID)

			return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, sourceVolumeID)
		}
		defer cs.volumeLocks.Release(sourceVolumeID)
	}

	// Create a modified request without any mutable parameters for RBD
	// NVMe-oF handles its own mutable parameters separately
	rbdReq := &csi.CreateVolumeRequest{
		Name:                      req.GetName(),
		CapacityRange:             req.GetCapacityRange(),
		VolumeCapabilities:        req.GetVolumeCapabilities(),
		Parameters:                req.GetParameters(),
		Secrets:                   req.GetSecrets(),
		VolumeContentSource:       req.GetVolumeContentSource(),
		AccessibilityRequirements: req.GetAccessibilityRequirements(),
		// MutableParameters intentionally not set - NVMe-oF manages these separately
	}

	// Step 2: Create RBD volume through backend. if exists, it is ok.
	// RBD backend automatically handles cloning when VolumeContentSource is present.
	res, err := cs.backendServer.CreateVolume(ctx, rbdReq)
	if err != nil {
		log.ErrorLog(ctx, "failed to create RBD volume: %v", err)

		return nil, err
	}

	backend := res.GetVolume()
	volumeID := backend.GetVolumeId()
	volumeContext := backend.GetVolumeContext()
	defer func() {
		// skip cleanup if there was no error
		if err == nil {
			return
		}

		cleanupCtx, cancel := cleanupContext(ctx)
		defer cancel()

		_, cleanupErr := cs.backendServer.DeleteVolume(
			cleanupCtx,
			&csi.DeleteVolumeRequest{
				VolumeId: volumeID,
				Secrets:  req.GetSecrets(),
			},
		)
		if cleanupErr != nil {
			log.ErrorLog(ctx, "failed to cleanup volume %q: %v", volumeID, cleanupErr)
		}
	}()

	rbdImageName := volumeContext["imageName"]
	rbdPoolName := volumeContext["pool"]
	// can be empty. if it was defined in config-map the rbd csi driver would have set it already
	rbdRadosNameSpace := res.GetVolume().GetVolumeContext()["radosNamespace"]

	// Step 4: Setup NVMe-oF resources
	var nvmeofData *nvmeof.NVMeoFVolumeData
	// Defer: Cleanup NVMe-oF on any error (BEFORE the call!)
	defer func() {
		// Cleanup NVMe-oF resources on subsequent errors.
		// only if there was an error and nvmeofData is not nil, it means resources were created.
		if err != nil && nvmeofData != nil {
			log.DebugLog(ctx, "Cleaning up NVMe-oF resources for volume %q due to error: %v", volumeID, err)
			cleanupCtx, cancel := cleanupContext(ctx)
			defer cancel()

			cleanupErr := cs.cleanupNVMeoFResources(cleanupCtx, nvmeofData)
			if cleanupErr != nil {
				log.ErrorLog(ctx, "failed to cleanup NVMe-oF resources for volume %q (subsystem %s, namespace %d): %v",
					volumeID, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID, cleanupErr)
			}
		}
	}()

	nvmeofData, err = cs.createNVMeoFResources(ctx, req, rbdPoolName, rbdRadosNameSpace, rbdImageName, volumeID)
	if err != nil {
		log.ErrorLog(ctx, "NVMe-oF resource setup failed for volumeID %s: %v", volumeID, err)

		return nil, err
	}
	// Step 5: Populate volume context for NodeServer
	err = populateVolumeContext(backend, nvmeofData)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to populate volume context: %v", err)
	}

	// Step 6: Store NVMe-oF metadata in the volume context
	err = cs.storeNVMeoFMetadata(ctx, req, volumeID, nvmeofData)
	if err != nil {
		return nil, err // Error already formatted with proper status code
	}

	return &csi.CreateVolumeResponse{Volume: backend}, nil
}

// DeleteVolume removes the volume from the gateaway and deletes the RBD-image from the backend.
func (cs *Server) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest,
) (*csi.DeleteVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// prevent concurrent requests for the same volume
	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volumeID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	// Get NVMe-oF metadata for cleanup
	nvmeofData, err := cs.getNVMeoFMetadata(ctx, req.GetSecrets(), volumeID)
	if err != nil {
		log.DebugLog(ctx, "No NVMe-oF metadata found, skipping NVMe-oF cleanup: %v", err)
	} else {
		// Clean up NVMe-oF resources
		if err := cs.cleanupNVMeoFResources(ctx, nvmeofData); err != nil {
			log.ErrorLog(ctx, "NVMe-oF cleanup failed (continuing with RBD deletion): %v", err)

			return nil, err
		}
	}
	// Delete RBD volume through backend

	return cs.backendServer.DeleteVolume(ctx, req)
}

// ControllerPublishVolume handles the publishing of a volume (run Add host GRPC).
func (cs *Server) ControllerPublishVolume(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (*csi.ControllerPublishVolumeResponse, error) {
	// Validate request
	if err := validatePublishVolumeRequest(req); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request validation failed: %v", err)
	}

	volumeID := req.GetVolumeId()
	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	nodeID := req.GetNodeId()
	if acquired := cs.hostLocks.TryAcquire(nodeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.hostLocks.Release(nodeID)

	// Publish NVMe-oF resources (add host, get listeners)
	result, err := cs.publishResources(ctx, req)
	if err != nil {
		if errors.Is(err, nvmeoferrors.ErrNoListeners) {
			return nil, nvmeoferrors.ToGRPCError(err)
		}

		return nil, status.Errorf(codes.Internal, "failed to publish resources: %v", err)
	}

	// Populate publish context with hostNQN and reconciled listeners
	publishContext := populatePublishContext(req, result.hostNQN, result.listeners)

	// Delegate to RBD backend to get service account restriction from image metadata.
	rbdResp, err := cs.backendServer.ControllerPublishVolume(ctx, req)
	if err != nil {
		return nil, err
	}
	if sa := rbdResp.GetPublishContext()[util.PublishContextServiceAccount]; sa != "" {
		publishContext[util.PublishContextServiceAccount] = sa
	}

	return &csi.ControllerPublishVolumeResponse{
		PublishContext: publishContext,
	}, nil
}

func (cs *Server) ControllerUnpublishVolume(
	ctx context.Context,
	req *csi.ControllerUnpublishVolumeRequest,
) (*csi.ControllerUnpublishVolumeResponse, error) {
	// Validate request
	if err := util.ValidateControllerUnpublishVolumeRequest(req); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "request validation failed: %v", err)
	}

	volumeID := req.GetVolumeId()
	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	nodeID := req.GetNodeId()
	if acquired := cs.hostLocks.TryAcquire(nodeID); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.hostLocks.Release(nodeID)

	// Since ControllerUnpublishVolume doesn't receive volume context,
	// we need to retrieve it from the volume metadata stored during CreateVolume
	secrets := req.GetSecrets()
	if secrets == nil {
		secretName, secretNamespace, err := util.GetControllerPublishSecretRef(req.GetVolumeId(), util.RBDType)
		if err != nil {
			log.WarningLog(ctx, "controller publish secret not found: %v", err)

			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}

		secrets, err = k8s.GetSecret(secretName, secretNamespace)
		if err != nil {
			return nil, fmt.Errorf("failed to get controller publish secret from k8s: %w", err)
		}
	}

	nvmeofData, err := cs.getNVMeoFMetadata(ctx, secrets, volumeID)
	if err != nil {
		log.ErrorLog(ctx, "failed to get NVMe-oF metadata for volumeID %s: %v", volumeID, err)

		return nil, nvmeoferrors.ToGRPCError(err)
	}

	// Unpublish NVMe-oF resources
	if err := cs.unpublishResources(ctx, secrets, nvmeofData, nodeID, req.GetVolumeId()); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unpublish resources: %v", err)
	}

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ControllerModifyVolume modifies the volume's QoS parameters.
func (cs *Server) ControllerModifyVolume(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
) (*csi.ControllerModifyVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	params := req.GetMutableParameters()
	if err := util.ValidateVolumeID(volumeID, true); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Step 1: Acquire volume lock
	if acquired := cs.volumeLocks.TryAcquire(volumeID); !acquired {
		log.ErrorLog(ctx, util.VolumeOperationAlreadyExistsFmt, volumeID)

		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, volumeID)
	}
	defer cs.volumeLocks.Release(volumeID)

	// Step 2: Validate that only known parameters are provided
	for param := range params {
		if !slices.Contains(nvmeofMutableParams, param) {
			return nil, status.Errorf(codes.InvalidArgument,
				"unknown mutable parameter: %s", param)
		}
	}

	// Step 3: Parse QoS parameters from mutable_parameters
	nvmeofQoS, err := nvmeof.NewNVMeoFQosVolumeFromParams(params)
	if err != nil {
		log.ErrorLog(ctx, "failed to parse NVMe-oF QoS parameters: %v", err)

		return nil, status.Errorf(codes.InvalidArgument, "failed to parse QoS parameters: %v", err)
	}
	hostsList, err := nvmeof.NewNVMeoFHostListFromParams(params)
	if err != nil {
		log.ErrorLog(ctx, "failed to parse NVMe-oF hosts parameters: %v", err)

		return nil, status.Errorf(codes.InvalidArgument, "failed to parse hosts parameters: %v", err)
	}
	if nvmeofQoS != nil {
		if err := cs.modifyNVMeoFQoS(ctx, req, nvmeofQoS); err != nil {
			return nil, err
		}
	}
	if hostsList != nil {
		if err := cs.modifyNVMeoFHosts(ctx, req, hostsList); err != nil {
			return nil, err
		}
	}

	return &csi.ControllerModifyVolumeResponse{}, nil
}

func (cs *Server) ControllerExpandVolume(
	ctx context.Context,
	req *csi.ControllerExpandVolumeRequest,
) (*csi.ControllerExpandVolumeResponse, error) {
	err := cs.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_EXPAND_VOLUME)
	if err != nil {
		log.ErrorLog(ctx, "invalid expand volume req: %v", err)

		return nil, err
	}
	// expand volume is handled by rbd backend server
	return cs.backendServer.ControllerExpandVolume(ctx, req)
}

// CreateSnapshot forwards the snapshot creation to the backend RBD driver. Because Snapshots do not need to
// be available in the NVMe-oF gateway, there are no further actions needed.
func (cs *Server) CreateSnapshot(
	ctx context.Context,
	req *csi.CreateSnapshotRequest,
) (*csi.CreateSnapshotResponse, error) {
	err := cs.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT)
	if err != nil {
		log.ErrorLog(ctx, "invalid create snapshot req: %v", err)

		return nil, err
	}

	// create snapshot is handled by rbd backend server
	return cs.backendServer.CreateSnapshot(ctx, req)
}

// DeleteSnapshot forwards the snapshot deletion to the backend RBD driver. Because Snapshots are not
// available in the NVMe-oF gateway, there are no further actions needed.
func (cs *Server) DeleteSnapshot(
	ctx context.Context,
	req *csi.DeleteSnapshotRequest,
) (*csi.DeleteSnapshotResponse, error) {
	err := cs.ValidateControllerServiceRequest(csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT)
	if err != nil {
		log.ErrorLog(ctx, "invalid delete snapshot req: %v", err)

		return nil, err
	}

	// delete snapshot is handled by rbd backend server
	return cs.backendServer.DeleteSnapshot(ctx, req)
}

// GroupControllerGetCapabilities delegates to the RBD backend group controller.
func (cs *Server) GroupControllerGetCapabilities(
	ctx context.Context,
	req *csi.GroupControllerGetCapabilitiesRequest,
) (*csi.GroupControllerGetCapabilitiesResponse, error) {
	return cs.backendGroupServer.GroupControllerGetCapabilities(ctx, req)
}

// CreateVolumeGroupSnapshot delegates to the RBD backend group controller.
func (cs *Server) CreateVolumeGroupSnapshot(
	ctx context.Context,
	req *csi.CreateVolumeGroupSnapshotRequest,
) (*csi.CreateVolumeGroupSnapshotResponse, error) {
	return cs.backendGroupServer.CreateVolumeGroupSnapshot(ctx, req)
}

// DeleteVolumeGroupSnapshot delegates to the RBD backend group controller.
func (cs *Server) DeleteVolumeGroupSnapshot(
	ctx context.Context,
	req *csi.DeleteVolumeGroupSnapshotRequest,
) (*csi.DeleteVolumeGroupSnapshotResponse, error) {
	return cs.backendGroupServer.DeleteVolumeGroupSnapshot(ctx, req)
}

// GetVolumeGroupSnapshot delegates to the RBD backend group controller.
func (cs *Server) GetVolumeGroupSnapshot(
	ctx context.Context,
	req *csi.GetVolumeGroupSnapshotRequest,
) (*csi.GetVolumeGroupSnapshotResponse, error) {
	return cs.backendGroupServer.GetVolumeGroupSnapshot(ctx, req)
}

// validateDHCHAPParameter helper function to validates the DH-CHAP parameters.
func validateDHCHAPParameter(dhchapMode string) error {
	if dhchapMode != nvmeof.DHCHAPEmpty && dhchapMode != nvmeof.DHCHAPModeNone &&
		dhchapMode != nvmeof.DHCHAPModeUniDirectional && dhchapMode != nvmeof.DHCHAPModeBiDirectional {
		return fmt.Errorf("invalid dhchapMode: %s", dhchapMode)
	}

	return nil
}

// validateCreateVolumeRequest validates the incoming request for nvmeof.
// the rest of the parameters are validated by RBD.
func validateCreateVolumeRequest(req *csi.CreateVolumeRequest) error {
	// Validate required parameters
	params := req.GetParameters()
	if params["nvmeofGatewayAddress"] == "" {
		return errors.New("missing required parameter nvmeofGatewayAddress")
	}

	// Validate listeners JSON if provided
	countOfListeners, err := validateListenersParameter(params["listeners"])
	if err != nil {
		return err
	}
	// Validate network mask if provided
	err = validateNetworkMask(params["networkMask"])
	if err != nil {
		return fmt.Errorf("invalid network mask parameter: %w", err)
	}
	networkMask := params["networkMask"]
	// Must have EITHER listeners XOR networkMask
	if countOfListeners == 0 && networkMask == "" {
		return errors.New("must specify either 'listeners' xor 'networkMask', but got neither")
	}
	if countOfListeners > 0 && networkMask != "" {
		return errors.New("must specify either 'listeners' xor 'networkMask', but got both")
	}

	// Validate QoS parameters - cannot mix RBD and NVMe-oF QoS
	// Check for RBD QoS parameters in regular params (not mutableParams - already validated above)
	if rbd.HasQoSParams(params) {
		return errors.New("setting RBD QoS parameters on NVMe-oF volumes is not supported")
	}

	// Validate that only known mutable parameters are provided
	mutableParams := req.GetMutableParameters()
	for param := range mutableParams {
		if !slices.Contains(nvmeofMutableParams, param) {
			return fmt.Errorf("unknown mutable parameter: %s", param)
		}
	}

	// It take the mutableParams value from the volumeAttributesClassName in the PersistentVolumeClaim yaml.
	_, err = nvmeof.NewNVMeoFQosVolumeFromParams(mutableParams)
	if err != nil {
		return fmt.Errorf("invalid NVMe-oF QoS parameters: %w", err)
	}

	_, err = nvmeof.NewNVMeoFHostListFromParams(mutableParams)
	if err != nil {
		return fmt.Errorf("invalid NVMe-oF hosts parameters (for external clients): %w", err)
	}
	err = validateDHCHAPParameter(params["dhchapMode"])
	if err != nil {
		return err
	}

	return nil
}

// validatePublishVolumeRequest validates the incoming request for publishing a volume.
func validatePublishVolumeRequest(req *csi.ControllerPublishVolumeRequest) error {
	volumeContext := req.GetVolumeContext()
	requiredParams := []string{
		"subsystemNQN", "nvmeofGatewayAddress",
	}
	for _, param := range requiredParams {
		if volumeContext[param] == "" {
			return fmt.Errorf("missing required parameter: %s", param)
		}
	}

	return util.ValidateControllerPublishVolumeRequest(req)
}

// validateListenersParameter parses the listeners JSON parameter and validates its contents.
// it possible to have zero listeners if networkMask is provided,
// because in that case the gateway will automatically create listeners
// for all interfaces in the specified network mask.
// Also it possible to have listeners with empty address or port,
// in that case the gateway will listen on all
// interfaces (0.0.0.0) and use the default port (4420).
// example of listeners JSON:
// [
//
//	{
//	  "hostname": "gateway-1",
//	  "address": "192.168.234.123",
//	  "port": 4420
//	},
//	{
//	  "hostname": "gateway-2.ceph.example.net"
//	}
//
// ].
func validateListenersParameter(listenersJSON string) (int, error) {
	listeners, err := nvmeof.SetupListeners(listenersJSON)
	if err != nil {
		return -1, err
	}

	return len(listeners), nil
}

// Validate network mask CIDR format.
func validateNetworkMask(networkMask string) error {
	if networkMask == "" {
		return nil
	}

	_, _, err := net.ParseCIDR(networkMask)
	if err != nil {
		return fmt.Errorf("invalid network mask CIDR format: %w", err)
	}

	return nil
}

// withGatewayConnection is a helper that manages the common pattern of:
// 1. Getting secrets (with fallback to k8s secret)
// 2. Getting NVMe-oF metadata
// 3. Connecting to gateway with proper cleanup
// 4. Executing the provided operation function.
func (cs *Server) withGatewayConnection(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
	volumeID string,
	fn func(context.Context, *nvmeof.GatewayRpcClient, *nvmeof.NVMeoFVolumeData) error,
) error {
	// Step 1: Get secrets
	secrets := req.GetSecrets()
	if secrets == nil {
		secretName, secretNamespace, err := util.GetControllerPublishSecretRef(volumeID, util.RBDType)
		if err != nil {
			log.ErrorLog(ctx, "Failed to get secret reference: %v", err)

			return status.Errorf(codes.Internal, "failed to get secret reference: %v", err)
		}

		secrets, err = k8s.GetSecret(secretName, secretNamespace)
		if err != nil {
			log.ErrorLog(ctx, "Failed to get secret from k8s: %v", err)

			return status.Errorf(codes.Internal, "failed to get secret: %v", err)
		}
	}

	// Step 2: Get NVMe-oF metadata
	nvmeofData, err := cs.getNVMeoFMetadata(ctx, secrets, volumeID)
	if err != nil {
		log.ErrorLog(ctx, "Failed to get NVMe-oF metadata: %v", err)

		return nvmeoferrors.ToGRPCError(err)
	}

	// Step 3: Connect to gateway
	config := &nvmeof.GatewayConfig{
		Address: nvmeofData.GatewayManagementInfo.Address,
		Port:    nvmeofData.GatewayManagementInfo.Port,
	}
	gateway, err := connectGateway(ctx, config)
	if err != nil {
		log.ErrorLog(ctx, "Gateway connection failed: %v", err)

		return status.Errorf(codes.Unavailable, "gateway connection failed: %v", err)
	}
	defer func() {
		if closeErr := gateway.Destroy(); closeErr != nil {
			log.ErrorLog(ctx, "Failed to close gateway connection: %v", closeErr)
		}
	}()

	// Step 4: Execute the operation
	return fn(ctx, gateway, nvmeofData)
}

// modifyNVMeoFHosts handles adding or removing hosts from the subsystem based on the provided host list.
func (cs *Server) modifyNVMeoFHosts(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
	hostsList *nvmeof.NVMeoFHostList,
) error {
	volumeID := req.GetVolumeId()

	return cs.withGatewayConnection(ctx, req, volumeID, func(
		ctx context.Context,
		gateway *nvmeof.GatewayRpcClient,
		nvmeofData *nvmeof.NVMeoFVolumeData,
	) error {
		log.DebugLog(ctx, "Modifying hosts for subsystem=%s, nsid=%d: desired hosts=%v",
			nvmeofData.SubsystemNQN, nvmeofData.NamespaceID, hostsList)

		err := gateway.UpdateHostsForSubsystem(ctx, nvmeofData.SubsystemNQN, hostsList.HostNQNs)
		if err != nil {
			log.ErrorLog(ctx, "Failed to update hosts for subsystem: %v", err)

			return status.Errorf(codes.Internal, "failed to update hosts for subsystem: %v", err)
		}

		log.DebugLog(ctx, "Successfully modified hosts for volume %s", volumeID)

		return nil
	})
}

// modifyNVMeoFQoS handles NVMe-oF gateway QoS modification.
func (cs *Server) modifyNVMeoFQoS(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
	qos *nvmeof.NVMeoFQosVolume,
) error {
	volumeID := req.GetVolumeId()

	return cs.withGatewayConnection(ctx, req, volumeID, func(
		ctx context.Context,
		gateway *nvmeof.GatewayRpcClient,
		nvmeofData *nvmeof.NVMeoFVolumeData,
	) error {
		log.DebugLog(ctx, "Setting QoS for subsystem=%s, nsid=%d", nvmeofData.SubsystemNQN, nvmeofData.NamespaceID)

		err := gateway.SetQoSLimitsForNamespace(ctx, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID, *qos)
		if err != nil {
			// Check if error is EEXIST (RBD QoS already set)
			if errors.Is(err, nvmeoferrors.ErrRbdQoSExists) {
				log.ErrorLog(ctx, "RBD QoS already configured on volume")

				return status.Error(codes.InvalidArgument,
					"RBD QoS already configured on this volume, cannot set NVMe-oF gateway QoS")
			}

			log.ErrorLog(ctx, "Failed to set QoS limits: %v", err)

			return status.Errorf(codes.Internal, "failed to set QoS limits: %v", err)
		}

		log.DebugLog(ctx, "Successfully modified NVMe-oF QoS for volume %s", volumeID)

		return nil
	})
}

// ensureSubsystem checks if the subsystem exists, and creates it if not.
// then creates the listener.
func ensureSubsystem(
	ctx context.Context,
	gateway *nvmeof.GatewayRpcClient,
	subsystemNQN,
	networkMask string,
	listeners []nvmeof.ListenerDetails,
) error {
	exists, err := gateway.SubsystemExists(ctx, subsystemNQN)
	if err != nil {
		return err
	}
	if !exists {
		// Create if it doesn't exist (controller decision)
		err = gateway.CreateSubsystem(ctx, subsystemNQN, networkMask)
		if err != nil {
			return err
		}
	}

	// Listeners already created automatically by the gateway when subsystem is created with networkMask
	if networkMask != "" {
		return nil
	}

	// if the subsystem exists, we need to ensure the listeners are created. (if exists, it is OK)
	// Create all listeners
	for i, listener := range listeners {
		log.DebugLog(ctx, "Creating listener %d: %s", i, listener.String())
		if err := gateway.CreateListener(ctx, subsystemNQN, listener); err != nil {
			return fmt.Errorf("failed to create listener %d (%s): %w", i, listener.String(), err)
		}
	}
	log.DebugLog(ctx, "Listener %v for the subsystem %s were created", listeners, subsystemNQN)

	return nil
}

// createNVMeoFResources sets up the NVMe-oF resources for the given RBD volume.
func (cs *Server) createNVMeoFResources(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	rbdPoolName,
	rbdRadosNameSpace,
	rbdImageName,
	volumeID string,
) (*nvmeof.NVMeoFVolumeData, error) {
	// Step 1: Extract parameters (already validated)
	params := req.GetParameters()

	networkMask := params["networkMask"]
	nvmeofData := &nvmeof.NVMeoFVolumeData{}

	if err := nvmeofData.SetFromParameters(params, volumeID); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to set NVMe-oF volume data: %v", err)
	}

	// extract Qos parameters if any
	mutableParams := req.GetMutableParameters()
	// It take the mutableParams value from the volumeAttributesClassName in the PersistentVolumeClaim yaml.
	// We already verified in the validateCreateVolumeRequest that there is no RBD QoS
	nvmeofQoS, err := nvmeof.NewNVMeoFQosVolumeFromParams(mutableParams)
	if err != nil {
		log.ErrorLog(ctx, "failed to parse NVMe-oF QoS parameters: %v", err)

		return nil, status.Errorf(codes.InvalidArgument, "failed to parse QoS parameters: %v", err)
	}
	// If VAC with hosts list is given (for external client)
	// We need to parse the hosts list and pass it to the gateway for creating host entries
	// and adding them to the subsystem.
	hostsList, err := nvmeof.NewNVMeoFHostListFromParams(mutableParams)
	if err != nil {
		log.ErrorLog(ctx, "failed to parse NVMe-oF hosts parameters: %v", err)

		return nil, status.Errorf(codes.InvalidArgument, "failed to parse hosts parameters: %v", err)
	}
	// Step 2: Connect to gateway
	config, err := getGatewayConfigFromRequest(params)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid gateway config: %v", err)
	}
	gateway, err := connectGateway(ctx, config)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "gateway connection failed: %v", err)
	}
	defer func() {
		if closeErr := gateway.Destroy(); closeErr != nil {
			log.ErrorLog(ctx, "Warning: failed to close gateway connection: %v", closeErr)
		}
	}()

	// Creates on one subsystem run together: creating a subsystem and its
	// listeners is idempotent on the gateway. Deletes are kept out.
	release, err := cs.subsystemLocks.acquireCreate(ctx, nvmeofData.SubsystemNQN)
	if err != nil {
		log.ErrorLog(ctx, "gave up waiting for subsystem %s: %v", nvmeofData.SubsystemNQN, err)

		return nil, status.Errorf(codes.Aborted, "gave up waiting for subsystem %s: %v", nvmeofData.SubsystemNQN, err)
	}
	defer release()

	// Step 3: Ensure subsystem exists (and listener)
	if err := ensureSubsystem(ctx, gateway, nvmeofData.SubsystemNQN, networkMask, nvmeofData.ListenerInfo); err != nil {
		return nvmeofData, status.Errorf(codes.Internal, "subsystem setup failed: %v", err)
	}

	// Step 4: Create namespace and set its uuid
	nsid, err := gateway.CreateNamespace(ctx, nvmeofData.SubsystemNQN, rbdPoolName, rbdRadosNameSpace, rbdImageName)
	if err != nil {
		return nvmeofData, status.Errorf(codes.Internal, "namespace creation failed: %v", err)
	}
	log.DebugLog(ctx, "Namespace created: %s/%s with NSID: %d", rbdPoolName, rbdImageName, nsid)
	nvmeofData.NamespaceID = nsid

	// Step 5: Set QoS limits if any
	if nvmeofQoS != nil {
		log.DebugLog(ctx, "Setting QoS limits: %s", nvmeofQoS)
		if err := gateway.SetQoSLimitsForNamespace(ctx, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID,
			*nvmeofQoS); err != nil {
			return nvmeofData, status.Errorf(codes.Internal, "setting QoS limits failed: %v", err)
		}
	}
	// these hosts are for external clients, and they come from the VAC parameters.
	if hostsList != nil {
		log.DebugLog(ctx, "Adding hosts to subsystem: %s", hostsList)
		for _, host := range hostsList.HostNQNs {
			// TODO - for now we create host with empty DH-CHAP keys,
			// in the future we can extend the VAC parameters to allow passing DH-CHAP keys for each host if needed??
			if err := gateway.AddHost(ctx, nvmeofData.SubsystemNQN, host, nvmeof.DHCHAPKeys{}); err != nil {
				return nvmeofData, status.Errorf(codes.Internal, "adding host %s to subsystem failed: %v", host, err)
			}
		}
	}

	uuid, err := gateway.GetUUIDBySubsystemAndNameSpaceID(ctx, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID)
	if err != nil {
		return nvmeofData, status.Errorf(codes.Internal, "get namespace uuid failed: %v", err)
	}
	nvmeofData.NamespaceUUID = uuid

	return nvmeofData, nil
}

// cleanupNVMeoFResources removes the namespace of a volume, then the subsystem if
// it is empty. It is idempotent and safe to call even if the subsystem doesn't
// exist or has active namespaces. Both steps run under one delete hold of the
// subsystem lock, so no create runs in between.
func (cs *Server) cleanupNVMeoFResources(
	ctx context.Context,
	nvmeofData *nvmeof.NVMeoFVolumeData,
) error {
	// Step 1: Connect to gateway using stored management address
	gateway, err := connectGateway(ctx, &nvmeof.GatewayConfig{
		Address: nvmeofData.GatewayManagementInfo.Address,
		Port:    nvmeofData.GatewayManagementInfo.Port,
	})
	if err != nil {
		return status.Errorf(codes.Internal, "gateway connection failed: %v", err)
	}
	defer func() {
		if closeErr := gateway.Destroy(); closeErr != nil {
			log.ErrorLog(ctx, "Warning: failed to close gateway connection: %v", closeErr)
		}
	}()

	// Deletes run together, creates are kept out until the namespace and the subsystem are dealt with.
	release, err := cs.subsystemLocks.acquireDelete(ctx, nvmeofData.SubsystemNQN)
	if err != nil {
		log.ErrorLog(ctx, "gave up waiting for subsystem %s: %v", nvmeofData.SubsystemNQN, err)

		return status.Errorf(codes.Aborted, "gave up waiting for subsystem %s: %v", nvmeofData.SubsystemNQN, err)
	}
	defer release()

	// Step 2: Delete the namespace. NsID 0 means it was never created.
	if nvmeofData.NamespaceID == 0 {
		log.DebugLog(ctx, "No namespace ID found in NVMe-oF metadata, skipping namespace deletion")
	} else if err := deleteNamespaceIfOwned(ctx, gateway, nvmeofData); err != nil {
		return err
	}

	// Step 3: Delete the subsystem if empty. DeleteSubsystem treats a missing subsystem as success, a busy one is
	// ignored below.
	// The gateway automatically deletes all listeners when it deletes the subsystem.
	if err := gateway.DeleteSubsystem(ctx, nvmeofData.SubsystemNQN); err != nil {
		if errors.Is(err, nvmeoferrors.ErrSubsystemHasNamespaces) {
			// The subsystem is shared by other volumes. Its namespace was removed
			// above, and the gateway will delete the subsystem and listeners after
			// All remaining namespaces are removed!
			log.DebugLog(ctx, "Keeping subsystem %s because it still has namespaces",
				nvmeofData.SubsystemNQN)

			return nil
		}

		return status.Errorf(codes.Internal, "failed to delete subsystem %s: %v", nvmeofData.SubsystemNQN, err)
	}

	return nil
}

type namespaceDeleter interface {
	GetUUIDBySubsystemAndNameSpaceID(ctx context.Context, subsystemNQN string, namespaceID uint32) (string, error)
	DeleteNamespace(ctx context.Context, subsystemNQN string, namespaceID uint32) error
}

// deleteNamespaceIfOwned deletes the namespace only if it still belongs to
// this volume. The gateway reuses freed namespace IDs, so on a retried
// DeleteVolume the stored ID may now point to another volume's namespace.
func deleteNamespaceIfOwned(
	ctx context.Context,
	gateway namespaceDeleter,
	nvmeofData *nvmeof.NVMeoFVolumeData,
) error {
	if nvmeofData.NamespaceUUID == "" {
		// The uuid is recorded only once the namespace is set up, so an empty
		// uuid means this is a CreateVolume rollback. The namespace was created
		// in the same RPC and nothing has freed its ID since, so deleting by
		// ID cannot hit another volume.
		return deleteNamespace(ctx, gateway, nvmeofData)
	}

	uuid, err := gateway.GetUUIDBySubsystemAndNameSpaceID(ctx, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID)
	switch {
	case errors.Is(err, nvmeoferrors.ErrNamespaceNotFound):
		log.DebugLog(ctx, "Namespace %d for subsystem %s is already deleted",
			nvmeofData.NamespaceID, nvmeofData.SubsystemNQN)

		return nil
	case err != nil:
		return status.Errorf(codes.Internal, "failed to verify namespace %d for subsystem %s: %v",
			nvmeofData.NamespaceID, nvmeofData.SubsystemNQN, err)
	case !strings.EqualFold(uuid, nvmeofData.NamespaceUUID):
		log.WarningLog(ctx,
			"Namespace %d for subsystem %s belongs to another volume (uuid %q, expected %q), skipping deletion",
			nvmeofData.NamespaceID, nvmeofData.SubsystemNQN, uuid, nvmeofData.NamespaceUUID)

		return nil
	}

	return deleteNamespace(ctx, gateway, nvmeofData)
}

// deleteNamespace removes the namespace and reports gateway failures as CSI
// Internal errors.
func deleteNamespace(
	ctx context.Context,
	gateway namespaceDeleter,
	nvmeofData *nvmeof.NVMeoFVolumeData,
) error {
	log.DebugLog(ctx, "Deleting namespace %d for subsystem %s", nvmeofData.NamespaceID, nvmeofData.SubsystemNQN)
	if err := gateway.DeleteNamespace(ctx, nvmeofData.SubsystemNQN, nvmeofData.NamespaceID); err != nil {
		return status.Errorf(codes.Internal, "failed to delete namespace %d for subsystem %s: %v",
			nvmeofData.NamespaceID, nvmeofData.SubsystemNQN, err)
	}
	log.DebugLog(ctx, "Namespace %d deleted for subsystem %s", nvmeofData.NamespaceID, nvmeofData.SubsystemNQN)

	return nil
}

// publishResult holds the result of publishing a volume to a host.
type publishResult struct {
	hostNQN   string
	listeners []nvmeof.ListenerDetails
}

// reconcileListeners ensures we have up-to-date listener information.
// This handles gateway scale-up/scale-down scenarios where listeners may change.
// Returns the current listeners from the gateway.
func (cs *Server) reconcileListeners(
	ctx context.Context,
	gateway *nvmeof.GatewayRpcClient,
	subsystemNQN string,
) ([]nvmeof.ListenerDetails, error) {
	// Get current listeners from gateway
	log.DebugLog(ctx, "Fetching current listeners for subsystem %s", subsystemNQN)
	autoListeners, err := gateway.ListListeners(ctx, subsystemNQN)
	if err != nil {
		return nil, fmt.Errorf("failed to list auto-created listeners: %w", err)
	}
	currentListeners := nvmeof.ConvertListenersFromProto(autoListeners.GetListeners())

	if len(currentListeners) == 0 {
		return nil, fmt.Errorf("no listeners found for subsystem %s", subsystemNQN)
	}

	log.DebugLog(ctx, "Found %d listener(s) for subsystem %s", len(currentListeners), subsystemNQN)

	return currentListeners, nil
}

// publishHost adds the host to the subsystem with DH-CHAP authentication.
// Returns the hostNQN that was added.
func (cs *Server) publishHost(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
	gateway *nvmeof.GatewayRpcClient,
	subsystemNQN string,
) (string, error) {
	nodeID := req.GetNodeId()

	// Get hostNQN from nodeID
	hostNQN, err := getHostNQNFromNodeID(nodeID)
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid nodeID format: %v", err)
	}

	// Get DH-CHAP configuration from volume context
	volumeContext := req.GetVolumeContext()
	dhchapMode := volumeContext[vcDHCHAPMode] // "none", "unidirectional", "bidirectional", or empty

	var dhchapKeys nvmeof.DHCHAPKeys
	dhchapKeys, err = cs.setupDHCHAPKeys(ctx, req, nodeID, subsystemNQN, hostNQN, dhchapMode)
	if err != nil {
		return "", err
	}

	// Add host to subsystem
	if err := gateway.AddHost(ctx, subsystemNQN, hostNQN, dhchapKeys); err != nil {
		return "", fmt.Errorf("failed to add host %s: %w", hostNQN, err)
	}

	log.DebugLog(ctx, "Host %s successfully added to subsystem %s", hostNQN, subsystemNQN)

	return hostNQN, nil
}

// publishResources publishes the HostNQN to be allowed to see the Volume.
// It manages gateway connection, publishes the host, and reconciles listeners.
// Returns publishResult containing hostNQN and updated listeners.
func (cs *Server) publishResources(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (*publishResult, error) {
	// Get volume context from the volume (contains subsystem info from CreateVolume)
	volumeContext := req.GetVolumeContext()
	subsystemNQN := volumeContext[vcSubsystemNQN]
	gatewayAddr := volumeContext[vcGatewayAddress]
	gatewayPortStr := volumeContext[vcGatewayPort]

	// Convert gateway port from string to uint32
	gatewayPort, err := strconv.ParseUint(gatewayPortStr, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway port %s: %w", gatewayPortStr, err)
	}

	// Connect to gateway
	config := &nvmeof.GatewayConfig{
		Address: gatewayAddr,
		Port:    uint32(gatewayPort),
	}
	gateway, err := connectGateway(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("gateway connection failed: %w", err)
	}
	defer func() {
		if closeErr := gateway.Destroy(); closeErr != nil {
			log.ErrorLog(ctx, "Warning: failed to close gateway connection: %v", closeErr)
		}
	}()

	// Publish host to subsystem
	hostNQN, err := cs.publishHost(ctx, req, gateway, subsystemNQN)
	if err != nil {
		return nil, err
	}

	// Reconcile listeners
	listeners, err := cs.reconcileListeners(ctx, gateway, subsystemNQN)
	if err != nil {
		// With networkMask the gateway creates the listeners and the monitor may not report them yet.
		// There are no stored listeners to fall back to, so abort and let the publish be retried.
		if volumeContext[vcNetworkMask] != "" {
			return nil, fmt.Errorf("%w: subsystem %s did not publish listeners yet",
				nvmeoferrors.ErrNoListeners, subsystemNQN)
		}
		// Log warning but don't fail - use listeners from volumeContext as fallback
		log.WarningLog(ctx, "Failed to reconcile listeners (continuing with stored listeners): %v", err)
		// Parse stored listeners from volumeContext
		listenersJSON := volumeContext[vcListeners]
		if err := json.Unmarshal([]byte(listenersJSON), &listeners); err != nil {
			return nil, fmt.Errorf("failed to parse stored listeners: %w", err)
		}
	}

	return &publishResult{
		hostNQN:   hostNQN,
		listeners: listeners,
	}, nil
}

// unpublishResources removes the host from the NVMe-oF subsystem.
func (cs *Server) unpublishResources(ctx context.Context,
	secrets map[string]string, data *nvmeof.NVMeoFVolumeData, nodeID, volumeID string,
) error {
	// Extract host NQN from nodeID
	hostNQN, err := getHostNQNFromNodeID(nodeID)
	if err != nil {
		return fmt.Errorf("invalid nodeID format: %w", err)
	}
	subsystemNQN := data.SubsystemNQN
	gatewayAddr := data.GatewayManagementInfo.Address
	gatewayPort := data.GatewayManagementInfo.Port

	// Connect to gateway and add host
	config := &nvmeof.GatewayConfig{
		Address: gatewayAddr,
		Port:    gatewayPort,
	}
	gateway, err := connectGateway(ctx, config)
	if err != nil {
		return fmt.Errorf("gateway connection failed: %w", err)
	}
	defer func() {
		if closeErr := gateway.Destroy(); closeErr != nil {
			log.ErrorLog(ctx, "Warning: failed to close gateway connection: %v", closeErr)
		}
	}()

	// check if there are more namespaces in this subsystem with this host, if so, do not remove the host.
	namespaces, err := gateway.ListNamespaces(ctx, subsystemNQN)
	if err != nil {
		return fmt.Errorf("failed to list namespaces for subsystem %s: %w", subsystemNQN, err)
	}
	// Count other namespaces in the subsystem (excluding this volume's namespace)
	otherNamespacesCount := len(namespaces.GetNamespaces()) - 1

	if otherNamespacesCount > 0 {
		log.DebugLog(ctx, "Subsystem %s still has %d other namespaces, not removing host %s",
			subsystemNQN, otherNamespacesCount, hostNQN)

		return nil
	}

	// Remove host from subsystem
	if err := gateway.RemoveHost(ctx, subsystemNQN, hostNQN); err != nil {
		return fmt.Errorf("failed to remove host %s from subsystem %s: %w",
			hostNQN, subsystemNQN, err)
	}
	log.DebugLog(ctx, "Host %s removed from subsystem %s", hostNQN, subsystemNQN)

	// Cleanup DH-CHAP keys if any
	if data.Security.DhchapMode == nvmeof.DHCHAPModeUniDirectional ||
		data.Security.DhchapMode == nvmeof.DHCHAPModeBiDirectional {
		err = cs.cleanupDHCHAPKeys(ctx, secrets, nodeID, volumeID, subsystemNQN,
			data.Security.DhchapMode, data.Security.AuthenticationKMSID)
		if err != nil {
			return fmt.Errorf("failed to cleanup DH-CHAP keys for host %s: %w", hostNQN, err)
		}
	}

	return nil
}

// getHostNQNFromNodeID constructs the host NQN from the nodeID. just concatenate the prefix
// with the nodeID. the hostnqn format is nqn.<YOUR-DATE>.<YOUR-REVERSE-DOMAIN>:<user-part>,
// we use the default prefix (nqn.2014-08.org.nvmexpress:)
// and append the nodeID as user-part. Also there is no need to add an UUID as user-part,
// as the nodeID is already unique.
func getHostNQNFromNodeID(nodeID string) (string, error) {
	const prefix = "nqn.2014-08.org.nvmexpress:"
	if nodeID == "" {
		return "", fmt.Errorf("invalid nodeID format: %s", nodeID)
	}

	return prefix + nodeID, nil
}

// VolumeContext metadata keys.
const (
	// NVMe-oF resource info.
	vcSubsystemNQN  = "SubsystemNQN"
	vcNamespaceID   = "NamespaceID"
	vcNamespaceUUID = "NamespaceUUID"
	vcHostNQN       = "HostNQN"

	// Multiple listeners stored as JSON.
	vcListeners = "listeners"

	// Network mask used by the gateway to auto-create listeners (StorageClass parameter copied by the RBD backend).
	vcNetworkMask = "networkMask"

	// Gateway management info.
	vcGatewayAddress = "GatewayAddress"
	vcGatewayPort    = "GatewayPort"

	// Additional KMS ID for authentication if needed.
	vcAuthenticationKMSID = "authenticationKMSID"

	// DH-CHAP mode for authentication.
	vcDHCHAPMode = "dhchapMode"
)

// toRBDMetadataKey converts clean volume context key to prefixed RBD metadata key.
func toRBDMetadataKey(vcKey string) string {
	return ".rbd.nvmeof." + vcKey
}

// populateVolumeContext adds NVMe-oF information to volume context for NodeServer.
func populateVolumeContext(volume *csi.Volume, data *nvmeof.NVMeoFVolumeData) error {
	if volume.VolumeContext == nil {
		volume.VolumeContext = make(map[string]string)
	}
	gatewayManagementInfoPortStr := strconv.FormatUint(uint64(data.GatewayManagementInfo.Port), 10)

	volume.VolumeContext[vcSubsystemNQN] = data.SubsystemNQN
	volume.VolumeContext[vcNamespaceID] = strconv.FormatUint(uint64(data.NamespaceID), 10)
	volume.VolumeContext[vcNamespaceUUID] = data.NamespaceUUID
	volume.VolumeContext[vcGatewayAddress] = data.GatewayManagementInfo.Address
	volume.VolumeContext[vcGatewayPort] = gatewayManagementInfoPortStr

	// Store listeners as JSON
	listenersJSON, err := json.Marshal(data.ListenerInfo)
	if err != nil {
		return fmt.Errorf("failed to marshal listener info: %w", err)
	}
	volume.VolumeContext[vcListeners] = string(listenersJSON)

	// Store Security info
	volume.VolumeContext[vcAuthenticationKMSID] = data.Security.AuthenticationKMSID
	volume.VolumeContext[vcDHCHAPMode] = data.Security.DhchapMode

	return nil
}

// populatePublishContext creates a publish context for the volume.
// It takes the hostNQN and listeners from publishResources and builds the context.
func populatePublishContext(
	req *csi.ControllerPublishVolumeRequest,
	hostNQN string,
	listeners []nvmeof.ListenerDetails,
) map[string]string {
	publishContext := make(map[string]string)

	// Copy all volume context fields to publish context
	maps.Copy(publishContext, req.GetVolumeContext())

	// Marshal listeners to JSON
	listenersJSON, err := json.Marshal(listeners)
	if err != nil {
		// Should never happen with valid ListenerDetails, but log and use empty
		log.ErrorLogMsg("failed to marshal listeners (using empty): %v", err)
		listenersJSON = []byte("[]")
	}

	// Override/add publish-specific fields
	publishContext[vcHostNQN] = hostNQN
	publishContext[vcListeners] = string(listenersJSON) // Override with reconciled listeners

	return publishContext
}

// storeNVMeoFMetadata stores all NVMe-oF data in RBD volume metadata for cleanup operations.
func (cs *Server) storeNVMeoFMetadata(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	volumeID string,
	nvmeofData *nvmeof.NVMeoFVolumeData,
) error {
	// Create RBD manager
	mgr := rbdutil.NewManager(cs.backendServer.Driver.GetInstanceID(), nil, req.GetSecrets())
	defer mgr.Destroy(ctx)

	// Get RBD volume
	rbdVol, err := mgr.GetVolumeByID(ctx, volumeID)
	if err != nil {
		return status.Errorf(codes.Aborted, "failed to find volume with ID %q: %v", volumeID, err)
	}
	defer rbdVol.Destroy(ctx)

	gatewayManagementInfoPortStr := strconv.FormatUint(uint64(nvmeofData.GatewayManagementInfo.Port), 10)

	// Serialize listeners to JSON
	listenersJSON, err := json.Marshal(nvmeofData.ListenerInfo)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to serialize listeners: %v", err)
	}

	// Prepare all metadata entries
	metadata := map[string]string{
		// NVMe-oF resource info
		toRBDMetadataKey(vcSubsystemNQN):  nvmeofData.SubsystemNQN,
		toRBDMetadataKey(vcNamespaceID):   strconv.FormatUint(uint64(nvmeofData.NamespaceID), 10),
		toRBDMetadataKey(vcNamespaceUUID): nvmeofData.NamespaceUUID,

		// Listeners as JSON
		toRBDMetadataKey(vcListeners): string(listenersJSON),

		// Gateway management info
		toRBDMetadataKey(vcGatewayAddress): nvmeofData.GatewayManagementInfo.Address,
		toRBDMetadataKey(vcGatewayPort):    gatewayManagementInfoPortStr,

		// DH-CHAP mode
		toRBDMetadataKey(vcDHCHAPMode):          nvmeofData.Security.DhchapMode,
		toRBDMetadataKey(vcAuthenticationKMSID): nvmeofData.Security.AuthenticationKMSID,
	}

	// Store all metadata entries
	for key, value := range metadata {
		if value == "" {
			log.WarningLog(ctx, "Skipping empty metadata value for key: %s", key)

			continue
		}

		if err := rbdVol.SetMetadata(key, value); err != nil {
			log.ErrorLog(ctx, "Failed to store %s metadata: %v", key, err)

			return status.Errorf(codes.Internal, "failed to store %s metadata: %v", key, err)
		}
	}

	log.DebugLog(ctx, "All NVMe-oF metadata stored successfully for volume: %s", volumeID)

	return nil
}

// getNVMeoFMetadata retrieves all NVMe-oF data from RBD volume metadata.
func (cs *Server) getNVMeoFMetadata(
	ctx context.Context,
	secrets map[string]string,
	volumeID string,
) (*nvmeof.NVMeoFVolumeData, error) {
	// Create RBD manager
	mgr := rbdutil.NewManager(cs.backendServer.Driver.GetInstanceID(), nil, secrets)
	defer mgr.Destroy(ctx)

	// Get RBD volume
	rbdVol, err := mgr.GetVolumeByID(ctx, volumeID)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to find volume with ID %q: %w",
			nvmeoferrors.ErrMetadataNotFound, volumeID, err)
	}
	defer rbdVol.Destroy(ctx)

	// Retrieve all metadata including gateway management info
	metadata := make(map[string]string)

	// Required metadata keys
	requiredKeys := []string{
		toRBDMetadataKey(vcSubsystemNQN),
		toRBDMetadataKey(vcNamespaceID),
		toRBDMetadataKey(vcNamespaceUUID),
		toRBDMetadataKey(vcListeners),
		toRBDMetadataKey(vcGatewayAddress),
		toRBDMetadataKey(vcGatewayPort),
	}
	optionalKeys := []string{
		toRBDMetadataKey(vcDHCHAPMode),
		toRBDMetadataKey(vcAuthenticationKMSID),
	}

	// Retrieve all metadata values
	for _, key := range requiredKeys {
		value, err := rbdVol.GetMetadata(key)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to get %s: %w",
				nvmeoferrors.ErrMetadataNotFound, key, err)
		}
		if value == "" {
			return nil, fmt.Errorf("%w: metadata %s is empty",
				nvmeoferrors.ErrMetadataNotFound, key)
		}
		metadata[key] = value
	}

	// Optional metadata keys
	for _, key := range optionalKeys {
		value, err := rbdVol.GetMetadata(key)
		if err != nil {
			log.DebugLog(ctx, "Optional metadata %s not found: %v", key, err)

			continue
		}
		if value == "" {
			log.DebugLog(ctx, "Optional metadata %s is empty", key)

			continue
		}
		metadata[key] = value
	}

	// Parse namespace ID
	nsid, err := strconv.ParseUint(metadata[toRBDMetadataKey(vcNamespaceID)], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid namespace ID: %w",
			nvmeoferrors.ErrMetadataCorrupted, err)
	}

	gatewayPort, err := strconv.ParseUint(metadata[toRBDMetadataKey(vcGatewayPort)], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gateway port: %w",
			nvmeoferrors.ErrMetadataCorrupted, err)
	}

	// Parse listeners from JSON
	var listeners []nvmeof.ListenerDetails
	if err := json.Unmarshal([]byte(metadata[toRBDMetadataKey(vcListeners)]), &listeners); err != nil {
		return nil, fmt.Errorf("%w: failed to parse listeners JSON: %w",
			nvmeoferrors.ErrMetadataCorrupted, err)
	}

	// Construct NVMe-oF volume data
	nvmeofData := &nvmeof.NVMeoFVolumeData{
		SubsystemNQN:  metadata[toRBDMetadataKey(vcSubsystemNQN)],
		NamespaceID:   uint32(nsid),
		NamespaceUUID: metadata[toRBDMetadataKey(vcNamespaceUUID)],
		ListenerInfo:  listeners,
		// Store gateway management info separately
		GatewayManagementInfo: nvmeof.GatewayConfig{
			Address: metadata[toRBDMetadataKey(vcGatewayAddress)],
			Port:    uint32(gatewayPort),
		},
		Security: nvmeof.NVMeoFSecurityConfig{
			DhchapMode:          metadata[toRBDMetadataKey(vcDHCHAPMode)],
			AuthenticationKMSID: metadata[toRBDMetadataKey(vcAuthenticationKMSID)],
		},
	}

	return nvmeofData, nil
}

// getGatewayConfigFromRequest extracts gateway configuration from request parameters.
func getGatewayConfigFromRequest(params map[string]string) (*nvmeof.GatewayConfig, error) {
	address := params["nvmeofGatewayAddress"]
	if address == "" {
		return nil, errors.New("nvmeofGatewayAddress parameter is required")
	}

	config := &nvmeof.GatewayConfig{
		Address: address,
	}
	if portStr := params["nvmeofGatewayPort"]; portStr != "" {
		parsed, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid port %s: %w", portStr, err)
		}
		config.Port = uint32(parsed)
	}

	return config, nil
}

// connectGateway creates and connects a gateway client for this operation.
func connectGateway(ctx context.Context, config *nvmeof.GatewayConfig) (*nvmeof.GatewayRpcClient, error) {
	gateway, err := nvmeof.NewGatewayRpcClient(config)
	if err != nil {
		log.DebugLog(ctx, "failed to connect to management gateway: %s", config)

		return nil, fmt.Errorf("failed to connect to management gateway %s: %w",
			config, err)
	}
	log.DebugLog(ctx, "Connected to the gateway %s", config)

	return gateway, nil
}
