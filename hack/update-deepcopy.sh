#!/usr/bin/env bash

# Copyright 2026 Microsoft Corporation
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# shellcheck source=hack/utils.sh
source "${REPO_ROOT}/hack/utils.sh"

DEEPCOPY_GEN="${DEEPCOPY_GEN:-deepcopy-gen}"

"${DEEPCOPY_GEN}" \
  --output-file zz_generated.deepcopy.go \
  --go-header-file "${REPO_ROOT}/hack/boilerplate.go.txt" \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/azureresourcesapi \
  github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi

# Post-process generated files.
#
# deepcopy-gen resolves the azcorearm.ResourceID type alias to its internal
# definition (github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/internal/resource),
# producing an import that is not accessible outside the Azure SDK module.
# We replace it with the public import path and rewrite DeepCopyInto calls on
# ResourceID to use arm.DeepCopyResourceID which round-trips through String/Parse.
#
# Additionally, deepcopy-gen emits .DeepCopyInto() calls for time.Time which
# does not implement the interface. We replace those with plain value copies.
# Keep the spelling of json.RawMessage used by the API types when deepcopy-gen
# resolves the alias to jsontext.Value, so Go versions generate the same code.
for f in \
  "${REPO_ROOT}/arohcp-cosmos-client/api/metadataapi/zz_generated.deepcopy.go" \
  "${REPO_ROOT}/arohcp-cosmos-client/api/coreapi/zz_generated.deepcopy.go" \
  "${REPO_ROOT}/arohcp-cosmos-client/api/fleetapi/zz_generated.deepcopy.go" \
  "${REPO_ROOT}/arohcp-cosmos-client/api/kubeapplierapi/zz_generated.deepcopy.go" \
  "${REPO_ROOT}/arohcp-cosmos-client/api/azureresourcesapi/zz_generated.deepcopy.go" \
  "${REPO_ROOT}/arohcp-cosmos-client/api/billingapi/zz_generated.deepcopy.go"; do

  if [[ ! -f "${f}" ]]; then
    continue
  fi

  # Determine the function prefix based on which package we're in.
  # DeepCopyResourceID lives in the coreapi package (moved from arm), so it is
  # referenced unqualified within coreapi and as coreapi.DeepCopyResourceID
  # everywhere else.
  if [[ "${f}" == *"/coreapi/"* ]]; then
    RESOURCEID_FUNC="DeepCopyResourceID"
  else
    RESOURCEID_FUNC="coreapi.DeepCopyResourceID"
  fi

  # Fix internal Azure SDK import path and type references.
  os::util::sed \
    -e 's|resource "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/internal/resource"|azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"|g' \
    -e 's|resource\.ResourceID|azcorearm.ResourceID|g' \
    "${f}"

  # Restore the public json.RawMessage alias in generated copies.
  os::util::sed \
    -e 's|jsontext "encoding/json/jsontext"|json "encoding/json"|' \
    -e 's|jsontext\.Value|json.RawMessage|g' \
    "${f}"

  # Fix pointer-type azcorearm.ResourceID fields: replace two-line
  #     *out = new(azcorearm.ResourceID)
  #     (*in).DeepCopyInto(*out)
  # with single-line call to DeepCopyResourceID.
  os::util::sed -E \
    "/\*out = new\(azcorearm\.ResourceID\)/{N;s|\*out = new\(azcorearm\.ResourceID\)\n[[:space:]]*\(\*in\)\.DeepCopyInto\(\*out\)|*out = ${RESOURCEID_FUNC}(*in)|;}" \
    "${f}"

  # Fix value-type azcorearm.ResourceID field (e.g. ServiceProviderCluster.ResourceID).
  os::util::sed \
    "s/in\.ResourceID\.DeepCopyInto(&out\.ResourceID)/out.ResourceID = *${RESOURCEID_FUNC}(\&in.ResourceID)/g" \
    "${f}"

  # Fix pointer-type time.Time fields (time.Time has no DeepCopyInto).
  os::util::sed \
    '/\*out = new(time\.Time)/{n;s/(\*in)\.DeepCopyInto(\*out)/**out = **in/;}' \
    "${f}"

  # Fix value-type time.Time fields.
  for field in LastTransitionTime StartTime ExpirationTimestamp EndOfLifeTimestamp CreationTime; do
    os::util::sed \
      "s/in\.${field}\.DeepCopyInto(&out\.${field})/out.${field} = in.${field}/g" \
      "${f}"
  done

  # Fix pointer-type semver.Version fields (github.com/blang/semver/v4).
  os::util::sed \
    '/\*out = new(v4\.Version)/{n;s/(\*in)\.DeepCopyInto(\*out)/**out = **in/;}' \
    "${f}"

done

# Format generated files so import ordering matches project conventions.
make -C "${REPO_ROOT}" fmt
