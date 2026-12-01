// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package identity

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

const (
	testCacheClusterResourceID      = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/test-cluster"
	testCacheOtherClusterResourceID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/other-cluster"
	testCacheIdentityResourceID     = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/ingress"
	// testCacheOtherIdentityResourceID has the same identity name as
	// testCacheIdentityResourceID in a different resource group.
	testCacheOtherIdentityResourceID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/other-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/ingress"

	testCacheTTL = time.Minute
)

// identityResult is one outcome of the fetch function the cache calls on a
// miss, mirroring what getUserAssignedIdentity returns: the metadata to record
// and the error to accumulate.
type identityResult struct {
	metadata *coreapi.IdentityMetadataValue
	err      error
}

// resolvedMetadata returns a successful outcome whose fields are derived from
// clientID, so tests can tell results of different fetches apart.
func resolvedMetadata(clientID string) identityResult {
	return identityResult{
		metadata: &coreapi.IdentityMetadataValue{
			ClientID:    ptr.To(clientID),
			PrincipalID: ptr.To(clientID + "-principal"),
			TenantID:    ptr.To(clientID + "-tenant"),
		},
	}
}

// failedMetadata returns a failed outcome. Every failure records a
// RetrievalError; accumulated is nil for a not-found identity, which the
// resolver does not treat as a sync failure, and non-nil otherwise.
func failedMetadata(message string, accumulated error) identityResult {
	return identityResult{
		metadata: &coreapi.IdentityMetadataValue{RetrievalError: ptr.To(message)},
		err:      accumulated,
	}
}

// countingFetch returns a fetch function that serves results in order, and a
// pointer to the number of calls it has received.
func countingFetch(results ...identityResult) (func() (*coreapi.IdentityMetadataValue, error), *int) {
	calls := 0
	fetch := func() (*coreapi.IdentityMetadataValue, error) {
		index := calls
		calls++
		if index >= len(results) {
			return nil, errors.New("unexpected extra fetch call")
		}
		return results[index].metadata, results[index].err
	}
	return fetch, &calls
}

// resourceIDOf parses an ARM resource ID, panicking on a malformed literal.
func resourceIDOf(resourceID string) *azcorearm.ResourceID {
	return metadataapi.Must(azcorearm.ParseResourceID(resourceID))
}

// clusterResourceID is the HCP cluster the cached reads are authorized for.
func clusterResourceID() *azcorearm.ResourceID {
	return resourceIDOf(testCacheClusterResourceID)
}

// identityResourceID is the managed identity being read.
func identityResourceID() *azcorearm.ResourceID {
	return resourceIDOf(testCacheIdentityResourceID)
}

