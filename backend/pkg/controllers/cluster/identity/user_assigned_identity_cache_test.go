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

// Entry expiry, concurrency safety and the rest of the TTL mechanics belong to
// k8s.io/apimachinery/pkg/util/cache and are tested there. These tests cover
// only the behaviour this package adds on top of it: which results are
// cacheable, how entries are keyed, and the copies handed out to callers.

func TestUserAssignedIdentityCache_cachesSuccessfulResults(t *testing.T) {
	t.Parallel()

	cache := newUserAssignedIdentityCache(testCacheTTL)
	fetched := resolvedMetadata("client")
	want := resolvedMetadata("client")
	fetch, calls := countingFetch(fetched)

	got, err := cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	// A miss hands the fetched value straight back to the caller.
	require.Same(t, fetched.metadata, got)

	// Mutating what the caller owns must not change what the cache serves, so
	// the entry has to be a copy taken at insertion.
	*fetched.metadata.ClientID = "mutated"
	fetched.metadata.PrincipalID = ptr.To("replaced")

	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, want.metadata, got)

	// The same holds for a value handed out on a hit.
	*got.ClientID = "mutated again"

	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, want.metadata, got)
	assert.Equal(t, 1, *calls)
}

func TestUserAssignedIdentityCache_neverCachesFailures(t *testing.T) {
	t.Parallel()

	accumulated := errors.New("simulated azure Get failure")

	testCases := []struct {
		name   string
		failed identityResult
	}{
		{
			name:   "a failure that is accumulated",
			failed: failedMetadata("simulated azure Get failure", accumulated),
		},
		{
			// A not-found identity records a RetrievalError without an
			// accumulated error and must not be cached either.
			name:   "a failure that is not accumulated",
			failed: failedMetadata("ResourceNotFound", nil),
		},
		{
			// Nothing returns a value alongside an error today. Caching one
			// would serve a value read during a failed call as a success.
			name:   "a value returned alongside an error",
			failed: identityResult{metadata: resolvedMetadata("client").metadata, err: accumulated},
		},
		{
			name:   "no value at all",
			failed: identityResult{err: accumulated},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cache := newUserAssignedIdentityCache(testCacheTTL)
			succeeded := resolvedMetadata("client-2")
			fetch, calls := countingFetch(tc.failed, succeeded)

			got, err := cache.getCachedUserAssignedIdentity(
				metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
				metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
				fetch,
			)
			require.ErrorIs(t, err, tc.failed.err)
			assert.Equal(t, tc.failed.metadata, got)

			// Nothing was cached, so the next call fetches again instead of
			// serving the failure for the rest of the TTL.
			got, err = cache.getCachedUserAssignedIdentity(
				metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
				metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
				fetch,
			)
			require.NoError(t, err)
			assert.Equal(t, succeeded.metadata, got)
			assert.Equal(t, 2, *calls)
		})
	}
}

func TestUserAssignedIdentityCache_keysEntriesByClusterAndIdentity(t *testing.T) {
	t.Parallel()

	cache := newUserAssignedIdentityCache(testCacheTTL)
	forThisCluster := resolvedMetadata("client")
	forOtherCluster := resolvedMetadata("other-cluster-client")
	forOtherResourceGroup := resolvedMetadata("other-rg-client")
	fetch, calls := countingFetch(forThisCluster, forOtherCluster, forOtherResourceGroup)

	got, err := cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, forThisCluster.metadata, got)

	// A read authorized as another cluster's Service Managed Identity must not
	// reuse this cluster's entry.
	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheOtherClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, forOtherCluster.metadata, got)

	// Same cluster and identity name, different target resource group.
	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheOtherIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, forOtherResourceGroup.metadata, got)

	// ARM resource IDs are case-insensitive, so casing must not split entries.
	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(testCacheClusterResourceID))),
		metadataapi.Must(azcorearm.ParseResourceID(strings.ToUpper(testCacheIdentityResourceID))),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, forThisCluster.metadata, got)

	assert.Equal(t, 3, *calls)
}

// TestUserAssignedIdentityCache_usesTheConfiguredTTL checks the one part of
// expiry this package owns: that the ttl given to the constructor is the
// lifetime entries actually get. Expiry semantics themselves belong to
// k8s.io/apimachinery/pkg/util/cache.
func TestUserAssignedIdentityCache_usesTheConfiguredTTL(t *testing.T) {
	t.Parallel()

	fakeClock := clocktesting.NewFakeClock(time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC))
	cache := newUserAssignedIdentityCacheWithClock(testCacheTTL, fakeClock)
	first := resolvedMetadata("client")
	second := resolvedMetadata("client-2")
	fetch, calls := countingFetch(first, second)

	got, err := cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, first.metadata, got)

	// Just inside the configured TTL.
	fakeClock.Step(testCacheTTL - time.Second)

	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, first.metadata, got)
	assert.Equal(t, 1, *calls)

	// Just past it, so a longer or shorter lifetime than the configured one
	// shows up here.
	fakeClock.Step(2 * time.Second)

	got, err = cache.getCachedUserAssignedIdentity(
		metadataapi.Must(azcorearm.ParseResourceID(testCacheClusterResourceID)),
		metadataapi.Must(azcorearm.ParseResourceID(testCacheIdentityResourceID)),
		fetch,
	)
	require.NoError(t, err)
	assert.Equal(t, second.metadata, got)
	assert.Equal(t, 2, *calls)
}
