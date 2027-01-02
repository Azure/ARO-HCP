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
	"errors"
	"testing"
)

// vaultAlreadyExistsMessage is the message Azure actually returns, quoted from
// the stage run in ARO-30683.
const vaultAlreadyExistsMessage = "The vault name 'cust-kv-uhbhruym7vvwo' is already in use. Vault names are globally unique so it is possible that the name is already taken."

// saltedTemplate is the shape of a compiled bicep template that declares the
// salt parameter, reduced to the part these helpers read.
func saltedTemplate() map[string]interface{} {
	return map[string]interface{}{
		"parameters": map[string]interface{}{
			"clusterName":             map[string]interface{}{"type": "string"},
			keyVaultNameSaltParameter: map[string]interface{}{"type": "string"},
		},
	}
}

func TestIsKeyVaultNameUnavailableError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "vault name refused inside a DeploymentFailed envelope",
			err:  deploymentFailedError(t, "VaultAlreadyExists", vaultAlreadyExistsMessage),
			want: true,
		},
		{
			name: "a different nested deployment failure",
			err:  deploymentFailedError(t, "InvalidTemplateDeployment", "the template is not valid"),
			want: false,
		},
		{
			name: "a deployment rejected outright, with no error document",
			err:  conflictError("DeploymentActive"),
			want: false,
		},
		{
			name: "not an Azure error at all",
			err:  errors.New("boom"),
			want: false,
		},
		{
			name: "no error",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isKeyVaultNameUnavailableError(tc.err); got != tc.want {
				t.Errorf("isKeyVaultNameUnavailableError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTemplateDeclaresParameter(t *testing.T) {
	tests := []struct {
		name     string
		template map[string]interface{}
		want     bool
	}{
		{name: "declares it", template: saltedTemplate(), want: true},
		{
			name:     "declares other parameters only",
			template: map[string]interface{}{"parameters": map[string]interface{}{"clusterName": map[string]interface{}{"type": "string"}}},
			want:     false,
		},
		{name: "declares no parameters at all", template: map[string]interface{}{"resources": []interface{}{}}, want: false},
		{
			name:     "parameters is not an object",
			template: map[string]interface{}{"parameters": "nonsense"},
			want:     false,
		},
		{name: "empty template", template: map[string]interface{}{}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := templateDeclaresParameter(tc.template, keyVaultNameSaltParameter); got != tc.want {
				t.Errorf("templateDeclaresParameter() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShouldRetryWithFreshKeyVaultName(t *testing.T) {
	refused := deploymentFailedError(t, "VaultAlreadyExists", vaultAlreadyExistsMessage)
	unsalted := map[string]interface{}{"parameters": map[string]interface{}{"clusterName": map[string]interface{}{"type": "string"}}}

	tests := []struct {
		name     string
		err      error
		template map[string]interface{}
		retries  int
		want     bool
	}{
		{
			name:     "first refusal of a salted template",
			err:      refused,
			template: saltedTemplate(),
			retries:  0,
			want:     true,
		},
		{
			name:     "last allowed retry",
			err:      refused,
			template: saltedTemplate(),
			retries:  maxKeyVaultNameSaltRetries - 1,
			want:     true,
		},
		{
			name:     "retries exhausted",
			err:      refused,
			template: saltedTemplate(),
			retries:  maxKeyVaultNameSaltRetries,
			want:     false,
		},
		{
			// A fresh salt cannot change a name the template does not derive
			// from it, so retrying would only repeat the same failure.
			name:     "template has no salt parameter",
			err:      refused,
			template: unsalted,
			retries:  0,
			want:     false,
		},
		{
			name:     "a failure that is not about the vault name",
			err:      deploymentFailedError(t, "InvalidTemplateDeployment", "the template is not valid"),
			template: saltedTemplate(),
			retries:  0,
			want:     false,
		},
		{
			name:     "the deployment succeeded",
			err:      nil,
			template: saltedTemplate(),
			retries:  0,
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRetryWithFreshKeyVaultName(tc.err, tc.template, tc.retries); got != tc.want {
				t.Errorf("shouldRetryWithFreshKeyVaultName() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFreshKeyVaultNameSalt guards the two properties the retry depends on:
// the salt is non-empty, and it changes between calls. It does not try to
// establish a uniqueness guarantee — that belongs to the generator, not here.
// The point is only that a future change to a constant or derived salt, which
// would silently turn the retry into a no-op that re-requests the refused name
// and burns maxKeyVaultNameSaltRetries deployments, fails loudly instead.
func TestFreshKeyVaultNameSalt(t *testing.T) {
	first, second := freshKeyVaultNameSalt(), freshKeyVaultNameSalt()
	if first == "" || second == "" {
		t.Fatalf("freshKeyVaultNameSalt() returned an empty salt (%q, %q), which would leave the name unchanged", first, second)
	}
	if first == second {
		t.Errorf("freshKeyVaultNameSalt() returned %q twice; a retry would ask for the name that was just refused", first)
	}
}
