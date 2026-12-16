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

package slotmanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/assets"
	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/lease"
	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
)

const lifecycleCatalog = `version: 2
asset_pools:
- name: bundles
  kind: infrastructure_identities
  boskos_resource_type: bundle-type
  resource_name_prefix: bundle
environments:
  dev:
    deployment_environment: {name: ci01, infrastructure_subscription: dev-infra}
    pools:
    - name: shard0
      region: westus3
      region_mode: runtime-selected
      slot_count: 1
      subscriptions: {e2e: dev-e2e}
      slot_assets:
        e2e_identities:
          allocation: dedicated
          resource_group_prefix: identities
          resource_group_count: 1
        infrastructure_identities:
          allocation: leased
          asset_pool: bundles
          units_per_slot: 2
  other:
    deployment_environment: {name: other-ci, infrastructure_subscription: dev-infra}
    pools:
    - name: shard1
      region: centralus
      region_mode: runtime-selected
      slot_count: 3
      subscriptions: {e2e: other-e2e}
      slot_assets:
        e2e_identities:
          allocation: dedicated
          resource_group_prefix: other-identities
          resource_group_count: 1
        infrastructure_identities:
          allocation: leased
          asset_pool: bundles
`

type lifecycleHandler struct {
	kind             catalog.AssetKind
	calls            *[]string
	fail             string
	before           func(string, assets.LeaseRequest)
	admit            func(context.Context) error
	assetInventories *[]catalog.AssetInventory
	poolRequests     *[]assets.PoolRequest
	// setting is bound to the "setting" option to observe --asset-admission-option.
	setting int
}

func (h *lifecycleHandler) Kind() assets.Kind { return h.kind }
func (h *lifecycleHandler) AttachOptions(flags *pflag.FlagSet) {
	flags.IntVar(&h.setting, "setting", 0, "test option")
}
func (h *lifecycleHandler) Declared(pool catalog.Pool) bool {
	for _, assetRequirement := range pool.Requirements() {
		if assetRequirement.Kind == h.kind {
			return true
		}
	}
	return false
}
func (h *lifecycleHandler) call(phase string, request assets.LeaseRequest) error {
	*h.calls = append(*h.calls, phase+":"+string(h.kind))
	if h.before != nil {
		h.before(phase, request)
	}
	if h.fail == phase {
		return fmt.Errorf("fake %s failed", phase)
	}
	return nil
}
func (h *lifecycleHandler) AcquireLease(_ context.Context, request assets.LeaseRequest) error {
	if err := h.call("resolve", request); err != nil {
		return err
	}
	if h.kind == catalog.KindInfrastructureIdentities {
		resolved := &catalog.ResolvedInfrastructureIdentities{Allocation: catalog.AllocationLeased, Identities: []string{"fake-service", "fake-management"}}
		for _, lease := range request.AcquiredSlotState.Leases.Assets[h.kind] {
			resolved.ResourceGroups = append(resolved.ResourceGroups, lease.ResourceName)
		}
		request.AcquiredSlotState.Slot.Assets.InfrastructureIdentities = resolved
	}
	return nil
}
func (h *lifecycleHandler) ReleaseLease(ctx context.Context, request assets.LeaseRequest) error {
	*h.calls = append(*h.calls, "release:"+string(h.kind))
	return request.LeaseJournal.ReleaseAsset(ctx, h.kind)
}
func (h *lifecycleHandler) ApplyPools(_ context.Context, request assets.PoolRequest) error {
	*h.calls = append(*h.calls, "apply:"+string(h.kind))
	if h.assetInventories != nil {
		*h.assetInventories = request.AssetInventories
	}
	if h.poolRequests != nil {
		*h.poolRequests = append(*h.poolRequests, request)
	}
	return nil
}
func (h *lifecycleHandler) ValidatePools(ctx context.Context, request assets.PoolRequest) error {
	return h.ApplyPools(ctx, request)
}
func (h *lifecycleHandler) AdmitLease(ctx context.Context, request assets.LeaseRequest) error {
	if request.SkipAdmissionCleanup {
		return nil
	}
	if h.admit != nil {
		if err := h.admit(ctx); err != nil {
			return err
		}
	}
	return h.call("admit", request)
}
func (h *lifecycleHandler) PublishLease(_ context.Context, request assets.LeaseRequest, contract *lease.RuntimeContractBuilder) error {
	if err := h.call("publish", request); err != nil {
		return err
	}
	return contract.Add(string(h.kind), "FAKE_"+string(h.kind), "ready")
}

