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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	vaultLegacyCAKey     = "vault-legacy-ca"
	vaultServerName      = "vault"
	vaultPodSelector     = "app=" + vaultServerName
	vaultCertPEMType     = "CERTIFICATE"
	vaultCertField       = "cert"
	vaultEncryptedOption = "encrypted"
	vaultKMSIDOption     = "encryptionKMSID"
)

var vaultTLSSecretNames = []string{
	"vault-ca-secret", "vault-server-tls", "vault-client-tls-secret",
	"vault-client-cert-secret", "vault-client-key-secret",
}

func generateVaultTLSSecrets(ns string) ([]v1.Secret, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate Vault CA key: %w", err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "vault-e2e-ca"},
		NotBefore:    time.Now().Add(-time.Minute), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("failed to create Vault CA certificate: %w", err)
	}
	ca, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Vault CA certificate: %w", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: vaultCertPEMType, Bytes: der})
	server := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: vaultServerName},
		DNSNames:    []string{"localhost", vaultServerName, fmt.Sprintf("vault.%s.svc.cluster.local", ns)},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverPEM, serverKey, err := signVaultTLSCertificate(server, ca, key)
	if err != nil {
		return nil, err
	}
	client := &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "ceph-csi-e2e"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientPEM, clientKey, err := signVaultTLSCertificate(client, ca, key)
	if err != nil {
		return nil, err
	}
	data := []map[string][]byte{
		{vaultCertField: caPEM},
		{"tls.crt": serverPEM, "tls.key": serverKey, "ca.crt": caPEM},
		{vaultCertField: clientPEM, "key": clientKey},
		{vaultCertField: clientPEM},
		{"key": clientKey},
	}
	secrets := make([]v1.Secret, len(data))
	for i := range data {
		secrets[i] = v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: vaultTLSSecretNames[i], Namespace: ns},
			Data:       data[i], Type: v1.SecretTypeOpaque,
		}
	}

	return secrets, nil
}

func signVaultTLSCertificate(template, ca *x509.Certificate, caKey *ecdsa.PrivateKey) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate Vault TLS key: %w", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Vault TLS certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encode Vault TLS key: %w", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: vaultCertPEMType, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

func createVaultTLSSecrets(c kubernetes.Interface) error {
	secrets, err := generateVaultTLSSecrets(cephCSINamespace)
	if err != nil {
		return err
	}
	for i := range secrets {
		secret := &secrets[i]
		_, err = c.CoreV1().Secrets(cephCSINamespace).Create(context.TODO(), secret, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create Vault TLS Secret %s: %w", secret.Name, err)
		}
	}

	return nil
}

func registerVaultTLSTests(f *framework.Framework) {
	for _, tc := range []struct {
		name, kmsID    string
		legacyCA, mtls bool
	}{
		{"TLS with a legacy request CA", "vault-tls-legacy-test", true, false},
		{"TLS with a CA Secret", "vault-tls-test", false, false},
		{"mTLS with a combined client Secret", "vault-mtls-test", false, true},
		{"mTLS with separate client Secrets", "vault-mtls-separate-test", false, true},
	} {
		It("validate encrypted RBD volume with Vault "+tc.name, Label("acceptance"), func() {
			if skipVault {
				Skip("Vault deployment is disabled")
			}
			if tc.legacyCA {
				addVaultLegacyCA(f)
			}
			if tc.mtls {
				// Prove that the listener requires a client certificate, rather
				// than accepting the volume test over server-authenticated TLS.
				opt := &metav1.ListOptions{LabelSelector: vaultPodSelector}
				_, stdErr := execCommandInPodAndAllowFail(f,
					"vault status -address=https://localhost:8444 -ca-cert=/vault/tls/ca.crt", cephCSINamespace, opt)
				Expect(stdErr).To(ContainSubstring("Error checking seal status"))
			}
			err := deleteResource(rbdExamplePath + "storageclass.yaml")
			Expect(err).NotTo(HaveOccurred())
			// Restore before suite teardown, which deletes the default StorageClass.
			defer func() {
				err := deleteResource(rbdExamplePath + "storageclass.yaml")
				Expect(err).NotTo(HaveOccurred())
				err = createRBDStorageClass(f.ClientSet, f, defaultSCName, nil, nil, deletePolicy)
				Expect(err).NotTo(HaveOccurred())
			}()
			err = createRBDStorageClass(f.ClientSet, f, defaultSCName, nil,
				map[string]string{vaultEncryptedOption: strconv.FormatBool(true), vaultKMSIDOption: tc.kmsID}, deletePolicy)
			Expect(err).NotTo(HaveOccurred())
			err = validateEncryptedPVCAndAppBinding(pvcPath, appPath, vaultKMS, f)
			Expect(err).NotTo(HaveOccurred())
			validateRBDImageCount(f, 0, defaultRBDPool)
			validateOmapCount(f, 0, rbdType, defaultRBDPool, volumesType)
		})
	}
}

func addVaultLegacyCA(f *framework.Framework) {
	ca, err := f.ClientSet.CoreV1().Secrets(cephCSINamespace).Get(context.TODO(), "vault-ca-secret", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	for _, name := range []string{rbdProvisionerSecretName, rbdNodePluginSecretName} {
		secret, err := f.ClientSet.CoreV1().Secrets(cephCSINamespace).Get(context.TODO(), name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		secret.Data[vaultLegacyCAKey] = ca.Data[vaultCertField]
		_, err = f.ClientSet.CoreV1().Secrets(cephCSINamespace).Update(context.TODO(), secret, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() error {
			return removeVaultLegacyCA(f.ClientSet, cephCSINamespace, name)
		})
	}
}

func removeVaultLegacyCA(c kubernetes.Interface, ns, name string) error {
	// Suite teardown may already have deleted the credential Secret.
	secret, err := c.CoreV1().Secrets(ns).Get(context.TODO(), name, metav1.GetOptions{})
	if apierrs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	delete(secret.Data, vaultLegacyCAKey)
	_, err = c.CoreV1().Secrets(ns).Update(context.TODO(), secret, metav1.UpdateOptions{})
	if apierrs.IsNotFound(err) {
		return nil
	}

	return err
}
