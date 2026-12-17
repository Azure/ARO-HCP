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

package azureresourcesapihelpers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"k8s.io/utils/ptr"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeploymentstacks/v2"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

func TestDeploymentStackDesireSpecHash(t *testing.T) {
	target, err := azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Resources/deploymentStacks/stack")
	require.NoError(t, err)
	spec := azureresourcesapi.DeploymentStackDesireSpec{
		TargetResourceID: target,
		Authentication:   azureresourcesapi.DeploymentStackDesireAuthentication{Type: azureresourcesapi.DeploymentStackDesireAuthenticationTypeFPA},
		Action:           azureresourcesapi.DeploymentStackDesireActionTypeApply,
		Stack: &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{
			Template: map[string]any{"b": float64(42), "a": []any{float64(1), float64(2)}},
		}},
	}
	hash, err := DeploymentStackDesireSpecHash(spec)
	require.NoError(t, err)
	require.Len(t, hash, 64)
	for _, stack := range []string{
		` { "properties": { "template": { "a": [1, 2], "b": 42 } } } `,
		`{"properties":{"template":{"a":[1,2],"\u0062":42}}}`,
	} {
		other := *spec.DeepCopy()
		require.NoError(t, json.Unmarshal([]byte(stack), &other.Stack))
		actual, err := DeploymentStackDesireSpecHash(other)
		require.NoError(t, err)
		require.Equal(t, hash, actual, "object order, whitespace and string escaping must not affect the hash")
	}
	for name, mutate := range map[string]func(*azureresourcesapi.DeploymentStackDesireSpec){
		"array order": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Stack.Properties.Template.(map[string]any)["a"] = []any{float64(2), float64(1)}
		},
		"template": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Stack.Properties.Template.(map[string]any)["b"] = float64(43)
		},
		"delete policy": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Stack.Properties.ActionOnUnmanage = &armdeploymentstacks.ActionOnUnmanage{Resources: ptr.To(armdeploymentstacks.UnmanageActionResourceModeDelete)}
		},
		"bypass out of sync": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Stack.Properties.BypassStackOutOfSyncError = ptr.To(true)
		},
		"target": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.TargetResourceID, _ = azcorearm.ParseResourceID(target.String() + "-other")
		},
		"action": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Action = azureresourcesapi.DeploymentStackDesireActionTypeDelete
		},
		"authentication type": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Authentication.Type = azureresourcesapi.DeploymentStackDesireAuthenticationTypeSMI
		},
		"tenant": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Authentication.FirstPartyApplication = &azureresourcesapi.DeploymentStackDesireAuthenticationFirstPartyApplication{TenantID: "tenant"}
		},
		"SMI": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Authentication.ServiceManagedIdentity = &azureresourcesapi.DeploymentStackDesireAuthenticationServiceManagedIdentity{ServiceManagedIdentityResourceID: metadataapi.Must(azcorearm.ParseResourceID("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/smi"))}
		},
		"identity URL": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.Authentication.ServiceManagedIdentity = &azureresourcesapi.DeploymentStackDesireAuthenticationServiceManagedIdentity{ClusterIdentityURL: "https://identity.example.com"}
		},
		"interval": func(spec *azureresourcesapi.DeploymentStackDesireSpec) {
			spec.ReconcileInterval.Duration = 6 * time.Hour
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := spec.DeepCopy()
			mutate(other)
			actual, err := DeploymentStackDesireSpecHash(*other)
			require.NoError(t, err)
			require.NotEqual(t, hash, actual, "the whole spec must contribute to the hash")
		})
	}
	spec.Stack.Properties.Template = map[string]any{"number": json.Number("9007199254740993")}
	hash, err = DeploymentStackDesireSpecHash(spec)
	require.NoError(t, err)
	spec.Stack.Properties.Template = map[string]any{"number": json.Number("9007199254740992")}
	otherHash, err := DeploymentStackDesireSpecHash(spec)
	require.NoError(t, err)
	require.NotEqual(t, hash, otherHash, "canonicalization must retain the numbers marshaled by the SDK")
	spec.Stack.Properties.Template = make(chan int)
	_, err = DeploymentStackDesireSpecHash(spec)
	require.Error(t, err, "non-JSON SDK data must fail hashing")
}

