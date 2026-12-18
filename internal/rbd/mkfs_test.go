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
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestMkfsError(t *testing.T) {
	t.Parallel()

	cause := errors.New("exit status 1")
	err := mkfsError("mkfs.xfs", []byte("mkfs.xfs: invalid option -- 'O'\nUsage: mkfs.xfs ...\n"), cause)
	require.ErrorIs(t, err, cause)
	require.EqualError(t, err, "failed to run mkfs.xfs: exit status 1, output: mkfs.xfs: invalid option -- 'O'\n"+
		"Usage: mkfs.xfs ...")

	err = mkfsError("mkfs.ext4", []byte(" \n"), cause)
	require.EqualError(t, err, "failed to run mkfs.ext4: exit status 1")
	require.ErrorIs(t, err, cause)

	err = mkfsError("mkfs", nil, fs.ErrNotExist)
	require.EqualError(t, err, "failed to run mkfs: "+fs.ErrNotExist.Error())
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestExt4CasefoldFeature(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		options string
		want    string
	}{
		{"", ""},
		{"casefold", ""},
		{"-m0 -Enodiscard,assume_storage_prezeroed=1", ""},
		{"-O casefold", "casefold"},
		{"-Ocasefold", "casefold"},
		{"-q -Ocasefold", "casefold"},
		{"-m0 -O  project,casefold,extent -N1024", "casefold"},
		{"-qO+CASEFOLD", "casefold"},
		{"-O ^casefold", ""},
		{"-Ocasefold -O ^casefold", ""},
		{"-Ocasefold,-casefold", ""},
		{"-O^casefold -Ocasefold", "casefold"},
		{"-Ocasefold -O none", ""},
		{"-Oencrypt,casefold -O clear,casefold", "casefold"},
		{"-Oencrypt", ""},
		{"-O casefold -Oencrypt", "encrypted_casefold"},
		{"-Oencrypt,casefold", "encrypted_casefold"},
		{"-Oencrypt,casefold,^encrypt", "casefold"},
		{"-O fname_encoding", "casefold"},
		{"-Ocasefold,^fname_encoding", ""},
		{"-O FNAME_ENCODING -O-casefold", ""},
		{"-O^casefold,+fname_encoding,encrypt", "encrypted_casefold"},
		{"-O FEATURE_I17", "casefold"},
		{"-O+FNAME_ENCODING -OFEATURE_I16", "encrypted_casefold"},
		{"-OFEATURE_I017,encrypt,-feature_i16", "casefold"},
		{"-OFEATURE_I+16,casefold", "encrypted_casefold"},
		{"-Ocasefold,^FEATURE_I17", ""},
		{"-OFEATURE_C17,FEATURE_I17x", ""},
		{"-E nodiscard,encoding=utf8", "casefold"},
		{"-Eencoding=utf8 -O^casefold", "casefold"},
		{"-Eencoding=utf8 -Oencrypt", "encrypted_casefold"},
		{"-Eencoding=utf8 -Enodiscard", "casefold"},
		{"-Eencoding_flags=strict", ""},
		{"-L casefold -O project", ""},
		{"-L -Ocasefold", ""},
		{"-O nocasefold,casefold_extra", ""},
		{"-- -Ocasefold", ""},
		{"-O", ""},
	} {
		t.Run(tc.options, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ext4CasefoldFeature(strings.Fields(tc.options)))
		})
	}
}

func TestCheckExt4Casefold(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	noLoad := func(_ context.Context, name string) error {
		t.Fatalf("unexpected attempt to load %s", name)

		return nil
	}

	// No sysfs access is needed for ordinary volumes or a disabled feature.
	require.NoError(t, checkExt4Casefold(ctx, []string{"-Oencrypt"}, nil, noLoad))
	require.NoError(t, checkExt4Casefold(ctx, []string{"-O", "^casefold"}, nil, noLoad))

	// Use the mkfsOptions from the example RBD StorageClass.
	args := strings.Fields("-m0 -Enodiscard,lazy_itable_init=1,lazy_journal_init=1 -O casefold")
	supported := &fstest.MapFile{Data: []byte("supported\n")}
	sysfs := fstest.MapFS{"ext4/features/casefold": supported}
	require.NoError(t, checkExt4Casefold(ctx, args, sysfs, noLoad))

	// An existing ext4 directory means ext4 is loaded, even if casefold is missing.
	sysfs = fstest.MapFS{"ext4/features/encryption": supported}
	err := checkExt4Casefold(ctx, args, sysfs, noLoad)
	require.ErrorContains(t, err, "casefold")
	require.ErrorIs(t, err, fs.ErrNotExist)
	sysfs["ext4/features/casefold"] = &fstest.MapFile{Data: []byte("unsupported\n")}
	require.ErrorContains(t, checkExt4Casefold(ctx, args, sysfs, noLoad), "not supported")

	sysfs = fstest.MapFS{}
	err = checkExt4Casefold(ctx, args, sysfs, func(context.Context, string) error { return fs.ErrPermission })
	require.ErrorIs(t, err, fs.ErrPermission)
	err = checkExt4Casefold(ctx, args, sysfs, func(_ context.Context, name string) error {
		require.Equal(t, "ext4", name)
		sysfs["ext4/features/casefold"] = supported

		return nil
	})
	require.NoError(t, err)

	// The node plugin appends -Oencrypt for volumes using fscrypt.
	args = append(args, "-Oencrypt")
	err = checkExt4Casefold(ctx, args, sysfs, noLoad)
	require.ErrorContains(t, err, "encrypted_casefold")
	sysfs["ext4/features/encrypted_casefold"] = supported
	require.NoError(t, checkExt4Casefold(ctx, args, sysfs, noLoad))
}
