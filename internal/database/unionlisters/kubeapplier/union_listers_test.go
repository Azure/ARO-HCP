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

package kubeapplier_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/database/listers/kubeapplierlisters"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
	unionkubeapplier "github.com/Azure/ARO-HCP/internal/database/unionlisters/kubeapplier"
)

const (
	testSub          = "00000000-0000-0000-0000-000000000001"
	testRG           = "rg"
	testCluster      = "c"
	testNodePool     = "np"
	testExternalAuth = "ea"
)

var (
	mgmtAID = metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/1/managementclusters/mgmt-a"))
	mgmtBID = metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/2/managementclusters/mgmt-b"))
	mgmtUnregistered = metadataapi.Must(azcorearm.ParseResourceID(
		"/providers/microsoft.redhatopenshift/stamps/9/managementclusters/mgmt-z"))
)

func mustParseID(t *testing.T, s string) *azcorearm.ResourceID {
	t.Helper()
	id, err := azcorearm.ParseResourceID(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return id
}

// --- ApplyDesire fixtures ------------------------------------------------

func newApplyDesire(t *testing.T, idStr string, mgmt *azcorearm.ResourceID) *kubeapplierapi.ApplyDesire {
	t.Helper()
	return &kubeapplierapi.ApplyDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: mustParseID(t, idStr)},
		Spec:           kubeapplierapi.ApplyDesireSpec{ManagementCluster: mgmt},
	}
}

// applySublisters returns two SliceApplyDesireListers, one per MC, populated
// with disjoint fixtures so test assertions can tell them apart.
func applySublisters(t *testing.T) (a, b *kubeapplierlistertesting.SliceApplyDesireLister) {
	t.Helper()
	a = &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{
			newApplyDesire(t,
				kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(testSub, testRG, testCluster, "a1"),
				mgmtAID),
			newApplyDesire(t,
				kubeapplierapihelpers.ToNodePoolScopedApplyDesireResourceIDString(testSub, testRG, testCluster, testNodePool, "a2"),
				mgmtAID),
		},
	}
	b = &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{
			newApplyDesire(t,
				kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(testSub, testRG, "other-cluster", "b1"),
				mgmtBID),
		},
	}
	return a, b
}

// --- ReadDesire fixtures -------------------------------------------------

func newReadDesire(t *testing.T, idStr string, mgmt *azcorearm.ResourceID) *kubeapplierapi.ReadDesire {
	t.Helper()
	return &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: mustParseID(t, idStr)},
		Spec:           kubeapplierapi.ReadDesireSpec{ManagementCluster: mgmt},
	}
}

func readSublisters(t *testing.T) (a, b *kubeapplierlistertesting.SliceReadDesireLister) {
	t.Helper()
	a = &kubeapplierlistertesting.SliceReadDesireLister{
		Desires: []*kubeapplierapi.ReadDesire{
			newReadDesire(t,
				kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(testSub, testRG, testCluster, "a1"),
				mgmtAID),
			newReadDesire(t,
				kubeapplierapihelpers.ToNodePoolScopedReadDesireResourceIDString(testSub, testRG, testCluster, testNodePool, "a2"),
				mgmtAID),
		},
	}
	b = &kubeapplierlistertesting.SliceReadDesireLister{
		Desires: []*kubeapplierapi.ReadDesire{
			newReadDesire(t,
				kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(testSub, testRG, "other-cluster", "b1"),
				mgmtBID),
		},
	}
	return a, b
}

// ============================================================================
// UnionApplyDesireLister
// ============================================================================

