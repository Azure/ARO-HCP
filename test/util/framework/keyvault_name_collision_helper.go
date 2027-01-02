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

// Azure Key Vault sometimes refuses a vault name that nothing is actually
// using. ARM telemetry for ARO-30683, "[CIHealth][PROD/DEV] E2E customer-infra
// deployment fails: Key Vault name already in use (VaultAlreadyExists)", shows
// the Key Vault resource provider racing itself against Azure DNS: its CNAME
// write times out after 60s, DNS applies the record anyway, the provider's own
// retry then finds that record already present, and the create is failed with
// 409 VaultAlreadyExists roughly a minute in. Nothing on the client side went
// wrong, and the vault name the test asked for may now be held by an orphaned
// DNS record that no later create can displace.
//
// Deploying the same template again cannot help, because the name is derived
// deterministically from the resource group and cluster name and so comes out
// identical every time. The helpers here instead re-deploy with a fresh salt,
// which asks for a different name. That works whether or not the refused name
// was left poisoned, and it also covers the unrelated case of a name genuinely
// taken by somebody else.

import (
	"k8s.io/apimachinery/pkg/util/rand"
)

// keyVaultNameSaltParameter is the bicep parameter that varies the generated
// customer Key Vault name. Templates that do not declare it are never retried
// this way, because for them a new salt would change nothing.
const keyVaultNameSaltParameter = "keyVaultNameSalt"

// keyVaultNameUnavailableCode is the Azure error code for a vault name that
// cannot be used. It arrives nested inside a DeploymentFailed envelope, as
// details[].message, which is why the whole error document has to be walked.
const keyVaultNameUnavailableCode = "vaultalreadyexists"

// maxKeyVaultNameSaltRetries bounds how many times a deployment is sent again
// under a fresh Key Vault name. Each attempt costs roughly a minute of Key
// Vault provider timeout, and repeated failures across fresh, unrelated names
// mean something other than this race is wrong.
const maxKeyVaultNameSaltRetries = 2

// isKeyVaultNameUnavailableError reports whether a deployment failed because
// Azure refused the Key Vault name it asked for.
func isKeyVaultNameUnavailableError(err error) bool {
	_, found := deploymentErrorCodes(err)[keyVaultNameUnavailableCode]
	return found
}

// templateDeclaresParameter reports whether an ARM template JSON document
// declares the named parameter. Sending a parameter a template does not declare
// is rejected by ARM, so this gates the retry.
func templateDeclaresParameter(template map[string]interface{}, name string) bool {
	parameters, ok := template["parameters"].(map[string]interface{})
	if !ok {
		return false
	}
	_, declared := parameters[name]
	return declared
}

// shouldRetryWithFreshKeyVaultName reports whether a failed deployment is worth
// sending again under a different Key Vault name.
func shouldRetryWithFreshKeyVaultName(err error, template map[string]interface{}, retries int) bool {
	return err != nil &&
		retries < maxKeyVaultNameSaltRetries &&
		isKeyVaultNameUnavailableError(err) &&
		templateDeclaresParameter(template, keyVaultNameSaltParameter)
}

// freshKeyVaultNameSalt returns a new salt value. It only ever reaches
// uniqueString, so its own characters never have to satisfy Key Vault's naming
// rules.
func freshKeyVaultNameSalt() string {
	return rand.String(8)
}
