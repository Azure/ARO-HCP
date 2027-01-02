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

package framework

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
	"github.com/Azure/ARO-HCP/test/util/mipool"
)

func mustOpenFreshPoolLock(t *testing.T, dir string) *os.File {
	t.Helper()
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	// isolate from other tests by keeping a per-temp lock
	_ = os.Rename(lockFile.Name(), filepath.Join(dir, fmt.Sprintf("lock-%d", time.Now().UnixNano())+".tmp"))
	lockFile, err = os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("recreate lock file: %v", err)
	}
	return lockFile
}

func writePoolTestState(t *testing.T, path string, entries []leasedIdentityPoolEntry) {
	t.Helper()
	updated, err := yaml.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal pool state: %v", err)
	}
	if err := os.WriteFile(path, updated, 0666); err != nil {
		t.Fatalf("write pool state: %v", err)
	}
}

func readPoolTestState(t *testing.T, path string) []leasedIdentityPoolEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pool state: %v", err)
	}
	var entries []leasedIdentityPoolEntry
	if err := yaml.Unmarshal(data, &entries); err != nil {
		t.Fatalf("unmarshal pool state: %v", err)
	}
	return entries
}

func TestAssignNToReturnsLeaseHandlesForPartialReservations(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateFree, Generation: 3}},
		{ResourceGroup: "rg-b", Current: leaseEntry{State: leaseStateFree, Generation: 5}},
		{ResourceGroup: "rg-c", Current: leaseEntry{State: leaseStateFree, Generation: 11}},
	})
	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	leases, err := state.assignNTo("spec-1", 2)
	if err != nil {
		t.Fatalf("assignNTo error = %v", err)
	}
	if len(leases) != 2 {
		t.Fatalf("assigned %d leases, want 2", len(leases))
	}
	want := map[string]uint64{"rg-a": 4, "rg-b": 6}
	for _, lease := range leases {
		if wantGen, ok := want[lease.ResourceGroup]; !ok {
			t.Fatalf("assigned unexpected lease %+v", lease)
		} else if lease.Generation != wantGen {
			t.Fatalf("lease %s generation = %d, want %d", lease.ResourceGroup, lease.Generation, wantGen)
		}
	}

	got := state.entries
	assertAssigned := func(resourceGroup string, wantGen uint64) {
		for _, e := range got {
			if e.ResourceGroup != resourceGroup {
				continue
			}
			if e.Current.State != leaseStateAssigned {
				t.Fatalf("pool entry %s state = %q, want assigned", resourceGroup, e.Current.State)
			}
			if e.Current.Generation != wantGen {
				t.Fatalf("pool entry %s generation = %d, want %d", resourceGroup, e.Current.Generation, wantGen)
			}
			return
		}
		t.Fatalf("pool entry %s missing after assignment", resourceGroup)
	}
	assertAssigned("rg-a", 4)
	assertAssigned("rg-b", 6)
	for _, e := range got {
		if e.ResourceGroup == "rg-c" && e.Current.State != leaseStateFree {
			t.Fatalf("rg-c changed by partial reservation: %q", e.Current.State)
		}
	}
}

func TestAssignNToIgnoredForPartialReservedFailure(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateFree, Generation: 3}},
	})
	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	if _, err := state.assignNTo("spec-1", 2); err == nil {
		t.Fatal("assignNTo succeeded with fewer free containers than requested")
	}
	for _, e := range state.entries {
		if e.ResourceGroup == "rg-a" && e.Current.State != leaseStateFree {
			t.Fatalf("rg-a changed after failed reservation: %q", e.Current.State)
		}
	}
}

