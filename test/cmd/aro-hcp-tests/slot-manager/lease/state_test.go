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

package lease

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Azure/ARO-HCP/test/cmd/aro-hcp-tests/slot-manager/catalog"
	"github.com/Azure/ARO-HCP/test/pkg/leaseenv"
)

func TestAssetRequirementsPreserveWireNames(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		wire           string
		requirementKey string
		assetPoolKey   string
		marshal        func(any) ([]byte, error)
		unmarshal      func([]byte, any) error
	}{
		{"yaml", "requirements:\n- asset_pool: bundles\n", "requirements:", "asset_pool: bundles", yaml.Marshal, yaml.Unmarshal},
		{"json", `{"Requirements":[{"AssetPool":"bundles"}]}`, `"Requirements":`, `"AssetPool":"bundles"`, json.Marshal, json.Unmarshal},
	} {
		t.Run(test.name, func(t *testing.T) {
			var slot catalog.ExpandedSlot
			if err := test.unmarshal([]byte(test.wire), &slot); err != nil {
				t.Fatal(err)
			}
			if len(slot.AssetRequirements) != 1 || slot.AssetRequirements[0].AssetPoolName != "bundles" {
				t.Fatalf("state wire keys did not populate renamed fields: %+v", slot.AssetRequirements)
			}
			data, err := test.marshal(slot)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), test.requirementKey) || !strings.Contains(string(data), test.assetPoolKey) {
				t.Fatalf("renamed fields changed wire keys: %s", data)
			}
		})
	}
}