func lifecycleOptions(t *testing.T, slotCatalog, server string, registry *assets.Registry) *RawAcquireOptions {
	t.Helper()
	return &RawAcquireOptions{
		ClusterProfileDir:   writeAcquireTestClusterProfile(t, "dev-e2e"),
		Environment:         "dev",
		SharedDir:           t.TempDir(),
		CatalogPath:         writeAcquireTestCatalogFromYAML(t, slotCatalog),
		LeaseProxyServerURL: server,
		LeaseProxyTimeout:   100 * time.Millisecond,
		MaxWaitForLease:     0,
		LeaseWaitInterval:   time.Millisecond,
		AssetRegistry:       registry,
		ResolveSubscriptions: func(context.Context, string, string, string, string) (catalog.ResolvedSubscriptions, error) {
			return catalog.ResolvedSubscriptions{
				E2E:            catalog.ResolvedSubscription{Name: "dev-e2e", ID: "e2e-id"},
				Infrastructure: catalog.ResolvedSubscription{Name: "dev-infra", ID: "infra-id"},
			}, nil
		},
		// SetupAzureGlobalLogger is a no-op in tests, so the path is never read or
		// written. It only needs to satisfy Validate's non-empty requirement.
		AzureGlobalLoggerLogPath: "azure-global-logger-test.log",
		SetupAzureGlobalLogger:   noopSetupAzureGlobalLogger,
	}
}

func TestAdmissionPopulatesDedicatedBundleBeforePublication(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprintf("later-asset-fails-%t", failure), func(t *testing.T) {
			calls := []string{}
			e2e := &lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls}
			mock := &lifecycleHandler{kind: catalog.KindMockIdentities, calls: &calls}
			infra := &lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls}
			if failure {
				infra.fail = "admit"
			}
			registry, err := assets.NewRegistry(e2e, mock, infra)
			if err != nil {
				t.Fatal(err)
			}
			server, _, _ := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
				"aro-hcp-dev-shard0-slot": {successAcquireReply("aro-hcp-dev-shard0-slot-00")},
				"bundle-type":             {successAcquireReply("bundle-04"), successAcquireReply("bundle-01")},
			})
			defer server.Close()
			slotCatalog := strings.Replace(lifecycleCatalog, "      slot_assets:\n", "      slot_assets:\n        mock_identities: {allocation: dedicated}\n", 1)
			options := lifecycleOptions(t, slotCatalog, server.URL, registry)
			resolve := options.ResolveSubscriptions
			options.ResolveSubscriptions = func(ctx context.Context, profile, deploy, e2e, infra string) (catalog.ResolvedSubscriptions, error) {
				subscriptions, err := resolve(ctx, profile, deploy, e2e, infra)
				subscriptions.E2E.ID = "11111111-1111-1111-1111-111111111111"
				return subscriptions, err
			}
			admissions := 0
			mock.before = func(phase string, request assets.LeaseRequest) {
				if phase != "admit" {
					return
				}
				admissions++
				state := request.AcquiredSlotState
				if state.Slot.Assets.MockIdentities != nil {
					t.Fatal("mock identities resolved before admission")
				}
				principal := func(name string) leaseenv.MockPrincipal {
					return leaseenv.MockPrincipal{ClientID: uuid.NewString(), PrincipalID: uuid.NewString(), CertificateName: name}
				}
				state.Slot.Assets.MockIdentities = &leaseenv.MockIdentityBundlePayload{SlotName: state.Slot.ResourceName, SubscriptionID: state.Slot.Subscriptions.E2E.ID, MSI: principal("msi"), Backend: principal("backend"), ClustersService: principal("cs")}
			}
			err = Acquire(t.Context(), options)
			if (err != nil) != failure || admissions != 1 {
				t.Fatalf("acquisition error=%v, admission count=%d", err, admissions)
			}
			env, _ := lease.EnvFile(options.SharedDir)
			if failure {
				if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("published despite another asset failing admission")
				}
				return
			}
			state, err := lease.LoadAcquiredSlotState(options.SharedDir)
			if err != nil || state.Slot.Assets.MockIdentities == nil {
				t.Fatalf("admitted bundle was not persisted: %v", err)
			}
			if err := state.ValidateForPublication(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(env); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAcquireAssetAdmissionOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		options     []string
		wantSetting int
		wantError   string
	}{
		{name: "none", wantSetting: 0},
		{name: "applied to the named kind only", options: []string{"e2e_identities.setting=7"}, wantSetting: 7},
		{name: "unknown kind", options: []string{"mock_identities.setting=1"}, wantError: "unknown asset kind"},
		{name: "unknown key", options: []string{"e2e_identities.settin=1"}, wantError: "no option \"settin\""},
		{name: "invalid value", options: []string{"e2e_identities.setting=many"}, wantError: "e2e_identities.setting"},
		{name: "malformed", options: []string{"e2e_identities"}, wantError: "<kind>.<key>=<value>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			e2e := &lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls}
			infra := &lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls}
			registry, err := assets.NewRegistry(e2e, infra)
			if err != nil {
				t.Fatal(err)
			}
			server, _, _ := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
				"aro-hcp-dev-shard0-slot": {successAcquireReply("aro-hcp-dev-shard0-slot-00")},
				"bundle-type":             {successAcquireReply("bundle-00"), successAcquireReply("bundle-01")},
			})
			defer server.Close()
			options := lifecycleOptions(t, lifecycleCatalog, server.URL, registry)
			options.AssetAdmissionOptions = tc.options
			err = Acquire(t.Context(), options)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), "--asset-admission-option") || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected option error containing %q, got %v", tc.wantError, err)
				}
				if len(calls) != 0 {
					t.Fatalf("invalid options must fail before leasing, got calls %v", calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e2e.setting != tc.wantSetting || infra.setting != 0 {
				t.Fatalf("expected e2e setting %d and untouched infra setting, got %d and %d", tc.wantSetting, e2e.setting, infra.setting)
			}
		})
	}
}