func TestUnionApplyDesireLister_EmptyUnion(t *testing.T) {
	ctx := context.Background()
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()

	if got, err := u.List(ctx); err != nil || len(got) != 0 {
		t.Errorf("empty List: got (%v, %v), want (empty, nil)", got, err)
	}
	if _, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "a1"); !cosmosstorageutils.IsNotFoundError(err) {
		t.Errorf("empty GetForCluster: want NotFound, got %v", err)
	}
	if _, err := u.GetForNodePool(ctx, testSub, testRG, testCluster, testNodePool, "a2"); !cosmosstorageutils.IsNotFoundError(err) {
		t.Errorf("empty GetForNodePool: want NotFound, got %v", err)
	}
	if got, err := u.ListForManagementCluster(ctx, mgmtAID); err != nil || got != nil {
		t.Errorf("empty ListForManagementCluster: got (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := u.ListForCluster(ctx, testSub, testRG, testCluster); err != nil || len(got) != 0 {
		t.Errorf("empty ListForCluster: got (%v, %v), want (empty, nil)", got, err)
	}
	if got, err := u.ListForNodePool(ctx, testSub, testRG, testCluster, testNodePool); err != nil || len(got) != 0 {
		t.Errorf("empty ListForNodePool: got (%v, %v), want (empty, nil)", got, err)
	}
	if got, err := u.ListForExternalAuth(ctx, testSub, testRG, testCluster, testExternalAuth); err != nil || len(got) != 0 {
		t.Errorf("empty ListForExternalAuth: got (%v, %v), want (empty, nil)", got, err)
	}
}

func TestUnionApplyDesireLister_ListForExternalAuth_AggregatesAcrossSublisters(t *testing.T) {
	ctx := context.Background()
	a := &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{
			newApplyDesire(t,
				kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(testSub, testRG, testCluster, testExternalAuth, "a1"),
				mgmtAID),
			newApplyDesire(t,
				kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(testSub, testRG, testCluster, "a2"),
				mgmtAID),
		},
	}
	b := &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{
			newApplyDesire(t,
				kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(testSub, testRG, testCluster, testExternalAuth, "b1"),
				mgmtBID),
			newApplyDesire(t,
				kubeapplierapihelpers.ToExternalAuthScopedApplyDesireResourceIDString(testSub, testRG, testCluster, "other-ea", "b2"),
				mgmtBID),
		},
	}
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	got, err := u.ListForExternalAuth(ctx, testSub, testRG, testCluster, testExternalAuth)
	if err != nil {
		t.Fatalf("ListForExternalAuth: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("ListForExternalAuth len = %d, want 2 (a1 from mgmt-a + b1 from mgmt-b)", len(got))
	}

	// A sublister error short-circuits the fan-out.
	sentinel := errors.New("boom")
	erroring := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	erroring.Add(mgmtAID, a)
	erroring.Add(mgmtBID, &erroringApplyLister{err: sentinel})
	if _, err := erroring.ListForExternalAuth(ctx, testSub, testRG, testCluster, testExternalAuth); !errors.Is(err, sentinel) {
		t.Errorf("ListForExternalAuth: want sentinel error, got %v", err)
	}
}

func TestUnionApplyDesireLister_AggregatesAcrossSublisters(t *testing.T) {
	ctx := context.Background()
	a, b := applySublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	got, err := u.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("List len = %d, want 3 (2 from mgmt-a + 1 from mgmt-b)", len(got))
	}
}

func TestUnionApplyDesireLister_ListForManagementCluster_DelegatesToSingleSublister(t *testing.T) {
	ctx := context.Background()
	a, b := applySublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	gotA, err := u.ListForManagementCluster(ctx, mgmtAID)
	if err != nil {
		t.Fatalf("ListForManagementCluster mgmt-a: %v", err)
	}
	if len(gotA) != 2 {
		t.Errorf("mgmt-a len = %d, want 2", len(gotA))
	}

	gotB, err := u.ListForManagementCluster(ctx, mgmtBID)
	if err != nil {
		t.Fatalf("ListForManagementCluster mgmt-b: %v", err)
	}
	if len(gotB) != 1 {
		t.Errorf("mgmt-b len = %d, want 1", len(gotB))
	}

	// Unregistered MC returns (nil, nil).
	gotZ, err := u.ListForManagementCluster(ctx, mgmtUnregistered)
	if err != nil {
		t.Fatalf("ListForManagementCluster unregistered: %v", err)
	}
	if gotZ != nil {
		t.Errorf("unregistered MC: want nil, got %v", gotZ)
	}

	// Case-insensitive lookup: the registered key is lowercased.
	upper := mustParseID(t, strings.ToUpper(mgmtAID.String()))
	gotUpper, err := u.ListForManagementCluster(ctx, upper)
	if err != nil {
		t.Fatalf("ListForManagementCluster uppercased mgmt-a: %v", err)
	}
	if len(gotUpper) != 2 {
		t.Errorf("uppercased mgmt-a len = %d, want 2 (case-insensitive)", len(gotUpper))
	}
}

