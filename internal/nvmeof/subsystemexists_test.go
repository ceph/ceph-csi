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
	"testing"

	pb "github.com/ceph/ceph-nvmeof/lib/go/nvmeof"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// statusListClient answers ListSubsystems with a fixed response.
type statusListClient struct {
	pb.GatewayClient
	resp *pb.SubsystemsInfoCli
	err  error
	req  *pb.ListSubsystemsReq
}

func (c *statusListClient) ListSubsystems(
	_ context.Context, req *pb.ListSubsystemsReq, _ ...grpc.CallOption,
) (*pb.SubsystemsInfoCli, error) {
	c.req = req

	return c.resp, c.err
}

func TestSubsystemExists(t *testing.T) {
	t.Parallel()

	const subsystemNQN = "nqn.2016-06.io.spdk:cnode1"

	tests := []struct {
		name       string
		subsystems []*pb.SubsystemCli
		want       bool
	}{
		{
			name:       "subsystem exists",
			subsystems: []*pb.SubsystemCli{{Nqn: subsystemNQN}},
			want:       true,
		},
		{
			name:       "only other subsystems exist",
			subsystems: []*pb.SubsystemCli{{Nqn: "nqn.2016-06.io.spdk:other"}},
		},
		{
			name: "no subsystems",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := &namespaceListClient{subsystems: test.subsystems}
			gateway := &GatewayRpcClient{client: client}

			got, err := gateway.SubsystemExists(context.Background(), subsystemNQN)
			require.NoError(t, err)
			require.Equal(t, test.want, got)

			// only the subsystem we want is asked for, not all of them
			require.NotNil(t, client.listReq.SubsystemNqn)
			require.Equal(t, subsystemNQN, client.listReq.GetSubsystemNqn())
		})
	}
}

func TestSubsystemExistsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		resp *pb.SubsystemsInfoCli
		err  error
	}{
		{
			name: "RPC fails",
			err:  errors.New("connection refused"),
		},
		{
			// not ENOENT: something else is wrong, so it is not "does not exist"
			name: "gateway error other than a missing subsystem",
			resp: &pb.SubsystemsInfoCli{Status: 22, ErrorMessage: "invalid request"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gateway := &GatewayRpcClient{client: &statusListClient{resp: test.resp, err: test.err}}

			got, err := gateway.SubsystemExists(context.Background(), "nqn.2016-06.io.spdk:cnode1")
			require.Error(t, err)
			require.False(t, got)
		})
	}
}
