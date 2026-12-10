// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package submissioncache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCacheCapacityTTLAndNonSliding(t *testing.T) {
	now := time.Now()
	c := New[string, string](2, 15*time.Minute, func() time.Time { return now })
	c.Put("a", "original")
	now = now.Add(time.Minute)
	c.Put("b", "second")
	now = now.Add(13 * time.Minute)
	value, ok := c.Get("a")
	require.True(t, ok)
	require.Equal(t, "original", value)
	c.Put("a", "replacement")
	now = now.Add(time.Minute)
	_, ok = c.Get("a")
	require.False(t, ok, "neither reads nor duplicate puts extend TTL")
	require.Equal(t, 1, c.Size())
	c.Put("c", "third")
	c.Put("d", "fourth")
	_, ok = c.Get("b")
	require.False(t, ok, "oldest entry is evictable even before expiry")
	require.Equal(t, 2, c.Size())
	now = now.Add(15 * time.Minute)
	require.Zero(t, c.Size())
}

func TestRemoveReleasesEntryEarly(t *testing.T) {
	now := time.Now()
	c := New[string, struct{}](2, time.Hour, func() time.Time { return now })
	c.Put("a", struct{}{})
	c.Remove("a")
	c.Remove("missing")
	_, ok := c.Get("a")
	require.False(t, ok)
	c.Put("a", struct{}{})
	_, ok = c.Get("a")
	require.True(t, ok, "a released key can be claimed again")
	require.Equal(t, 1, c.Size())
}

func TestNonPositiveCapacityDisablesCaching(t *testing.T) {
	for _, capacity := range []int{0, -1} {
		c := New[string, struct{}](capacity, time.Hour, time.Now)
		c.Put("a", struct{}{})
		_, ok := c.Get("a")
		require.False(t, ok)
		require.Zero(t, c.Size())
	}
}