func TestUnionApplyDesireLister_GetForCluster_FirstHitWins(t *testing.T) {
	ctx := context.Background()
	a, b := applySublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	// Exists in sublister a.
	got, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "a1")
	if err != nil {
		t.Fatalf("GetForCluster a1: %v", err)
	}
	if got == nil {
		t.Fatal("GetForCluster a1: nil")
	}

	// Exists in sublister b.
	got, err = u.GetForCluster(ctx, testSub, testRG, "other-cluster", "b1")
	if err != nil {
		t.Fatalf("GetForCluster b1: %v", err)
	}
	if got == nil {
		t.Fatal("GetForCluster b1: nil")
	}

	// Nowhere — NotFound (both sublisters reported NotFound, union folds them).
	if _, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "missing"); !cosmosstorageutils.IsNotFoundError(err) {
		t.Errorf("GetForCluster missing: want NotFound, got %v", err)
	}
}

func TestUnionApplyDesireLister_GetForCluster_NonNotFoundShortCircuits(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("boom")
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, &erroringApplyLister{err: sentinel})

	_, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "a1")
	if !errors.Is(err, sentinel) {
		t.Errorf("GetForCluster: want sentinel error, got %v", err)
	}
}

func TestUnionApplyDesireLister_RemoveDropsSublister(t *testing.T) {
	ctx := context.Background()
	a, b := applySublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	u.Remove(mgmtAID)

	got, err := u.List(ctx)
	if err != nil {
		t.Fatalf("List after Remove: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("after Remove mgmt-a: len = %d, want 1", len(got))
	}
	if got, _ := u.ListForManagementCluster(ctx, mgmtAID); got != nil {
		t.Errorf("ListForManagementCluster mgmt-a after Remove: want nil, got %v", got)
	}

	// Remove of an unregistered MC is a no-op.
	u.Remove(mgmtUnregistered)
	if got, err := u.List(ctx); err != nil || len(got) != 1 {
		t.Errorf("List after no-op Remove: len = %d, err = %v; want 1, nil", len(got), err)
	}

	// Nil rid is a no-op.
	u.Remove(nil)
	u.Add(nil, b) // also a no-op
	if got, _ := u.List(ctx); len(got) != 1 {
		t.Errorf("List after nil Add/Remove: len = %d, want 1", len(got))
	}
}

func TestUnionApplyDesireLister_AddReplaces(t *testing.T) {
	ctx := context.Background()
	a1, _ := applySublisters(t)
	a2 := &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{
			newApplyDesire(t,
				kubeapplierapihelpers.ToClusterScopedApplyDesireResourceIDString(testSub, testRG, testCluster, "replacement"),
				mgmtAID),
		},
	}
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()
	u.Add(mgmtAID, a1)
	u.Add(mgmtAID, a2) // second Add under the same MC replaces the first

	got, err := u.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("after replacing Add: len = %d, want 1", len(got))
	}
}

func TestUnionApplyDesireLister_ConcurrentAddRemoveVsRead(t *testing.T) {
	ctx := context.Background()
	a, b := applySublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ApplyDesire]()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				u.Add(mgmtAID, a)
				u.Add(mgmtBID, b)
				u.Remove(mgmtAID)
				u.Remove(mgmtBID)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = u.List(ctx)
				_, _ = u.GetForCluster(ctx, testSub, testRG, testCluster, "a1")
				_, _ = u.ListForManagementCluster(ctx, mgmtAID)
			}
		}
	}()

	// Run for many iterations; race detector catches data races if any.
	for i := 0; i < 1000; i++ {
		_, _ = u.List(ctx)
	}
	close(stop)
	wg.Wait()
}