func TestAssignNToIgnoredForPartialReservations(t *testing.T) {
	// a spec that assigned 3 containers for its clusters should not have them returned after a single-use failure
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 1}},
		{ResourceGroup: "rg-b", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 1}},
		{ResourceGroup: "rg-c", Current: leaseEntry{State: leaseStateFree, Generation: 7}},
	})
	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	leases := []leasedIdentityLease{
		{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 1},
		{ResourceGroup: "rg-b", LeasedBy: "spec-1", Generation: 1},
	}
	for _, lease := range leases {
		if err := state.releaseLease(lease, func() error { return nil }); err != nil {
			t.Fatalf("releaseLease(%s) error = %v", lease.ResourceGroup, err)
		}
	}
	got := readPoolTestState(t, path)
	for _, e := range got {
		if e.ResourceGroup == "rg-a" || e.ResourceGroup == "rg-b" {
			if e.Current.State != leaseStateFree {
				t.Fatalf("pool entry %s state = %q, want free", e.ResourceGroup, e.Current.State)
			}
		}
	}
}

func TestReleaseLeasedIdentitiesReturnsUnusedReservationsWithoutAzure(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 1}},
		{ResourceGroup: "rg-b", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 2}},
		{ResourceGroup: "rg-c", Current: leaseEntry{State: leaseStateFree, Generation: 9}},
	})

	tc := &perItOrDescribeTestContext{
		pooledLeasedIdentityLeases: []leasedIdentityLease{
			{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 1},
			{ResourceGroup: "rg-b", LeasedBy: "spec-1", Generation: 2},
		},
		perBinaryInvocationTestContext: &perBinaryInvocationTestContext{
			pooledIdentities: true,
			// no azure credentials: Azure must not be needed to return unused reservations
			identityPoolState: &leasedIdentityPoolState{
				statePath: path,
				lockFile:  lockFile,
			},
		},
	}
	if err := tc.releaseLeasedIdentities(context.Background()); err != nil {
		t.Fatalf("releaseLeasedIdentities: %v", err)
	}
	got := readPoolTestState(t, path)
	for _, want := range []string{"rg-a", "rg-b"} {
		for _, e := range got {
			if e.ResourceGroup != want {
				continue
			}
			if e.Current.State != leaseStateFree {
				t.Fatalf("pool entry %s state = %q, want free", want, e.Current.State)
			}
		}
	}
}

func TestReleaseLeasedIdentitiesReleasesUnusedReservationsAndKeepsFailedCleanupBusy(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 1}},
		{ResourceGroup: "rg-b", Current: leaseEntry{State: leaseStateBusy, LeasedBy: "spec-1", Generation: 2}},
	})

	state := &leasedIdentityPoolState{
		statePath: path,
		lockFile:  lockFile,
	}

	credsErr := fmt.Errorf("subscription lookup failed")
	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: &perBinaryInvocationTestContext{
			pooledIdentities:  true,
			identityPoolState: state,
			azureCredentials:  failTokenCredential{},
			subscriptionID:    "",
			subscriptionName:  "",
			tenantID:          "",
			testUserClientID:  "",
			location:          "eastus",
		},
		pooledLeasedIdentityLeases: []leasedIdentityLease{
			{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 1},
			{ResourceGroup: "rg-b", LeasedBy: "spec-1", Generation: 2},
		},
	}
	// rg-a should return locally without Azure clients; rg-b needs Azure and must stay pending
	err = tc.releaseLeasedIdentities(context.Background())
	if !errors.Is(err, credsErr) && err == nil {
		t.Fatalf("releaseLeasedIdentities() error = nil, want subscription lookup error")
	}
	got := readPoolTestState(t, path)
	for _, e := range got {
		switch e.ResourceGroup {
		case "rg-a":
			if e.Current.State != leaseStateFree {
				t.Fatalf("unused reservation rg-a state = %q, want free", e.Current.State)
			}
		case "rg-b":
			if e.Current.State != leaseStateBusy {
				t.Fatalf("failed release rg-b state = %q, want busy", e.Current.State)
			}
		}
	}
}