func TestWriteAndLoadAcquiredSlotStateAndEnvFile(t *testing.T) {
	t.Parallel()

	sharedDir := t.TempDir()
	state := resolvedTestState()
	state.RuntimeRegion = "eastus2"
	state.Slot.ResourceType = "aro-hcp-dev-westus3-slot"
	state.Slot.ResourceName = "aro-hcp-dev-westus3-slot-00"
	state.LeasedResourceName = state.Slot.ResourceName
	state.Leases.Primary = Lease{ResourceType: state.Slot.ResourceType, ResourceName: state.Slot.ResourceName}
	state.Slot.Subscriptions.E2E.Name = "ARO HCP E2E Hosted Clusters (EA Subscription)"

	if err := WriteAcquiredSlotState(sharedDir, state); err != nil {
		t.Fatalf("expected state write to succeed: %v", err)
	}
	contract := NewRuntimeContractBuilder()
	if err := AddCoreRuntimeExports(contract, state, "ARO HCP E2E Hosted Clusters (EA Subscription)", "/var/run/aro-hcp-dev"); err != nil {
		t.Fatal(err)
	}
	if err := WriteRuntimeContract(sharedDir, contract); err != nil {
		t.Fatalf("expected env file write to succeed: %v", err)
	}

	loadedState, err := LoadAcquiredSlotState(sharedDir)
	if err != nil {
		t.Fatalf("expected state load to succeed: %v", err)
	}
	if loadedState.Slot.ResourceName != state.Slot.ResourceName {
		t.Fatalf("expected resource name %q, got %q", state.Slot.ResourceName, loadedState.Slot.ResourceName)
	}
	if loadedState.RuntimeRegion != state.RuntimeRegion {
		t.Fatalf("expected runtime region %q, got %q", state.RuntimeRegion, loadedState.RuntimeRegion)
	}

	envFile, err := EnvFile(sharedDir)
	if err != nil {
		t.Fatalf("expected env file path to resolve: %v", err)
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("expected env file read to succeed: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, `export ARO_HCP_E2E_SLOT_NAME='aro-hcp-dev-westus3-slot-00'`) {
		t.Fatalf("expected env file to contain ARO_HCP_E2E_SLOT_NAME export, got %q", content)
	}
	if !strings.Contains(content, `export ARO_HCP_E2E_SLOT_RESOURCE_TYPE='aro-hcp-dev-westus3-slot'`) {
		t.Fatalf("expected env file to contain ARO_HCP_E2E_SLOT_RESOURCE_TYPE export, got %q", content)
	}
	if !strings.Contains(content, `export CUSTOMER_SUBSCRIPTION='ARO HCP E2E Hosted Clusters (EA Subscription)'`) {
		t.Fatalf("expected env file to contain CUSTOMER_SUBSCRIPTION export, got %q", content)
	}
	if !strings.Contains(content, `export CUSTOMER_SUBSCRIPTION_ID='e2e-id'`) {
		t.Fatalf("expected env file to contain CUSTOMER_SUBSCRIPTION_ID export, got %q", content)
	}
	if !strings.Contains(content, `export SELECTED_CLUSTER_PROFILE_DIR='/var/run/aro-hcp-dev'`) {
		t.Fatalf("expected env file to contain SELECTED_CLUSTER_PROFILE_DIR export, got %q", content)
	}
	if !strings.Contains(content, `export SELECTED_LOCATION='eastus2'`) {
		t.Fatalf("expected env file to contain SELECTED_LOCATION export, got %q", content)
	}
	if strings.Contains(content, "ARO_HCP_E2E_SLOT_REGION") {
		t.Fatalf("expected env file to omit ARO_HCP_E2E_SLOT_REGION export, got %q", content)
	}
	if strings.Contains(content, "ARO_HCP_E2E_SLOT_SUBSCRIPTION") {
		t.Fatalf("expected env file to omit ARO_HCP_E2E_SLOT_SUBSCRIPTION export, got %q", content)
	}
}

func TestWriteAcquiredSlotStateAndRuntimeContract(t *testing.T) {
	t.Parallel()

	sharedDir := t.TempDir()
	state := resolvedTestState()
	state.Slot.AssetRequirements = []catalog.AssetRequirement{
		{Kind: catalog.KindInfrastructureIdentities, Allocation: catalog.AllocationLeased, UnitsPerSlot: 1},
	}
	state.Leases.Assets = map[catalog.AssetKind][]Lease{
		catalog.KindInfrastructureIdentities: {{ResourceType: "bundle", ResourceName: "bundle-00"}},
	}
	state.Slot.Assets = catalog.ResolvedAssets{
		InfrastructureIdentities: &catalog.ResolvedInfrastructureIdentities{
			Allocation: catalog.AllocationLeased, ResourceGroups: []string{"bundle-00"}, Identities: []string{"service"},
		},
		E2EIdentities: &catalog.ResolvedE2EIdentitiesAsset{
			ProvisioningRegion: "westus3",
			ResourceGroups:     []string{"identity-rg-00", "identity-rg-01"},
		},
	}

	if err := WriteAcquiredSlotState(sharedDir, state); err != nil {
		t.Fatalf("expected v2 state write to succeed: %v", err)
	}
	contract := NewRuntimeContractBuilder()
	if err := AddCoreRuntimeExports(contract, state, "dev-e2e", "/var/run/aro-hcp-dev"); err != nil {
		t.Fatal(err)
	}
	if err := WriteRuntimeContract(sharedDir, contract); err != nil {
		t.Fatalf("expected v2 runtime contract write to succeed: %v", err)
	}
	envPath, err := EnvFile(sharedDir)
	if err != nil {
		t.Fatalf("expected runtime contract path resolution to succeed: %v", err)
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("expected runtime contract read to succeed: %v", err)
	}
	content := string(data)
	for _, expected := range []string{
		"export ARO_HCP_DEPLOY_ENV='ci01'",
		"export INFRA_SUBSCRIPTION_ID='infra-id'",
	} {
		if !strings.Contains(content, expected) {
			t.Fatalf("expected runtime contract to contain %q, got %q", expected, content)
		}
	}
}

func TestRuntimeContractRejectsExportCollisions(t *testing.T) {
	t.Parallel()

	for _, owner := range []string{"core", "asset"} {
		contract := NewRuntimeContractBuilder()
		if err := contract.Add("core", "SHARED_VALUE", "one"); err != nil {
			t.Fatalf("expected first export to succeed: %v", err)
		}
		if err := contract.Add(owner, "SHARED_VALUE", "two"); err == nil || !strings.Contains(err.Error(), "already owned") {
			t.Fatalf("expected export collision for owner %q, got %v", owner, err)
		}
	}
}

func TestE2EOnlyStateAndRuntimeOmitInfrastructure(t *testing.T) {
	t.Parallel()
	for _, infrastructure := range []catalog.ResolvedSubscription{{}, {Name: "unused", ID: "unused-id"}} {
		state := resolvedTestState()
		state.Slot.Subscriptions.Infrastructure = infrastructure
		state.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
		state.Slot.IdentityContainerPrefix = "identities-00"
		state.Slot.IdentityContainerCount = 1
		state.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
			Allocation: catalog.AllocationDedicated, ResourceGroups: []string{"identities-00-00"},
		}
		if err := state.ValidateForPublication(); err != nil {
			t.Fatalf("E2E-only state required infrastructure: %v", err)
		}
		contract := NewRuntimeContractBuilder()
		if err := AddCoreRuntimeExports(contract, state, "dev-e2e", "profile"); err != nil {
			t.Fatal(err)
		}
		if data := contract.MarshalShell(); strings.Contains(string(data), leaseenv.InfrastructureSubscriptionID) {
			t.Fatalf("E2E-only runtime contract exported infrastructure: %s", data)
		}
	}
}

func TestAdmittedIdentityContainersPreserveOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		admitted []string
		wantErr  bool
	}{
		{name: "pending admission"},
		{name: "safe subset", admitted: []string{"identities-00-00", "identities-00-02"}},
		{name: "foreign container", admitted: []string{"other"}, wantErr: true},
		{name: "duplicate container", admitted: []string{"identities-00-00", "identities-00-00"}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := resolvedTestState()
			state.Slot.IdentityContainerPrefix = "identities-00"
			state.Slot.IdentityContainerCount = 3
			state.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
			owned := []string{"identities-00-00", "identities-00-01", "identities-00-02"}
			state.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{Allocation: catalog.AllocationDedicated, ResourceGroups: owned}
			state.AdmittedIdentityContainers = test.admitted
			if err := state.ValidateForAdmission(); (err != nil) != test.wantErr {
				t.Fatalf("validation error=%v, want error=%t", err, test.wantErr)
			}
			dir := t.TempDir()
			if err := WriteAcquiredSlotState(dir, state); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadAcquiredSlotState(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.Slot.IdentityContainerNames(), owned) || !reflect.DeepEqual(loaded.AdmittedIdentityContainers, test.admitted) || !reflect.DeepEqual(loaded.Leases, state.Leases) {
				t.Fatalf("ownership or admitted subset changed after persistence: %+v", loaded)
			}
			if err := loaded.ValidateForRelease(); err != nil {
				t.Fatalf("admission eligibility must not prevent lease release: %v", err)
			}
		})
	}
}

func TestRuntimeContractShellIdentifiers(t *testing.T) {
	t.Parallel()
	add := NewRuntimeContractBuilder().Add
	for _, key := range []string{"NAME", "_name", "Name_01"} {
		if err := add("asset", key, "value"); err != nil {
			t.Errorf("valid identifier %q rejected: %v", key, err)
		}
	}
	// Test the validator directly; never execute the rejected shell syntax.
	for _, key := range []string{"", "0NAME", " NAME", "NAME ", "A-B", "A.B", "A;B", "A$(id)", "A`id`", "A/B", "A\\B", "A(B)", "A[0]", "A|B", "A&B", "A\nB", "é", "NAME=value"} {
		if err := add("asset", key, "value"); err == nil {
			t.Errorf("unsafe identifier %q accepted", key)
		}
	}
	if err := add(" \t", "EMPTY_OWNER", "value"); err == nil {
		t.Error("empty export owner accepted")
	}
	contract := NewRuntimeContractBuilder()
	value := "one'$(printf unsafe)`printf unsafe`\nsecond line"
	if err := contract.Add("asset", "VALUE", value); err != nil {
		t.Fatal(err)
	}
	sharedDir := t.TempDir()
	if err := WriteRuntimeContract(sharedDir, contract); err != nil {
		t.Fatal(err)
	}
	envFile, err := EnvFile(sharedDir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `VALUE=stale; . "$1"; sh -c 'printf "%s" "$VALUE"'`, "sh", envFile)
	output, err := cmd.CombinedOutput()
	if err != nil || string(output) != value {
		t.Fatalf("shell value was not safely exported: %q, %v", output, err)
	}
}

