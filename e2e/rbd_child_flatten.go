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
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/kubernetes/test/e2e/framework"
)

// Small limits trigger flattening with three snapshots instead of hundreds.
const (
	childFlattenSoftLimit = 2
	childFlattenHardLimit = 3
	minSnapshotsFlag      = "minsnapshotsonimage"
	maxSnapshotsFlag      = "maxsnapshotsonimage"
)

// validateChildFlattenLocations reuses one source PVC for all four locations.
func validateChildFlattenLocations(f *framework.Framework) {
	Expect(createRBDSnapshotClass(f)).To(Succeed())
	defer func() { Expect(deleteRBDSnapshotClass()).To(Succeed()) }()
	pvc, err := loadPVC(pvcPath)
	Expect(err).NotTo(HaveOccurred())
	pvc.Namespace = f.UniqueName
	Expect(createPVCAndvalidatePV(f.ClientSet, pvc, deployTimeout)).To(Succeed())
	defer func() { Expect(deletePVCAndValidatePV(f.ClientSet, pvc, deployTimeout)).To(Succeed()) }()
	info, err := getImageInfoFromPVC(pvc.Namespace, pvc.Name, f)
	Expect(err).NotTo(HaveOccurred())

	for _, location := range []struct {
		name               string
		differentPool      bool
		differentNamespace bool
	}{
		{name: "same pool and namespace"},
		{name: "different pool", differentPool: true},
		{name: "different namespace", differentNamespace: true},
		{name: "different pool and namespace", differentPool: true, differentNamespace: true},
	} {
		By("flattening a child in " + location.name)
		validateChildFlattenLocation(f, pvc, info.imageName, location.differentPool, location.differentNamespace)
		// Snapshot deletion may finish asynchronously in Ceph. Start the next
		// scenario only after this source has no remaining snapshot dependencies.
		err = wait.PollUntilContextTimeout(context.TODO(), poll, time.Duration(deployTimeout)*time.Minute,
			true, func(_ context.Context) (bool, error) {
				command := "rbd snap ls --all --format=json " + imageSpec(defaultRBDPool, info.imageName)
				stdout, stderr, err := execCommandInToolBoxPod(f, command, rookNamespace)
				if err != nil {
					return false, fmt.Errorf("failed to list source snapshots: %w: %s", err, stderr)
				}
				var snaps []json.RawMessage
				if err = json.Unmarshal([]byte(stdout), &snaps); err != nil {
					return false, err
				}

				return len(snaps) == 0, nil
			})
		Expect(err).NotTo(HaveOccurred(), "source snapshots must be removed before reusing the PVC")
	}
}

