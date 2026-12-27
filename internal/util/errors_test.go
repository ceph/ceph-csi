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

package util

import (
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/ceph/go-ceph/rados"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeCephError int

func (e fakeCephError) Error() string  { return "fake ceph error" }
func (e fakeCephError) ErrorCode() int { return int(e) }

func TestStatusFromCephError(t *testing.T) {
	t.Parallel()
	eacces := fakeCephError(-int(syscall.EACCES))
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"key not accepted", fmt.Errorf("connecting failed: %w: %w", ErrAuthenticationFailed, eacces), codes.Unauthenticated},
		{"EACCES on a later request is missing caps", fmt.Errorf("x: %w", eacces), codes.PermissionDenied},
		{"EPERM is missing caps", fmt.Errorf("x: %w", rados.ErrPermissionDenied), codes.PermissionDenied},
		{"marker alone is enough", fmt.Errorf("x: %w", ErrAuthenticationFailed), codes.Unauthenticated},
		{"other errno keeps the default", fakeCephError(-int(syscall.ENOENT)), codes.Internal},
		{"plain error keeps the default", errors.New("boom"), codes.Internal},
		{"cluster ID not in the config", fmt.Errorf("x: %w", ErrConfigNotFound), codes.FailedPrecondition},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := status.Code(StatusFromCephError(tt.err, codes.Internal)); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMarkAuthFailure(t *testing.T) {
	t.Parallel()
	eacces := fakeCephError(-int(syscall.EACCES))
	if err := markAuthFailure(eacces); !errors.Is(err, ErrAuthenticationFailed) || !errors.Is(err, eacces) {
		t.Errorf("EACCES must be marked and stay inspectable, got %v", err)
	}
	others := []error{
		fakeCephError(-int(syscall.EPERM)),
		fakeCephError(-int(syscall.ETIMEDOUT)),
		errors.New("boom"),
	}
	for _, err := range others {
		if got := markAuthFailure(err); errors.Is(got, ErrAuthenticationFailed) {
			t.Errorf("%v must not be marked", err)
		}
	}
}

// The call sites pass Internal, InvalidArgument or NotFound as the default.
func TestStatusFromCephErrorDefaultAndMessage(t *testing.T) {
	t.Parallel()
	eacces := fakeCephError(-int(syscall.EACCES))

	if got := status.Code(StatusFromCephError(errors.New("x"), codes.InvalidArgument)); got != codes.InvalidArgument {
		t.Errorf("default must be kept for other errors, got %v", got)
	}
	if got := status.Code(StatusFromCephError(eacces, codes.InvalidArgument)); got != codes.PermissionDenied {
		t.Errorf("EACCES must override an InvalidArgument default, got %v", got)
	}
	if got := status.Code(StatusFromCephError(ErrConfigNotFound, codes.InvalidArgument)); got != codes.FailedPrecondition {
		t.Errorf("a missing cluster ID must override an InvalidArgument default, got %v", got)
	}
	aborted := status.Error(codes.Aborted, "busy")
	if got := StatusFromCephError(aborted, codes.Internal); !errors.Is(got, aborted) {
		t.Errorf("an existing status must be kept, got %v", got)
	}
	wrapped := fmt.Errorf("x: %w", aborted)
	if got := StatusFromCephError(wrapped, codes.Internal); status.Code(got) != codes.Aborted {
		t.Errorf("a wrapped status must be kept, got %v", got)
	}
	if StatusFromCephError(nil, codes.Internal) != nil {
		t.Error("nil must stay nil")
	}
	err := StatusFromCephError(fmt.Errorf("failed to connect: %w", eacces), codes.InvalidArgument)
	if got := status.Convert(err).Message(); got != "failed to connect: fake ceph error" {
		t.Errorf("message must stay the error text, got %q", got)
	}
}
