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

package cifailurepatterns

import (
	"strconv"
	"strings"
	"testing"
)

const shellTestPrefix = "error running Shell Step, failed to execute shell command: "

func shellTestInput(body string, gomega bool) Input {
	value := shellTestPrefix + body
	input := Input{Source: "rp-provision", TestName: "Run pipeline step management/network (stamp=1)"}
	if gomega {
		value = "upgrade coordinator reported failure: errors occurred during execution: [stamp 1: " + value + "]"
		input.Source = "e2e"
		input.Text = "Unexpected error:\n    <*errors.errorString | 0x1234>:\n    " + strings.ReplaceAll(value, "\n", "\n    ") + "\n    {\n        s: " + strconv.Quote(value) + ",\n    }\noccurred"
	} else {
		input.Text = `time=2026-12-03T00:00:00Z level=ERROR msg="Step errored." err=` + strconv.Quote(value)
	}
	return input
}

func TestShellFirstLineDiagnosticSurvivesTransport(t *testing.T) {
	body := "ERROR: registry authorization denied (HTTP 403)\nexit status 1"
	rp := Extract(shellTestInput(body, false))[0]
	e2e := Extract(shellTestInput(body, true))[0]
	if rp.Key != e2e.Key || !strings.Contains(rp.Canonical, "authorization denied") || !strings.Contains(rp.Canonical, "403") {
		t.Fatalf("lost first-line diagnostic or transport parity: RP=%+v e2e=%+v", rp, e2e)
	}
	other := Extract(shellTestInput(strings.ReplaceAll(body, "403", "404"), false))[0]
	if rp.Key == other.Key {
		t.Fatal("different diagnostic statuses merged")
	}
}

func TestShellFinalAttemptOwnsCodesAndLocation(t *testing.T) {
	input := shellTestInput("Launching worker\nWaiting for worker to finish (state: pending, elapsed 66s)...\nsignal: killed", false)
	final := Extract(input)[0]
	for _, code := range []string{"AuthorizationFailed", "QuotaExceeded"} {
		prior := `level=INFO msg="Retrying step." error=` + strconv.Quote(shellTestPrefix+"ERROR CODE: "+code+"\nMicrosoft.RedHatOpenShift/clusters\nexit status 1") + "\n"
		withHistory := input
		withHistory.Text = prior + input.Text
		got := Extract(withHistory)[0]
		if got.Key != final.Key || got.OuterCode != "" || got.Provider != "" || strings.Contains(got.Canonical, code) {
			t.Fatalf("earlier attempt contaminated final evidence: %+v", got)
		}
		for _, location := range got.Locations {
			if location.Start < len(prior) || location.End > len(withHistory.Text) || location.End <= location.Start {
				t.Fatalf("location escaped final raw field: %+v", location)
			}
		}
	}
}

func TestShellCompactFallbackPreservesSemantics(t *testing.T) {
	base := "Launching worker\nWaiting for worker to finish (state: pending, elapsed 0s)...\nWaiting for worker to finish (state: pending, elapsed 66s)...\nsignal: killed"
	first := Extract(shellTestInput(base, false))[0]
	variant := "Launching worker\nWaiting for worker to finish (state: pending, elapsed 3s)...\nWaiting for worker to finish (state: pending, elapsed 99s)...\nWaiting for worker to finish (state: pending, elapsed 199s)...\nsignal: killed"
	for _, gomega := range []bool{false, true} {
		got := Extract(shellTestInput(variant, gomega))[0]
		if got.Key != first.Key || strings.Count(got.Canonical, "Waiting for worker") != 1 || !strings.Contains(got.Canonical, "signal: killed") || got.Outcome != "fallback" {
			t.Fatalf("progress observations fragmented fallback: %+v", got)
		}
	}
	changes := map[string]string{
		"target":           strings.ReplaceAll(base, "worker", "another-worker"),
		"state":            strings.ReplaceAll(base, "pending", "Running"),
		"terminal":         strings.ReplaceAll(base, "signal: killed", "exit status 1"),
		"unknown number":   strings.ReplaceAll(base, "Launching worker", "Launching worker with 17 partitions"),
		"state transition": strings.Replace(base, "state: pending, elapsed 66s", "state: Running, elapsed 66s", 1),
	}
	for name, body := range changes {
		t.Run(name, func(t *testing.T) {
			if got := Extract(shellTestInput(body, false))[0]; got.Key == first.Key {
				t.Fatalf("semantic distinction merged: %+v", got)
			}
		})
	}
	ordered := strings.Replace(base, "\nsignal: killed", "\nWaiting for worker to finish (state: Running, elapsed 70s)...\nsignal: killed", 1)
	reversed := "Launching worker\nWaiting for worker to finish (state: Running, elapsed 70s)...\nWaiting for worker to finish (state: pending, elapsed 66s)...\nsignal: killed"
	if Extract(shellTestInput(ordered, false))[0].Key == Extract(shellTestInput(reversed, false))[0].Key {
		t.Fatal("ordered state transitions merged")
	}
}

