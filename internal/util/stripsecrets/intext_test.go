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

func TestInText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "key in an echoed argument",
			text: "rbd: error: --key=AQBsecretkey is not a valid key\n",
			want: "rbd: error: --key=***stripped*** is not a valid key\n",
		},
		{
			name: "keyfile in an echoed argument",
			text: "error: --keyfile=/tmp/csi/keys/keyfile-abc missing",
			want: "error: --keyfile=***stripped*** missing",
		},
		{
			name: "secret in an option list keeps the options after it",
			text: "mount error: -o name=admin,secret=AQBsecretkey,mds_namespace=abc failed",
			want: "mount error: -o name=admin,secret=***stripped***,mds_namespace=abc failed",
		},
		{
			name: "several occurrences are all stripped",
			text: "--key=AQBone and --key=AQBtwo",
			want: "--key=***stripped*** and --key=***stripped***",
		},
		{
			name: "secret at the end of the text",
			text: "failed with -o secret=AQBsecretkey",
			want: "failed with -o secret=***stripped***",
		},
		{
			name: "already stripped text is left alone",
			text: "command succeeded: rbd --key=***stripped*** info",
			want: "command succeeded: rbd --key=***stripped*** info",
		},
		{
			name: "nothing to strip",
			text: "rbd: error: image does not exist\n",
			want: "rbd: error: image does not exist\n",
		},
		{
			name: "empty text",
			text: "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := InText(tt.text)
			if got != tt.want {
				t.Errorf("InText()\n got: %q\nwant: %q", got, tt.want)
			}
			if strings.Contains(got, "AQB") || strings.Contains(got, "keyfile-abc") {
				t.Errorf("secret material leaked into stripped text: %q", got)
			}
		})
	}
}
