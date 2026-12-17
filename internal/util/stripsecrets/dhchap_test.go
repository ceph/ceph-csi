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

package stripsecrets

import (
	"strings"
	"testing"
)

func TestInTextStripsDHCHAPKeys(t *testing.T) {
	t.Parallel()

	text := "nvme connect --dhchap-secret DHHC-1:00:hostkey== --dhchap-ctrl-secret DHHC-1:01:ctrlsystemkey=="
	got := InText(text)

	for _, secret := range []string{"hostkey", "ctrlsystemkey"} {
		if strings.Contains(got, secret) {
			t.Errorf("InText() left %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, dhchapSecretArg) || !strings.Contains(got, dhchapCtrlSecretArg) {
		t.Errorf("InText() dropped the flag names from %q", got)
	}
}

func TestInArgsStripsDHCHAPKeys(t *testing.T) {
	t.Parallel()

	args := []string{
		"connect", "-t", "tcp", "-n", "nqn.2016-08.io.ceph:subsystem",
		dhchapSecretArg, "DHHC-1:00:hostkey==",
		dhchapCtrlSecretArg, "DHHC-1:01:ctrlsystemkey==",
	}
	got := InArgs(args)

	for _, secret := range []string{"hostkey", "ctrlsystemkey"} {
		for _, arg := range got {
			if strings.Contains(arg, secret) {
				t.Errorf("InArgs() left %q in %q", secret, arg)
			}
		}
	}
	if got[6] != strippedValue || got[8] != strippedValue {
		t.Errorf("InArgs() = %q, want both values replaced", got)
	}
	if got[5] != dhchapSecretArg || got[7] != dhchapCtrlSecretArg {
		t.Errorf("InArgs() = %q, want the flag names kept", got)
	}
}

func TestInTextStripsDHCHAPKeysSeparatedByAnyWhitespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "one space, the ordinary case",
			text: "--dhchap-secret DHHC-1:00:hostkey==",
			want: "--dhchap-secret ***stripped***",
		},
		{
			name: "several spaces",
			text: "--dhchap-secret  DHHC-1:00:hostkey==",
			want: "--dhchap-secret ***stripped***",
		},
		{
			name: "a tab",
			text: "--dhchap-secret\tDHHC-1:00:hostkey==",
			want: "--dhchap-secret ***stripped***",
		},
		{
			name: "spaces and a tab before the control secret",
			text: "nvme connect --dhchap-ctrl-secret \t DHHC-1:01:ctrlsystemkey== --transport tcp",
			want: "nvme connect --dhchap-ctrl-secret ***stripped*** --transport tcp",
		},
		{
			name: "both flags in one line",
			text: "nvme connect --dhchap-secret   DHHC-1:00:hostkey== --dhchap-ctrl-secret  DHHC-1:01:ctrlsystemkey==",
			want: "nvme connect --dhchap-secret ***stripped*** --dhchap-ctrl-secret ***stripped***",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := InText(tt.text)
			if got != tt.want {
				t.Errorf("InText()\n got: %q\nwant: %q", got, tt.want)
			}
			for _, secret := range []string{"hostkey", "ctrlsystemkey"} {
				if strings.Contains(got, secret) {
					t.Errorf("InText() left %q in %q", secret, got)
				}
			}
		})
	}
}
