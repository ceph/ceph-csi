/*
Copyright 2025 The CephCSI Authors.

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
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/secretcache"
	corev1 "k8s.io/api/core/v1"
)

// Credentials are read for every operation that needs them, and a single
// tenant Secret often backs many volumes, so the same Secret gets fetched over
// and over. A short TTL keeps those reads off the API server without holding
// on to rotated credentials for long.
const (
	secretCacheTTL = 30 * time.Second

	// The cluster wide informer this replaces kept every Secret in the cluster
	// in memory. Only the Secrets that are actually used get cached here, and
	// at most this many of them are kept per process.
	secretCacheMaxEntries = 128
)

var (
	secretCacheMu sync.Mutex
	secretCache   *secretcache.Cache

	// newSecretCache creates the process wide cache. It is a variable so tests
	// can replace it: building the real one needs a cluster.
	newSecretCache func() (*secretcache.Cache, error) = _newSecretCache
)

// _newSecretCache is the real implementation of [newSecretCache], do not call
// it directly.
func _newSecretCache() (*secretcache.Cache, error) {
	client, err := NewK8sClient()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Kubernetes: %w", err)
	}

	// The cache outlives individual requests, so shared reads run on a
	// context that is not tied to any of them.
	cache, err := secretcache.New(context.Background(), client, secretCacheTTL, secretCacheMaxEntries)
	if err != nil {
		return nil, fmt.Errorf("failed to create secret cache: %w", err)
	}

	return cache, nil
}

// getSecretCache returns the process wide Secret cache, creating it on first
// use. Failing to build it is not remembered, the next caller tries again.
func getSecretCache() (*secretcache.Cache, error) {
	secretCacheMu.Lock()
	defer secretCacheMu.Unlock()

	if secretCache != nil {
		return secretCache, nil
	}

	cache, err := newSecretCache()
	if err != nil {
		return nil, err
	}
	secretCache = cache

	return secretCache, nil
}

// GetSecret retrieves a Kubernetes Secret by its name and namespace.
// It returns a map of key-value pairs contained in the Secret's data.
// If the Secret does not exist or cannot be accessed, it returns an error.
//
// Reads go through a small cache: callers asking for the same Secret share one
// API server GET, and changes to a Secret are picked up within the cache TTL.
func GetSecret(secretName, secretNamespace string) (map[string]string, error) {
	cache, err := getSecretCache()
	if err != nil {
		return nil, err
	}

	return readSecret(cache, secretName, secretNamespace)
}

// readSecret reads a Secret through cache. It is separate from GetSecret so
// that tests can pass a cache of their own.
func readSecret(cache *secretcache.Cache, secretName, secretNamespace string) (map[string]string, error) {
	secretData, err := cache.Get(context.TODO(), &corev1.SecretReference{
		Name:      secretName,
		Namespace: secretNamespace,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get secret %q in namespace %q information: %w",
			secretName, secretNamespace, err)
	}

	return secretData, nil
}
