// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software distributed
// under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR
// CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cifailurepatterns

import (
	"fmt"
	"strings"
	"testing"
)

const computeQuotaTestPrefix = "Operation could not be completed as it results in exceeding approved standardDSv3Family Cores quota. Additional details - Deployment Model: Resource Manager, Location: eastasia, "
const computeQuotaTestCounters = "Current Limit: 10, Current Usage: 8, Additional Required: 8, (Minimum) New Limit Required: 16"

func computeQuotaTestInput(message string) Input {
	return Input{Source: "e2e", Text: fmt.Sprintf(`diagnostic π
GET https://management.example.test/providers/Microsoft.Compute/virtualMachines/example
ERROR CODE: DeploymentFailed
{"error":{"code":"DeploymentFailed","details":[{"code":"OperationNotAllowed","message":%q}]}}`, message)}
}

func TestAzureComputeQuotaCompleteCountersMerge(t *testing.T) {
	t.Parallel()
	var key string
	for _, counters := range []string{
		computeQuotaTestCounters,
		"Current Limit: 20, Current Usage: 20, Additional Required: 4, (Minimum) New Limit Required: 24",
	} {
		message := computeQuotaTestPrefix + counters + ". Diagnostic: request rejected"
		got := Extract(computeQuotaTestInput(message))[0]
		if key != "" && got.Key != key {
			t.Fatalf("quota counter values fragmented the same failure: %+v", got)
		}
		key = got.Key
		for _, detail := range []string{"standardDSv3Family Cores quota", "Resource Manager", "eastasia", "Diagnostic: request rejected"} {
			if !strings.Contains(got.Canonical, detail) {
				t.Fatalf("quota normalization lost %q: %+v", detail, got)
			}
		}
		if strings.Contains(got.Canonical, "truncated") {
			t.Fatalf("complete quota detail was labelled truncated: %+v", got)
		}
	}
}

func TestAzureComputeQuotaTruncationCutsMerge(t *testing.T) {
	t.Parallel()
	var key string
	for _, counters := range []string{
		"", "Current", "Current Limit:", "Current Limit: 10, Current Usage: 8, Add",
		computeQuotaTestCounters + ".", computeQuotaTestCounters + ". Setup Al",
	} {
		message := computeQuotaTestPrefix + counters + "... message truncated\nMachine worker-bc234: NotReady: NetworkPluginNotReady; no CNI configuration"
		input := computeQuotaTestInput(message)
		findings := Extract(input)
		if len(findings) != 1 {
			t.Fatalf("quota normalization changed finding cardinality: %+v", findings)
		}
		got := findings[0]
		if key != "" && key != got.Key {
			t.Fatalf("truncation cut fragmented the same visible quota failure: %+v", got)
		}
		key = got.Key
		for _, detail := range []string{"standardDSv3Family", "eastasia", "truncated", "NotReady: NetworkPluginNotReady; no CNI configuration"} {
			if !strings.Contains(got.Canonical, detail) {
				t.Fatalf("quota normalization discarded %q: %+v", detail, got)
			}
		}
		if got.OuterCode != "DeploymentFailed" || got.DetailCode != "OperationNotAllowed" || got.Provider != "Microsoft.Compute" {
			t.Fatalf("quota normalization changed Azure context: %+v", got)
		}
		quoted := fmt.Sprintf("%q", message)
		start := strings.Index(input.Text, quoted)
		covered := false
		for _, loc := range got.Locations {
			if loc.Start <= start && loc.End >= start+len(quoted) && loc.Start >= 0 && loc.End <= len(input.Text) {
				covered = true
			}
		}
		if !covered {
			t.Fatalf("raw quota detail was lost from byte evidence locations: %+v", got)
		}
	}
}

func TestAzureComputeQuotaPreservesSemanticBoundaries(t *testing.T) {
	t.Parallel()
	base := computeQuotaTestPrefix + computeQuotaTestCounters + "... message truncated"
	plain := Extract(computeQuotaTestInput(base))[0]
	keys := map[string]bool{plain.Key: true}
	for _, tc := range []struct{ name, message, want string }{
		{"family", strings.Replace(base, "standardDSv3Family", "standardDSv5Family", 1), "standardDSv5Family"},
		{"region", strings.Replace(base, "eastasia", "westus3", 1), "westus3"},
		{"model", strings.Replace(base, "Resource Manager", "Classic", 1), "Classic"},
		{"node missing", base + "\nMachine worker-bc234: ReadyUnknown: waiting for a Node to exist", "ReadyUnknown: waiting for a Node to exist"},
		{"network", base + "\nMachine worker-bc234: NotReady: NetworkPluginNotReady", "NetworkPluginNotReady"},
		{"unknown field", computeQuotaTestPrefix + "Current Limit: 10, Diagnostic: permission denied... message truncated", "Current Limit: 10, Diagnostic: permission denied"},
		{"unknown tail", computeQuotaTestPrefix + computeQuotaTestCounters + ". Diagnostic: permission denied... message truncated", "Current Limit: 10"},
		{"invalid number", computeQuotaTestPrefix + "Current Limit: 10x... message truncated", "Current Limit: 10x"},
		{"noninteger final counter", computeQuotaTestPrefix + computeQuotaTestCounters + ".5. Diagnostic: invalid counter", "New Limit Required: 16.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Extract(computeQuotaTestInput(tc.message))[0]
			if keys[got.Key] || !strings.Contains(got.Canonical, tc.want) {
				t.Fatalf("quota normalization merged or discarded distinct evidence: %+v", got)
			}
			keys[got.Key] = true
		})
	}
	complete := Extract(computeQuotaTestInput(computeQuotaTestPrefix + computeQuotaTestCounters + "."))[0]
	if complete.Key == plain.Key {
		t.Fatal("complete and explicitly truncated evidence merged")
	}
}

func TestAzureComputeQuotaDoesNotNormalizeUnrelatedCounts(t *testing.T) {
	t.Parallel()
	var previousKey string
	for _, count := range []string{"10", "20"} {
		message := "An operation is already in progress. Current Limit: " + count + "... message truncated"
		got := Extract(computeQuotaTestInput(message))[0]
		if !strings.Contains(got.Canonical, "Current Limit: "+count) || got.Key == previousKey {
			t.Fatalf("non-quota diagnostics were normalized: %+v", got)
		}
		previousKey = got.Key
	}
}