// ============================================================================
// UnionReadDesireLister
// ============================================================================

func TestUnionReadDesireLister(t *testing.T) {
	ctx := context.Background()
	a, b := readSublisters(t)
	u := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ReadDesire]()
	u.Add(mgmtAID, a)
	u.Add(mgmtBID, b)

	t.Run("List aggregates", func(t *testing.T) {
		got, err := u.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 3 {
			t.Errorf("List len = %d, want 3", len(got))
		}
	})

	t.Run("GetForCluster first-hit-wins", func(t *testing.T) {
		if _, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "a1"); err != nil {
			t.Errorf("GetForCluster a1: %v", err)
		}
		if _, err := u.GetForCluster(ctx, testSub, testRG, "other-cluster", "b1"); err != nil {
			t.Errorf("GetForCluster b1: %v", err)
		}
		if _, err := u.GetForCluster(ctx, testSub, testRG, testCluster, "missing"); !cosmosstorageutils.IsNotFoundError(err) {
			t.Errorf("GetForCluster missing: want NotFound, got %v", err)
		}
	})

	t.Run("GetForNodePool", func(t *testing.T) {
		if _, err := u.GetForNodePool(ctx, testSub, testRG, testCluster, testNodePool, "a2"); err != nil {
			t.Errorf("GetForNodePool a2: %v", err)
		}
		if _, err := u.GetForNodePool(ctx, testSub, testRG, testCluster, testNodePool, "missing"); !cosmosstorageutils.IsNotFoundError(err) {
			t.Errorf("GetForNodePool missing: want NotFound, got %v", err)
		}
	})

	t.Run("ListForManagementCluster delegates", func(t *testing.T) {
		gotA, err := u.ListForManagementCluster(ctx, mgmtAID)
		if err != nil {
			t.Fatalf("ListForManagementCluster mgmt-a: %v", err)
		}
		if len(gotA) != 2 {
			t.Errorf("mgmt-a len = %d, want 2", len(gotA))
		}
	})

	t.Run("Remove", func(t *testing.T) {
		u2 := unionkubeapplier.NewUnionDesireLister[kubeapplierapi.ReadDesire]()
		u2.Add(mgmtAID, a)
		u2.Add(mgmtBID, b)
		u2.Remove(mgmtAID)
		got, err := u2.List(ctx)
		if err != nil {
			t.Fatalf("List after Remove: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("after Remove mgmt-a: len = %d, want 1", len(got))
		}
	})
}

// --- helpers -------------------------------------------------------------

// erroringApplyLister returns the configured error from every method. Used to
// verify that non-NotFound errors short-circuit the union's Get methods.
type erroringApplyLister struct {
	err error
}

var _ kubeapplierlisters.ApplyDesireLister = &erroringApplyLister{}

func (e *erroringApplyLister) List(ctx context.Context) ([]*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetForCluster(ctx context.Context, _, _, _, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetForNodePool(ctx context.Context, _, _, _, _, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetForSystemAdminCredentialRequest(ctx context.Context, _, _, _, _, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetForSystemAdminCredentialRevocation(ctx context.Context, _, _, _, _, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetForManagementCluster(ctx context.Context, _, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) GetByResourceID(ctx context.Context, _ string) (*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) ListForManagementCluster(ctx context.Context, _ *azcorearm.ResourceID) ([]*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) ListForCluster(ctx context.Context, _, _, _ string) ([]*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) ListForNodePool(ctx context.Context, _, _, _, _ string) ([]*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
func (e *erroringApplyLister) ListForExternalAuth(ctx context.Context, _, _, _, _ string) ([]*kubeapplierapi.ApplyDesire, error) {
	return nil, e.err
}
