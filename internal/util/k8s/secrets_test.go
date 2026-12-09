/*
Copyright 2026 The CephCSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package k8s

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/secretcache"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testSecretName      = "creds"
	testSecretNamespace = "tenant"
)

func testSecret(value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: testSecretNamespace},
		Data:       map[string][]byte{"key": []byte(value)},
	}
}

// newTestCache returns a cache backed by client, so the tests do not need a
// cluster to build one.
func newTestCache(t *testing.T, client kubernetes.Interface, ttl time.Duration) *secretcache.Cache {
	t.Helper()

	cache, err := secretcache.New(context.Background(), client, ttl, 16)
	if err != nil {
		t.Fatal(err)
	}

	return cache
}

// countReads counts the GETs that reach the fake clientset.
func countReads(client *kubefake.Clientset) *atomic.Int32 {
	reads := &atomic.Int32{}
	client.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads.Add(1)

		return false, nil, nil
	})

	return reads
}

func TestReadSecretSharesOneRead(t *testing.T) {
	t.Parallel()

	client := kubefake.NewClientset(testSecret("value"))
	reads := countReads(client)
	cache := newTestCache(t, client, time.Hour)

	var wg sync.WaitGroup

	errs := make(chan error, 20)

	for range 20 {
		wg.Go(func() {
			data, err := readSecret(cache, testSecretName, testSecretNamespace)
			if err != nil {
				errs <- err

				return
			}
			if data["key"] != "value" {
				errs <- fmt.Errorf("unexpected data %v", data)
			}
		})
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("expected 1 API server read, got %d", n)
	}
}

func TestReadSecretExpires(t *testing.T) {
	t.Parallel()

	client := kubefake.NewClientset(testSecret("old"))
	cache := newTestCache(t, client, 100*time.Millisecond)

	if data, err := readSecret(cache, testSecretName, testSecretNamespace); err != nil || data["key"] != "old" {
		t.Fatalf("first read returned %v, %v", data, err)
	}

	if _, err := client.CoreV1().Secrets(testSecretNamespace).Update(
		context.Background(), testSecret("new"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Still cached, the TTL has not run out yet.
	if data, err := readSecret(cache, testSecretName, testSecretNamespace); err != nil || data["key"] != "old" {
		t.Fatalf("cached read returned %v, %v", data, err)
	}

	time.Sleep(150 * time.Millisecond)

	if data, err := readSecret(cache, testSecretName, testSecretNamespace); err != nil || data["key"] != "new" {
		t.Fatalf("read after expiry returned %v, %v", data, err)
	}
}

func TestReadSecretDoesNotCacheErrors(t *testing.T) {
	t.Parallel()

	client := kubefake.NewClientset()
	cache := newTestCache(t, client, time.Hour)

	if _, err := readSecret(cache, testSecretName, testSecretNamespace); !apierrors.IsNotFound(err) {
		t.Fatalf("expected a NotFound error, got %v", err)
	}

	if _, err := client.CoreV1().Secrets(testSecretNamespace).Create(
		context.Background(), testSecret("value"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	data, err := readSecret(cache, testSecretName, testSecretNamespace)
	if err != nil {
		t.Fatalf("expected the secret to be read after it was created, got %v", err)
	}
	if data["key"] != "value" {
		t.Errorf("unexpected data %v", data)
	}
}

func TestReadSecretReturnsCopy(t *testing.T) {
	t.Parallel()

	client := kubefake.NewClientset(testSecret("value"))
	cache := newTestCache(t, client, time.Hour)

	data, err := readSecret(cache, testSecretName, testSecretNamespace)
	if err != nil {
		t.Fatal(err)
	}
	data["key"] = "tampered"

	again, err := readSecret(cache, testSecretName, testSecretNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if again["key"] != "value" {
		t.Errorf("caller changed the cached data, got %q", again["key"])
	}
}

func TestReadSecretInvalidReference(t *testing.T) {
	t.Parallel()

	client := kubefake.NewClientset()
	cache := newTestCache(t, client, time.Hour)

	if _, err := readSecret(cache, "", testSecretNamespace); err == nil {
		t.Error("expected an error for a secret without a name")
	}
	if _, err := readSecret(cache, testSecretName, ""); err == nil {
		t.Error("expected an error for a secret without a namespace")
	}
}