// validateChildFlattenLocation constructs a child directly in Ceph to isolate
// flattening from cross-StorageClass provisioning. Creating a CSI snapshot of
// the source must flatten that child using its own pool and namespace.
func validateChildFlattenLocation(
	f *framework.Framework, pvc *v1.PersistentVolumeClaim, imageName string,
	differentPool, differentNamespace bool,
) {
	run := func(command string) string {
		stdout, stderr, err := execCommandInToolBoxPod(f, command, rookNamespace)
		Expect(err).NotTo(HaveOccurred(), "command: %s, stderr: %s", command, stderr)

		return stdout
	}
	pool := defaultRBDPool
	if differentPool {
		pool = f.UniqueName + "-flatten"
		Expect(createPool(f, pool)).To(Succeed())
		defer func() { Expect(deletePool(pool, false, f)).To(Succeed()) }()
	}
	namespace := radosNamespace
	if differentNamespace {
		namespace = f.UniqueName + "-flatten"
	}
	if namespace != "" && (differentPool || differentNamespace) {
		options := fmt.Sprintf("--pool %s --namespace %s", pool, namespace)
		run("rbd namespace create " + options)
		defer func() { run("rbd namespace remove " + options) }()
	}

	source := imageSpec(defaultRBDPool, imageName)

	// Only one real clone is needed. Empty snapshots bring the source just
	// above the soft limit without creating hundreds of PVCs.
	defer func() {
		run(fmt.Sprintf(
			"for i in $(seq 0 %d); do rbd snap rm %s@flatten-$i || exit 1; done", childFlattenSoftLimit, source))
	}()
	run(fmt.Sprintf(
		"for i in $(seq 0 %d); do rbd snap create %s@flatten-$i || exit 1; done", childFlattenSoftLimit, source))
	child := fmt.Sprintf("%s/%s-temp", pool, imageName)
	if namespace != "" {
		child = fmt.Sprintf("%s/%s/%s-temp", pool, namespace, imageName)
	}
	run(fmt.Sprintf("rbd clone --rbd-default-clone-format=2 %s@flatten-0 %s", source, child))
	defer func() { run("rbd rm " + child) }()

	hasParent := func() (bool, error) {
		stdout, stderr, err := execCommandInToolBoxPod(f, "rbd info --format=json "+child, rookNamespace)
		if err != nil {
			return false, fmt.Errorf("failed to inspect %s: %w: %s", child, err, stderr)
		}
		var image struct {
			Parent *json.RawMessage `json:"parent"`
		}
		if err = json.Unmarshal([]byte(stdout), &image); err != nil {
			return false, err
		}

		return image.Parent != nil, nil
	}
	parent, err := hasParent()
	Expect(err).NotTo(HaveOccurred())
	Expect(parent).To(BeTrue(), "child must have a parent before the CSI request")

	snap := getSnapshot(snapshotPath)
	snap.Namespace = f.UniqueName
	snap.Spec.Source.PersistentVolumeClaimName = &pvc.Name
	defer func() { Expect(deleteSnapshot(&snap, deployTimeout)).To(Succeed()) }()
	Expect(createSnapshot(&snap, deployTimeout)).To(Succeed())

	err = wait.PollUntilContextTimeout(context.TODO(), poll, time.Duration(deployTimeout)*time.Minute,
		true, func(_ context.Context) (bool, error) {
			parent, err := hasParent()

			return !parent, err
		})
	Expect(err).NotTo(HaveOccurred(), "child %s must lose its parent after flattening", child)
}

func rbdControllerContainer(containers []v1.Container) *v1.Container {
	for i := range containers {
		if containers[i].Name == rbdContainerName {
			return &containers[i]
		}
	}

	return nil
}