func TestAcquiredSlotStateRejectsInvalidJournals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*AcquiredSlotState)
		want   string
	}{
		{"unsupported version", func(s *AcquiredSlotState) { s.Version = 3 }, "unsupported slot state version"},
		{"missing primary", func(s *AcquiredSlotState) { s.Leases.Primary = Lease{} }, "empty primary lease"},
		{"blank primary", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceName = " " }, "empty primary lease"},
		{"padded primary", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceName = " slot-00 " }, "leading or trailing whitespace"},
		{"missing type", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceType = "" }, "incomplete lease"},
		{"blank type", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceType = " " }, "incomplete lease"},
		{"invalid return state", func(s *AcquiredSlotState) { s.Leases.Primary.ReturnState = "invalid" }, "invalid return state"},
		{"incomplete asset", func(s *AcquiredSlotState) {
			s.Leases.Assets = map[catalog.AssetKind][]Lease{"unknown-kind": {{ResourceType: "bundle", ResourceName: " "}}}
		}, "incomplete lease"},
		{"padded asset", func(s *AcquiredSlotState) {
			s.Leases.Assets = map[catalog.AssetKind][]Lease{"unknown-kind": {{ResourceType: "bundle", ResourceName: " bundle-00 "}}}
		}, "leading or trailing whitespace"},
		{"duplicate lease", func(s *AcquiredSlotState) {
			s.Leases.Assets = map[catalog.AssetKind][]Lease{"unknown-kind": {s.Leases.Primary}}
		}, "duplicate lease"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := resolvedTestState()
			tc.mutate(state)
			for _, validate := range []func() error{state.ValidateForAdmission, state.ValidateForPublication, state.ValidateForRelease} {
				if err := validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected error %q, got %v", tc.want, err)
				}
			}
			if err := WriteAcquiredSlotState(t.TempDir(), state); err == nil {
				t.Fatal("invalid journal must not be persisted")
			}
		})
	}
	dir := t.TempDir()
	stateFile, err := SlotStateFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, []byte("version: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAcquiredSlotState(dir); err == nil || !strings.Contains(err.Error(), "unsupported slot state version") {
		t.Fatalf("load must reject unsupported journal versions: %v", err)
	}
}

func resolvedTestState() *AcquiredSlotState {
	return &AcquiredSlotState{
		Version:            acquiredSlotStateVersion,
		DeployEnvironment:  "ci01",
		RuntimeRegion:      "centralus",
		LeasedResourceName: "slot-00",
		Leases:             LeaseSet{Primary: Lease{ResourceType: "slot", ResourceName: "slot-00"}},
		Slot: catalog.ExpandedSlot{
			Environment:       "dev",
			PoolName:          "shard0",
			DeployEnvironment: "ci01",
			ResourceType:      "slot",
			ResourceName:      "slot-00",
			Subscriptions: catalog.ResolvedSubscriptions{
				E2E:            catalog.ResolvedSubscription{Name: "dev-e2e", ID: "e2e-id"},
				Infrastructure: catalog.ResolvedSubscription{Name: "dev-infra", ID: "infra-id"},
			},
		},
	}
}

