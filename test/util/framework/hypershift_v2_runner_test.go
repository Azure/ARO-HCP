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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

const v2TestResourceID = "/subscriptions/customer-sub/resourceGroups/customer-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/customer-cluster"

func TestHyperShiftV2ConfigValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		labelFilter     string
		change          func(*HyperShiftV2Config)
		wantErr         string
		wantValid       bool
		wantLabelFilter string
	}{
		{name: "When the label filter is empty, it should use the default feature-label filter", labelFilter: "", wantValid: true, wantLabelFilter: DefaultHyperShiftV2LabelFilter},
		{name: "When the label filter is whitespace, it should use the default feature-label filter", labelFilter: "   ", wantValid: true, wantLabelFilter: DefaultHyperShiftV2LabelFilter},
		{name: "When a custom label filter is supplied, it should trim and accept the configuration", labelFilter: " hosted-cluster-health && !lifecycle ", wantValid: true, wantLabelFilter: "hosted-cluster-health && !lifecycle"},
		{name: "When the binary is missing, it should fail before provisioning", change: func(c *HyperShiftV2Config) { c.Binary += "-missing" }, wantErr: "executable"},
		{name: "When management access is missing, it should fail before provisioning", change: func(c *HyperShiftV2Config) { c.ManagementKubeconfig = "" }, wantErr: "HYPERSHIFT_V2_MANAGEMENT_KUBECONFIG"},
		{name: "When the management kubeconfig is invalid, it should fail before provisioning", change: func(c *HyperShiftV2Config) { c.ManagementKubeconfig += "-missing" }, wantErr: "management kubeconfig"},
		{name: "When the artifact destination is missing, it should fail before provisioning", change: func(c *HyperShiftV2Config) { c.ArtifactDir = "" }, wantErr: "artifact directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			config := newHyperShiftV2Fixture(t)
			g.Expect(os.WriteFile(config.Binary, []byte("#!/bin/sh\nexit 0\n"), 0700)).To(Succeed(), "create a local executable")
			config.LabelFilter = tt.labelFilter
			if tt.change != nil {
				tt.change(&config)
			}
			err := config.Validate()
			if tt.wantValid {
				g.Expect(err).NotTo(HaveOccurred(), "valid prerequisites should pass validation")
				g.Expect(config.effectiveLabelFilter()).To(Equal(tt.wantLabelFilter), "the effective label filter should resolve as expected")
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "invalid prerequisites must fail clearly")
		})
	}
}

func TestResolveHyperShiftV2Target(t *testing.T) {
	t.Parallel()
	cluster := func(name, namespace, resourceID string) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedCluster",
			"metadata": map[string]interface{}{
				"name": name, "namespace": namespace,
				"annotations": map[string]interface{}{hypershiftv1beta1.ManagedAzureResourceIDAnnotation: resourceID},
			},
		}}
	}
	tests := []struct {
		name    string
		objects []runtime.Object
		want    types.NamespacedName
		wantErr string
	}{
		{
			name: "When an exact resource annotation matches, it should use the actual HC name and namespace",
			objects: []runtime.Object{cluster("internal-name", "actual-hc-namespace", strings.ToUpper(v2TestResourceID)),
				cluster("customer-cluster", "unrelated-namespace", v2TestResourceID+"-other")},
			want: types.NamespacedName{Name: "internal-name", Namespace: "actual-hc-namespace"},
		},
		{
			name:    "When no HC belongs to the resource, it should fail instead of choosing another cluster",
			objects: []runtime.Object{cluster("customer-cluster", "wrong-customer", strings.Replace(v2TestResourceID, "customer-sub", "other-sub", 1))},
			wantErr: "found 0",
		},
		{
			name:    "When multiple HCs match, it should reject the ambiguous target",
			objects: []runtime.Object{cluster("a", "ns-a", v2TestResourceID), cluster("b", "ns-b", v2TestResourceID)},
			wantErr: "found 2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			gvr := schema.GroupVersionResource{Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "hostedclusters"}
			client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "HostedClusterList"}, tt.objects...)
			target, err := resolveHyperShiftV2Target(t.Context(), client, v2TestResourceID)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "target discovery should explain why it cannot select a cluster")
				return
			}
			g.Expect(err).NotTo(HaveOccurred(), "target discovery should succeed")
			g.Expect(target).To(BeComparableTo(tt.want), "the adapter should use the HC namespace rather than the control-plane namespace")
		})
	}
}

