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
	"strings"
	"testing"
)

func TestGomegaDottedDetailsPreserveDistinctCauses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		detail string
	}{
		{"hostname", "failed to call api.example.test"},
		{"version", "failed to validate version 4.18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys [2]string
			for i, cause := range []string{"permission denied", "quota exceeded"} {
				detail := tc.detail + ": " + cause
				for _, wrapper := range []string{"", "    <*errors.errorString | 0x1234>:\n"} {
					raw := "Expected success, but got an error:\n" + wrapper + "    " + detail
					finding := Extract(Input{Text: raw})[0]
					if finding.Canonical != detail || finding.RuleID != "assertion.context" {
						t.Fatalf("lost dotted error detail: got %+v, want %q", finding, detail)
					}
					if wrapper != "" && finding.Key != keys[i] {
						t.Fatalf("type wrapper changed semantic identity for %q", detail)
					}
					keys[i] = finding.Key
				}
			}
			if keys[0] == keys[1] {
				t.Fatal("distinct causes were merged after a period in the detail line")
			}
		})
	}
}

func TestGomegaStandaloneEllipsisIsNotAssertionEvidence(t *testing.T) {
	t.Parallel()

	for _, wrapper := range []string{"", "    <*errors.errorString | 0x1234>:\n"} {
		raw := "Expected success, but got an error:\n" + wrapper + "    ...\n"
		if detail := extractGomegaSuccessFailureContext(raw); detail != "" {
			t.Fatalf("ellipsis was selected as assertion evidence: %q", detail)
		}
		if finding := Extract(Input{Text: raw})[0]; finding.RuleID == "assertion.context" || finding.Canonical == "..." {
			t.Fatalf("ellipsis produced an assertion-context finding: %+v", finding)
		}
	}
}

func TestExtractGomegaSuccessFailureSkipsLabelLine(t *testing.T) {
	t.Parallel()

	raw := `Expected success, but got an error:
    IDMS verification failed:
        No trust bundle available for cluster`

	got := extractGomegaSuccessFailureContext(raw)
	if strings.HasSuffix(strings.TrimSpace(got), ":") {
		t.Fatalf("extractGomegaSuccessFailureContext should skip label lines ending with ':', got=%q", got)
	}
	if !strings.Contains(strings.ToLower(got), "no trust bundle") {
		t.Fatalf("expected the actual error detail line, got=%q", got)
	}
}

func TestGomegaDeadlineRetainsUnavailableOperator(t *testing.T) {
	t.Parallel()
	var previousKey string
	for _, operator := range []string{"image-registry", "ingress"} {
		detail := "cluster operators not available: " + operator + " (Available=False, Progressing=True, Degraded=True)"
		plain := Extract(Input{Text: "context deadline exceeded\n" + detail})[0]
		for _, annotation := range []string{"", "    <*errors.joinError | 0x1234>:\n"} {
			raw := "Expected success, but got an error:\n" + annotation + "    context deadline exceeded\n    " + detail + "\n    {\n        errs: [],\n    }"
			got := Extract(Input{Text: raw})[0]
			if !strings.Contains(got.Canonical, detail) || got.Key != plain.Key {
				t.Fatalf("assertion wrapper lost the actual operator: %+v / %+v", got, plain)
			}
		}
		if previousKey == plain.Key {
			t.Fatal("different unavailable operators merged")
		}
		previousKey = plain.Key
	}
	const context = "failed waiting for the requested operation to stabilize"
	withDetail := Extract(Input{Text: "Expected success, but got an error:\n    " + context + "\n    context deadline exceeded\n    cluster operators not available: ingress"})[0]
	withoutDetail := Extract(Input{Text: "Expected success, but got an error:\n    " + context})[0]
	if withDetail.Key != withoutDetail.Key {
		t.Fatalf("operator detail displaced meaningful assertion context: %+v / %+v", withDetail, withoutDetail)
	}
}

func TestExtractEvidenceGomegaOccurredExtracts(t *testing.T) {
	t.Parallel()

	raw := `fail [github.com/Azure/ARO-HCP/test/e2e/complete_cluster_create_multiversion.go:75]: Unexpected error:
    <*errors.errorString | 0xc001051550>: 
    no graph nodes found for stable-5.2
    {
        s: "no graph nodes found for stable-5.2",
    }
occurred`

	got := Extract(Input{Text: raw})[0].Canonical
	if strings.EqualFold(strings.TrimSpace(got), "occurred") {
		t.Fatalf("canonical should not be the Gomega boilerplate 'occurred', got=%q", got)
	}
	if !strings.Contains(strings.ToLower(got), "no graph nodes found") {
		t.Fatalf("canonical should contain inner error 'no graph nodes found', got=%q", got)
	}
}

