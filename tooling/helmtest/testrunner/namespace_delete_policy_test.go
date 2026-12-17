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

package testrunner

import (
	"os"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"

	"sigs.k8s.io/yaml"
)

func TestNamespaceDeletePolicy(t *testing.T) {
	raw, err := os.ReadFile("../../../mgmt-agent/deploy/templates/namespace-delete-policy.yaml")
	require.NoError(t, err)
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	require.NoError(t, yaml.UnmarshalStrict(raw, &policy))
	require.NotNil(t, policy.Spec.FailurePolicy)
	require.Equal(t, admissionregistrationv1.Fail, *policy.Spec.FailurePolicy)
	require.Len(t, policy.Spec.MatchConditions, 1)
	require.NotNil(t, policy.Spec.MatchConstraints)
	require.Len(t, policy.Spec.MatchConstraints.ResourceRules, 1)
	require.Equal(t, "request.userInfo.username == 'system:serviceaccount:{{ .Release.Namespace }}:{{ .Values.serviceAccount.name }}'", policy.Spec.MatchConditions[0].Expression)
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	require.Equal(t, []string{""}, rule.APIGroups)
	require.Equal(t, []string{"v1"}, rule.APIVersions)
	require.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Delete}, rule.Operations)
	require.Equal(t, []string{"namespaces"}, rule.Resources)
	require.NotNil(t, rule.Scope)
	require.Equal(t, admissionregistrationv1.ClusterScope, *rule.Scope)
	bindingRaw, err := os.ReadFile("../../../mgmt-agent/deploy/templates/namespace-delete-policy-binding.yaml")
	require.NoError(t, err)
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	require.NoError(t, yaml.UnmarshalStrict(bindingRaw, &binding))
	require.Equal(t, policy.Name, binding.Spec.PolicyName)
	require.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
	require.Len(t, policy.Spec.Validations, 1)

	env, err := cel.NewEnv(
		ext.Strings(),
		cel.Variable("oldObject", cel.DynType),
	)
	require.NoError(t, err)
	ast, issues := env.Compile(policy.Spec.Validations[0].Expression)
	if issues != nil {
		require.NoError(t, issues.Err())
	}
	program, err := env.Program(ast)
	require.NoError(t, err)

	const validKlusterletNamespace = "klusterlet-2r9nhugpbdko2vai55lv2ikki9h9958r"
	for _, tc := range []struct {
		name  string
		allow bool
	}{
		{"multicluster-engine", true},
		{validKlusterletNamespace, true},
		{"klusterlet-addon-controller", false},
		{"kube-system", false},
		{"default", false},
		{"ocm-dev-" + validKlusterletNamespace[len("klusterlet-"):], false},
		{validKlusterletNamespace + "0", false},
		{validKlusterletNamespace[:len(validKlusterletNamespace)-1], false},
		{"klusterlet-" + "w" + validKlusterletNamespace[len("klusterlet-")+1:], false},
		{"klusterlet-" + "2R9NHUGPBDKO2VAI55LV2IKKI9H9958R", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, _, err := program.Eval(map[string]any{
				"oldObject": map[string]any{"metadata": map[string]any{"name": tc.name}},
			})
			require.NoError(t, err)
			require.Equal(t, tc.allow, result.Value())
		})
	}
}