func TestInfrastructureRuntimeMatchesJournal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*AcquiredSlotState)
		want   string
	}{
		{"reordered groups", func(s *AcquiredSlotState) {
			s.Slot.Assets.InfrastructureIdentities.ResourceGroups = []string{"bundle-01", "bundle-00"}
		}, ""},
		{"wrong resolved allocation", func(s *AcquiredSlotState) {
			s.Slot.Assets.InfrastructureIdentities.Allocation = catalog.AllocationDedicated
		}, "requires leased allocation"},
		{"wrong demanded allocation", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements[0].Allocation = catalog.AllocationDedicated
		}, "requires leased allocation"},
		{"foreign group", func(s *AcquiredSlotState) {
			s.Slot.Assets.InfrastructureIdentities.ResourceGroups[0] = "foreign-00"
		}, "does not match acquired leases"},
		{"duplicate group", func(s *AcquiredSlotState) {
			s.Slot.Assets.InfrastructureIdentities.ResourceGroups[1] = "bundle-00"
		}, "does not match acquired leases"},
		{"missing journal", func(s *AcquiredSlotState) {
			s.Leases.Assets = nil
		}, "does not match acquired leases"},
		{"zero demand", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements[0].UnitsPerSlot = 0
			s.Slot.Assets.InfrastructureIdentities.ResourceGroups = nil
			s.Leases.Assets = nil
		}, "unresolved demanded asset"},
		{"extra lease", func(s *AcquiredSlotState) {
			s.Leases.Assets[catalog.KindInfrastructureIdentities] = append(s.Leases.Assets[catalog.KindInfrastructureIdentities], Lease{ResourceType: "bundle", ResourceName: "bundle-02"})
		}, "does not match acquired leases"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := resolvedTestState()
			state.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindInfrastructureIdentities, Allocation: catalog.AllocationLeased, UnitsPerSlot: 2}}
			state.Slot.Assets.InfrastructureIdentities = &catalog.ResolvedInfrastructureIdentities{
				Allocation: catalog.AllocationLeased, ResourceGroups: []string{"bundle-00", "bundle-01"}, Identities: []string{"service"},
			}
			state.Leases.Assets = map[catalog.AssetKind][]Lease{catalog.KindInfrastructureIdentities: {
				{ResourceType: "bundle", ResourceName: "bundle-00"},
				{ResourceType: "bundle", ResourceName: "bundle-01"},
			}}
			tc.mutate(state)
			if err := state.ValidateForRelease(); err != nil {
				t.Fatalf("resolved asset mismatch must not prevent release: %v", err)
			}
			admissionErr := state.ValidateForAdmission()
			if tc.want == "" && admissionErr != nil || tc.want != "" && (admissionErr == nil || !strings.Contains(admissionErr.Error(), tc.want)) {
				t.Fatalf("expected pre-admission validation %q, got %v", tc.want, admissionErr)
			}
			err := AddCoreRuntimeExports(NewRuntimeContractBuilder(), state, "dev-e2e", "profile")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("matching journal and resolved groups rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected runtime rejection containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAcquiredSlotStateSeparatesJournalAndRuntimeValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*AcquiredSlotState)
		want   string
	}{
		{"partial journal", func(s *AcquiredSlotState) { s.Slot = catalog.ExpandedSlot{} }, "empty slot environment"},
		{"deploy environment", func(s *AcquiredSlotState) { s.DeployEnvironment = " " }, "empty deploy_environment"},
		{"runtime region", func(s *AcquiredSlotState) { s.RuntimeRegion = " " }, "empty runtime_region"},
		{"runtime region is not inferred from provisioning region", func(s *AcquiredSlotState) {
			s.RuntimeRegion = ""
			s.Slot.Region = "westus3"
		}, "empty runtime_region"},
		{"slot environment", func(s *AcquiredSlotState) { s.Slot.Environment = " " }, "empty slot environment"},
		{"slot type", func(s *AcquiredSlotState) { s.Slot.ResourceType = " " }, "empty slot resource_type"},
		{"slot name", func(s *AcquiredSlotState) { s.Slot.ResourceName = " " }, "empty slot resource_name"},
		{"leased name", func(s *AcquiredSlotState) { s.LeasedResourceName = " " }, "empty leased_resource_name"},
		{"pool name", func(s *AcquiredSlotState) { s.Slot.PoolName = " " }, "empty slot pool_name"},
		{"slot deploy environment", func(s *AcquiredSlotState) { s.Slot.DeployEnvironment = " " }, "empty slot deploy_environment"},
		{"deploy mismatch", func(s *AcquiredSlotState) { s.Slot.DeployEnvironment = "ci02" }, "deploy_environment does not match"},
		{"journal name mismatch", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceName = "slot-01" }, "primary lease name does not match"},
		{"leased name mismatch", func(s *AcquiredSlotState) { s.LeasedResourceName = "slot-01" }, "primary lease name does not match"},
		{"journal type mismatch", func(s *AcquiredSlotState) { s.Leases.Primary.ResourceType = "other" }, "primary lease type does not match"},
		{"e2e name", func(s *AcquiredSlotState) { s.Slot.Subscriptions.E2E.Name = " " }, "unresolved E2E subscription"},
		{"e2e ID", func(s *AcquiredSlotState) { s.Slot.Subscriptions.E2E.ID = " " }, "unresolved E2E subscription"},
		{"infra name", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindInfrastructureIdentities}}
			s.Slot.Subscriptions.Infrastructure.Name = " "
		}, "unresolved infrastructure subscription"},
		{"infra ID", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindInfrastructureIdentities}}
			s.Slot.Subscriptions.Infrastructure.ID = " "
		}, "unresolved infrastructure subscription"},
		{"primary returning", func(s *AcquiredSlotState) { s.Leases.Primary.ReturnState = "returning" }, "primary lease is no longer held"},
		{"primary returned", func(s *AcquiredSlotState) { s.Leases.Primary.ReturnState = "returned" }, "primary lease is no longer held"},
		{"asset returning", func(s *AcquiredSlotState) {
			s.Leases.Assets = map[catalog.AssetKind][]Lease{"unknown-kind": {{ResourceType: "bundle", ResourceName: "bundle-00", ReturnState: "returning"}}}
		}, "asset lease \"bundle-00\" is no longer held"},
		{"asset returned", func(s *AcquiredSlotState) {
			s.Leases.Assets = map[catalog.AssetKind][]Lease{"unknown-kind": {{ResourceType: "bundle", ResourceName: "bundle-00", ReturnState: "returned"}}}
		}, "asset lease \"bundle-00\" is no longer held"},
		{"unresolved assets", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities}}
		}, "unresolved demanded asset"},
		{"truncated dedicated identities", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
			s.Slot.IdentityContainerPrefix, s.Slot.IdentityContainerCount = "identities-00", 2
			s.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
				Allocation: catalog.AllocationDedicated, ResourceGroups: []string{"identities-00-00"},
			}
		}, "does not match dedicated identity containers"},
		{"foreign dedicated identity", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
			s.Slot.IdentityContainerPrefix, s.Slot.IdentityContainerCount = "identities-00", 1
			s.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
				Allocation: catalog.AllocationDedicated, ResourceGroups: []string{"foreign-00-00"},
			}
		}, "does not match dedicated identity containers"},
		{"duplicate dedicated identities", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
			s.Slot.IdentityContainerPrefix, s.Slot.IdentityContainerCount = "identities-00", 2
			s.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
				Allocation: catalog.AllocationDedicated, ResourceGroups: []string{"identities-00-00", "identities-00-00"},
			}
		}, "does not match dedicated identity containers"},
		{"wrong resolved identity allocation", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated}}
			s.Slot.IdentityContainerPrefix, s.Slot.IdentityContainerCount = "identities-00", 1
			s.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
				Allocation: catalog.AllocationLeased, ResourceGroups: []string{"identities-00-00"},
			}
		}, "requires dedicated allocation"},
		{"wrong demanded identity allocation", func(s *AcquiredSlotState) {
			s.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationLeased}}
			s.Slot.IdentityContainerPrefix, s.Slot.IdentityContainerCount = "identities-00", 1
			s.Slot.Assets.E2EIdentities = &catalog.ResolvedE2EIdentitiesAsset{
				Allocation: catalog.AllocationDedicated, ResourceGroups: []string{"identities-00-00"},
			}
		}, "requires dedicated allocation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := resolvedTestState()
			tc.mutate(state)
			if err := state.ValidateForRelease(); err != nil {
				t.Fatalf("runtime failure must not prevent release: %v", err)
			}
			if err := state.ValidateForPublication(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected runtime validation error %q, got %v", tc.want, err)
			}
			if err := state.ValidateForAdmission(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected pre-admission validation error %q, got %v", tc.want, err)
			}
			dir := t.TempDir()
			if err := WriteAcquiredSlotState(dir, state); err != nil {
				t.Fatalf("runtime failure must not prevent journal persistence: %v", err)
			}
			loaded, err := LoadAcquiredSlotState(dir)
			if err != nil || !reflect.DeepEqual(loaded.Leases, state.Leases) {
				t.Fatalf("failed to reload release journal: %+v, %v", loaded, err)
			}
			contract := NewRuntimeContractBuilder()
			if err := AddCoreRuntimeExports(contract, state, "dev-e2e", "profile"); err == nil {
				t.Fatal("invalid runtime state published core exports")
			}
			if data := contract.MarshalShell(); len(data) != 0 {
				t.Fatalf("failed validation partially published core exports: %q", data)
			}
			envFile, err := EnvFile(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(envFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid runtime state created an env file: %v", err)
			}
		})
	}
}

