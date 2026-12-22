/*
Copyright 2023 The Ceph-CSI Authors.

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

package cephfs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cephcsi "github.com/ceph/ceph-csi/api/deploy/kubernetes"
	"github.com/ceph/ceph-csi/internal/cephfs/mounter"
	"github.com/ceph/ceph-csi/internal/cephfs/store"
	fsutil "github.com/ceph/ceph-csi/internal/cephfs/util"
	csicommon "github.com/ceph/ceph-csi/internal/csi-common"
	hc "github.com/ceph/ceph-csi/internal/health-checker"
	"github.com/ceph/ceph-csi/internal/util"
)

func Test_setMountOptions(t *testing.T) {
	t.Parallel()

	cliKernelMountOptions := "noexec,nodev"
	cliFuseMountOptions := "default_permissions,auto_cache"

	configKernelMountOptions := "crc"
	configFuseMountOptions := "allow_other"

	csiConfig := []cephcsi.ClusterInfo{
		{
			ClusterID: "cluster-1",
			CephFS: cephcsi.CephFS{
				KernelMountOptions: configKernelMountOptions,
				FuseMountOptions:   configFuseMountOptions,
			},
		},
		{
			ClusterID: "cluster-2",
			CephFS: cephcsi.CephFS{
				KernelMountOptions: "",
				FuseMountOptions:   "",
			},
		},
	}

	csiConfigFileContent, err := json.Marshal(csiConfig)
	if err != nil {
		t.Errorf("failed to marshal csi config info %v", err)
	}
	tmpConfPath := t.TempDir() + "/ceph-csi.json"
	t.Logf("path = %s", tmpConfPath)
	err = os.WriteFile(tmpConfPath, csiConfigFileContent, 0o600)
	if err != nil {
		t.Errorf("failed to write %s file content: %v", tmpConfPath, err)
	}

	tests := []struct {
		name       string
		ns         *cephfsNodeServer
		mnt        mounter.VolumeMounter
		volOptions *store.VolumeOptions
		want       string
	}{
		{
			name: "KernelMountOptions set in cluster-1 config and not set in CLI",
			ns:   &cephfsNodeServer{},
			mnt:  mounter.VolumeMounter(mounter.NewKernelMounter()),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-1",
			},
			want: configKernelMountOptions,
		},
		{
			name: "FuseMountOptions set in cluster-1 config and not set in CLI",
			ns:   &cephfsNodeServer{},
			mnt:  mounter.VolumeMounter(&mounter.FuseMounter{}),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-1",
			},
			want: configFuseMountOptions,
		},
		{
			name: "KernelMountOptions set in cluster-1 config and set in CLI",
			ns: &cephfsNodeServer{
				kernelMountOptions: cliKernelMountOptions,
			},
			mnt: mounter.VolumeMounter(mounter.NewKernelMounter()),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-1",
			},
			want: configKernelMountOptions,
		},
		{
			name: "FuseMountOptions not set in cluster-2 config and set in CLI",
			ns: &cephfsNodeServer{
				fuseMountOptions: cliFuseMountOptions,
			},
			mnt: mounter.VolumeMounter(&mounter.FuseMounter{}),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-1",
			},
			want: configFuseMountOptions,
		},
		{
			name: "KernelMountOptions not set in cluster-2 config and set in CLI",
			ns: &cephfsNodeServer{
				kernelMountOptions: cliKernelMountOptions,
			},
			mnt: mounter.VolumeMounter(mounter.NewKernelMounter()),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-2",
			},
			want: cliKernelMountOptions,
		},
		{
			name: "FuseMountOptions not set in cluster-1 config and set in CLI",
			ns: &cephfsNodeServer{
				fuseMountOptions: cliFuseMountOptions,
			},
			mnt: mounter.VolumeMounter(&mounter.FuseMounter{}),
			volOptions: &store.VolumeOptions{
				ClusterID: "cluster-2",
			},
			want: cliFuseMountOptions,
		},
	}

	volCap := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			driver := &csicommon.CSIDriver{}
			tt.ns.DefaultNodeServer = csicommon.NewDefaultNodeServer(
				driver, "cephfs", "", map[string]string{}, map[string]string{},
			)

			err := tt.ns.setMountOptions(tt.mnt, tt.volOptions, volCap, tmpConfPath)
			if err != nil {
				t.Errorf("setMountOptions() = %v", err)
			}

			switch tt.mnt.(type) {
			case *mounter.FuseMounter:
				if !strings.Contains(tt.volOptions.FuseMountOptions, tt.want) {
					t.Errorf("Set FuseMountOptions = %v Required FuseMountOptions = %v", tt.volOptions.FuseMountOptions, tt.want)
				}
			case mounter.KernelMounter:
				if !strings.Contains(tt.volOptions.KernelMountOptions, tt.want) {
					t.Errorf("Set KernelMountOptions = %v Required KernelMountOptions = %v", tt.volOptions.KernelMountOptions, tt.want)
				}
			}
		})
	}
}

func TestNodeUnstageVolumeMountinfo(t *testing.T) {
	t.Parallel()

	if os.Getenv("CEPH_CSI_RUN_ALL_TESTS") == "" {
		t.Skip("not running test that requires root permissions and a writable /csi/mountinfo")
	}
	require.NoError(t, os.MkdirAll("/csi/mountinfo", 0o700))

	ns := &cephfsNodeServer{
		DefaultNodeServer: csicommon.NewDefaultNodeServer(
			&csicommon.CSIDriver{}, "cephfs", "", map[string]string{}, map[string]string{},
		),
		VolumeLocks:   util.NewIDLocker(),
		healthChecker: hc.NewHealthCheckManager(),
	}
	volID := fsutil.VolumeID(t.Name())
	stagingPath := filepath.Join(t.TempDir(), "staging")
	req := &csi.NodeUnstageVolumeRequest{VolumeId: string(volID), StagingTargetPath: stagingPath}

	writeRecord := func() {
		require.NoError(t, fsutil.WriteNodeStageMountinfo(volID, &fsutil.NodeStageMountinfo{
			VolumeCapability: &csi.VolumeCapability{},
		}))
	}
	hasRecord := func() bool {
		record, err := fsutil.GetNodeStageMountinfo(volID)
		require.NoError(t, err)

		return record != nil
	}

	// An open file keeps the staging path busy, so the unmount fails.
	require.NoError(t, os.Mkdir(stagingPath, 0o700))
	require.NoError(t, ns.Mounter.Mount("tmpfs", stagingPath, "tmpfs", nil))
	file, err := os.Create(filepath.Join(stagingPath, "busy"))
	require.NoError(t, err)
	writeRecord()
	_, err = ns.NodeUnstageVolume(t.Context(), req)
	require.Equal(t, codes.Internal, status.Code(err))
	assert.True(t, hasRecord(), "the volume is still mounted")

	require.NoError(t, file.Close())
	_, err = ns.NodeUnstageVolume(t.Context(), req)
	require.NoError(t, err)
	require.False(t, hasRecord(), "the volume is unmounted")

	writeRecord()
	require.NoError(t, os.Remove(stagingPath))
	_, err = ns.NodeUnstageVolume(t.Context(), req)
	require.NoError(t, err)
	require.False(t, hasRecord(), "the staging path is gone")
}
