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
	"strings"
	"time"

	utilcache "k8s.io/apimachinery/pkg/util/cache"
	utilsclock "k8s.io/utils/clock"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// userAssignedIdentityCacheKey identifies one cached successful ARM User
// Assigned Identities Get result. Both components are lowercased full ARM
// resource IDs, so subscription and resource group are part of the key.
// Entries are kept per HCP cluster because the Get is authorized as that
// cluster's Service Managed Identity and must not be reused for another
// cluster.
type userAssignedIdentityCacheKey struct {
	hcpClusterResourceID string
	identityResourceID   string
}

// userAssignedIdentityCache reuses recent successful ARM User Assigned
// Identities Get results so repeated reconciles of the same cluster do not
// repeat reads that just succeeded.
//
// Entries expire a fixed ttl after insertion and expiry is their only
// invalidation: hits do not extend an entry's lifetime, and nothing clears
// entries when a peer identity fails, a sweep finishes, or a database write
// fails. The cache is process-local and in-memory, so a restart starts cold.
//
// The zero value is not usable. Use newUserAssignedIdentityCache.
type userAssignedIdentityCache struct {
	// entries maps userAssignedIdentityCacheKey to
	// *coreapi.IdentityMetadataValue and is safe for concurrent use.
	entries *utilcache.Expiring
	// ttl is how long a successful result stays reusable after insertion.
	ttl time.Duration
}

// newUserAssignedIdentityCache returns a cache whose successful entries are
// reusable for ttl after insertion.
func newUserAssignedIdentityCache(ttl time.Duration) *userAssignedIdentityCache {
	return newUserAssignedIdentityCacheWithClock(ttl, utilsclock.RealClock{})
}

// newUserAssignedIdentityCacheWithClock is newUserAssignedIdentityCache with an
// injectable clock, so a test can check that ttl is the lifetime entries
// actually get without sleeping.
func newUserAssignedIdentityCacheWithClock(ttl time.Duration, clock utilsclock.Clock) *userAssignedIdentityCache {
	return &userAssignedIdentityCache{
		entries: utilcache.NewExpiringWithClock(clock),
		ttl:     ttl,
	}
}

// getCachedUserAssignedIdentity returns the metadata of identityResourceID as
// read for the cluster clusterID, calling fetch only when no unexpired
// successful result is cached.
//
// On a hit it returns a detached copy and a nil error without calling fetch.
// On a miss it returns whatever fetch returned, unaltered, and caches a
// detached copy of it only on an unambiguous success: a non-nil value with a
// nil RetrievalError and no error. Every failure fetch can report, including a
// not-found identity that carries no error, sets RetrievalError and is
// therefore never cached, so the next call retries instead of serving a stale
// result.
//
// The caller owns the returned value and may mutate it. Insertion happens as
// soon as fetch succeeds, independently of what the caller later does with the
// result, so a failure to persist it does not invalidate the observation.
func (c *userAssignedIdentityCache) getCachedUserAssignedIdentity(
	clusterID *azcorearm.ResourceID,
	identityResourceID *azcorearm.ResourceID,
	fetch func() (*coreapi.IdentityMetadataValue, error),
) (*coreapi.IdentityMetadataValue, error) {
	cacheKey := userAssignedIdentityCacheKey{
		hcpClusterResourceID: strings.ToLower(clusterID.String()),
		identityResourceID:   strings.ToLower(identityResourceID.String()),
	}

	if cached, ok := c.entries.Get(cacheKey); ok {
		return cached.(*coreapi.IdentityMetadataValue).DeepCopy(), nil
	}

	identityMetadata, err := fetch()
	// Only an unambiguous success is cached. Every failure fetch reports today
	// sets RetrievalError, so the error check is currently redundant, but a
	// value returned alongside an error must never be served later: skipping a
	// cacheable result only costs another read, whereas caching a value read
	// during a failed call would hand it out as a success for a whole ttl.
	if identityMetadata != nil && identityMetadata.RetrievalError == nil && err == nil {
		c.entries.Set(cacheKey, identityMetadata.DeepCopy(), c.ttl)
	}

	return identityMetadata, err
}