// withRBDChildFlattenLimits changes limits only for this spec and restores the
// original configuration even if setup or a scenario fails.
func withRBDChildFlattenLimits(f *framework.Framework, test func()) {
	ctx := context.TODO()
	deployments := f.ClientSet.AppsV1().Deployments(cephCSINamespace)
	name := rbdDeployment.getDeploymentName()
	deployment, err := deployments.Get(ctx, name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	original := rbdControllerContainer(deployment.Spec.Template.Spec.Containers)
	Expect(original).NotTo(BeNil(), "RBD container missing from deployment %s", name)

	var restore, configure func() error
	if operatorDeployment {
		// Update the Driver CR, not the Deployment reconciled by the operator.
		const specKey = "spec"
		soft, hard, err := snapshotLimits(append(append([]string{}, original.Command...), original.Args...))
		Expect(err).NotTo(HaveOccurred())
		client, err := dynamic.NewForConfig(f.ClientConfig())
		Expect(err).NotTo(HaveOccurred())
		drivers := client.Resource(schema.GroupVersionResource{
			Group: "csi.ceph.io", Version: "v1", Resource: "drivers",
		}).Namespace(cephCSINamespace)
		driverName := strings.TrimSuffix(name, "-ctrlplugin")
		driver, err := drivers.Get(ctx, driverName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		args, _, err := unstructured.NestedStringSlice(driver.Object,
			specKey, "controllerPlugin", "containerExtraArgs", rbdContainerName)
		Expect(err).NotTo(HaveOccurred())
		patchArgs := func(args []string, wantSoft, wantHard int) error {
			patch, err := json.Marshal(map[string]any{specKey: map[string]any{
				"controllerPlugin": map[string]any{
					"containerExtraArgs": map[string]any{rbdContainerName: args},
				},
			}})
			if err != nil {
				return err
			}
			_, err = drivers.Patch(ctx, driverName, types.MergePatchType, patch, metav1.PatchOptions{})
			if err != nil {
				return err
			}

			return waitForRBDSnapshotLimits(f, wantSoft, wantHard)
		}
		restore = func() error { return patchArgs(args, soft, hard) }
		configure = func() error {
			return patchArgs(childFlattenArgs(args), childFlattenSoftLimit, childFlattenHardLimit)
		}
	} else {
		// Scale down first so pod anti-affinity cannot block the replacement
		// controller on a single-node cluster.
		updateContainer := func(command, args []string) error {
			return updateDeploymentContainers(f.ClientSet, cephCSINamespace, name,
				func(containers []v1.Container) []v1.Container {
					controller := rbdControllerContainer(containers)
					Expect(controller).NotTo(BeNil(), "RBD container missing from deployment %s", name)
					controller.Command = command
					controller.Args = args

					return containers
				}, deployTimeout)
		}
		restore = func() error { return updateContainer(original.Command, original.Args) }
		configure = func() error {
			return updateContainer(withoutSnapshotLimits(original.Command), childFlattenArgs(original.Args))
		}
	}

	defer func() {
		Expect(restore()).To(Succeed(), "restore original RBD snapshot limits")
		Expect(waitForLeaderLeaseTransfer(f.ClientSet, cephCSINamespace)).To(Succeed())
	}()
	Expect(configure()).To(Succeed())
	Expect(waitForLeaderLeaseTransfer(f.ClientSet, cephCSINamespace)).To(Succeed())
	test()
}

// Wait for the operator to reconcile the arguments before checking the rollout.
func waitForRBDSnapshotLimits(f *framework.Framework, soft, hard int) error {
	name := rbdDeployment.getDeploymentName()
	err := wait.PollUntilContextTimeout(context.TODO(), poll, time.Duration(deployTimeout)*time.Minute,
		true, func(ctx context.Context) (bool, error) {
			d, err := f.ClientSet.AppsV1().Deployments(cephCSINamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				if isRetryableAPIError(err) {
					return false, nil
				}

				return false, err
			}
			container := rbdControllerContainer(d.Spec.Template.Spec.Containers)
			if container == nil {
				return false, fmt.Errorf("container %s missing from deployment %s", rbdContainerName, d.Name)
			}
			args := append(append([]string{}, container.Command...), container.Args...)
			currentSoft, currentHard, err := snapshotLimits(args)

			return currentSoft == soft && currentHard == hard && (d.Spec.Replicas == nil || *d.Spec.Replicas > 0), err
		})
	if err != nil {
		return err
	}

	return waitForDeploymentComplete(f.ClientSet, name, cephCSINamespace, deployTimeout)
}

// snapshotLimits reads either --flag=value or --flag value. Defaults match cmd/cephcsi.go.
func snapshotLimits(args []string) (int, int, error) {
	soft, hard := 250, 450
	for i, arg := range args {
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name != minSnapshotsFlag && name != maxSnapshotsFlag {
			continue
		}
		if !hasValue && i+1 < len(args) {
			value = args[i+1]
		}
		limit, err := strconv.Atoi(value)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid %s: %w", name, err)
		}
		if name == minSnapshotsFlag {
			soft = limit
		} else {
			hard = limit
		}
	}

	return soft, hard, nil
}

func withoutSnapshotLimits(args []string) []string {
	var filtered []string
	for i := 0; i < len(args); i++ {
		name, _, hasValue := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		if name == minSnapshotsFlag || name == maxSnapshotsFlag {
			if !hasValue {
				i++
			}

			continue
		}
		filtered = append(filtered, args[i])
	}

	return filtered
}

func childFlattenArgs(args []string) []string {
	return append(withoutSnapshotLimits(args),
		fmt.Sprintf("--%s=%d", minSnapshotsFlag, childFlattenSoftLimit),
		fmt.Sprintf("--%s=%d", maxSnapshotsFlag, childFlattenHardLimit))
}
