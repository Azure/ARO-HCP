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

# Compiles demo/bicep and test/e2e-setup/bicep with the pinned `bicep`
# binary and diffs the result (compiler version/templateHash metadata
# stripped) against the committed golden fixtures in
# hack/bicep-golden-fixtures/. It does the same for the subscription
# templates that tooling/subscription-management embeds, against
# tooling/subscription-management/pkg/subscriptions/templates/. A real diff
# here means the pinned bicep version (or a bicep source change) altered
# compiled output, not just the compiler's own version string, and needs
# review before being accepted: run hack/generate-bicep-golden.sh and commit
# the result.

set -o errexit
set -o nounset
set -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GOLDEN_DIR="$REPO_ROOT/hack/bicep-golden-fixtures"
SUBSCRIPTION_TEMPLATES_DIR="$REPO_ROOT/tooling/subscription-management/pkg/subscriptions/templates"

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

make -C "$REPO_ROOT/test" BICEP_OUTPUT_DIR="$tmpdir/golden/" bicep-fixtures
make -C "$REPO_ROOT/tooling/subscription-management" BICEP_OUTPUT_DIR="$tmpdir/subscription-templates/" bicep-fixtures

strip_metadata() {
  jq 'walk(if type == "object" and has("_generator") and (._generator|type) == "object" then ._generator |= del(.version, .templateHash) else . end)' "$1"
}

fail=0

# compare_fixtures FRESH_DIR COMMITTED_DIR: every compiled file must match its
# committed counterpart, and every committed file must still have a source.
compare_fixtures() {
  local fresh_dir="$1" committed_dir="$2" fresh committed rel
  while IFS= read -r -d '' fresh; do
    rel="${fresh#"$fresh_dir"/}"
    committed="$committed_dir/$rel"
    if [[ ! -f "$committed" ]]; then
      echo "ERROR: $rel was generated from a bicep source but has no committed fixture at $committed"
      echo "  run hack/generate-bicep-golden.sh and commit the new file"
      fail=1
      continue
    fi
    if ! diff -u "$committed" <(strip_metadata "$fresh") >/tmp/bicep-fixture-diff.$$.txt; then
      echo "ERROR: bicep-compiled output for $rel differs from the committed fixture beyond compiler version/templateHash metadata:"
      cat /tmp/bicep-fixture-diff.$$.txt
      echo "  run hack/generate-bicep-golden.sh, review the diff, and commit the change if it is expected"
      fail=1
    fi
    rm -f /tmp/bicep-fixture-diff.$$.txt
  done < <(find "$fresh_dir" -name '*.json' -print0)

  while IFS= read -r -d '' committed; do
    rel="${committed#"$committed_dir"/}"
    if [[ ! -f "$fresh_dir/$rel" ]]; then
      echo "ERROR: committed fixture $rel no longer has a matching bicep source"
      echo "  run hack/generate-bicep-golden.sh and commit the removal"
      fail=1
    fi
  done < <(find "$committed_dir" -name '*.json' -print0)
}

compare_fixtures "$tmpdir/golden" "$GOLDEN_DIR"
compare_fixtures "$tmpdir/subscription-templates" "$SUBSCRIPTION_TEMPLATES_DIR"

exit "$fail"