func TestShellRetryObservationsPreserveLimitsAndReasons(t *testing.T) {
	body := "Launching worker\n[readiness] attempt 2 failed (elapsed 10s/300s; not ready); retrying in 5s...\n[readiness] attempt 3 failed (elapsed 20s/300s; not ready); retrying in 5s...\nsignal: killed"
	key := Extract(shellTestInput(body, false))[0].Key
	variant := strings.NewReplacer("attempt 2", "attempt 4", "attempt 3", "attempt 8", "elapsed 10s", "elapsed 40s", "elapsed 20s", "elapsed 80s").Replace(body)
	if Extract(shellTestInput(variant, false))[0].Key != key {
		t.Fatal("retry observations fragmented fallback")
	}
	for name, changed := range map[string]string{
		"budget":  strings.ReplaceAll(body, "/300s", "/600s"),
		"backoff": strings.ReplaceAll(body, "retrying in 5s", "retrying in 10s"),
		"reason":  strings.ReplaceAll(body, "not ready", "not authorized"),
	} {
		t.Run(name, func(t *testing.T) {
			if Extract(shellTestInput(changed, false))[0].Key == key {
				t.Fatal("configured or diagnostic retry detail merged")
			}
		})
	}
	for _, limit := range []string{"300", "600"} {
		summary := "readiness: giving up after 5 attempt(s) / 299s (limit " + limit + "s)\nexit status 1"
		got := Extract(shellTestInput(summary, false))[0]
		if !strings.Contains(got.Canonical, "limit "+limit+"s") {
			t.Fatalf("configured terminal limit lost: %+v", got)
		}
	}
}

func TestShellOpaqueStatusUsesAvailableContext(t *testing.T) {
	for _, status := range []string{"signal: killed", "exit status 1"} {
		firstInput := shellTestInput(status, false)
		secondInput := firstInput
		secondInput.TestName = "Run pipeline step management/database (stamp=1)"
		first, second := Extract(firstInput)[0], Extract(secondInput)[0]
		if first.Key == second.Key || first.Outcome != "fallback" || !strings.Contains(first.Canonical, "management/network") || !strings.Contains(strings.Join(first.QualityReasons, " "), "generic_evidence") {
			t.Fatalf("opaque statuses lost scope or weakness: first=%+v second=%+v", first, second)
		}
		firstInput.TestName = ""
		unscoped := Extract(firstInput)[0]
		if unscoped.Outcome != "fallback" || unscoped.Canonical == status || !strings.Contains(strings.Join(unscoped.QualityReasons, " "), "generic_evidence") {
			t.Fatalf("missing identity became a confidently bare status: %+v", unscoped)
		}
	}
}

func TestShellUnknownOutputAndAmbiguousAggregatesStayConservative(t *testing.T) {
	for _, gomega := range []bool{false, true} {
		one := shellTestInput("observation 17\nsignal: killed", gomega)
		two := shellTestInput("observation 18\nsignal: killed", gomega)
		if Extract(one)[0].Key == Extract(two)[0].Key {
			t.Fatal("unknown numeric output was masked")
		}
	}
	repeated := shellTestInput("observation 17\nobservation 17\nsignal: killed", false)
	single := shellTestInput("observation 17\nsignal: killed", false)
	if Extract(repeated)[0].Key == Extract(single)[0].Key {
		t.Fatal("unknown repeated output was coalesced as progress")
	}
	separated := shellTestInput("Waiting for worker to finish (state: pending, elapsed 0s)...\nworker changed its annotation\nWaiting for worker to finish (state: pending, elapsed 60s)...\nsignal: killed", false)
	if got := Extract(separated)[0]; strings.Count(got.Canonical, "Waiting for worker") != 2 {
		t.Fatalf("nonadjacent observations were coalesced: %+v", got)
	}
	mixed := shellTestInput("signal: killed", true)
	mixed.Text = strings.ReplaceAll(mixed.Text, "[stamp 1: ", "[stamp 1: failed to run ARM step: ERROR CODE: AuthorizationFailed; stamp 2: ")
	got := Extract(mixed)[0]
	if !strings.Contains(got.Canonical, "AuthorizationFailed") {
		t.Fatalf("shell sibling stole mixed aggregate: %+v", got)
	}
	// Two independently reported JSON errors do not establish which caused the
	// process to fail. Retain both without claiming one is the root code.
	ambiguous := shellTestInput("{\"level\":\"ERROR\",\"msg\":\"collecting diagnostics\",\"error\":\"DeploymentNotFound\"}\n{\"level\":\"ERROR\",\"msg\":\"run failed\",\"error\":\"InternalOperationError\"}\nexit status 1", false)
	got = Extract(ambiguous)[0]
	if got.Outcome != "fallback" || got.OuterCode != "" || !strings.Contains(got.Canonical, "DeploymentNotFound") || !strings.Contains(got.Canonical, "InternalOperationError") {
		t.Fatalf("ambiguous diagnostics lost evidence or claimed a cause: %+v", got)
	}
}

