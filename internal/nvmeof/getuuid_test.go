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

package nvmeof

import (
	"context"
	"errors"
	"syscall"
	"testing"

	pb "github.com/ceph/ceph-nvmeof/lib/go/nvmeof"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	nvmeoferrors "github.com/ceph/ceph-csi/internal/nvmeof/errors"
)

type namespaceListClient struct {
	pb.GatewayClient
	resp          *pb.NamespacesInfo
	err           error
	subsystems    []*pb.SubsystemCli
	subsystemsErr error
	listReq       *pb.ListSubsystemsReq // the last ListSubsystems request
}

func (c *namespaceListClient) ListNamespaces(
	_ context.Context, _ *pb.ListNamespacesReq, _ ...grpc.CallOption,
) (*pb.NamespacesInfo, error) {
	return c.resp, c.err
}

// ListSubsystems answers like the gateway: only the requested subsystem, and
// ENOENT if the gateway does not have it.
func (c *namespaceListClient) ListSubsystems(
	_ context.Context, req *pb.ListSubsystemsReq, _ ...grpc.CallOption,
) (*pb.SubsystemsInfoCli, error) {
	c.listReq = req

	var found []*pb.SubsystemCli
	for _, s := range c.subsystems {
		if s.GetNqn() == req.GetSubsystemNqn() {
			found = append(found, s)
		}
	}
	if len(found) == 0 {
		return &pb.SubsystemsInfoCli{
			Status:       int32(syscall.ENOENT),
			ErrorMessage: "Failure listing subsystems: No such subsystem \"" + req.GetSubsystemNqn() + "\"",
		}, c.subsystemsErr
	}

	return &pb.SubsystemsInfoCli{Subsystems: found}, c.subsystemsErr
}

func TestGetUUIDBySubsystemAndNameSpaceID(t *testing.T) {
	t.Parallel()

	const (
		subsystemNQN = "nqn.2016-06.io.spdk:cnode1"
		namespaceID  = uint32(1)
		uuid         = "7f0d5f9e-4b0e-4c8e-9f7e-2a1c3d4e5f60"
		// spdkInvalidParam is the SPDK JSON-RPC code the gateway passes through
		// when the subsystem does not exist; it is not an errno.
		spdkInvalidParam = int32(32602)
	)

	tests := []struct {
		name          string
		resp          *pb.NamespacesInfo
		err           error
		subsystems    []*pb.SubsystemCli
		subsystemsErr error
		wantUUID      string
		wantErr       bool
		wantNotFound  bool
	}{
		{
			name:     "namespace matches the requested ID",
			resp:     &pb.NamespacesInfo{Namespaces: []*pb.NamespaceCli{{Nsid: namespaceID, Uuid: uuid}}},
			wantUUID: uuid,
		},
		{
			name:         "subsystem has no namespaces",
			resp:         &pb.NamespacesInfo{},
			wantErr:      true,
			wantNotFound: true,
		},
		{
			name:         "namespace ID is not in the list",
			resp:         &pb.NamespacesInfo{Namespaces: []*pb.NamespaceCli{{Nsid: 2, Uuid: uuid}}},
			wantErr:      true,
			wantNotFound: true,
		},
		{
			name: "subsystem is missing",
			resp: &pb.NamespacesInfo{
				Status:       spdkInvalidParam,
				ErrorMessage: "Failure listing namespaces: Subsystem with NQN '" + subsystemNQN + "' not found",
			},
			wantErr:      true,
			wantNotFound: true,
		},
		{
			name:       "gateway error while the subsystem still exists",
			resp:       &pb.NamespacesInfo{Status: spdkInvalidParam, ErrorMessage: "invalid request"},
			subsystems: []*pb.SubsystemCli{{Nqn: subsystemNQN}},
			wantErr:    true,
		},
		{
			name:          "subsystem lookup fails",
			resp:          &pb.NamespacesInfo{Status: spdkInvalidParam},
			subsystemsErr: errors.New("connection refused"),
			wantErr:       true,
		},
		{
			name:       "unrelated gateway error",
			resp:       &pb.NamespacesInfo{Status: int32(syscall.EINVAL), ErrorMessage: "invalid request"},
			subsystems: []*pb.SubsystemCli{{Nqn: subsystemNQN}},
			wantErr:    true,
		},
		{
			name:    "RPC fails",
			err:     errors.New("connection refused"),
			wantErr: true,
		},
		{
			name:    "gateway returns a nil response",
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gateway := &GatewayRpcClient{
				client: &namespaceListClient{
					resp:          test.resp,
					err:           test.err,
					subsystems:    test.subsystems,
					subsystemsErr: test.subsystemsErr,
				},
			}

			got, err := gateway.GetUUIDBySubsystemAndNameSpaceID(context.Background(), subsystemNQN, namespaceID)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if test.wantNotFound {
				require.ErrorIs(t, err, nvmeoferrors.ErrNamespaceNotFound)
			} else {
				require.NotErrorIs(t, err, nvmeoferrors.ErrNamespaceNotFound)
			}
			require.Equal(t, test.wantUUID, got)
		})
	}
}