func TestHyperShiftV2Args(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		labelFilter string
	}{
		{name: "When the default filter is passed, it should forward the default feature-label filter", labelFilter: DefaultHyperShiftV2LabelFilter},
		{name: "When hosted-cluster-conditions is passed, it should forward hosted-cluster-conditions", labelFilter: "hosted-cluster-conditions"},
		{name: "When a Ginkgo boolean expression is passed, it should forward it verbatim", labelFilter: "hosted-cluster-health && !lifecycle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			args := hyperShiftV2Args(tt.labelFilter, "/tmp/junit.xml")
			g.Expect(args).To(ContainElement("-test.run=^TestE2EV2$"), "the child should run the v2 suite")
			g.Expect(args).To(ContainElement("--ginkgo.label-filter="+tt.labelFilter), "the child should select the configured label filter")
			g.Expect(args).To(ContainElement("--ginkgo.fail-on-empty"), "the child should fail if selection is empty")
			g.Expect(args).To(ContainElement("--e2e.junit-report=/tmp/junit.xml"), "the child should write a fresh native JUnit report")
		})
	}
}

func TestValidateHyperShiftV2JUnit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		report  string
		wantErr string
	}{
		{
			name:   "When testcases pass under testsuites, it should accept the report",
			report: `<testsuites><testsuite><testcase name="check one"/><testcase name="check two"/></testsuite></testsuites>`,
		},
		{
			name:   "When a single testsuite root passes, it should accept the report",
			report: `<testsuite><testcase name="check one"/></testsuite>`,
		},
		{
			name:   "When passing testcases are mixed with runtime skips, it should accept the report",
			report: `<testsuites><testsuite><testcase name="passing check"/><testcase name="aws only check"><skipped/></testcase></testsuite></testsuites>`,
		},
		{
			name:   "When an informing testcase fails via attribute, it should accept the report if at least one testcase passes",
			report: `<testsuites><testsuite><testcase name="passing check"/><testcase name="informing check" lifecycle="informing"><failure>assertion failed</failure></testcase></testsuite></testsuites>`,
		},
		{
			name:   "When an informing testcase errors via property, it should accept the report if at least one testcase passes",
			report: `<testsuites><testsuite><testcase name="passing check"/><testcase name="informing check"><properties><property name="lifecycle" value="informing"/></properties><error>boom</error></testcase></testsuite></testsuites>`,
		},
		{
			name:    "When a blocking testcase fails, it should reject the report",
			report:  `<testsuites><testsuite><testcase name="passing check"/><testcase name="blocking check"><failure>assertion failed</failure></testcase></testsuite></testsuites>`,
			wantErr: "blocking HyperShift v2 testcase",
		},
		{
			name:    "When a blocking testcase reports an error, it should reject the report",
			report:  `<testsuites><testsuite><testcase name="passing check"/><testcase name="blocking check"><error/></testcase></testsuite></testsuites>`,
			wantErr: "blocking HyperShift v2 testcase",
		},
		{
			name:    "When every testcase is skipped, it should reject the report",
			report:  `<testsuites><testsuite><testcase name="skipped check"><skipped/></testcase></testsuite></testsuites>`,
			wantErr: "no passing HyperShift v2 testcases",
		},
		{
			name:    "When every testcase is an informing failure, it should reject the report",
			report:  `<testsuites><testsuite><testcase name="informing check" lifecycle="informing"><failure>failed</failure></testcase></testsuite></testsuites>`,
			wantErr: "no passing HyperShift v2 testcases",
		},
		{
			name:    "When selection is empty, it should reject the report",
			report:  `<testsuites><testsuite/></testsuites>`,
			wantErr: "empty HyperShift v2 JUnit report",
		},
		{
			name:    "When testsuites has no testsuite child, it should reject the report",
			report:  `<testsuites/>`,
			wantErr: "missing testsuite element",
		},
		{
			name:    "When the root element is unexpected, it should reject the report",
			report:  `<report><testcase name="check"/></report>`,
			wantErr: "unexpected root element",
		},
		{
			name:    "When a testcase lacks a name, it should reject the report",
			report:  `<testsuite><testcase name="   "/></testsuite>`,
			wantErr: "without a name",
		},
		{
			name:    "When the report is malformed XML, it should fail",
			report:  `<testsuite><testcase`,
			wantErr: "decode",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			path := filepath.Join(t.TempDir(), "junit.xml")
			g.Expect(os.WriteFile(path, []byte(tt.report), 0600)).To(Succeed(), "write the native JUnit fixture")
			err := validateHyperShiftV2JUnit(path)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "an invalid or blocking-failed report must not pass")
				return
			}
			g.Expect(err).NotTo(HaveOccurred(), "a valid report with passing checks and no blocking failures should be accepted")
		})
	}
}

