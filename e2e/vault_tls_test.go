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
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"
)

func TestVaultTLSCertificates(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	secrets, err := generateVaultTLSSecrets("csi-test")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secrets).To(HaveLen(len(vaultTLSSecretNames)))
	roots := x509.NewCertPool()
	g.Expect(roots.AppendCertsFromPEM(secrets[0].Data["cert"])).To(BeTrue())
	serverCert, err := tls.X509KeyPair(secrets[1].Data["tls.crt"], secrets[1].Data["tls.key"])
	g.Expect(err).NotTo(HaveOccurred())
	leaf, err := x509.ParseCertificate(serverCert.Certificate[0])
	g.Expect(err).NotTo(HaveOccurred())
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "vault.csi-test.svc.cluster.local"})
	g.Expect(err).NotTo(HaveOccurred())
	clientCert, err := tls.X509KeyPair(secrets[2].Data["cert"], secrets[2].Data["key"])
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secrets[3].Data["cert"]).To(Equal(secrets[2].Data["cert"]))
	g.Expect(secrets[4].Data["key"]).To(Equal(secrets[2].Data["key"]))

	for _, tc := range []struct {
		name string
		auth tls.ClientAuthType
	}{
		{"TLS", tls.NoClientCert},
		{"mTLS", tls.RequireAndVerifyClientCert},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			server.TLS = &tls.Config{
				MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCert},
				ClientAuth: tc.auth, ClientCAs: roots,
			}
			server.StartTLS()
			t.Cleanup(server.Close)
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12, RootCAs: roots,
			}}}
			resp, err := client.Get(server.URL)
			if tc.auth == tls.RequireAndVerifyClientCert {
				g.Expect(err).To(HaveOccurred(), "mTLS must reject a client without a certificate")
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
				g.Expect(resp.Body.Close()).To(Succeed())
			}
			client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{clientCert},
			}}}
			resp, err = client.Get(server.URL)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
			g.Expect(resp.Body.Close()).To(Succeed())
		})
	}
}