func TestReleaseLeasedIdentitiesKeepsSucceededAndFailedPendingCleanupAcrossSpecBoundaries(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-a", Current: leaseEntry{State: leaseStateBusy, LeasedBy: "spec-1", Generation: 1}},
	})

	creds := &failTokenCredential{}
	parent := &perBinaryInvocationTestContext{
		identityPoolState: &leasedIdentityPoolState{statePath: path, lockFile: mustOpenFreshPoolLock(t, dir), entries: readPoolTestState(t, path)},
		pooledIdentities:  true,
		azureCredentials:  creds,
		subscriptionID:    "sub",
	}
	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: parent,
		pooledLeasedIdentityLeases: []leasedIdentityLease{
			{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 1},
		},
	}

	wantErr := fmt.Errorf("fic cleanup failed")
	err := tc.releaseLeasedIdentities(context.Background())
	if err == nil || !strings.Contains(err.Error(), "repro token denied") {
		t.Fatalf("releaseLeasedIdentities() = %v, want wrapped %v", err, wantErr)
	}

	// Simulate a later spec/context boundary; parent retains the pending lease so the pool is not lost.
	parent.contextLock.Lock()
	retained := append([]leasedIdentityLease(nil), parent.pendingCleanupLeases...)
	parent.contextLock.Unlock()
	if len(retained) == 0 {
		t.Fatalf("pendingCleanupLeases = %v, want non-empty after failed cleanup", parent.pendingCleanupLeases)
	}
	state2 := &leasedIdentityPoolState{statePath: path, lockFile: mustOpenFreshPoolLock(t, dir), entries: readPoolTestState(t, path)}
	parent.contextLock.Lock()
	parent.identityPoolState = state2
	parent.contextLock.Unlock()
	child := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: parent,
	}
	// Drain parent pending work into this child's tracking and retry.
	child.drainPendingLeasesForSpec()
	if child.releaseLeasedIdentities(context.Background()) == nil {
		t.Fatal("child releaseLeasedIdentities() = nil, want failure for retained busy lease")
	}

	parent.contextLock.Lock()
	retained = append([]leasedIdentityLease(nil), parent.pendingCleanupLeases...)
	parent.contextLock.Unlock()
	if len(retained) == 0 {
		t.Fatalf("pendingCleanupLeases = %v, want non-empty after retry failure", parent.pendingCleanupLeases)
	}
}

func TestReleaseLeasedIdentitiesReturnsUnusedReservationsBeforeAzureDiscovery(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	writePoolTestState(t, path, []leasedIdentityPoolEntry{
		{ResourceGroup: "rg-unused", Current: leaseEntry{State: leaseStateAssigned, LeasedBy: "spec-1", Generation: 1}},
		{ResourceGroup: "rg-busy", Current: leaseEntry{State: leaseStateBusy, LeasedBy: "spec-1", Generation: 2}},
	})
	lockPath := dir + "/identities-pool-state.lock"
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()

	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: &perBinaryInvocationTestContext{
			pooledIdentities:  true,
			identityPoolState: state,
			azureCredentials:  failTokenCredential{},
		},
		pooledLeasedIdentityLeases: []leasedIdentityLease{
			{ResourceGroup: "rg-unused", LeasedBy: "spec-1", Generation: 1},
			{ResourceGroup: "rg-busy", LeasedBy: "spec-1", Generation: 2},
		},
	}
	err = tc.releaseLeasedIdentities(context.Background())
	if err == nil {
		t.Fatal("releaseLeasedIdentities() = nil, want Azure failure for the busy entry")
	}
	got := readPoolTestState(t, path)
	for _, e := range got {
		switch e.ResourceGroup {
		case "rg-unused":
			if e.Current.State != leaseStateFree {
				t.Fatalf("rg-unused state = %q, want free", e.Current.State)
			}
		case "rg-busy":
			if e.Current.State != leaseStateBusy {
				t.Fatalf("rg-busy state = %q, want busy", e.Current.State)
			}
		}
	}
	parent := tc.perBinaryInvocationTestContext
	parent.contextLock.Lock()
	retained := append([]leasedIdentityLease(nil), parent.pendingCleanupLeases...)
	parent.contextLock.Unlock()
	if len(retained) != 1 || retained[0].ResourceGroup != "rg-busy" {
		t.Fatalf("pending leases = %+v, want only rg-busy", retained)
	}
}