func TestAcquireAdmissionDeadlineAndRollback(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"default", "extended", "expired", "expired without handler error"} {
		t.Run(scenario, func(t *testing.T) {
			var calls []string
			var firstDeadline time.Time
			wantTimeout := DefaultAdmissionTimeout
			if scenario == "extended" {
				wantTimeout = 30 * time.Minute
			}
			expires := strings.HasPrefix(scenario, "expired")
			if expires {
				wantTimeout = 20 * time.Millisecond
			}
			e2e := &lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls}
			infra := &lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls}
			e2e.admit = func(ctx context.Context) error {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > wantTimeout || (!expires && time.Until(deadline) < wantTimeout-time.Second) {
					t.Fatalf("handler received incorrect deadline: %v, expected budget %v", deadline, wantTimeout)
				}
				firstDeadline = deadline
				return nil
			}
			infra.admit = func(ctx context.Context) error {
				deadline, ok := ctx.Deadline()
				if !ok || !deadline.Equal(firstDeadline) {
					t.Fatal("all handlers must share one admission deadline")
				}
				if expires {
					<-ctx.Done()
					if scenario == "expired" {
						return ctx.Err()
					}
				}
				return nil
			}
			registry, err := assets.NewRegistry(e2e, infra)
			if err != nil {
				t.Fatal(err)
			}
			server, _, released := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
				"aro-hcp-dev-shard0-slot": {successAcquireReply("aro-hcp-dev-shard0-slot-00")},
				"bundle-type":             {successAcquireReply("bundle-00"), successAcquireReply("bundle-01")},
			})
			defer server.Close()
			options := lifecycleOptions(t, lifecycleCatalog, server.URL, registry)
			if scenario != "default" {
				options.AdmissionTimeout = wantTimeout.String()
			}
			err = Acquire(t.Context(), options)
			if expires {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected admission deadline failure, got %v", err)
				}
				for _, call := range calls {
					if strings.HasPrefix(call, "publish:") {
						t.Fatalf("published after expired admission: %v", calls)
					}
				}
				env, _ := lease.EnvFile(options.SharedDir)
				if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("runtime exports exist after timeout: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("successful admission must still publish after cancelling its own context: %v", err)
				}
				if err := Release(t.Context(), &RawReleaseOptions{SharedDir: options.SharedDir, LeaseProxyServerURL: server.URL, LeaseProxyTimeout: time.Second}); err != nil {
					t.Fatal(err)
				}
			}
			if t.Context().Err() != nil || len(*released) != 3 || (*released)[2] != "aro-hcp-dev-shard0-slot-00" {
				t.Fatalf("admission must not cancel its parent or prevent lease return: %v, %v", t.Context().Err(), *released)
			}
		})
	}
}

