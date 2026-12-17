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
	"context"
	"strings"
	"testing"
	"time"
)

const echoedSecret = "AQBsecretkey"

// echoSecretOnFailure repeats the secret carrying argument on stderr and then
// fails, the way the ceph tools do. The secret is passed as its own argument so
// that it is the same shape the helpers already strip from the arguments.
var echoSecretOnFailure = []string{
	"-c", `echo "rbd: error: $1 is not valid" >&2; exit 1`, "sh", "--key=" + echoedSecret,
}

func TestExecCommandSanitizesStderr(t *testing.T) {
	t.Parallel()

	_, stderr, err := ExecCommand(context.TODO(), "sh", echoSecretOnFailure...)
	if err == nil {
		t.Fatal("ExecCommand() returned no error for a failing command")
	}
	if strings.Contains(stderr, echoedSecret) {
		t.Errorf("stderr carries the secret: %q", stderr)
	}
}

func TestExecCommandWithTimeoutSanitizesStderr(t *testing.T) {
	t.Parallel()

	_, stderr, err := ExecCommandWithTimeout(context.TODO(), 10*time.Second, "sh", echoSecretOnFailure...)
	if err == nil {
		t.Fatal("ExecCommandWithTimeout() returned no error for a failing command")
	}
	if strings.Contains(stderr, echoedSecret) {
		t.Errorf("stderr carries the secret: %q", stderr)
	}
	if strings.Contains(err.Error(), echoedSecret) {
		t.Errorf("error carries the secret: %q", err.Error())
	}
}
