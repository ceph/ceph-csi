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

package journal

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetSnapshotOwner(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		attributes ImageAttributes
		want       string
	}{
		{
			name:       "owner is recorded",
			attributes: ImageAttributes{Owner: "tenant"},
			want:       "tenant",
		},
		{
			name:       "owner is recorded as backing snapshot ID by earlier releases",
			attributes: ImageAttributes{BackingSnapshotID: "tenant"},
			want:       "tenant",
		},
		{
			name:       "no owner",
			attributes: ImageAttributes{},
			want:       "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.attributes.GetSnapshotOwner())
		})
	}
}