func TestIndependentAssetLifecycleAndRollback(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"success", "resolve", "admit", "publish", "second acquire", "duplicate secondary", "unexpected name", "malformed secondary", "timeout", "primary state write", "secondary state write", "subscription resolution", "invalid runtime state", "foreign resolved asset", "skip e2e admission", "skip infra admission", "skip both admissions", "unskipped admission fails"} {
		t.Run(scenario, func(t *testing.T) {
			calls := []string{}
			e2e := &lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls}
			infra := &lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls}
			skipE2E := scenario == "skip e2e admission" || scenario == "skip both admissions" || scenario == "unskipped admission fails"
			skipInfra := scenario == "skip infra admission" || scenario == "skip both admissions"
			if skipE2E {
				e2e.fail = "admit"
			}
			if skipInfra || scenario == "unskipped admission fails" {
				infra.fail = "admit"
			}
			if scenario == "resolve" || scenario == "admit" || scenario == "publish" {
				infra.fail = scenario
			}
			registry, err := assets.NewRegistry(
				e2e,
				infra,
			)
			if err != nil {
				t.Fatal(err)
			}
			second := successAcquireReply("bundle-01")
			switch scenario {
			case "second acquire":
				second = leaseProxyReply{statusCode: http.StatusForbidden, body: "denied"}
			case "duplicate secondary":
				second = successAcquireReply("bundle-04")
			case "unexpected name":
				second = successAcquireReply("foreign-90")
			case "malformed secondary":
				second = successAcquireReply(" bundle-01 ")
			case "timeout":
				second = delayedLeaseProxyReply(150*time.Millisecond, unavailableAcquireReply("bundle-type"))
			}
			server, acquired, released := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
				"aro-hcp-dev-shard0-slot": {successAcquireReply("aro-hcp-dev-shard0-slot-00")},
				"bundle-type":             {successAcquireReply("bundle-04"), second},
			})
			defer server.Close()
			options := lifecycleOptions(t, lifecycleCatalog, server.URL, registry)
			command := &cobra.Command{}
			if err := BindAcquireOptions(options, command); err != nil {
				t.Fatal(err)
			}
			var flags []string
			if skipE2E {
				flags = append(flags, "--disable-asset-admission=e2e_identities")
			}
			if skipInfra {
				flags = append(flags, "--disable-asset-admission=infrastructure_identities")
			}
			if err := command.ParseFlags(flags); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			logger := funcr.New(func(_, message string) {
				fmt.Fprintln(&logs, message)
				if strings.Contains(message, "Acquired slot and wrote shared artifacts") {
					env, _ := lease.EnvFile(options.SharedDir)
					if _, err := os.Stat(env); err != nil {
						t.Fatalf("success logged before runtime contract was published: %v", err)
					}
				}
			}, funcr.Options{})
			writes := 0
			options.WriteState = func(dir string, state *lease.AcquiredSlotState) error {
				writes++
				if scenario == "foreign resolved asset" && state.Slot.Assets.InfrastructureIdentities != nil {
					state.Slot.Assets.InfrastructureIdentities.ResourceGroups[0] = "foreign-00"
				}
				if (scenario == "primary state write" && writes == 1) || (scenario == "secondary state write" && len(state.Leases.Assets[catalog.KindInfrastructureIdentities]) == 1) {
					return errors.New("state disk write failed")
				}
				return lease.WriteAcquiredSlotState(dir, state)
			}
			resolve := options.ResolveSubscriptions
			options.ResolveSubscriptions = func(ctx context.Context, profile, deploy, e2e, infra string) (catalog.ResolvedSubscriptions, error) {
				state, err := lease.LoadAcquiredSlotState(options.SharedDir)
				if err != nil || state.Leases.Primary.ResourceName != "aro-hcp-dev-shard0-slot-00" {
					t.Fatalf("primary not persisted before subscription resolution: %+v, %v", state, err)
				}
				if scenario == "subscription resolution" {
					return catalog.ResolvedSubscriptions{}, errors.New("profile binding mismatch")
				}
				if scenario == "invalid runtime state" {
					return catalog.ResolvedSubscriptions{}, nil
				}
				return resolve(ctx, profile, deploy, e2e, infra)
			}
			infra.before = func(phase string, request assets.LeaseRequest) {
				state, err := lease.LoadAcquiredSlotState(options.SharedDir)
				if err != nil {
					t.Fatal(err)
				}
				want := []lease.Lease{{ResourceType: "bundle-type", ResourceName: "bundle-04"}, {ResourceType: "bundle-type", ResourceName: "bundle-01"}}
				if !reflect.DeepEqual(state.Leases.Assets[catalog.KindInfrastructureIdentities], want) {
					t.Fatalf("%s ran without exact secondary names persisted: %+v", phase, state.Leases)
				}
				if phase == "admit" && request.AcquiredSlotState.Slot.Assets.InfrastructureIdentities == nil {
					t.Fatal("admission ran before resolution")
				}
				if phase == "admit" && (!strings.Contains(logs.String(), "Acquired primary slot lease") || !strings.Contains(logs.String(), "Starting asset admission")) {
					t.Fatalf("missing progress logs before admission: %s", logs.String())
				}
				env, _ := lease.EnvFile(options.SharedDir)
				if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("runtime contract was visible before all admission/publication passed")
				}
			}
			err = Acquire(logr.NewContext(context.Background(), logger), options)
			wantSuccess := scenario == "success" || scenario == "skip e2e admission" || scenario == "skip infra admission" || scenario == "skip both admissions"
			if loggedSuccess := strings.Contains(logs.String(), "Acquired slot and wrote shared artifacts"); loggedSuccess != wantSuccess {
				t.Fatalf("success log does not match acquisition outcome: %s; error: %v", logs.String(), err)
			}
			for kind, skipped := range map[catalog.AssetKind]bool{catalog.KindE2EIdentities: skipE2E, catalog.KindInfrastructureIdentities: skipInfra} {
				loggedSkip := false
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "WARNING: asset admission explicitly disabled") && strings.Contains(line, string(kind)) {
						loggedSkip = true
					}
				}
				if loggedSkip != skipped {
					t.Fatalf("admission warning does not match opt-out for %s: %s", kind, logs.String())
				}
			}
			if wantSuccess {
				if err != nil {
					t.Fatalf("acquire failed: %v", err)
				}
				wantCalls := []string{"resolve:e2e_identities", "resolve:infrastructure_identities"}
				if !skipE2E {
					wantCalls = append(wantCalls, "admit:e2e_identities")
				}
				if !skipInfra {
					wantCalls = append(wantCalls, "admit:infrastructure_identities")
				}
				wantCalls = append(wantCalls, "publish:e2e_identities", "publish:infrastructure_identities")
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Fatalf("incorrect admission order: %v", calls)
				}
				env, _ := lease.EnvFile(options.SharedDir)
				data, err := os.ReadFile(env)
				if err != nil || !strings.Contains(string(data), "ARO_HCP_DEPLOY_ENV='ci01'") || !strings.Contains(string(data), "FAKE_infrastructure_identities='ready'") {
					t.Fatalf("incomplete runtime contract: %s, %v", data, err)
				}
				if len(*released) != 0 || len(*acquired) != 3 {
					t.Fatalf("incorrect acquisitions/releases: %v / %v", *acquired, *released)
				}
				if err := Acquire(context.Background(), options); err == nil || !strings.Contains(err.Error(), "already exists") {
					t.Fatalf("second acquisition should not overwrite existing leases: %v", err)
				}
				if err := Release(context.Background(), &RawReleaseOptions{
					SharedDir: options.SharedDir, LeaseProxyServerURL: server.URL, LeaseProxyTimeout: time.Second,
				}); err != nil {
					t.Fatalf("releasing acquired assets: %v", err)
				}
				if want := []string{"bundle-04", "bundle-01", "aro-hcp-dev-shard0-slot-00"}; !reflect.DeepEqual(*released, want) {
					t.Fatalf("release missed acquired assets: got %v want %v", *released, want)
				}
				return
			}
			if err == nil {
				t.Fatal("expected fail-closed acquisition")
			}
			if infra.fail != "" && !strings.Contains(err.Error(), "fake "+infra.fail+" failed") {
				t.Fatalf("expected failure from %s, got %v", infra.fail, err)
			}
			if scenario == "invalid runtime state" || scenario == "foreign resolved asset" {
				wantError := "unresolved E2E subscription"
				if scenario == "foreign resolved asset" {
					wantError = "does not match acquired leases"
				}
				if !strings.Contains(err.Error(), wantError) {
					t.Fatalf("expected runtime validation failure, got %v", err)
				}
				for _, call := range calls {
					if !strings.HasPrefix(call, "resolve:") && !strings.HasPrefix(call, "release:") {
						t.Fatalf("invalid state reached admission: %v", calls)
					}
				}
			}
			wantReleased := []string{"bundle-04", "bundle-01", "aro-hcp-dev-shard0-slot-00"}
			switch scenario {
			case "primary state write", "subscription resolution":
				wantReleased = []string{"aro-hcp-dev-shard0-slot-00"}
			case "second acquire", "duplicate secondary", "malformed secondary", "timeout", "secondary state write":
				wantReleased = []string{"bundle-04", "aro-hcp-dev-shard0-slot-00"}
			case "unexpected name":
				wantReleased[1] = "foreign-90"
			}
			if !reflect.DeepEqual(*released, wantReleased) {
				t.Fatalf("rollback missed acquired leases: got %v want %v; error: %v", *released, wantReleased, err)
			}
			if _, err := lease.LoadAcquiredSlotState(options.SharedDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("successful rollback did not remove state: %v", err)
			}
			envFile, _ := lease.EnvFile(options.SharedDir)
			if _, err := os.Stat(envFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed acquisition published a runtime contract: %v", err)
			}
		})
	}
}