func TestExtractEvidenceGomegaCauseStructExtracts(t *testing.T) {
	t.Parallel()

	raw := `fail [github.com/Azure/ARO-HCP/test/e2e/control_plane_automated_z_stream_upgrade.go:137]: Unexpected error:
    <wait.errInterrupted>: 
    timed out waiting for the condition
    {
        cause: <*errors.errorString | 0xc0009c2890>{
            s: "timed out waiting for the condition",
        },
    }
occurred`

	got := Extract(Input{Text: raw})[0].Canonical
	if strings.EqualFold(strings.TrimSpace(got), "cause: {") {
		t.Fatalf("canonical should not be 'cause: {', got=%q", got)
	}
	if strings.EqualFold(strings.TrimSpace(got), "occurred") {
		t.Fatalf("canonical should not be 'occurred', got=%q", got)
	}
	if !strings.Contains(strings.ToLower(got), "timed out waiting") {
		t.Fatalf("canonical should contain 'timed out waiting', got=%q", got)
	}
}

func TestExtractEvidenceGomegaJoinErrorOccurred(t *testing.T) {
	t.Parallel()

	raw := `fail [github.com/Azure/ARO-HCP/test/util/framework/per_test_framework.go:246]: Unexpected error:
    <*errors.joinError | 0xc000e4a0f0>: 
    found 1 managed resource groups left behind HCP clusters in cluster-listing-xk5f98
    {
        errs: [
            <*errors.errorString | 0xc00198c880>{
                s: "found 1 managed resource groups left behind HCP clusters in cluster-listing-xk5f98",
            },
        ],
    }
occurred`

	got := Extract(Input{Text: raw})[0].Canonical
	if strings.EqualFold(strings.TrimSpace(got), "occurred") {
		t.Fatalf("canonical should not be 'occurred', got=%q", got)
	}
	if !strings.Contains(strings.ToLower(got), "managed resource groups left behind") {
		t.Fatalf("canonical should contain 'managed resource groups left behind', got=%q", got)
	}
}

func TestBestGomegaInnerError(t *testing.T) {
	t.Parallel()

	text := `    <*errors.errorString | 0xc001051550>: 
    no graph nodes found for stable-5.2
    {
        s: "no graph nodes found for stable-5.2",
    }`

	got := bestGomegaInnerError(text)
	if !strings.Contains(got, "no graph nodes found") {
		t.Fatalf("expected inner error, got=%q", got)
	}
}

func TestExtractEvidenceLogfmtStepErrorExtracts(t *testing.T) {
	t.Parallel()

	raw := `time=2026-04-17T11:04:14.653Z level=INFO msg="Running step." serviceGroup=Microsoft.Azure.ARO.HCP.Management.Infra resourceGroup=management step=delete-non-swift-user-nodepools
time=2026-04-17T11:04:19.211Z level=ERROR msg="Step errored." serviceGroup=Microsoft.Azure.ARO.HCP.Management.Infra resourceGroup=management step=delete-non-swift-user-nodepools err="failed to prepare kubeconfig: failed to ensure cluster admin role: /me request is only valid with delegated authentication flow."`

	got := Extract(Input{Text: raw})[0].Canonical
	if strings.Contains(strings.ToLower(got), "step errored") {
		t.Fatalf("canonical phrase should not contain logfmt boilerplate 'Step errored.', got=%q", got)
	}
	if !strings.Contains(strings.ToLower(got), "failed to prepare kubeconfig") {
		t.Fatalf("canonical phrase should contain the actionable err= value, got=%q", got)
	}
}

func TestExtractEvidenceLogfmtImageMirrorPrefersInnerTransferFailure(t *testing.T) {
	t.Parallel()

	raw := `time=2026-04-20T03:12:18.644Z level=ERROR msg="Step errored." serviceGroup=Microsoft.Azure.ARO.HCP.RP.Frontend resourceGroup=global step=mirror-image err="error running Image Mirror Step, failed to execute shell command: Checking USE_OC_LOGIN_REGISTRIES: registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org
Setting up registry authentication for CI source registry.
info: Using registry public hostname registry.build05.ci.openshift.org
Saved credentials for registry.build05.ci.openshift.org into /tmp/tmp.w3CTaww54H/containers/auth.json
Logging into target ACR example-registry.
Login Succeeded
Mirroring image registry.build05.ci.openshift.org/ci-op-98gxy5d6/pipeline@sha256:94b3bb4a4fb4e0fc3d4dc38328ba5f9dde008d11c9255e631310d86a3a96523f to example-registry.azurecr.io/ci-op-98gxy5d6/pipeline:94b3bb4a4fb4e0fc3d4dc38328ba5f9dde008d11c9255e631310d86a3a96523f.
The image will still be available under it's original digest sha256:94b3bb4a4fb4e0fc3d4dc38328ba5f9dde008d11c9255e631310d86a3a96523f in the target registry.
Error: Put "https://example-registry.azurecr.io/v2/ci-op-98gxy5d6/pipeline/blobs/uploads/2ec77b7f-548b-4f97-9b7f-430a6c8db396?_nouploadcache=false&_state=...": read tcp 172.24.116.8:38578->172.64.66.1:443: read: connection reset by peer
 exit status 1"`

	got := Extract(Input{Text: raw})[0].Canonical
	lowered := strings.ToLower(got)
	if strings.Contains(lowered, "checking use_oc_login_registries") {
		t.Fatalf("expected canonical phrase to skip image-mirror setup preamble, got=%q", got)
	}
	if !strings.Contains(lowered, "connection reset by peer") {
		t.Fatalf("expected canonical phrase to keep the inner transfer failure, got=%q", got)
	}
}

