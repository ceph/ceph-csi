/*
Copyright 2021 The Ceph-CSI Authors.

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
	"fmt"
	"strings"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

var (
	vaultExamplePath     = "../examples/kms/vault/"
	vaultServicePath     = "vault.yaml"
	vaultRBACPath        = "csi-vaulttokenreview-rbac.yaml"
	vaultConfigPath      = "kms-config.yaml"
	vaultTenantPath      = "tenant-sa.yaml"
	vaultTenantAdminPath = "tenant-sa-admin.yaml"
	vaultUserSecret      = "user-secret.yaml"
)

func deployVault(c kubernetes.Interface, deployTimeout int) {
	// hack to make operator E2E pass as deploy-ceph-csi-operaotr
	// creates this configmap as part of cephcsi deployment
	err := retryKubectlArgs(
		cephCSINamespace,
		kubectlDelete,
		deployTimeout,
		"cm",
		"ceph-csi-encryption-kms-config",
		"--ignore-not-found=true")
	Expect(err).ShouldNot(HaveOccurred())

	err = createVaultTLSSecrets(c)
	Expect(err).ShouldNot(HaveOccurred())

	createORDeleteVault(kubectlCreate)
	opt := metav1.ListOptions{
		LabelSelector: vaultPodSelector,
	}

	pods, err := c.CoreV1().Pods(cephCSINamespace).List(context.TODO(), opt)
	Expect(err).ShouldNot(HaveOccurred())
	Expect(pods.Items).Should(HaveLen(1))
	name := pods.Items[0].Name
	err = waitForPodInRunningState(name, cephCSINamespace, c, deployTimeout, noError)
	if err != nil {
		logsCSIPods(vaultPodSelector, c)
		logsCSIPods("job-name=vault-init-job", c)
	}
	Expect(err).ShouldNot(HaveOccurred())
	err = waitForJobCompletion(c, cephCSINamespace, "vault-init-job", deployTimeout)
	if err != nil {
		logsCSIPods(vaultPodSelector, c)
		logsCSIPods("job-name=vault-init-job", c)
	}
	Expect(err).ShouldNot(HaveOccurred())
}

func deleteVault() {
	createORDeleteVault(kubectlDelete)
	args := append([]string{"secret"}, vaultTLSSecretNames...)
	args = append(args, "--ignore-not-found=true")
	err := retryKubectlArgs(cephCSINamespace, kubectlDelete, deployTimeout, args...)
	Expect(err).ShouldNot(HaveOccurred())
}

func createORDeleteVault(action kubectlAction) {
	serviceData, err := replaceNamespaceInTemplate(vaultExamplePath + vaultServicePath)
	if err != nil {
		logAndFail("failed to read content from %s %v", vaultExamplePath+vaultServicePath, err)
	}
	serviceData = strings.ReplaceAll(serviceData, "vault.default", "vault."+cephCSINamespace)
	serviceData = strings.ReplaceAll(serviceData, "value: default", "value: "+cephCSINamespace)

	rbacData, err := replaceNamespaceInTemplate(vaultExamplePath + vaultRBACPath)
	if err != nil {
		logAndFail("failed to read content from %s %v", vaultExamplePath+vaultRBACPath, err)
	}

	configData, err := replaceNamespaceInTemplate(vaultExamplePath + vaultConfigPath)
	if err != nil {
		logAndFail("failed to read content from %s %v", vaultExamplePath+vaultConfigPath, err)
	}
	configData = strings.ReplaceAll(configData, "default", cephCSINamespace)

	// On create: RBAC first so the ServiceAccount exists before the
	// vault-init-job tries to use it. On delete: service before RBAC.
	manifests := []struct {
		data string
		desc string
	}{
		{rbacData, "vault rbac"},
		{serviceData, "vault service"},
		{configData, "vault configmap"},
	}
	if action == kubectlDelete {
		manifests[0], manifests[1] = manifests[1], manifests[0]
	}

	for _, m := range manifests {
		err = retryKubectlInput(cephCSINamespace, action, m.data, deployTimeout)
		if err != nil {
			logAndFail("failed to %s %s: %v", action, m.desc, err)
		}
	}
}

// createTenantServiceAccount uses the tenant-sa.yaml example file to create
// the ServiceAccount for the tenant and configured Hashicorp Vault with a
// kv-store that the ServiceAccount has access to.
func createTenantServiceAccount(c kubernetes.Interface, ns string) error {
	err := createORDeleteTenantServiceAccount(kubectlCreate, ns)
	if err != nil {
		return fmt.Errorf("failed to create ServiceAccount: %w", err)
	}

	// wait for the Job to finish
	const jobName = "vault-tenant-sa"
	err = waitForJobCompletion(c, cephCSINamespace, jobName, deployTimeout)
	if err != nil {
		return fmt.Errorf("job %s/%s did not succeed: %w", cephCSINamespace, jobName, err)
	}

	return nil
}

// deleteTenantServiceAccount removed the ServiceAccount and other objects that
// were created with createTenantServiceAccount.
func deleteTenantServiceAccount(ns string) {
	err := createORDeleteTenantServiceAccount(kubectlDelete, ns)
	Expect(err).ShouldNot(HaveOccurred())
}

// createORDeleteTenantServiceAccount is a helper that reads the tenant-sa.yaml
// example file and replaces the default namespaces with the current deployment
// configuration.
func createORDeleteTenantServiceAccount(action kubectlAction, ns string) error {
	err := retryKubectlFile(ns, action, vaultExamplePath+vaultTenantPath, deployTimeout)
	if err != nil {
		return fmt.Errorf("failed to %s tenant ServiceAccount: %w", action, err)
	}

	// the ServiceAccount needs permissions in Vault, the admin job sets that up
	data, err := replaceNamespaceInTemplate(vaultExamplePath + vaultTenantAdminPath)
	if err != nil {
		return fmt.Errorf("failed to read content from %q: %w", vaultExamplePath+vaultTenantAdminPath, err)
	}

	// replace the value for TENANT_NAMESPACE
	data = strings.ReplaceAll(data, "value: tenant", "value: "+ns)

	// replace "default" in the URL to the Vault service
	data = strings.ReplaceAll(data, "vault.default", "vault."+cephCSINamespace)

	err = retryKubectlInput(cephCSINamespace, action, data, deployTimeout)
	if err != nil {
		return fmt.Errorf("failed to %s ServiceAccount: %w", action, err)
	}

	return nil
}