func TestUnsupportedAssetsAndConflictingSelectorsFailBeforeNetwork(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"missing demanded infra binding", "conflicting selector", "unknown admission kind"} {
		t.Run(scenario, func(t *testing.T) {
			server, acquired, _ := newTestLeaseProxyServer(t, nil)
			defer server.Close()
			options := lifecycleOptions(t, lifecycleCatalog, server.URL, nil)
			expected := "deployment_environment.infrastructure_subscription"
			switch scenario {
			case "missing demanded infra binding":
				options.CatalogPath = writeAcquireTestCatalogFromYAML(t, strings.Replace(lifecycleCatalog, "name: ci01, infrastructure_subscription: dev-infra", "name: ci01", 1))
			case "unknown admission kind":
				options.CatalogPath = writeAcquireTestCatalog(t, catalog.RegionModeRuntimeSelected, "westus3")
				options.DisabledAssetAdmission = []string{"e2e-identities"}
				expected = `--disable-asset-admission: unknown asset kind "e2e-identities"`
			case "conflicting selector":
				options.CatalogPath = writeAcquireTestCatalog(t, catalog.RegionModeRuntimeSelected, "westus3")
				options.DeployEnv = "prod"
				expected = "no candidate pool with deploy_env"
			}
			err := Acquire(context.Background(), options)
			if err == nil || !strings.Contains(err.Error(), expected) {
				t.Fatalf("expected selector/handler error %q, got %v", expected, err)
			}
			if len(*acquired) != 0 {
				t.Fatalf("invalid request reached network: %v", *acquired)
			}
		})
	}
}