func TestExtractEvidenceLogfmtImageMirrorPrefersRegistryResolutionFailure(t *testing.T) {
	t.Parallel()

	raw := `time=2026-05-05T04:33:39.731Z level=ERROR msg="Step errored." serviceGroup=Microsoft.Azure.ARO.HCP.Velero resourceGroup=global step=mirror-hypershift-plugin-image err="error running Image Mirror Step, failed to execute shell command: Checking USE_OC_LOGIN_REGISTRIES: registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org registry.build05.ci.openshift.org
Configure authentication for source registry registry.redhat.io using synthetic test credentials.
Logging into target ACR example-registry.
Login Succeeded
Mirroring image registry.redhat.io/oadp/oadp-hypershift-velero-plugin-rhel9@sha256:381926cbc8ac3a769b17174452453ddc98c731981332374de7a0927617513a96 to example-registry.azurecr.io/oadp/oadp-hypershift-velero-plugin-rhel9:381926cbc8ac3a769b17174452453ddc98c731981332374de7a0927617513a96.
The image will still be available under it's original digest sha256:381926cbc8ac3a769b17174452453ddc98c731981332374de7a0927617513a96 in the target registry.
Error response from registry: failed to resolve sha256:381926cbc8ac3a769b17174452453ddc98c731981332374de7a0927617513a96: unavailable: Server error encountered while finding repo
 exit status 1"`

	got := Extract(Input{Text: raw})[0].Canonical
	lowered := strings.ToLower(got)
	if strings.Contains(lowered, "checking use_oc_login_registries") {
		t.Fatalf("expected canonical phrase to skip image-mirror setup preamble, got=%q", got)
	}
	if !strings.Contains(lowered, "failed to resolve") || !strings.Contains(lowered, "server error encountered while finding repo") {
		t.Fatalf("expected canonical phrase to keep the registry resolution failure, got=%q", got)
	}
}

func TestGomegaNestedUnexpectedErrorRetainsCause(t *testing.T) {
	t.Parallel()

	var previousKey string
	for _, cause := range []string{"connect: connection refused", "i/o timeout"} {
		var causeKey string
		for _, variant := range []struct {
			wrapper string
			context string
			address string
		}{
			{"Consistently", `failed to compute post-upgrade node pool hash for "nodepool-ab123"`, "192.0.2.1"},
			{"Eventually", `failed to inspect cluster state for "cluster-cd456"`, "192.0.2.2"},
		} {
			detail := `list nodes: Get "https://api.example.test/api/v1/nodes": dial tcp ` + variant.address + ":443: " + cause
			raw := "diagnostic π\nThe function passed to " + variant.wrapper + " failed at /src/check.go:42 with:\n" +
				variant.context + "\nUnexpected error:\n    <*fmt.wrapError | 0x1234>:\n    " + detail +
				"\n    {\n        err: <*url.Error>{},\n    }\noccurred"
			findings := Extract(Input{Text: raw, Source: "e2e", TestName: "node pool stability"})
			if len(findings) != 1 {
				t.Fatalf("nested error changed finding cardinality: %+v", findings)
			}
			got := findings[0]
			if !strings.Contains(got.Canonical, "list nodes:") || !strings.Contains(got.Canonical, cause) {
				t.Fatalf("outer context displaced the actual error: %+v", got)
			}
			if causeKey != "" && got.Key != causeKey {
				t.Fatalf("wrapper, outer context or address changed cause identity: %+v", got)
			}
			causeKey = got.Key
			if len(got.Locations) != 1 || got.Locations[0].Start != strings.Index(raw, detail) ||
				got.Locations[0].End != strings.Index(raw, detail)+len(detail) {
				t.Fatalf("selected error does not retain its raw UTF-8 byte span: %+v", got)
			}
		}
		if causeKey == previousKey {
			t.Fatal("connection refusal and timeout merged")
		}
		previousKey = causeKey
	}
}

