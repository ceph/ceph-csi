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

// Package filesystems provides helpers for formatting block devices.
package filesystems

import (
	"fmt"
	"strings"
)

// MkfsError wraps a formatting failure with the command's diagnostic output.
func MkfsError(mkfs string, cmdOut []byte, err error) error {
	output := strings.TrimSpace(string(cmdOut))
	if output == "" {
		return fmt.Errorf("failed to run %s: %w", mkfs, err)
	}

	return fmt.Errorf("failed to run %s: %w, output: %s", mkfs, err, output)
}
