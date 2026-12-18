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

package rbd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// mkfsError includes the formatter's diagnostics in the error returned to kubelet.
func mkfsError(mkfs string, cmdOut []byte, err error) error {
	output := strings.TrimSpace(string(cmdOut))
	if output == "" {
		return fmt.Errorf("failed to run %s: %w", mkfs, err)
	}

	return fmt.Errorf("failed to run %s: %w, output: %s", mkfs, err, output)
}

type ext4Features struct {
	casefold bool
	encrypt  bool
}

// mke2fs applies -O lists in order. Names and numeric aliases refer to the
// same incompatibility bits, including when a later option clears a bit.
func (features *ext4Features) apply(list string) {
	for name := range strings.SplitSeq(strings.ToLower(list), ",") {
		if name == "none" || name == "clear" {
			*features = ext4Features{}

			continue
		}
		enabled := !strings.HasPrefix(name, "^") && !strings.HasPrefix(name, "-")
		if !enabled || strings.HasPrefix(name, "+") {
			name = name[1:]
		}
		if number, ok := strings.CutPrefix(name, "feature_i"); ok {
			// Numeric feature names allow a leading plus sign and zeros.
			number = strings.TrimPrefix(number, "+")
			name = "feature_i" + strings.TrimLeft(number, "0")
		}
		switch name {
		case "casefold", "fname_encoding", "feature_i17":
			features.casefold = enabled
		case "encrypt", "feature_i16":
			features.encrypt = enabled
		}
	}
}

// ext4CasefoldFeature returns the kernel feature required by the final mkfs.ext4
// arguments. An empty result means that casefold was not requested.
func ext4CasefoldFeature(args []string) string {
	var features ext4Features
	var hasEncoding bool
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		arg, ok := strings.CutPrefix(args[i], "-")
		if !ok {
			continue
		}
		// Skip mkfs.ext4 flags that take no value, including in groups like -qOcasefold.
		arg = strings.TrimLeft(arg, "cjnqvDFKSV")
		if arg == "" {
			continue
		}
		option, value := arg[0], arg[1:]
		if value == "" && i+1 < len(args) {
			i++
			value = args[i]
		}

		switch option {
		case 'O':
			features.apply(value)
		case 'E', 'R':
			// An explicit encoding enables casefold independently of -O.
			hasEncoding = hasEncoding || strings.Contains(","+value, ",encoding=")
		}
	}

	if !features.casefold && !hasEncoding {
		return ""
	}
	if features.encrypt {
		return "encrypted_casefold"
	}

	return "casefold"
}

// checkExt4Casefold checks the requested ext4 feature in sysfs before formatting.
func checkExt4Casefold(
	ctx context.Context,
	args []string,
	sysfs fs.FS,
	modprobe func(context.Context, string) error,
) error {
	feature := ext4CasefoldFeature(args)
	if feature == "" {
		return nil
	}

	if _, err := fs.Stat(sysfs, "ext4"); errors.Is(err, fs.ErrNotExist) {
		// Load ext4 so sysfs can report casefold support before the first ext4 mount.
		if err = modprobe(ctx, "ext4"); err != nil {
			return fmt.Errorf("failed to load ext4 to check casefold support: %w", err)
		}
	}
	data, err := fs.ReadFile(sysfs, "ext4/features/"+feature)
	if err != nil {
		return fmt.Errorf("cannot verify ext4 %s support on this node: %w", feature, err)
	}
	if strings.TrimSpace(string(data)) != "supported" {
		return fmt.Errorf("ext4 %s is not supported on this node", feature)
	}

	return nil
}