func TestGomegaNestedUnexpectedErrorPreservesSelectionBoundaries(t *testing.T) {
	t.Parallel()

	const context = "failed to inspect node pool state"
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{"untyped diagnostic", "untyped diagnostic\n    <*errors.errorString>:\n    unrelated diagnostic", context},
		{"empty typed error", "    <*fmt.wrapError>:\n    {\n        err: nil,\n    }", context},
		{"multiline error", "    <*errors.errorString>:\n    client diagnostics\n    error: credentials are required", "error: credentials are required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := context + "\nUnexpected error:\n" + test.body + "\noccurred"
			got := Extract(Input{Text: raw})[0]
			if got.Key != Extract(Input{Text: test.want})[0].Key {
				t.Fatalf("nested block displaced meaningful evidence: %+v", got)
			}
		})
	}

	const inner = "list nodes: Unauthorized"
	meaningful := "Expected success, but got an error:\n    failed to stabilize the workload"
	baseline := Extract(Input{Text: meaningful})[0]
	nested := Extract(Input{Text: meaningful + "\nUnexpected error:\n    <*errors.errorString>:\n    " + inner})[0]
	if baseline.Key != nested.Key {
		t.Fatalf("nested error displaced existing assertion context: %+v / %+v", baseline, nested)
	}
}

func TestGomegaNestedUnexpectedErrorPreservesAzurePrecedence(t *testing.T) {
	t.Parallel()

	raw := "failed to inspect node pool state\nUnexpected error:\n    <*fmt.wrapError>:\n" +
		"    list nodes: diagnostic\nERROR CODE: DeploymentFailed\n" +
		`{"error":{"code":"DeploymentFailed","details":[{"code":"AuthorizationFailed","message":"permission denied"}]}}`
	got := Extract(Input{Text: raw})[0]
	if got.OuterCode != "DeploymentFailed" || got.DetailCode != "AuthorizationFailed" ||
		!strings.Contains(got.Canonical, "permission denied") {
		t.Fatalf("nested assertion displaced Azure detail: %+v", got)
	}
}

func TestGomegaMatcherNarrationRetainsFailureCondition(t *testing.T) {
	t.Parallel()

	var previousKey string
	for _, reason := range []string{"BackupKMSKeyFingerprintMismatch", "BackupExpired"} {
		detail := `recovery 1 ended in state Failed, phase "Failed"; expected Completed. conditions: RecoveryInputsValidated=False(` + reason + ")"
		var reasonKey string
		for _, narration := range []string{
			"",
			"At one point, however, the function did return successfully.\n",
			"At one point, however, the function did return successfully.\nYet, Eventually failed because the matcher was not satisfied:\n",
			"At one point, however, the function did return successfully.\nYet, Consistently failed because the matcher was not satisfied:\n",
		} {
			raw := "diagnostic π\ncluster recovery should reach Completed\n" + detail + "\n" + narration +
				"Expected\n    <RecoveryState>: Pending\nto equal\n    <RecoveryState>: Completed"
			findings := Extract(Input{Text: raw, Source: "e2e", TestName: "recovery reaches Completed"})
			if len(findings) != 1 {
				t.Fatalf("matcher narration changed finding cardinality: %+v", findings)
			}
			got := findings[0]
			if !strings.Contains(got.Canonical, "RecoveryInputsValidated=False("+reason+")") ||
				!strings.Contains(got.Canonical, `state Failed, phase "Failed"; expected Completed`) {
				t.Fatalf("matcher narration displaced the recovery condition: %+v", got)
			}
			if reasonKey != "" && got.Key != reasonKey {
				t.Fatalf("matcher narration fragmented the same failure: %+v", got)
			}
			reasonKey = got.Key
			start := strings.Index(raw, detail)
			if len(got.Locations) != 1 || got.Locations[0] != (Location{Start: start, End: start + len(detail)}) {
				t.Fatalf("selected recovery condition lost its raw byte span: %+v", got)
			}
		}
		if previousKey == reasonKey {
			t.Fatal("different recovery conditions merged")
		}
		previousKey = reasonKey
	}
}

func TestGomegaMatcherNarrationPreservesExtendedDiagnosticLines(t *testing.T) {
	t.Parallel()

	for _, detail := range []string{
		"At one point, however, the function did return successfully. RecoveryInputsValidated=False(BackupExpired)",
		"Yet, Eventually failed because the matcher was not satisfied: RecoveryInputsValidated=False(BackupExpired)",
		"Yet, Consistently failed because the matcher was not satisfied: RecoveryInputsValidated=False(BackupExpired)",
	} {
		raw := "recovery should complete\n" + detail + "\nExpected\n    <RecoveryState>: Pending\nto equal\n    <RecoveryState>: Completed"
		got := Extract(Input{Text: raw})[0]
		if !strings.Contains(got.Canonical, "RecoveryInputsValidated=False(BackupExpired)") {
			t.Fatalf("diagnostic text was discarded with narration: %+v", got)
		}
	}
}