func TestAdmissionDefersOnlyMockResolution(t *testing.T) {
	state := resolvedTestState()
	state.Slot.AssetRequirements = append(state.Slot.AssetRequirements, catalog.AssetRequirement{Kind: catalog.KindMockIdentities, Allocation: catalog.AllocationDedicated, UnitsPerSlot: 1})
	if err := state.ValidateForAdmission(); err != nil {
		t.Fatalf("unresolved mock prevented admission: %v", err)
	}
	if err := state.ValidateForPublication(); err == nil {
		t.Fatal("unresolved mock permitted runtime publication")
	}
	state.Slot.AssetRequirements[len(state.Slot.AssetRequirements)-1].Allocation = catalog.AllocationLeased
	if err := state.ValidateForAdmission(); err == nil {
		t.Fatal("invalid mock allocation permitted admission")
	}
}

func TestPublicationRechecksAdmissionMutations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*AcquiredSlotState)
		want   string
	}{
		{"missing bundle", func(state *AcquiredSlotState) { state.Slot.Assets.MockIdentities = nil }, "requires one resolved dedicated bundle"},
		{"foreign slot", func(state *AcquiredSlotState) { state.Slot.Assets.MockIdentities.SlotName = "slot-01" }, "does not match slot customer subscription"},
		{"foreign subscription", func(state *AcquiredSlotState) {
			state.Slot.Assets.MockIdentities.SubscriptionID = "00000000-0000-0000-0000-000000000008"
		}, "does not match slot customer subscription"},
		{"duplicate principal", func(state *AcquiredSlotState) {
			state.Slot.Assets.MockIdentities.Backend = state.Slot.Assets.MockIdentities.MSI
		}, "distinct nonzero"},
		{"returning lease", func(state *AcquiredSlotState) { state.Leases.Primary.ReturnState = "returning" }, "no longer held"},
		{"unresolved subscription", func(state *AcquiredSlotState) { state.Slot.Subscriptions.E2E.ID = "" }, "unresolved E2E subscription"},
		{"unresolved nonmock", func(state *AcquiredSlotState) {
			state.Slot.AssetRequirements = append(state.Slot.AssetRequirements, catalog.AssetRequirement{Kind: catalog.KindE2EIdentities, Allocation: catalog.AllocationDedicated})
		}, "unresolved demanded asset"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := resolvedTestState()
			state.Slot.Subscriptions.E2E.ID = "00000000-0000-0000-0000-000000000007"
			state.Slot.AssetRequirements = []catalog.AssetRequirement{{Kind: catalog.KindMockIdentities, Allocation: catalog.AllocationDedicated, UnitsPerSlot: 1}}
			if err := state.ValidateForAdmission(); err != nil {
				t.Fatalf("valid pre-admission state rejected: %v", err)
			}
			state.Slot.Assets.MockIdentities = &leaseenv.MockIdentityBundlePayload{
				SlotName: state.Slot.ResourceName, SubscriptionID: state.Slot.Subscriptions.E2E.ID,
				MSI:             leaseenv.MockPrincipal{ClientID: "00000000-0000-0000-0000-000000000001", PrincipalID: "00000000-0000-0000-0000-000000000002", CertificateName: "msi"},
				Backend:         leaseenv.MockPrincipal{ClientID: "00000000-0000-0000-0000-000000000003", PrincipalID: "00000000-0000-0000-0000-000000000004", CertificateName: "backend"},
				ClustersService: leaseenv.MockPrincipal{ClientID: "00000000-0000-0000-0000-000000000005", PrincipalID: "00000000-0000-0000-0000-000000000006", CertificateName: "cs"},
			}
			if err := state.ValidateForPublication(); err != nil {
				t.Fatalf("complete state rejected: %v", err)
			}
			test.mutate(state)
			if err := state.ValidateForPublication(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("post-admission mutation should fail with %q: %v", test.want, err)
			}
			contract := NewRuntimeContractBuilder()
			if err := AddCoreRuntimeExports(contract, state, "dev-e2e", "profile"); err == nil || len(contract.MarshalShell()) != 0 {
				t.Fatalf("invalid post-admission state exposed exports: %v", err)
			}
			if err := WriteAcquiredSlotState(t.TempDir(), state); err != nil {
				t.Fatalf("post-admission mutation prevented journal persistence: %v", err)
			}
		})
	}
}