func TestShellAzureJSONRetainsRequestProvider(t *testing.T) {
	keys := map[string]string{}
	for _, tc := range []struct{ provider, resource string }{
		{"Microsoft.Compute", "virtualMachines"},
		{"Microsoft.Network", "virtualNetworks"},
	} {
		body := "GET https://management.example.test/subscriptions/11111111-1111-1111-1111-111111111111/resourceGroups/example/providers/" + tc.provider + "/" + tc.resource + "/example?api-version=2024-01-01\nERROR CODE: DeploymentFailed\n" +
			`{"error":{"code":"DeploymentFailed","details":[{"code":"Conflict","message":"resource is busy"}]}}` + "\nexit status 1"
		for _, gomega := range []bool{false, true} {
			got := Extract(shellTestInput(body, gomega))[0]
			if got.Provider != tc.provider || got.DetailCode != "Conflict" || !strings.Contains(got.Canonical, "resource is busy") {
				t.Fatalf("request provider or JSON diagnostic lost: %+v", got)
			}
			if previous := keys[tc.provider]; previous != "" && got.Key != previous {
				t.Fatalf("transport changed Azure diagnostic identity: %+v", got)
			}
			keys[tc.provider] = got.Key
		}
	}
	if keys["Microsoft.Compute"] == keys["Microsoft.Network"] {
		t.Fatal("different Azure providers merged")
	}
}

func TestShellAzureJSONWithoutSignalWords(t *testing.T) {
	var key string
	for _, counters := range []string{
		computeQuotaTestCounters,
		"Current Limit: 20, Current Usage: 20, Additional Required: 4, (Minimum) New Limit Required: 24",
	} {
		body := "GET https://management.example.test/providers/Microsoft.Compute/virtualMachines/example\n" +
			`{"code":"InvalidTemplateDeployment","details":[{"code":"OperationNotAllowed","message":` + strconv.Quote(computeQuotaTestPrefix+counters) + `}]}` + "\nexit status 1"
		for _, gomega := range []bool{false, true} {
			got := Extract(shellTestInput(body, gomega))[0]
			if got.OuterCode != "InvalidTemplateDeployment" || got.DetailCode != "OperationNotAllowed" || got.Provider != "Microsoft.Compute" {
				t.Fatalf("recognized Azure JSON bypassed extraction: %+v", got)
			}
			if key != "" && got.Key != key {
				t.Fatalf("quota counters or transport fragmented Azure failure: %+v", got)
			}
			key = got.Key
			for _, detail := range []string{"standardDSv3Family", "eastasia", "Resource Manager"} {
				if !strings.Contains(got.Canonical, detail) {
					t.Fatalf("quota identity lost %q: %+v", detail, got)
				}
			}
		}
	}
}

func TestShellNativeSignalStatusesStayWeakAndScoped(t *testing.T) {
	for _, status := range []string{
		"signal: segmentation fault (core dumped)",
		"signal: broken pipe",
		"signal: bus error",
		"signal: trace/breakpoint trap",
		"signal: user defined signal 1",
	} {
		t.Run(status, func(t *testing.T) {
			var key string
			for _, gomega := range []bool{false, true} {
				input := shellTestInput(status, gomega)
				got := Extract(input)[0]
				otherInput := input
				otherInput.TestName = "Run pipeline step management/database"
				other := Extract(otherInput)[0]
				if got.Key == other.Key || got.Outcome != "fallback" || !strings.Contains(got.Canonical, input.TestName) || !strings.Contains(got.Canonical, status) || !strings.Contains(strings.Join(got.QualityReasons, " "), "generic_evidence") {
					t.Fatalf("native status lost weakness, evidence or scope: %+v / %+v", got, other)
				}
				if key != "" && got.Key != key {
					t.Fatalf("transport changed opaque process status identity: %+v", got)
				}
				key = got.Key
			}
		})
	}
}

func TestShellNativeStatusDoesNotReplaceDiagnostic(t *testing.T) {
	var key string
	for _, status := range []string{"signal: bus error", "signal: broken pipe"} {
		for _, gomega := range []bool{false, true} {
			body := "ERROR: permission denied while opening configuration\n" + status
			got := Extract(shellTestInput(body, gomega))[0]
			if !strings.Contains(got.Canonical, "permission denied while opening configuration") {
				t.Fatalf("terminal process status displaced diagnostic: %+v", got)
			}
			if key != "" && got.Key != key {
				t.Fatalf("terminal process status fragmented the primary diagnostic: %+v", got)
			}
			key = got.Key
		}
	}
	unknown := Extract(shellTestInput("reading configuration shard 17\nsignal: bus error", false))[0]
	if !strings.Contains(unknown.Canonical, "reading configuration shard 17") || !strings.Contains(unknown.Canonical, "signal: bus error") {
		t.Fatalf("unknown script output was discarded for a native status: %+v", unknown)
	}
}