func TestReleaseLeaseCleanupFailureKeepsIdentityBusy(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{{
		ResourceGroup: "rg-a",
		Current:       leaseEntry{State: leaseStateBusy, LeasedBy: "spec-1", Generation: 7},
	}})
	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	wantErr := fmt.Errorf("fic cleanup failed")
	err = state.releaseLease(leasedIdentityLease{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 7}, func() error { return wantErr })
	if !errors.Is(err, wantErr) {
		t.Fatalf("releaseLease error = %v, want wrapped %v", err, wantErr)
	}
	got := readPoolTestState(t, path)
	if got[0].Current.State != leaseStateBusy {
		t.Fatalf("pool state after failed cleanup = %q, want busy", got[0].Current.State)
	}
	if got[0].Current.LeasedBy != "spec-1" || got[0].Current.Generation != 7 {
		t.Fatalf("pool lease after failed cleanup = %+v, want owner spec-1 generation 7", got[0].Current)
	}
}

func TestReleaseLeaseOverlappingLeaseKeepsBusyIdentity(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/pool.yaml"
	lockFile, err := os.OpenFile(filepath.Join(dir, "identities-pool-state.lock"), os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer lockFile.Close()
	writePoolTestState(t, path, []leasedIdentityPoolEntry{{
		ResourceGroup: "rg-a",
		Current:       leaseEntry{State: leaseStateBusy, LeasedBy: "spec-1", Generation: 7},
	}})
	state := &leasedIdentityPoolState{statePath: path, lockFile: lockFile, entries: readPoolTestState(t, path)}
	err = state.releaseLease(leasedIdentityLease{ResourceGroup: "rg-a", LeasedBy: "spec-1", Generation: 7}, func() error {
		writePoolTestState(t, path, []leasedIdentityPoolEntry{{
			ResourceGroup: "rg-a",
			Current:       leaseEntry{State: leaseStateBusy, LeasedBy: "spec-2", Generation: 8},
		}})
		return nil
	})
	if err == nil {
		t.Fatal("releaseLease succeeded for a stale lease")
	}
	got := readPoolTestState(t, path)
	if got[0].Current.State != leaseStateBusy {
		t.Fatalf("pool state after overlapping lease = %q, want busy", got[0].Current.State)
	}
	if got[0].Current.LeasedBy != "spec-2" || got[0].Current.Generation != 8 {
		t.Fatalf("pool lease after overlapping lease = %+v, want owner spec-2 generation 8", got[0].Current)
	}
}

func TestTransitionToFree(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		initial   leaseEntry
		wantState leaseState
	}{
		{
			name:      "free entry is a no-op",
			initial:   leaseEntry{State: leaseStateFree},
			wantState: leaseStateFree,
		},
		{
			name:      "assigned entry is freed",
			initial:   leaseEntry{State: leaseStateAssigned, LeasedBy: "test-spec-1"},
			wantState: leaseStateFree,
		},
		{
			name:      "busy entry is freed",
			initial:   leaseEntry{State: leaseStateBusy, LeasedBy: "test-spec-1"},
			wantState: leaseStateFree,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			entry := &leasedIdentityPoolEntry{
				ResourceGroup: "rg-test",
				Current:       tc.initial,
			}
			if err := entry.transitionToFree(); err != nil {
				t.Fatalf("transitionToFree() error = %v", err)
			}
			if entry.Current.State != tc.wantState {
				t.Fatalf("transitionToFree() state = %q, want %q", entry.Current.State, tc.wantState)
			}
			if entry.Current.LeasedBy != "" {
				t.Errorf("transitionToFree() leasedBy = %q, want empty", entry.Current.LeasedBy)
			}
		})
	}
}

