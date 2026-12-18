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

package actions

import (
	"context"
	"reflect"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

// ValidateLockChanges verifies that only intended Actions entries change in the compiler lock.
func ValidateLockChanges(ctx context.Context, read ReadFunc, before, after string, family string, intents []map[string]any) error {
	leftValue, err := policy.DecodeEvidence([]byte(before))
	if err != nil {
		return err
	}
	rightValue, err := policy.DecodeEvidence([]byte(after))
	if err != nil {
		return err
	}
	left, err := policy.EvidenceObject(leftValue)
	if err != nil {
		return err
	}
	right, err := policy.EvidenceObject(rightValue)
	if err != nil {
		return err
	}
	old, ok := left["entries"].(map[string]any)
	if !ok {
		return policy.RejectEvidence("invalid compiler actions lock")
	}
	current, ok := right["entries"].(map[string]any)
	if !ok {
		return policy.RejectEvidence("invalid compiler actions lock")
	}
	delete(left, "entries")
	delete(right, "entries")
	if !reflect.DeepEqual(left, right) {
		return policy.RejectEvidence("compiler containers or non-action lock fields changed")
	}
	allowed := map[[2]string]bool{}
	for _, item := range intents {
		pkg, _ := item["package"].(string)
		target, _ := item["target"].(string)
		if item["ecosystem"] == "actions" && pkg != "" && target != "" {
			allowed[[2]string{pkg, target}] = true
		}
	}
	keys := map[string]bool{}
	for key := range old {
		keys[key] = true
	}
	for key := range current {
		keys[key] = true
	}
	for key := range keys {
		if reflect.DeepEqual(old[key], current[key]) {
			continue
		}
		for _, raw := range []any{old[key], current[key]} {
			if raw == nil {
				continue
			}
			entry, ok := raw.(map[string]any)
			if !ok || len(entry) != 3 {
				return policy.RejectEvidence("unrelated or malformed action lock entry")
			}
			pkg, pok := entry["repo"].(string)
			version, vok := entry["version"].(string)
			if !pok || !vok || key != pkg+"@"+version || Family(pkg) != family {
				return policy.RejectEvidence("unrelated or malformed action lock entry")
			}
		}
		if raw, exists := current[key]; exists {
			entry := raw.(map[string]any)
			sha, shaOK := entry["sha"].(string)
			if !shaOK || !allowed[[2]string{entry["repo"].(string), sha}] {
				return policy.RejectEvidence("lock pin is not the native intended upgrade")
			}
			if err := VerifyOfficialRelease(ctx, read, Family(entry["repo"].(string)), entry["version"].(string), sha); err != nil {
				return err
			}
		}
	}
	return nil
}
