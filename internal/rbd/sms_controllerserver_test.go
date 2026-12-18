/*
Copyright 2025 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rbd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	rbderrors "github.com/ceph/ceph-csi/internal/rbd/errors"
	"github.com/ceph/ceph-csi/internal/util"
)

func Test_validateMetadataAllocatedReq(t *testing.T) {
	t.Parallel()
	type args struct {
		req *csi.GetMetadataAllocatedRequest
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "valid request",
			args: args{
				req: &csi.GetMetadataAllocatedRequest{
					SnapshotId:     "snap-12345",
					StartingOffset: int64(0),
					MaxResults:     int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid request - missing snapshot ID",
			args: args{
				req: &csi.GetMetadataAllocatedRequest{
					SnapshotId:     "",
					StartingOffset: int64(0),
					MaxResults:     int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - negative starting offset",
			args: args{
				req: &csi.GetMetadataAllocatedRequest{
					SnapshotId:     "snap-12345",
					StartingOffset: int64(-1),
					MaxResults:     int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - negative max results",
			args: args{
				req: &csi.GetMetadataAllocatedRequest{
					SnapshotId:     "snap-12345",
					StartingOffset: int64(0),
					MaxResults:     int32(-100), // MaxResults should be greater than 0
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - empty secrets",
			args: args{
				req: &csi.GetMetadataAllocatedRequest{
					SnapshotId:     "snap-12345",
					StartingOffset: int64(0),
					MaxResults:     int32(100),
					Secrets:        map[string]string{},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateMetadataAllocatedReq(tt.args.req)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateMetadataAllocatedReq() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func Test_validateMetadataDeltaReq(t *testing.T) {
	t.Parallel()
	type args struct {
		req *csi.GetMetadataDeltaRequest
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "valid request",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "base-snap-12345",
					TargetSnapshotId: "target-snap-67890",
					StartingOffset:   int64(0),
					MaxResults:       int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid request - missing base snapshot ID",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "",
					TargetSnapshotId: "target-snap-67890",
					StartingOffset:   int64(0),
					MaxResults:       int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - missing target snapshot ID",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "base-snap-12345",
					TargetSnapshotId: "",
					StartingOffset:   int64(0),
					MaxResults:       int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - negative starting offset",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "base-snap-12345",
					TargetSnapshotId: "target-snap-67890",
					StartingOffset:   int64(-1),
					MaxResults:       int32(100),
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - negative max results",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "base-snap-12345",
					TargetSnapshotId: "target-snap-67890",
					StartingOffset:   int64(0),
					MaxResults:       int32(-100), // MaxResults should be greater than 0
					Secrets: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid request - empty secrets",
			args: args{
				req: &csi.GetMetadataDeltaRequest{
					BaseSnapshotId:   "base-snap-12345",
					TargetSnapshotId: "target-snap-67890",
					StartingOffset:   int64(0),
					MaxResults:       int32(100),
					Secrets:          map[string]string{},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := validateMetadataDeltaReq(tt.args.req); (err != nil) != tt.wantErr {
				t.Errorf("validateMetadataDeltaReq() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func Test_normalizeMaxResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		requestedMaxResults int32
		want                int32
	}{
		{
			name:                "zero value returns default",
			requestedMaxResults: 0,
			want:                defaultMaxResults,
		},
		{
			name:                "value exceeding maximum gets capped",
			requestedMaxResults: defaultMaxResults + 100,
			want:                defaultMaxResults,
		},
		{
			name:                "valid value within limits returns as-is",
			requestedMaxResults: 50,
			want:                50,
		},
		{
			name:                "value equal to maximum returns maximum",
			requestedMaxResults: defaultMaxResults,
			want:                defaultMaxResults,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			got := normalizeMaxResults(ctx, tt.requestedMaxResults)
			if got != tt.want {
				t.Errorf("normalizeMaxResults() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test_snapshotNotFound verifies that errors signaling a missing snapshot
// image or a missing journal/omap entry are detected as not-found, so that
// the SMS RPCs respond with codes.NotFound instead of codes.Internal. A pool
// lookup failure is deliberately left out of that set, see the dedicated case
// below.
func Test_snapshotNotFound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "plain ErrImageNotFound",
			err:  rbderrors.ErrImageNotFound,
			want: true,
		},
		{
			name: "plain ErrKeyNotFound",
			err:  util.ErrKeyNotFound,
			want: true,
		},
		{
			name: "wrapped ErrKeyNotFound as returned by the journal",
			err:  fmt.Errorf("failed to get snapshot from id %q: %w", "snap-id", util.ErrKeyNotFound),
			want: true,
		},
		{
			name: "double wrapped ErrObjectNotFound and ErrKeyNotFound",
			err:  fmt.Errorf("%w: %w: %w", util.ErrObjectNotFound, util.ErrKeyNotFound, errors.New("got err")),
			want: true,
		},
		{
			name: "wrapped ErrImageNotFound",
			err:  fmt.Errorf("snapshot %s not found: %w", "snap-id", rbderrors.ErrImageNotFound),
			want: true,
		},
		{
			// genSnapFromSnapID() can wrap util.ErrPoolNotFound after it has
			// already loaded the snapshot attributes, when the journal pool
			// stored in JournalPoolID cannot be resolved. The snapshot may
			// still exist then, so it must not be reported as not-found.
			name: "ErrPoolNotFound from the journal pool lookup",
			err:  fmt.Errorf("pool not found for %s: %w", "snap-id", util.ErrPoolNotFound),
			want: false,
		},
		{
			name: "unrelated error",
			err:  errors.New("some other failure"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := snapshotNotFound(tt.err); got != tt.want {
				t.Errorf("snapshotNotFound(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