func TestRunHyperShiftV2(t *testing.T) {
	const passingReport = `<testsuites><testsuite><testcase name="passing check"/><testcase name="skipped platform check"><skipped/></testcase><testcase name="informing check" lifecycle="informing"><failure>non-blocking</failure></testcase></testsuite></testsuites>`

	tests := []struct {
		name            string
		labelFilter     string
		wantLabelFilter string
		script          string
		wantErr         string
		timeout         time.Duration
	}{
		{
			name:            "When labelFilter is empty, it should use the default feature-label filter",
			labelFilter:     "",
			wantLabelFilter: DefaultHyperShiftV2LabelFilter,
			script:          "exit 0",
		},
		{
			name:            "When a custom labelFilter is supplied, it should pass it and record it in target.json",
			labelFilter:     "hosted-cluster-health && !lifecycle",
			wantLabelFilter: "hosted-cluster-health && !lifecycle",
			script:          "exit 0",
		},
		{
			name:            "When the child fails despite a passing report, it should propagate the exit status",
			labelFilter:     "hosted-cluster-health",
			wantLabelFilter: "hosted-cluster-health",
			script:          "exit 9",
			wantErr:         "exit status 9",
		},
		{
			name:            "When the child succeeds without a report, it should fail",
			labelFilter:     "hosted-cluster-health",
			wantLabelFilter: "hosted-cluster-health",
			script:          "rm \"$report\"\nexit 0",
			wantErr:         "JUnit report",
		},
		{
			name:            "When cancellation interrupts the child, it should return promptly",
			labelFilter:     "hosted-cluster-health",
			wantLabelFilter: "hosted-cluster-health",
			script:          "exec sleep 60",
			wantErr:         "context deadline exceeded",
			timeout:         500 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			config := newHyperShiftV2Fixture(t)
			config.LabelFilter = tt.labelFilter
			// Ambient settings from another invocation must not redirect the child.
			t.Setenv("KUBECONFIG", "/wrong-service-kubeconfig")
			t.Setenv("KUBECONFIG_SOURCE", "/wrong-source-kubeconfig")
			t.Setenv("E2E_HOSTED_CLUSTER_NAME", "wrong-cluster")
			t.Setenv("E2E_SHOW_ENV_HELP", "1")
			t.Setenv("MANAGED_SERVICE", "inherited-value")

			script := "#!/bin/sh\nset -eu\n" +
				"[ \"$E2E_HOSTED_CLUSTER_NAME\" = internal-name ]\n" +
				"[ \"$E2E_HOSTED_CLUSTER_NAMESPACE\" = actual-hc-namespace ]\n" +
				"[ -z \"$KUBECONFIG_SOURCE\" ]\n[ -z \"$E2E_SHOW_ENV_HELP\" ]\n" +
				"[ \"$KUBECONFIG\" = " + config.ManagementKubeconfig + " ]\n" +
				"[ \"$MANAGED_SERVICE\" = inherited-value ]\n" +
				"found_filter=no\nfound_fail_on_empty=no\n" +
				"for arg in \"$@\"; do\ncase \"$arg\" in " +
				"'--ginkgo.label-filter=" + tt.wantLabelFilter + "') found_filter=yes;; " +
				"--ginkgo.fail-on-empty) found_fail_on_empty=yes;; " +
				"--e2e.junit-report=*) report=${arg#*=};; esac\ndone\n" +
				"[ \"$found_filter\" = yes ]\n[ \"$found_fail_on_empty\" = yes ]\n" +
				"printf '%s' '" + passingReport + "' > \"$report\"\n" + tt.script + "\n"
			g.Expect(os.WriteFile(config.Binary, []byte(script), 0700)).To(Succeed(), "create a local child executable")
			ctx := t.Context()
			if tt.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.timeout)
				defer cancel()
			}
			start := time.Now()
			err := RunHyperShiftV2(ctx, config, v2TestResourceID, io.Discard)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "child failure should remain visible to the scenario")
			} else {
				g.Expect(err).NotTo(HaveOccurred(), "the child should verify the requested cluster")
				reports, globErr := filepath.Glob(filepath.Join(config.ArtifactDir, "run-*", "junit_hypershift_v2.xml"))
				g.Expect(globErr).NotTo(HaveOccurred(), "find the preserved JUnit result")
				g.Expect(reports).To(HaveLen(1), "preserve one native JUnit report")

				targetPath := filepath.Join(filepath.Dir(reports[0]), "target.json")
				targetBytes, readErr := os.ReadFile(targetPath)
				g.Expect(readErr).NotTo(HaveOccurred(), "read target.json metadata")
				var targetMeta struct {
					ResourceID  string               `json:"resourceID"`
					Target      types.NamespacedName `json:"target"`
					LabelFilter string               `json:"labelFilter"`
				}
				g.Expect(json.Unmarshal(targetBytes, &targetMeta)).To(Succeed(), "decode target.json metadata")
				g.Expect(targetMeta.ResourceID).To(Equal(v2TestResourceID))
				g.Expect(targetMeta.Target).To(Equal(types.NamespacedName{Name: "internal-name", Namespace: "actual-hc-namespace"}))
				g.Expect(targetMeta.LabelFilter).To(Equal(tt.wantLabelFilter))

				// A second invocation cannot pass by reading this first result.
				g.Expect(os.WriteFile(config.Binary, []byte("#!/bin/sh\nexit 0\n"), 0700)).To(Succeed(), "replace the executable with one that produces no report")
				g.Expect(RunHyperShiftV2(ctx, config, v2TestResourceID, io.Discard)).To(MatchError(ContainSubstring("JUnit report")), "a stale report must not satisfy a subsequent invocation")
			}
			if tt.timeout > 0 {
				g.Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue(), "preserve the cancellation cause")
				g.Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second), "cancellation must stop the child without waiting for its sleep")
			}
		})
	}
}

