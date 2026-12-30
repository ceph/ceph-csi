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
	"strconv"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/require"

	"github.com/ceph/ceph-csi/internal/nvmeof"
	nvmeoferrors "github.com/ceph/ceph-csi/internal/nvmeof/errors"
)

func TestGetHostNQNFromNodeID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		nodeID     string
		hostNQN    string
		shouldFail bool
	}{
		{
			nodeID:  "ip-10-0-79-198.us-east-2.compute.internal",
			hostNQN: "nqn.2014-08.org.nvmexpress:ip-10-0-79-198.us-east-2.compute.internal",
		},
		{
			nodeID:  "ip-10-0-79-198.us-east-2.compute.internal",
			hostNQN: "nqn.2014-08.org.nvmexpress:ip-10-0-79-198.us-east-2.compute.internal",
		},
		{
			nodeID:     "",
			shouldFail: true,
		},
	}

	for _, test := range tests {
		hostNQN, err := getHostNQNFromNodeID(test.nodeID)
		if test.shouldFail {
			require.Error(t, err)

			continue
		}

		require.Equal(t, test.hostNQN, hostNQN)
	}
}

func TestToRBDMetadataKey(t *testing.T) {
	t.Parallel()

	mdKey := toRBDMetadataKey("SubsystemNQN")
	require.Equal(t, ".rbd.nvmeof.SubsystemNQN", mdKey)
}

func TestPolulateVolumeContext(t *testing.T) {
	t.Parallel()

	volume := &csi.Volume{}
	config := &nvmeof.NVMeoFVolumeData{
		SubsystemNQN:  "nqn.2014-08.org.nvmexpress:uuid:e61ecd13-2727-42a3-947e-2127d63abacc",
		NamespaceID:   42,
		NamespaceUUID: "c1a0223f-a9ba-4f10-89c2-7496ad50e026",
		ListenerInfo: []nvmeof.ListenerDetails{
			{
				GatewayAddress: nvmeof.GatewayAddress{
					Address: "127.0.0.1",
					Port:    4420,
				},
				Hostname: "localhost",
			},
		},
		GatewayManagementInfo: nvmeof.GatewayConfig{
			Address: "127.0.0.2",
			Port:    5500,
		},
		Security: nvmeof.NVMeoFSecurityConfig{
			DhchapMode: "none",
		},
	}

	err := populateVolumeContext(volume, config)
	require.NoError(t, err)

	require.Equal(t, config.SubsystemNQN, volume.GetVolumeContext()["SubsystemNQN"])
	require.Equal(t, strconv.FormatUint(uint64(config.NamespaceID), 10), volume.GetVolumeContext()["NamespaceID"])
	require.Equal(t, config.NamespaceUUID, volume.GetVolumeContext()["NamespaceUUID"])
	listenersJSON := volume.GetVolumeContext()["listeners"]
	require.NotEmpty(t, listenersJSON)

	// Parse and validate the JSON
	var storedListeners []nvmeof.ListenerDetails
	err = json.Unmarshal([]byte(listenersJSON), &storedListeners)
	require.NoError(t, err)
	require.Len(t, storedListeners, 1)
	require.Equal(t, config.ListenerInfo[0].Address, storedListeners[0].Address)
	require.Equal(t, config.ListenerInfo[0].Port, storedListeners[0].Port)
	require.Equal(t, config.ListenerInfo[0].Hostname, storedListeners[0].Hostname)

	require.Equal(t, config.GatewayManagementInfo.Address, volume.GetVolumeContext()["GatewayAddress"])
	require.Equal(t,
		strconv.FormatUint(uint64(config.GatewayManagementInfo.Port), 10),
		volume.GetVolumeContext()["GatewayPort"])
}

func TestGetGatewayConfigFromRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		params     map[string]string
		shouldFail bool
		expectPort uint32
	}{
		{
			name:       "nil params",
			params:     nil,
			shouldFail: true,
		},
		{
			name: "address only, port defaults to 0 (NewGatewayRpcClient applies default)",
			params: map[string]string{
				"nvmeofGatewayAddress": "127.0.0.1",
			},
			expectPort: 0,
		},
		{
			name: "port only, address missing",
			params: map[string]string{
				"nvmeofGatewayPort": "5500",
			},
			shouldFail: true,
		},
		{
			name: "address and port",
			params: map[string]string{
				"nvmeofGatewayAddress": "127.0.0.1",
				"nvmeofGatewayPort":    "5500",
			},
			expectPort: 5500,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config, err := getGatewayConfigFromRequest(test.params)
			if test.shouldFail {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, config)
			require.Equal(t, test.expectPort, config.Port)
		})
	}
}

func TestValidateCreateVolumeRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		req              *csi.CreateVolumeRequest
		shouldFail       bool
		expectedErrorMsg string
	}{
		{
			name: "reject RBD topology groups before forwarding to the backend",
			req: &csi.CreateVolumeRequest{
				Parameters: map[string]string{"topologyGroup": "zones"},
			},
			shouldFail:       true,
			expectedErrorMsg: "topologyGroup is not supported for NVMe-oF",
		},
		{
			name: "valid request with supported mutable parameters",
			req: &csi.CreateVolumeRequest{
				Name: "test-volume",
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					"nvmeofGatewayAddress": "127.0.0.1",
					"listeners":            `[{"hostname":"gateway-1","address":"192.168.1.1","port":4420}]`,
				},
				MutableParameters: map[string]string{
					"rwIosPerSecond":    "1000",
					"rwMbytesPerSecond": "100",
					"rMbytesPerSecond":  "50",
					"wMbytesPerSecond":  "50",
				},
			},
			shouldFail: false,
		},
		{
			name: "invalid request with unsupported mutable parameter",
			req: &csi.CreateVolumeRequest{
				Name: "test-volume",
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					"nvmeofGatewayAddress": "127.0.0.1",
					"listeners":            `[{"hostname":"gateway-1","address":"192.168.1.1","port":4420}]`,
				},
				MutableParameters: map[string]string{
					"unsupportedParam": "value",
				},
			},
			shouldFail:       true,
			expectedErrorMsg: "unknown mutable parameter: unsupportedParam",
		},
		{
			name: "invalid request with RBD QoS parameters",
			req: &csi.CreateVolumeRequest{
				Name: "test-volume",
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					"nvmeofGatewayAddress": "127.0.0.1",
					"listeners":            `[{"hostname":"gateway-1","address":"192.168.1.1","port":4420}]`,
					"baseReadIops":         "1000",
				},
			},
			shouldFail:       true,
			expectedErrorMsg: "setting RBD QoS parameters on NVMe-oF volumes is not supported",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := validateCreateVolumeRequest(test.req)
			if test.shouldFail {
				require.Error(t, err)
				if test.expectedErrorMsg != "" {
					require.Contains(t, err.Error(), test.expectedErrorMsg)
				}

				return
			}

			require.NoError(t, err)
		})
	}
}

type fakeNamespaceDeleter struct {
	uuid       string
	uuidErr    error
	deleteErr  error
	deletedIDs []uint32
}

func (f *fakeNamespaceDeleter) GetUUIDBySubsystemAndNameSpaceID(
	_ context.Context,
	_ string,
	_ uint32,
) (string, error) {
	return f.uuid, f.uuidErr
}

func (f *fakeNamespaceDeleter) DeleteNamespace(_ context.Context, _ string, namespaceID uint32) error {
	f.deletedIDs = append(f.deletedIDs, namespaceID)

	return f.deleteErr
}

func TestDeleteNamespaceIfOwned(t *testing.T) {
	t.Parallel()

	const (
		subsystemNQN    = "nqn.2016-06.io.spdk:cnode1.rook-ceph"
		volumeUUID      = "7f0d5f9e-4b0e-4c8e-9f7e-2a1c3d4e5f60"
		otherVolumeUUID = "d80e6eae-dd36-4c83-ae84-e078b62c9333"
	)

	tests := []struct {
		name        string
		gatewayUUID string
		volumeUUID  string
		lookupErr   error
		deleteErr   error
		wantDeleted bool
		wantErr     bool
	}{
		{
			name:        "namespace belongs to this volume",
			gatewayUUID: volumeUUID,
			volumeUUID:  volumeUUID,
			wantDeleted: true,
		},
		{
			name:        "namespace ID was reused by another volume",
			gatewayUUID: otherVolumeUUID,
			volumeUUID:  volumeUUID,
		},
		{
			name:       "namespace already deleted",
			volumeUUID: volumeUUID,
			lookupErr:  fmt.Errorf("%w: gone", nvmeoferrors.ErrNamespaceNotFound),
		},
		{
			name:       "lookup fails",
			volumeUUID: volumeUUID,
			lookupErr:  errors.New("gateway connection failed"),
			wantErr:    true,
		},
		{
			name:        "delete fails",
			gatewayUUID: volumeUUID,
			volumeUUID:  volumeUUID,
			deleteErr:   errors.New("gateway busy"),
			wantDeleted: true,
			wantErr:     true,
		},
		{
			name:        "expected uuid is empty, CreateVolume rollback",
			wantDeleted: true,
		},
		{
			name:        "namespace uuid differs only in case",
			gatewayUUID: "7F0D5F9E-4B0E-4C8E-9F7E-2A1C3D4E5F60",
			volumeUUID:  volumeUUID,
			wantDeleted: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gateway := &fakeNamespaceDeleter{
				uuid:      test.gatewayUUID,
				uuidErr:   test.lookupErr,
				deleteErr: test.deleteErr,
			}
			nvmeofData := &nvmeof.NVMeoFVolumeData{
				SubsystemNQN:  subsystemNQN,
				NamespaceID:   1,
				NamespaceUUID: test.volumeUUID,
			}

			err := deleteNamespaceIfOwned(context.Background(), gateway, nvmeofData)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if test.wantDeleted {
				require.Equal(t, []uint32{1}, gateway.deletedIDs)
			} else {
				require.Empty(t, gateway.deletedIDs)
			}
		})
	}
}