func TestShellCompoundFallbackPreservesIndependentEvidence(t *testing.T) {
	const patch = "ERROR: the server was unable to return a response in the time allotted, but may still be processing the request (patch configmaps settings)"
	var baseKey string
	for _, gomega := range []bool{false, true} {
		base := Extract(shellTestInput(patch+"\nERROR: permission denied reading credentials\nsignal: killed", gomega))[0]
		if !strings.Contains(base.Canonical, "patch configmaps settings") || !strings.Contains(base.Canonical, "permission denied reading credentials") || !strings.Contains(base.Canonical, "signal: killed") || base.Outcome != "fallback" {
			t.Fatalf("compound fallback summarized away independent evidence: %+v", base)
		}
		if baseKey != "" && base.Key != baseKey {
			t.Fatalf("transport changed compound evidence: %+v", base)
		}
		baseKey = base.Key
		for _, body := range []string{
			patch + "\nERROR: disk full reading credentials\nsignal: killed",
			patch + "\nERROR: permission denied reading credentials\nexit status 1",
		} {
			if got := Extract(shellTestInput(body, gomega))[0]; got.Key == base.Key {
				t.Fatalf("independent cause or terminal status merged: %+v", got)
			}
		}
	}
}

func TestShellCompoundFallbackRetainsTransportIDNormalization(t *testing.T) {
	const body = "ERROR: remote request: stream error: stream ID 155; CANCEL; received from peer\nERROR: permission denied reading credentials\nsignal: killed"
	first := Extract(shellTestInput(body, false))[0]
	same := Extract(shellTestInput(strings.Replace(body, "155", "1301", 1), false))[0]
	other := Extract(shellTestInput(strings.Replace(body, "CANCEL", "REFUSED_STREAM", 1), false))[0]
	if first.Key != same.Key || first.Key == other.Key || !strings.Contains(first.Canonical, "permission denied reading credentials") || !strings.Contains(first.Canonical, "signal: killed") {
		t.Fatalf("lexical transport normalization lost compound distinctions: %+v / %+v / %+v", first, same, other)
	}
}

func TestShellAzureBannerCodeContinuation(t *testing.T) {
	const start = "GET https://management.example.test/providers/Microsoft.Compute/virtualMachines/example\nERROR: deployment validation failed\nERROR CODE: InvalidTemplateDeployment\n"
	var key string
	for _, counters := range []string{
		computeQuotaTestCounters,
		"Current Limit: 20, Current Usage: 20, Additional Required: 4, (Minimum) New Limit Required: 24",
	} {
		response := "{\n  \"code\": \"InvalidTemplateDeployment\",\n  \"details\": [{\"code\":\"OperationNotAllowed\",\"message\":" + strconv.Quote(computeQuotaTestPrefix+counters) + "}]\n}"
		body := start + response + "\nexit status 1"
		for _, gomega := range []bool{false, true} {
			got := Extract(shellTestInput(body, gomega))[0]
			if got.OuterCode != "InvalidTemplateDeployment" || got.DetailCode != "OperationNotAllowed" || got.Provider != "Microsoft.Compute" || !strings.Contains(got.Canonical, "standardDSv3Family") || !strings.Contains(got.Canonical, "eastasia") {
				t.Fatalf("one multiline SDK response treated as independent diagnostics: %+v", got)
			}
			if key != "" && got.Key != key {
				t.Fatalf("SDK banner or quota counters fragmented one failure: %+v", got)
			}
			key = got.Key
			for _, ambiguous := range []string{
				start + strings.Replace(response, `"code": "InvalidTemplateDeployment"`, `"code": "DeploymentFailed"`, 1) + "\nexit status 1",
				start + "response not available\nexit status 1",
				"ERROR: permission denied reading credentials\n" + body,
				strings.Replace(body, "\nERROR CODE:", "\nfetching another response\nERROR CODE:", 1),
			} {
				fallback := Extract(shellTestInput(ambiguous, gomega))[0]
				if fallback.Outcome != "fallback" || fallback.OuterCode != "" || fallback.Provider != "" || !strings.Contains(fallback.Canonical, "ERROR CODE: InvalidTemplateDeployment") || !strings.Contains(fallback.Canonical, "exit status 1") {
					t.Fatalf("unassociated or incomplete diagnostics promoted to a cause: %+v", fallback)
				}
			}
		}
	}
}