func TestUserAssignedIdentityCache_getCachedUserAssignedIdentity(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)

	t.Run("a miss fetches and later calls are served from the cache", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		want := resolvedMetadata("client")
		fetch, calls := countingFetch(want)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		// A miss hands the fetched value straight back to the caller.
		assert.Same(t, want.metadata, got)

		for range 2 {
			got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
			require.NoError(t, err)
			assert.Equal(t, want.metadata, got)
		}
		assert.Equal(t, 1, *calls)
	})

	t.Run("a hit does not extend the fixed TTL", func(t *testing.T) {
		t.Parallel()
		fakeClock := clocktesting.NewFakeClock(start)
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, fakeClock)
		first := resolvedMetadata("client")
		second := resolvedMetadata("client-2")
		fetch, calls := countingFetch(first, second)

		get := func() *coreapi.IdentityMetadataValue {
			got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
			require.NoError(t, err)
			return got
		}

		got := get()
		assert.Equal(t, first.metadata, got)

		fakeClock.Step(30 * time.Second)
		got = get()
		assert.Equal(t, first.metadata, got)
		assert.Equal(t, 1, *calls)

		// The hit at 30 seconds must not have pushed expiry past 60 seconds.
		fakeClock.Step(31 * time.Second)
		got = get()
		assert.Equal(t, second.metadata, got)
		assert.Equal(t, 2, *calls)
	})

	t.Run("an entry expires exactly at its TTL", func(t *testing.T) {
		t.Parallel()
		fakeClock := clocktesting.NewFakeClock(start)
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, fakeClock)
		first := resolvedMetadata("client")
		second := resolvedMetadata("client-2")
		fetch, calls := countingFetch(first, second)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, first.metadata, got)

		fakeClock.Step(testCacheTTL)
		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, second.metadata, got)
		assert.Equal(t, 2, *calls)
	})

	t.Run("the TTL is measured from insertion and not from the start of the fetch", func(t *testing.T) {
		t.Parallel()
		fakeClock := clocktesting.NewFakeClock(start)
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, fakeClock)
		want := resolvedMetadata("client")
		fetch, calls := countingFetch(want)
		// The fetch itself consumes 45 seconds of fake time.
		slowFetch := func() (*coreapi.IdentityMetadataValue, error) {
			fakeClock.Step(45 * time.Second)
			return fetch()
		}

		_, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), slowFetch)
		require.NoError(t, err)

		// 50 seconds after the result, so 95 seconds after the fetch started.
		fakeClock.Step(50 * time.Second)
		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), slowFetch)
		require.NoError(t, err)
		assert.Equal(t, want.metadata, got)
		assert.Equal(t, 1, *calls)
	})

	t.Run("a result carrying a RetrievalError is never cached", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		accumulated := errors.New("simulated azure Get failure")
		failed := failedMetadata("simulated azure Get failure", accumulated)
		// A not-found result records a RetrievalError without an accumulated
		// error, and must not be cached either.
		notFound := failedMetadata("ResourceNotFound", nil)
		succeeded := resolvedMetadata("client")
		fetch, calls := countingFetch(failed, notFound, succeeded)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.ErrorIs(t, err, accumulated)
		assert.Equal(t, failed.metadata, got)

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, notFound.metadata, got)

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, succeeded.metadata, got)
		assert.Equal(t, 3, *calls)
	})

	t.Run("a result that carries both a value and an error is never cached", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		// No current fetch reports an error without also setting
		// RetrievalError, so this guards the contract rather than a live path:
		// a value read during a failed call must never be served later.
		ambiguous := resolvedMetadata("client")
		ambiguous.err = errors.New("simulated azure Get failure")
		succeeded := resolvedMetadata("client-2")
		fetch, calls := countingFetch(ambiguous, succeeded)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.ErrorIs(t, err, ambiguous.err)
		assert.Equal(t, ambiguous.metadata, got)

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, succeeded.metadata, got)
		assert.Equal(t, 2, *calls)
	})

	t.Run("an expired entry is not served after a later failure", func(t *testing.T) {
		t.Parallel()
		fakeClock := clocktesting.NewFakeClock(start)
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, fakeClock)
		accumulated := errors.New("simulated azure Get failure")
		succeeded := resolvedMetadata("client")
		failed := failedMetadata("simulated azure Get failure", accumulated)
		fetch, calls := countingFetch(succeeded, failed)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, succeeded.metadata, got)

		fakeClock.Step(testCacheTTL + time.Second)
		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.ErrorIs(t, err, accumulated)
		// The expired success is not served as a fallback.
		assert.Equal(t, failed.metadata, got)
		assert.Nil(t, got.ClientID)
		assert.Equal(t, 2, *calls)
	})

	t.Run("a nil result is never cached", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		totalFailure := identityResult{err: errors.New("simulated total failure")}
		succeeded := resolvedMetadata("client")
		fetch, calls := countingFetch(totalFailure, succeeded)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.ErrorIs(t, err, totalFailure.err)
		assert.Nil(t, got)

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, succeeded.metadata, got)
		assert.Equal(t, 2, *calls)
	})

	t.Run("resource ID casing shares one entry", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		want := resolvedMetadata("client")
		fetch, calls := countingFetch(want)

		_, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)

		upperCasedCluster := resourceIDOf(strings.ToUpper(testCacheClusterResourceID))
		upperCasedIdentity := resourceIDOf(strings.ToUpper(testCacheIdentityResourceID))

		got, err := cache.getCachedUserAssignedIdentity(upperCasedCluster, upperCasedIdentity, fetch)
		require.NoError(t, err)
		assert.Equal(t, want.metadata, got)
		assert.Equal(t, 1, *calls)
	})

	t.Run("entries are separated by cluster and by identity", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		forThisCluster := resolvedMetadata("client")
		forOtherCluster := resolvedMetadata("other-cluster-client")
		forOtherResourceGroup := resolvedMetadata("other-rg-client")
		fetch, calls := countingFetch(forThisCluster, forOtherCluster, forOtherResourceGroup)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, forThisCluster.metadata, got)

		// Same identity, different HCP cluster.
		got, err = cache.getCachedUserAssignedIdentity(resourceIDOf(testCacheOtherClusterResourceID), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, forOtherCluster.metadata, got)

		// Same cluster and identity name, different target resource group.
		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), resourceIDOf(testCacheOtherIdentityResourceID), fetch)
		require.NoError(t, err)
		assert.Equal(t, forOtherResourceGroup.metadata, got)

		assert.Equal(t, 3, *calls)
	})

	t.Run("cached entries are detached from the fetched and returned values", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, clocktesting.NewFakeClock(start))
		fetched := resolvedMetadata("client")
		want := resolvedMetadata("client")
		fetch, calls := countingFetch(fetched)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		require.Same(t, fetched.metadata, got)

		// Mutating the fetched value, which the caller owns, must not change
		// what the cache serves later.
		*fetched.metadata.ClientID = "mutated"
		fetched.metadata.PrincipalID = ptr.To("replaced")

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, want.metadata, got)

		// The same holds for a value handed out on a hit.
		*got.ClientID = "mutated again"

		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, want.metadata, got)
		assert.Equal(t, 1, *calls)
	})

	t.Run("the constructor honors the configured TTL", func(t *testing.T) {
		t.Parallel()
		fakeClock := clocktesting.NewFakeClock(start)
		cache := newUserAssignedIdentityCacheWithClock(10*time.Second, fakeClock)
		first := resolvedMetadata("client")
		second := resolvedMetadata("client-2")
		fetch, calls := countingFetch(first, second)

		got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, first.metadata, got)

		fakeClock.Step(9 * time.Second)
		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, first.metadata, got)
		assert.Equal(t, 1, *calls)

		fakeClock.Step(2 * time.Second)
		got, err = cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
		require.NoError(t, err)
		assert.Equal(t, second.metadata, got)
		assert.Equal(t, 2, *calls)
	})

	t.Run("concurrent callers share one cache safely", func(t *testing.T) {
		t.Parallel()
		cache := newUserAssignedIdentityCache(testCacheTTL)
		want := resolvedMetadata("client")
		var lock sync.Mutex
		calls := 0
		fetch := func() (*coreapi.IdentityMetadataValue, error) {
			lock.Lock()
			defer lock.Unlock()
			calls++
			// Each caller gets its own value, as the real fetch does.
			return resolvedMetadata("client").metadata, nil
		}

		var waitGroup sync.WaitGroup
		for range 16 {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				got, err := cache.getCachedUserAssignedIdentity(clusterResourceID(), identityResourceID(), fetch)
				assert.NoError(t, err)
				assert.Equal(t, want.metadata, got)
			}()
		}
		waitGroup.Wait()

		// Overlapping misses may each fetch; the cache only has to be safe and
		// eventually serve hits.
		lock.Lock()
		defer lock.Unlock()
		assert.LessOrEqual(t, calls, 16)
	})
}
