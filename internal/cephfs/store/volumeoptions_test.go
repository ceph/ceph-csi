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

package store

import (
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func TestIsVolumeCreateRO(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		caps []*csi.VolumeCapability
		isRO bool
	}{
		{
			name: "valid access mode",
			caps: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
					},
				},
			},
			isRO: true,
		},
		{
			name: "Invalid access mode",
			caps: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
					},
				},
			},
			isRO: false,
		},
		{
			name: "valid access mode",
			caps: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
					},
				},
			},
			isRO: true,
		},
		{
			name: "Invalid access mode",
			caps: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
					},
				},
			},
			isRO: false,
		},
		{
			name: "Invalid access mode",
			caps: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
					},
				},
			},
			isRO: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantErr := IsVolumeCreateRO(tt.caps)
			if wantErr != tt.isRO {
				t.Errorf("isVolumeCreateRO() wantErr = %v, isRO %v", wantErr, tt.isRO)
			}
		})
	}
}

func TestIsShallowVolumeSupported(t *testing.T) {
	t.Parallel()
	type args struct {
		req *csi.CreateVolumeRequest
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "Invalid request",
			args: args{
				req: &csi.CreateVolumeRequest{
					Name: "",
					VolumeCapabilities: []*csi.VolumeCapability{
						{
							AccessType: &csi.VolumeCapability_Block{},
							AccessMode: &csi.VolumeCapability_AccessMode{
								Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
							},
						},
					},

					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "vol",
							},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "Invalid request",
			args: args{
				req: &csi.CreateVolumeRequest{
					Name: "",
					VolumeCapabilities: []*csi.VolumeCapability{
						{
							AccessType: &csi.VolumeCapability_Block{},
							AccessMode: &csi.VolumeCapability_AccessMode{
								Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
							},
						},
					},

					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Volume{
							Volume: &csi.VolumeContentSource_VolumeSource{
								VolumeId: "vol",
							},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "Invalid request",
			args: args{
				req: &csi.CreateVolumeRequest{
					Name: "",
					VolumeCapabilities: []*csi.VolumeCapability{
						{
							AccessType: &csi.VolumeCapability_Block{},
							AccessMode: &csi.VolumeCapability_AccessMode{
								Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
							},
						},
					},

					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snap",
							},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "valid request",
			args: args{
				req: &csi.CreateVolumeRequest{
					Name: "",
					VolumeCapabilities: []*csi.VolumeCapability{
						{
							AccessType: &csi.VolumeCapability_Block{},
							AccessMode: &csi.VolumeCapability_AccessMode{
								Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
							},
						},
					},

					VolumeContentSource: &csi.VolumeContentSource{
						Type: &csi.VolumeContentSource_Snapshot{
							Snapshot: &csi.VolumeContentSource_SnapshotSource{
								SnapshotId: "snap",
							},
						},
					},
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.args.req.GetVolumeContentSource().GetSnapshot())
			t.Log(IsVolumeCreateRO(tt.args.req.GetVolumeCapabilities()))
			t.Parallel()
			if got := IsShallowVolumeSupported(tt.args.req); got != tt.want {
				t.Errorf("IsShallowVolumeSupported() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExtractSnapshotRelativePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		absPath string
		want    string
		wantErr bool
	}{
		{
			// For a parent in the snapshot-retained state, Ceph reports no
			// root path, but getpath returns the same path as for a live
			// parent. The extraction does not use the parent root path
			name:    "snapshot-retained parent",
			absPath: "/volumes/csi/csi-vol-uuid/.snap/csi-snap-uuid/data-uuid",
			want:    ".snap/csi-snap-uuid/data-uuid",
			wantErr: false,
		},
		{
			name:    "group name ending in .snap",
			absPath: "/volumes/csi.snap/csi-vol-uuid/.snap/csi-snap-uuid/data-uuid",
			want:    ".snap/csi-snap-uuid/data-uuid",
			wantErr: false,
		},
		{
			name:    "no .snap in the path",
			absPath: "/volumes/csi/csi-vol-uuid/data-uuid",
			want:    "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := extractSnapshotRelativePath(tt.absPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("extractSnapshotRelativePath() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("extractSnapshotRelativePath() = %q, want %q", got, tt.want)
			}
		})
	}
}
