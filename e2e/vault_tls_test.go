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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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

func TestRemoveVaultLegacyCA(t *testing.T) {
	t.Parallel()
	const (
		ns      = "csi-test"
		name    = "csi-credentials"
		userID  = "userID"
		userKey = "userKey"
	)
	for _, tc := range []struct {
		name                    string
		getStatus, updateStatus int
		updated, forbidden      bool
	}{
		{"remove CA while preserving credentials", http.StatusOK, http.StatusOK, true, false},
		{"Secret already deleted", http.StatusNotFound, 0, false, false},
		{"GET forbidden", http.StatusForbidden, 0, false, true},
		{"Secret deleted before UPDATE", http.StatusOK, http.StatusNotFound, true, false},
		{"UPDATE forbidden", http.StatusOK, http.StatusForbidden, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			updates := make(chan v1.Secret, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/namespaces/"+ns+"/secrets/"+name {
					t.Errorf("unexpected API path: %s", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)

					return
				}
				secret := v1.Secret{
					TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, ResourceVersion: "1"},
					Data: map[string][]byte{
						userID: []byte("client"), userKey: []byte("credential"), vaultLegacyCAKey: []byte("ca"),
					},
				}
				status := tc.getStatus
				if r.Method == http.MethodPut {
					secret = v1.Secret{}
					if err := json.NewDecoder(r.Body).Decode(&secret); err != nil {
						t.Errorf("failed to decode Secret update: %v", err)
						w.WriteHeader(http.StatusBadRequest)

						return
					}
					updates <- secret
					status = tc.updateStatus
				} else if r.Method != http.MethodGet {
					t.Errorf("unexpected API method: %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)

					return
				}
				w.Header().Set("Content-Type", runtime.ContentTypeJSON)
				w.WriteHeader(status)
				var response any = secret
				if status != http.StatusOK {
					reason := metav1.StatusReasonForbidden
					if status == http.StatusNotFound {
						reason = metav1.StatusReasonNotFound
					}
					response = metav1.Status{
						TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
						Status:   metav1.StatusFailure, Reason: reason, Code: int32(status),
					}
				}
				if err := json.NewEncoder(w).Encode(response); err != nil {
					t.Errorf("failed to encode API response: %v", err)
				}
			}))
			t.Cleanup(server.Close)
			client, err := kubernetes.NewForConfig(&rest.Config{
				Host: server.URL,
				ContentConfig: rest.ContentConfig{
					ContentType: runtime.ContentTypeJSON, AcceptContentTypes: runtime.ContentTypeJSON,
				},
			})
			g.Expect(err).NotTo(HaveOccurred())
			err = removeVaultLegacyCA(client, ns, name)
			if tc.forbidden {
				g.Expect(apierrs.IsForbidden(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if tc.updated {
				g.Expect(updates).To(HaveLen(1))
				updated := <-updates
				g.Expect(updated.Data).To(Equal(map[string][]byte{
					userID: []byte("client"), userKey: []byte("credential"),
				}))
			} else {
				g.Expect(updates).To(BeEmpty())
			}
		})
	}
}