func TestPoolCommandsPreserveWholeCatalogInventory(t *testing.T) {
	t.Parallel()
	path := writeAcquireTestCatalogFromYAML(t, lifecycleCatalog)
	calls := []string{}
	var assetInventories []catalog.AssetInventory
	registry, err := assets.NewRegistry(
		&lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls},
		&lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls, assetInventories: &assetInventories},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, validate := range []bool{false, true} {
		err := runPoolAssetsCommand(context.Background(), registry, assetCommandOptionsForTest(assetCommandOptions{
			Environment: "dev", SlotCatalog: path, Pools: []string{"shard0"}, Subscriptions: []string{"dev-e2e"},
			AssetKinds: []string{string(catalog.KindInfrastructureIdentities)},
		}), validate)
		if err != nil || len(assetInventories) != 1 || assetInventories[0].Capacity != 5 {
			t.Fatalf("filtered command shrank full demand: %+v, %v", assetInventories, err)
		}
	}
	builtIn, err := newAssetRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if _, found := builtIn.GetHandler(assets.KindInfrastructureIdentities); !found {
		t.Fatal("built-in registry must include the infrastructure identities handler")
	}
}

func TestPoolHandlersReceiveOnlyDeclaredPoolsAndReferencedInventories(t *testing.T) {
	t.Parallel()
	slotCatalog, err := catalog.LoadCatalog(writeAcquireTestCatalogFromYAML(t, lifecycleCatalog))
	if err != nil {
		t.Fatal(err)
	}
	assetInventories, err := slotCatalog.AssetInventories()
	if err != nil {
		t.Fatal(err)
	}
	unrelatedInventory := assetInventories[0]
	unrelatedInventory.AssetPool.Name = "unrelated"
	assetInventories = append(assetInventories, unrelatedInventory)
	calls := []string{}
	var requests []assets.PoolRequest
	registry, err := assets.NewRegistry(
		&lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls, poolRequests: &requests},
		&lifecycleHandler{kind: catalog.KindInfrastructureIdentities, calls: &calls, poolRequests: &requests},
	)
	if err != nil {
		t.Fatal(err)
	}
	pools := append([]catalog.Pool{}, slotCatalog.Environments["dev"].Pools...)
	pools = append(pools, slotCatalog.Environments["other"].Pools...)
	e2eOnly := pools[0]
	e2eOnly.Name = "e2e-only"
	e2eOnly.SlotAssets.InfrastructureIdentities = nil
	pools = append(pools, e2eOnly)
	request := assets.PoolRequest{Pools: pools, AssetInventories: assetInventories, IncludeUnmanaged: true}
	for _, operation := range []func(context.Context, assets.PoolRequest, ...assets.Kind) error{registry.ApplyPools, registry.ValidatePools} {
		requests = nil
		if err := operation(t.Context(), request); err != nil {
			t.Fatal(err)
		}
		if len(requests) != 2 {
			t.Fatalf("expected both declared handlers, got %d requests", len(requests))
		}
		if !reflect.DeepEqual(requests[0].Pools, pools) || len(requests[0].AssetInventories) != 0 {
			t.Fatalf("required dedicated handler missed pools or received leased inventories: %+v", requests[0])
		}
		if !reflect.DeepEqual(requests[1].Pools, pools[:2]) || !reflect.DeepEqual(requests[1].AssetInventories, assetInventories[:1]) {
			t.Fatalf("leased handler lost whole-catalog capacity or received unrelated inventory: %+v", requests[1])
		}
		if !requests[0].IncludeUnmanaged || !requests[1].IncludeUnmanaged || len(request.Pools) != 3 || len(request.AssetInventories) != 2 {
			t.Fatal("handler scoping changed request options or the original request")
		}
	}
}