func newHyperShiftV2Fixture(t *testing.T) HyperShiftV2Config {
	t.Helper()
	g := NewWithT(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/hypershift.openshift.io/v1beta1/hostedclusters" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(map[string]interface{}{
			"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedClusterList",
			"metadata": metav1.ListMeta{},
			"items": []interface{}{map[string]interface{}{
				"apiVersion": "hypershift.openshift.io/v1beta1", "kind": "HostedCluster",
				"metadata": map[string]interface{}{
					"name": "internal-name", "namespace": "actual-hc-namespace",
					"annotations": map[string]string{hypershiftv1beta1.ManagedAzureResourceIDAnnotation: v2TestResourceID},
				},
			}},
		})
		if err != nil {
			t.Errorf("encode management API response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	kubeconfig := clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"management": {Server: server.URL}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"management": {}},
		Contexts:       map[string]*clientcmdapi.Context{"management": {Cluster: "management", AuthInfo: "management"}},
		CurrentContext: "management",
	}
	path := filepath.Join(dir, "management.kubeconfig")
	g.Expect(clientcmd.WriteToFile(kubeconfig, path)).To(Succeed(), "create local management access")
	return HyperShiftV2Config{Binary: filepath.Join(dir, "test-e2e-v2"), ManagementKubeconfig: path, ArtifactDir: filepath.Join(dir, "artifacts")}
}
