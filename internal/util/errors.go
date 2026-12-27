/*
Copyright 2019 The Ceph-CSI Authors.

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

package util

import (
	"errors"
	"fmt"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// cephErrno returns the (positive) errno of a go-ceph error, or 0.
func cephErrno(err error) int {
	var ce interface{ ErrorCode() int } // go-ceph errors carry a negative errno
	if errors.As(err, &ce) {
		return -ce.ErrorCode()
	}

	return 0
}

// markAuthFailure wraps err with ErrAuthenticationFailed when the cluster
// refused the connection with EACCES, which is how it answers an unknown user
// or a key that does not match. A valid user without mon caps may be refused the
// same way and reported as Unauthenticated too; sidecars treat both codes alike.
func markAuthFailure(err error) error {
	if cephErrno(err) == int(syscall.EACCES) {
		return fmt.Errorf("%w: %w", ErrAuthenticationFailed, err)
	}

	return err
}

// StatusFromCephError returns a gRPC status error for err. When the Ceph
// cluster refused the credentials, the CSI spec codes are used so that sidecars
// can tell a bad Secret from other failures: Unauthenticated when the key was
// not accepted (ErrAuthenticationFailed), PermissionDenied when the user is
// known but lacks the caps (EACCES or EPERM on a later request). A cluster ID
// that the config doesn't have (ErrConfigNotFound) is FailedPrecondition, as
// the config is often updated after the StorageClass is created, and the
// external-provisioner retries InvalidArgument only after --retry-interval-max.
// Any other error gets the code def. An error that already has a gRPC status
// keeps it.
//
// EPERM is also returned by Ceph for a few reasons that are not about
// credentials. They are reported as PermissionDenied too, which at worst makes
// a sidecar re-read a Secret that was fine.
func StatusFromCephError(err error, def codes.Code) error {
	if _, ok := status.FromError(err); ok {
		return err
	}

	switch errno := cephErrno(err); {
	case errors.Is(err, ErrAuthenticationFailed):
		def = codes.Unauthenticated
	case errno == int(syscall.EACCES), errno == int(syscall.EPERM):
		def = codes.PermissionDenied
	case errors.Is(err, ErrConfigNotFound):
		def = codes.FailedPrecondition
	}

	return status.Error(def, err.Error())
}

var (
	// ErrKeyNotFound is returned when requested key in omap is not found.
	ErrKeyNotFound = errors.New("key not found")
	// ErrObjectExists is returned when named omap is already present in rados.
	ErrObjectExists = errors.New("object exists")
	// ErrObjectNotFound is returned when named omap is not found in rados.
	ErrObjectNotFound = errors.New("object not found")
	// ErrSnapNameConflict is generated when a requested CSI snap name already exists on RBD but with
	// different properties, and hence is in conflict with the passed in CSI volume name.
	ErrSnapNameConflict = errors.New("snapshot name conflict")
	// ErrPoolNotFound is returned when pool is not found.
	ErrPoolNotFound = errors.New("pool not found")
	// ErrClusterIDNotSet is returned when cluster id is not set.
	ErrClusterIDNotSet = errors.New("clusterID must be set")
	// ErrMissingConfigForMonitor is returned when clusterID is not found for the mon.
	ErrMissingConfigForMonitor = errors.New("missing configuration of cluster ID for monitor")
	// ErrConfigNotFound is returned when no configuration is found for a cluster ID.
	ErrConfigNotFound = errors.New("missing configuration for cluster ID")
	// ErrInvalidVolID is returned when the volume ID cannot be decomposed into a CSI identifier.
	ErrInvalidVolID = errors.New("invalid volume ID")
	// ErrAuthenticationFailed is wrapped around the error of a connection that the
	// Ceph cluster refused because the user or its key was not accepted.
	ErrAuthenticationFailed = errors.New("authentication failed")
)