func TestAssignFromEnv(t *testing.T) {

	tests := []struct {
		name       string
		containers []string
		count      int
		wantErr    bool
		wantLen    int
	}{
		{
			name:       "exact match",
			containers: []string{"rg-00", "rg-01"},
			count:      2,
			wantLen:    2,
		},
		{
			name:       "more available than requested",
			containers: []string{"rg-00", "rg-01", "rg-02"},
			count:      2,
			wantLen:    2,
		},
		{
			name:       "single container",
			containers: []string{"rg-00"},
			count:      1,
			wantLen:    1,
		},
		{
			name:       "not enough containers",
			containers: []string{"rg-00"},
			count:      2,
			wantErr:    true,
		},
		{
			name:       "zero count",
			containers: []string{"rg-00", "rg-01"},
			count:      0,
			wantLen:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(leaseenv.MSIContainers, strings.Join(tt.containers, " "))

			tc := &perItOrDescribeTestContext{}
			err := tc.assignFromEnv(tt.containers, tt.count)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tc.miEnvAssigned {
					t.Fatal("miEnvAssigned should be false after assignment error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.miEnvAssigned {
				t.Fatal("miEnvAssigned should be true after successful env assignment")
			}
			if len(tc.miEnvAssignedContainers) != tt.wantLen {
				t.Fatalf("miEnvAssignedContainers length = %d, want %d", len(tc.miEnvAssignedContainers), tt.wantLen)
			}
			if tc.miEnvAssignedIdx != 0 {
				t.Fatalf("miEnvAssignedIdx = %d, want 0", tc.miEnvAssignedIdx)
			}
		})
	}
}

func TestAssignFromEnvIsIndependent(t *testing.T) {
	t.Setenv(leaseenv.MSIContainers, "rg-00 rg-01")

	containers := []string{"rg-00", "rg-01"}
	tc := &perItOrDescribeTestContext{}
	if err := tc.assignFromEnv(containers, 2); err != nil {
		t.Fatalf("assignFromEnv: %v", err)
	}
	containers[0] = "mutated"
	if tc.miEnvAssignedContainers[0] != "rg-00" {
		t.Fatalf("internal assignment mutated via caller slice: %v", tc.miEnvAssignedContainers)
	}
}

func TestLeaseFromEnv(t *testing.T) {
	t.Parallel()

	tc := &perItOrDescribeTestContext{}
	tc.miEnvAssignedContainers = []string{"rg-00", "rg-01", "rg-02"}
	tc.miEnvAssignedIdx = 0

	for i, wantRG := range []string{"rg-00", "rg-01", "rg-02"} {
		pool, err := tc.leaseFromEnv()
		if err != nil {
			t.Fatalf("lease %d: unexpected error: %v", i, err)
		}
		if pool.ResourceGroupName != wantRG {
			t.Fatalf("lease %d: ResourceGroupName = %q, want %q", i, pool.ResourceGroupName, wantRG)
		}
	}

	_, err := tc.leaseFromEnv()
	if err == nil {
		t.Fatal("expected error after exhausting all containers, got nil")
	}
}

func TestAssignFromEnvThenLeaseFromEnv(t *testing.T) {
	t.Setenv(leaseenv.MSIContainers, "rg-00 rg-01 rg-02")

	tc := &perItOrDescribeTestContext{}
	if err := tc.assignFromEnv([]string{"rg-00", "rg-01", "rg-02"}, 2); err != nil {
		t.Fatalf("assignFromEnv: %v", err)
	}

	pool1, err := tc.leaseFromEnv()
	if err != nil {
		t.Fatalf("first lease: %v", err)
	}
	if pool1.ResourceGroupName != "rg-00" {
		t.Fatalf("first lease RG = %q, want rg-00", pool1.ResourceGroupName)
	}

	pool2, err := tc.leaseFromEnv()
	if err != nil {
		t.Fatalf("second lease: %v", err)
	}
	if pool2.ResourceGroupName != "rg-01" {
		t.Fatalf("second lease RG = %q, want rg-01", pool2.ResourceGroupName)
	}

	_, err = tc.leaseFromEnv()
	if err == nil {
		t.Fatal("expected error after exhausting assigned containers, got nil")
	}
}

