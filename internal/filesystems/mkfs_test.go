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

package filesystems

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMkfsError(t *testing.T) {
	t.Parallel()

	cause := errors.New("exit status 1")
	err := MkfsError("mkfs.xfs", []byte("mkfs.xfs: invalid option -- 'O'\nUsage: mkfs.xfs ...\n"), cause)
	require.ErrorIs(t, err, cause)
	require.EqualError(t, err, "failed to run mkfs.xfs: exit status 1, output: mkfs.xfs: invalid option -- 'O'\n"+
		"Usage: mkfs.xfs ...")

	err = MkfsError("mkfs.ext4", []byte(" \n"), cause)
	require.EqualError(t, err, "failed to run mkfs.ext4: exit status 1")
	require.ErrorIs(t, err, cause)

	err = MkfsError("mkfs", nil, fs.ErrNotExist)
	require.EqualError(t, err, "failed to run mkfs: "+fs.ErrNotExist.Error())
	require.ErrorIs(t, err, fs.ErrNotExist)
}