func TestMissingE2EIdentitiesFailsBeforeAcquisition(t *testing.T) {
	t.Parallel()
	slotCatalog := `version: 2
environments:
  dev:
    deployment_environment: {name: ci01, infrastructure_subscription: dev-infra}
    pools:
    - name: shard0
      region: westus3
      region_mode: runtime-selected
      slot_count: 1
      subscriptions: {e2e: dev-e2e}
`
	server, acquired, released := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
		"aro-hcp-dev-shard0-slot": {successAcquireReply("aro-hcp-dev-shard0-slot-00")},
	})
	defer server.Close()
	options := lifecycleOptions(t, slotCatalog, server.URL, nil)
	options.ResolveSubscriptions = func(context.Context, string, string, string, string) (catalog.ResolvedSubscriptions, error) {
		t.Fatal("invalid catalog reached subscription resolution")
		return catalog.ResolvedSubscriptions{}, nil
	}
	if err := Acquire(context.Background(), options); err == nil || !strings.Contains(err.Error(), "must declare slot_assets.e2e_identities") {
		t.Fatalf("expected missing required E2E identities rejection: %v", err)
	}
	if len(*acquired) != 0 || len(*released) != 0 {
		t.Fatalf("invalid catalog reached lease proxy: %v / %v", *acquired, *released)
	}
	if _, err := lease.LoadAcquiredSlotState(options.SharedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid catalog created acquired state: %v", err)
	}
	path, _ := lease.EnvFile(options.SharedDir)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid catalog published a runtime contract: %v", err)
	}
}

