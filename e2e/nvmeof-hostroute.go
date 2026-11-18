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
	"context"
	"os/exec"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

// minikubeNodeName is the name of the (only) node of the minikube cluster.
const minikubeNodeName = "minikube"

// addNVMeoFHostRoute makes the Pod network reachable from the host.
//
// With minikube (podman driver) the Pod network only exists inside the
// minikube container. The first "nvme connect" runs inside that container and
// reaches the gateway Pod. When the connection drops later, the kernel
// reconnects from the network namespace of the host, which has no route to the
// Pod network. Every attempt then fails with -110 (ETIMEDOUT) and the NVMe
// controller stays in "connecting" forever.
//
// The route sends the Pod network to the minikube node. The returned function
// removes the route again. Nothing is done when the cluster is not minikube.
func addNVMeoFHostRoute(c clientset.Interface) func() {
	noop := func() {}

	node, err := c.CoreV1().Nodes().Get(context.TODO(), minikubeNodeName, metav1.GetOptions{})
	if err != nil {
		framework.Logf("not running on minikube (%v), no host route for the Pod network needed", err)

		return noop
	}

	var nodeIP string
	for _, a := range node.Status.Addresses {
		if a.Type == v1.NodeInternalIP {
			nodeIP = a.Address
		}
	}
	cidr := node.Spec.PodCIDR
	if nodeIP == "" || cidr == "" {
		framework.Logf("node %q has no InternalIP or PodCIDR, no host route for the Pod network added", node.Name)

		return noop
	}

	if !hostRoute("replace", cidr, nodeIP) {
		return noop
	}

	return func() { hostRoute("del", cidr, nodeIP) }
}

// hostRoute runs "ip route <action> <cidr> via <via>" on the host and returns
// true on success. A failure is only logged, the other tests keep running.
func hostRoute(action, cidr, via string) bool {
	ctx, cancel := context.WithTimeout(context.TODO(), 20*time.Second)
	defer cancel()

	args := []string{"route", action, cidr, "via", via}
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput() //nolint:gosec // e2e helper
	if err != nil {
		framework.Logf("failed to run \"ip %s\": %v: %s", strings.Join(args, " "), err, out)

		return false
	}
	framework.Logf("ran \"ip %s\"", strings.Join(args, " "))

	return true
}
