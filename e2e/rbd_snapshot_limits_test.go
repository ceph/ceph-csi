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

package e2e

import (
	"reflect"
	"slices"
	"testing"
)

func TestSnapshotLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		args       []string
		soft, hard int
		wantError  bool
	}{
		{name: "defaults", soft: 250, hard: 450},
		{name: "equals", args: []string{"--minsnapshotsonimage=2", "--maxsnapshotsonimage=3"}, soft: 2, hard: 3},
		{
			name: "separate values", args: []string{"--minsnapshotsonimage", "4", "--maxsnapshotsonimage", "8"},
			soft: 4, hard: 8,
		},
		{name: "partial override", args: []string{"--maxsnapshotsonimage=10"}, soft: 250, hard: 10},
		{
			name: "last value wins", args: []string{"--minsnapshotsonimage=10", "--minsnapshotsonimage=2"},
			soft: 2, hard: 450,
		},
		{name: "missing value", args: []string{"--minsnapshotsonimage"}, wantError: true},
		{name: "invalid value", args: []string{"--maxsnapshotsonimage=bad"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			soft, hard, err := snapshotLimits(tc.args)
			if (err != nil) != tc.wantError {
				t.Fatalf("snapshotLimits() error = %v, wantError = %t", err, tc.wantError)
			}
			if !tc.wantError && (soft != tc.soft || hard != tc.hard) {
				t.Fatalf("snapshotLimits() = %d/%d, want %d/%d", soft, hard, tc.soft, tc.hard)
			}
		})
	}
}

func TestChildFlattenArgs(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		nil,
		{"--type=rbd", "--minsnapshotsonimage=250", "--maxsnapshotsonimage=450", "--v=5"},
		{"--type=rbd", "--minsnapshotsonimage", "250", "--maxsnapshotsonimage", "450", "--v=5"},
		{"--type=rbd", "--minsnapshotsonimage=250", "--minsnapshotsonimage", "100", "--v=5"},
	} {
		original := slices.Clone(args)
		got := childFlattenArgs(args)
		want := []string{"--minsnapshotsonimage=2", "--maxsnapshotsonimage=3"}
		if len(args) != 0 {
			want = append([]string{"--type=rbd", "--v=5"}, want...)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("childFlattenArgs(%v) = %v, want %v", args, got, want)
		}
		if !reflect.DeepEqual(args, original) {
			t.Errorf("original arguments changed: got %v, want %v", args, original)
		}
	}
}