func TestE2EOnlySelectedPoolNeverResolvesInfrastructure(t *testing.T) {
	t.Parallel()
	e2ePool := `    - name: e2e-only
      region: westus3
      region_mode: runtime-selected
      slot_count: 1
      subscriptions: {e2e: dev-e2e}
      slot_assets:
        e2e_identities:
          allocation: dedicated
          resource_group_prefix: e2e-only
          resource_group_count: 1
`
	for _, scenario := range []string{"public", "optional binding", "mixed pools"} {
		t.Run(scenario, func(t *testing.T) {
			slotCatalog := "version: 2\nenvironments:\n  dev:\n    deployment_environment: {name: stg}\n    pools:\n" + e2ePool
			deploy := "stg"
			switch scenario {
			case "optional binding":
				slotCatalog = strings.Replace(slotCatalog, "{name: stg}", "{name: stg, infrastructure_subscription: inaccessible-infra}", 1)
			case "mixed pools":
				deploy = "ci01"
				slotCatalog = strings.Replace(lifecycleCatalog, "    pools:\n", "    pools:\n"+e2ePool, 1)
				slotCatalog = strings.Replace(slotCatalog, "subscriptions: {e2e: dev-e2e}\n      slot_assets:\n        e2e_identities:\n          allocation: dedicated\n          resource_group_prefix: identities", "subscriptions: {e2e: other-consumer}\n      slot_assets:\n        e2e_identities:\n          allocation: dedicated\n          resource_group_prefix: identities", 1)
			}
			calls := []string{}
			registry, err := assets.NewRegistry(&lifecycleHandler{kind: catalog.KindE2EIdentities, calls: &calls})
			if err != nil {
				t.Fatal(err)
			}
			server, acquired, released := newTestLeaseProxyServer(t, map[string][]leaseProxyReply{
				"aro-hcp-dev-e2e-only-slot": {successAcquireReply("aro-hcp-dev-e2e-only-slot-00")},
			})
			defer server.Close()
			options := lifecycleOptions(t, slotCatalog, server.URL, registry)
			options.AllowedSubscriptions = []string{"dev-e2e"}
			resolutions := 0
			options.ResolveSubscriptions = func(_ context.Context, profile, gotDeploy, e2e, infra string) (catalog.ResolvedSubscriptions, error) {
				resolutions++
				if gotDeploy != deploy || profile != options.ClusterProfileDir || e2e != "dev-e2e" || infra != "" {
					t.Fatalf("E2E-only pool passed infrastructure demand or wrong target: %q %q %q %q", profile, gotDeploy, e2e, infra)
				}
				return catalog.ResolvedSubscriptions{E2E: catalog.ResolvedSubscription{Name: e2e, ID: "e2e-id"}}, nil
			}
			if err := Acquire(t.Context(), options); err != nil {
				t.Fatalf("E2E-only acquisition failed: %v", err)
			}
			if resolutions != 1 || len(*acquired) != 1 || len(*released) != 0 {
				t.Fatalf("unexpected resolutions/acquisitions/releases: %d %v %v", resolutions, *acquired, *released)
			}
			state, err := lease.LoadAcquiredSlotState(options.SharedDir)
			if err != nil || state.Slot.Subscriptions.Infrastructure != (catalog.ResolvedSubscription{}) {
				t.Fatalf("E2E-only state retained infrastructure subscription: %+v, %v", state, err)
			}
			if err := state.ValidateForPublication(); err != nil {
				t.Fatalf("E2E-only persisted state is not runtime-ready: %v", err)
			}
			path, _ := lease.EnvFile(options.SharedDir)
			data, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(data), leaseenv.InfrastructureSubscriptionID) || !strings.Contains(string(data), "ARO_HCP_DEPLOY_ENV='"+deploy+"'") || !strings.Contains(string(data), "FAKE_e2e_identities='ready'") {
				t.Fatalf("incorrect E2E-only runtime exports: %s, %v", data, err)
			}
			wantCalls := []string{"resolve:e2e_identities", "admit:e2e_identities", "publish:e2e_identities"}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("E2E-only lifecycle invoked wrong handlers: %v", calls)
			}
		})
	}
}