func TestAcquiredSlotStateValidationVersions(t *testing.T) {
	t.Parallel()
	for _, version := range []int{-1, 0, 1, 3} {
		state := resolvedTestState()
		state.Version = version
		for _, validate := range []func() error{state.ValidateForAdmission, state.ValidateForPublication, state.ValidateForRelease} {
			if err := validate(); err == nil || !strings.Contains(err.Error(), "unsupported slot state version") {
				t.Fatalf("version %d was not rejected: %v", version, err)
			}
		}
	}
	var state *AcquiredSlotState
	if state.ValidateForAdmission() == nil || state.ValidateForPublication() == nil || state.ValidateForRelease() == nil {
		t.Fatal("nil state must fail all phase validators")
	}
}

func TestRuntimePublicationValidatesInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		customer string
		profile  string
		want     string
	}{
		{" ", "profile", "customer subscription is empty"},
		{"dev-e2e", " ", "selected cluster profile dir is empty"},
		{"other-e2e", "profile", "customer subscription does not match"},
	} {
		state := resolvedTestState()
		err := AddCoreRuntimeExports(NewRuntimeContractBuilder(), state, tc.customer, tc.profile)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected publication error %q, got %v", tc.want, err)
		}
	}
	if err := AddCoreRuntimeExports(NewRuntimeContractBuilder(), nil, "dev-e2e", "profile"); err == nil {
		t.Fatal("nil state must fail publication without panicking")
	}
	state := resolvedTestState()
	state.Slot.Subscriptions.E2E.ID = " "
	contract := NewRuntimeContractBuilder()
	if err := AddCoreRuntimeExports(contract, state, "dev-e2e", "profile"); err == nil {
		t.Fatal("expected publication to reject an unresolved customer subscription ID")
	}
	if exports := contract.MarshalShell(); strings.Contains(string(exports), leaseenv.CustomerSubscriptionID) {
		t.Fatalf("expected no %s export without a resolved subscription ID, got %q", leaseenv.CustomerSubscriptionID, exports)
	}
}