func TestGetLeasedIdentitiesUsesEnvPathWhenAssignedEmpty(t *testing.T) {
	t.Parallel()

	tc := &perItOrDescribeTestContext{}
	if err := tc.assignFromEnv([]string{"rg-00", "rg-01"}, 0); err != nil {
		t.Fatalf("assignFromEnv(0): %v", err)
	}
	if !tc.miEnvAssigned {
		t.Fatal("miEnvAssigned should be true after zero-count env assignment")
	}

	_, err := tc.getLeasedIdentities()
	if err == nil {
		t.Fatal("expected error leasing from empty env assignment, got nil")
	}
	if !strings.Contains(err.Error(), "parent-assigned") {
		t.Fatalf("error = %q, want parent-assigned env path (not file-pool fallback)", err)
	}
}

func TestAssignFromEnvRejectsNameOutsideLease(t *testing.T) {
	t.Setenv(leaseenv.MSIContainers, "rg-00")

	tc := &perItOrDescribeTestContext{}
	err := tc.assignFromEnv([]string{"not-in-the-lease"}, 1)
	if err == nil {
		t.Fatal("expected error for a container outside LEASED_MSI_CONTAINERS, got nil")
	}
	if tc.miEnvAssigned {
		t.Fatal("miEnvAssigned should stay false when the name is rejected")
	}

	allowed := &perItOrDescribeTestContext{}
	if err := allowed.assignFromEnv([]string{"RG-00"}, 1); err != nil {
		t.Fatalf("case-insensitive allowlist: %v", err)
	}
	pool, err := allowed.leaseFromEnv()
	if err != nil {
		t.Fatalf("leaseFromEnv: %v", err)
	}
	if pool.ResourceGroupName != "RG-00" {
		t.Fatalf("ResourceGroupName = %q, want RG-00", pool.ResourceGroupName)
	}
}

func TestAssignIdentityContainersRejectsUnleasedEnvName(t *testing.T) {
	t.Setenv(mipool.AssignedMIContainersEnvvar, "not-in-the-lease")
	t.Setenv(leaseenv.MSIContainers, "rg-00")

	tc := &perItOrDescribeTestContext{}
	err := tc.AssignIdentityContainers(context.Background(), 1, time.Second)
	if err == nil {
		t.Fatal("expected AssignIdentityContainers to reject a name outside the lease")
	}
	if tc.miEnvAssigned {
		t.Fatal("miEnvAssigned should stay false")
	}
}

func TestLeaseFromEnvConcurrent(t *testing.T) {
	const goroutines = 32
	tc := &perItOrDescribeTestContext{
		miEnvAssigned:           true,
		miEnvAssignedContainers: []string{"rg-00", "rg-01"},
	}

	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	leased := make([]string, goroutines)
	errs := make([]error, goroutines)
	for i := 0; i < goroutines; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			pool, err := tc.leaseFromEnv()
			if err != nil {
				errs[i] = err
				return
			}
			leased[i] = pool.ResourceGroupName
		}(i)
	}
	start.Done()
	done.Wait()

	counts := map[string]int{}
	var successes int
	for _, rg := range leased {
		if rg == "" {
			continue
		}
		successes++
		counts[rg]++
	}
	if successes != 2 || counts["rg-00"] != 1 || counts["rg-01"] != 1 {
		t.Fatalf("leased counts = %v successes = %d idx = %d errs = %v", counts, successes, tc.miEnvAssignedIdx, errs)
	}
}

type failTokenCredential struct{}

func (failTokenCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{}, fmt.Errorf("repro token denied")
}