func TestEffectiveReconcileBehavior(t *testing.T) {
	const (
		unrestricted = azureresourcesapi.DeploymentStackDesireReconcileBehaviorUnrestricted
		applyBlocked = azureresourcesapi.DeploymentStackDesireReconcileBehaviorApplyBlocked
		observeOnly  = azureresourcesapi.DeploymentStackDesireReconcileBehaviorObserveOnly
		suspended    = azureresourcesapi.DeploymentStackDesireReconcileBehaviorSuspended
	)
	for _, test := range []struct {
		name     string
		producer azureresourcesapi.DeploymentStackDesireReconcileBehavior
		admin    *azureresourcesapi.DeploymentStackDesireReconcileBehavior
		want     azureresourcesapi.DeploymentStackDesireReconcileBehavior
	}{
		{name: "producer unrestricted without admin override", producer: unrestricted, want: unrestricted},
		{name: "producer applyblocked without admin override", producer: applyBlocked, want: applyBlocked},
		{name: "producer observeonly without admin override", producer: observeOnly, want: observeOnly},
		{name: "producer suspended without admin override", producer: suspended, want: suspended},
		{name: "admin restricts unrestricted producer to applyblocked", producer: unrestricted, admin: ptr.To(applyBlocked), want: applyBlocked},
		{name: "admin restricts unrestricted producer to observeonly", producer: unrestricted, admin: ptr.To(observeOnly), want: observeOnly},
		{name: "admin restricts applyblocked producer to suspended", producer: applyBlocked, admin: ptr.To(suspended), want: suspended},
		{name: "admin cannot loosen observeonly producer to unrestricted", producer: observeOnly, admin: ptr.To(unrestricted), want: observeOnly},
		{name: "admin cannot loosen suspended producer to applyblocked", producer: suspended, admin: ptr.To(applyBlocked), want: suspended},
		{name: "equal producer and admin behaviors", producer: observeOnly, admin: ptr.To(observeOnly), want: observeOnly},
		{name: "empty producer behavior is treated as suspended", producer: "", want: suspended},
		{name: "unknown producer behavior is treated as suspended", producer: "Unknown", want: suspended},
		{name: "unknown admin behavior is treated as suspended", producer: unrestricted, admin: ptr.To(azureresourcesapi.DeploymentStackDesireReconcileBehavior("Unknown")), want: suspended},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := azureresourcesapi.DeploymentStackDesireSpec{
				ReconcileBehavior: test.producer,
				AdminOverrides:    azureresourcesapi.DeploymentStackDesireAdminOverrides{ReconcileBehavior: test.admin},
			}
			require.Equal(t, test.want, EffectiveReconcileBehavior(spec), "unexpected effective reconcile behavior")
		})
	}
}

func TestEffectiveBypassStackOutOfSyncError(t *testing.T) {
	withProducer := func(value *bool) *armdeploymentstacks.DeploymentStack {
		return &armdeploymentstacks.DeploymentStack{Properties: &armdeploymentstacks.DeploymentStackProperties{BypassStackOutOfSyncError: value}}
	}
	for _, test := range []struct {
		name  string
		stack *armdeploymentstacks.DeploymentStack
		admin *bool
		want  *bool
	}{
		{name: "neither set", stack: withProducer(nil), want: nil},
		{name: "no stack and no admin override", stack: nil, want: nil},
		{name: "stack without properties and no admin override", stack: &armdeploymentstacks.DeploymentStack{}, want: nil},
		{name: "producer true", stack: withProducer(ptr.To(true)), want: ptr.To(true)},
		{name: "producer false", stack: withProducer(ptr.To(false)), want: ptr.To(false)},
		{name: "admin true over unset producer", stack: withProducer(nil), admin: ptr.To(true), want: ptr.To(true)},
		{name: "admin true without a stack", stack: nil, admin: ptr.To(true), want: ptr.To(true)},
		{name: "admin false over producer true", stack: withProducer(ptr.To(true)), admin: ptr.To(false), want: ptr.To(false)},
		{name: "admin true over producer false", stack: withProducer(ptr.To(false)), admin: ptr.To(true), want: ptr.To(true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := azureresourcesapi.DeploymentStackDesireSpec{
				Stack:          test.stack,
				AdminOverrides: azureresourcesapi.DeploymentStackDesireAdminOverrides{ByPassOutOfSyncError: test.admin},
			}
			got := EffectiveBypassStackOutOfSyncError(spec)
			require.Equal(t, test.want, got, "unexpected effective BypassStackOutOfSyncError")
			if got != nil {
				require.NotSame(t, test.admin, got, "the result must not alias the admin override")
				if test.stack != nil && test.stack.Properties != nil {
					require.NotSame(t, test.stack.Properties.BypassStackOutOfSyncError, got, "the result must not alias the producer value")
				}
			}
		})
	}
}