// TestEnvAssignedContainersLeftToParent checks that a parent-managed child
// neither cleans its containers, which the parent does under the run-wide
// budget, nor touches the file-based pool.
func TestEnvAssignedContainersLeftToParent(t *testing.T) {
	t.Setenv("ARTIFACT_DIR", t.TempDir())
	t.Setenv(leaseenv.MSIContainers, "rg-a")

	inv := &perBinaryInvocationTestContext{
		pooledIdentities: true,
		azureCredentials: failTokenCredential{},
	}
	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: inv,
		subscriptionID:                 "00000000-0000-0000-0000-000000000000",
	}
	if err := tc.assignFromEnv([]string{"rg-a"}, 1); err != nil {
		t.Fatalf("assignFromEnv: %v", err)
	}
	if _, err := tc.leaseFromEnv(); err != nil {
		t.Fatalf("leaseFromEnv: %v", err)
	}

	state, err := inv.getLeasedIdentityPoolState()
	if err != nil {
		t.Fatalf("getLeasedIdentityPoolState: %v", err)
	}
	before, err := os.ReadFile(state.statePath)
	if err != nil {
		t.Fatalf("read pool file: %v", err)
	}

	visible, err := tc.leasedIdentityContainers()
	if err != nil {
		t.Fatalf("leasedIdentityContainers: %v", err)
	}
	if len(visible) != 1 || visible[0] != "rg-a" {
		t.Fatalf("leasedIdentityContainers = %v, want [rg-a]", visible)
	}

	// The credential fails every token request, so any Azure call would
	// surface as an error here.
	if err := tc.releaseLeasedIdentities(context.Background()); err != nil {
		t.Fatalf("releaseLeasedIdentities made Azure calls for parent-assigned containers: %v", err)
	}

	after, err := os.ReadFile(state.statePath)
	if err != nil {
		t.Fatalf("re-read pool file: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("file pool changed across env release:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestParentManagedRunNeverUsesFilePool(t *testing.T) {
	for _, tc := range []struct {
		name          string
		parentManaged string
		wantFilePool  bool
	}{
		{name: "parent allocation failed", parentManaged: "true"},
		{name: "parent pool disabled", parentManaged: "false", wantFilePool: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ARTIFACT_DIR", t.TempDir())
			t.Setenv(leaseenv.MSIContainers, "rg-a rg-b")
			t.Setenv(mipool.ParentManagedMIContainersEnvvar, tc.parentManaged)
			// The parent assigned nothing to this spec.
			t.Setenv(mipool.AssignedMIContainersEnvvar, "")

			spec := &perItOrDescribeTestContext{
				perBinaryInvocationTestContext: &perBinaryInvocationTestContext{
					pooledIdentities: true,
					azureCredentials: failTokenCredential{},
				},
				subscriptionID: "00000000-0000-0000-0000-000000000000",
			}
			assignErr := spec.AssignIdentityContainers(context.Background(), 1, time.Millisecond)
			_, statErr := os.Stat(msiPoolStateFilePath())
			if tc.wantFilePool {
				if assignErr != nil {
					t.Fatalf("AssignIdentityContainers without a parent pool: %v", assignErr)
				}
				if statErr != nil {
					t.Fatalf("file pool was not used without a parent pool: %v", statErr)
				}
				return
			}

			if assignErr == nil || !strings.Contains(assignErr.Error(), mipool.ParentManagedMIContainersEnvvar) {
				t.Fatalf("AssignIdentityContainers error = %v, want a parent allocation failure", assignErr)
			}
			if _, err := spec.NextLeasedIdentityPool(); err == nil || !strings.Contains(err.Error(), mipool.ParentManagedMIContainersEnvvar) {
				t.Fatalf("NextLeasedIdentityPool error = %v, want a parent allocation failure", err)
			}
			if leased, err := spec.leasedIdentityContainers(); err != nil || len(leased) != 0 {
				t.Fatalf("leasedIdentityContainers = %v, %v; want none", leased, err)
			}
			if err := spec.releaseLeasedIdentities(context.Background()); err != nil {
				t.Fatalf("releaseLeasedIdentities: %v", err)
			}
			if !os.IsNotExist(statErr) {
				t.Fatalf("file pool state was touched in a parent-managed run: %v", statErr)
			}
			if _, err := os.Stat(msiPoolStateFilePath()); !os.IsNotExist(err) {
				t.Fatalf("file pool state was created by lease, debug or release in a parent-managed run: %v", err)
			}
		})
	}
}
