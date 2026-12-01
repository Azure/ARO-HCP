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

package hypershift

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

const (
	hyperShiftV2RunTimeout    = 20 * time.Minute
	hyperShiftV2ClientTimeout = 30 * time.Second
	hyperShiftV2ChildTimeout  = 15 * time.Minute
	hyperShiftV2WaitDelay     = 5 * time.Second
)

func clusterResourceID(subscriptionID, resourceGroupName, clusterName string) string {
	return fmt.Sprintf(
		"/subscriptions/%s/resourceGroups/%s/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/%s",
		subscriptionID, resourceGroupName, clusterName,
	)
}

// DefaultHyperShiftV2LabelFilter selects the Managed Azure-compatible
// HyperShift v2 feature groups when callers do not supply HYPERSHIFT_V2_LABEL_FILTER.
const DefaultHyperShiftV2LabelFilter = "(hosted-cluster-health || hosted-cluster-security || hosted-cluster-node-communication || hosted-cluster-metrics || control-plane-workloads || azure-workload-identity) && !lifecycle"

const hyperShiftV2LifecycleInforming = "informing"

// HyperShiftV2Config supplies the executable, management access, artifact
// destination, and Ginkgo label filter for verifying a cluster owned by an
// ARO-HCP test scenario.
type HyperShiftV2Config struct {
	Binary               string
	ManagementKubeconfig string
	ArtifactDir          string
	LabelFilter          string
}

// NewHyperShiftV2ConfigFromEnv builds a HyperShiftV2Config from process
// environment variables, defaulting LabelFilter to defaultLabelFilter (or
// DefaultHyperShiftV2LabelFilter when both are empty). Setting
// HYPERSHIFT_V2_LABEL_FILTER overrides the scenario default.
func NewHyperShiftV2ConfigFromEnv(artifactDir, defaultLabelFilter string) HyperShiftV2Config {
	labelFilter := strings.TrimSpace(os.Getenv("HYPERSHIFT_V2_LABEL_FILTER"))
	if labelFilter == "" {
		labelFilter = strings.TrimSpace(defaultLabelFilter)
	}
	return HyperShiftV2Config{
		Binary:               strings.TrimSpace(os.Getenv("HYPERSHIFT_V2_BINARY")),
		ManagementKubeconfig: strings.TrimSpace(os.Getenv("HYPERSHIFT_V2_MANAGEMENT_KUBECONFIG")),
		ArtifactDir:          artifactDir,
		LabelFilter:          labelFilter,
	}
}

// Enabled reports whether upstream HyperShift v2 verification is enabled.
func (c HyperShiftV2Config) Enabled() bool {
	return strings.TrimSpace(c.Binary) != ""
}

func (c HyperShiftV2Config) effectiveLabelFilter() string {
	if filter := strings.TrimSpace(c.LabelFilter); filter != "" {
		return filter
	}
	return DefaultHyperShiftV2LabelFilter
}

// Validate checks local prerequisites before the scenario provisions resources.
func (c HyperShiftV2Config) Validate() error {
	info, err := os.Stat(c.Binary)
	if err != nil {
		return fmt.Errorf("HyperShift v2 executable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("HyperShift v2 binary %q is not executable", c.Binary)
	}
	if c.ManagementKubeconfig == "" {
		return errors.New("HYPERSHIFT_V2_MANAGEMENT_KUBECONFIG must identify a management-cluster kubeconfig")
	}
	if _, err := clientcmd.BuildConfigFromFlags("", c.ManagementKubeconfig); err != nil {
		return fmt.Errorf("load HyperShift v2 management kubeconfig: %w", err)
	}
	if c.ArtifactDir == "" {
		return errors.New("HyperShift v2 artifact directory is required")
	}
	return nil
}

// RunHyperShiftV2 runs the configured upstream checks against the unique
// HostedCluster annotated with resourceID. It preserves native JUnit and process
// output and fails when no passing checks executed or any blocking check failed.
// The caller retains ownership of cluster readiness, diagnostics, and deletion.
func RunHyperShiftV2(ctx context.Context, config HyperShiftV2Config, resourceID string, output io.Writer) error {
	if err := config.Validate(); err != nil {
		return err
	}
	if _, err := azcorearm.ParseResourceID(resourceID); err != nil {
		return fmt.Errorf("invalid ARO-HCP resource ID: %w", err)
	}
	labelFilter := config.effectiveLabelFilter()
	ctx, cancel := context.WithTimeout(ctx, hyperShiftV2RunTimeout)
	defer cancel()
	managementConfig, err := clientcmd.BuildConfigFromFlags("", config.ManagementKubeconfig)
	if err != nil {
		return fmt.Errorf("load management kubeconfig: %w", err)
	}
	managementConfig.Timeout = hyperShiftV2ClientTimeout
	managementClient, err := dynamic.NewForConfig(managementConfig)
	if err != nil {
		return fmt.Errorf("create management client: %w", err)
	}
	target, err := resolveHyperShiftV2Target(ctx, managementClient, resourceID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(config.ArtifactDir, 0755); err != nil {
		return fmt.Errorf("create v2 artifact directory: %w", err)
	}
	// A new directory prevents a stale report from satisfying this invocation.
	dir, err := os.MkdirTemp(config.ArtifactDir, "run-")
	if err != nil {
		return fmt.Errorf("create v2 invocation directory: %w", err)
	}
	metadata, err := json.MarshalIndent(struct {
		ResourceID  string               `json:"resourceID"`
		Target      types.NamespacedName `json:"target"`
		LabelFilter string               `json:"labelFilter"`
	}{resourceID, target, labelFilter}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode v2 target metadata: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "target.json"), metadata, 0644); err != nil {
		return fmt.Errorf("write v2 target metadata: %w", err)
	}
	logFile, err := os.Create(filepath.Join(dir, "output.log"))
	if err != nil {
		return fmt.Errorf("create v2 output log: %w", err)
	}
	defer logFile.Close()
	junitPath := filepath.Join(dir, "junit_hypershift_v2.xml")
	cmd := exec.CommandContext(ctx, config.Binary, hyperShiftV2Args(labelFilter, junitPath)...)
	cmd.Env = append(os.Environ(),
		"KUBECONFIG="+config.ManagementKubeconfig,
		"KUBECONFIG_SOURCE=", "KUBECONFIG_TARGET=", "E2E_SHOW_ENV_HELP=",
		"E2E_HOSTED_CLUSTER_NAME="+target.Name,
		"E2E_HOSTED_CLUSTER_NAMESPACE="+target.Namespace,
		"ARTIFACT_DIR="+dir,
	)
	cmd.Stdout = io.MultiWriter(output, logFile)
	cmd.Stderr = cmd.Stdout
	cmd.WaitDelay = hyperShiftV2WaitDelay
	runErr := cmd.Run()
	if runErr != nil {
		runErr = fmt.Errorf("run HyperShift v2 checks (%s) for %s: %w", labelFilter, target, errors.Join(runErr, ctx.Err()))
	}
	return errors.Join(runErr, validateHyperShiftV2JUnit(junitPath))
}

func hyperShiftV2Args(labelFilter, junitPath string) []string {
	return []string{
		"-test.run=^TestE2EV2$",
		"--ginkgo.label-filter=" + labelFilter,
		"--ginkgo.fail-on-empty",
		"--ginkgo.no-color",
		"--ginkgo.timeout=" + hyperShiftV2ChildTimeout.String(),
		"--e2e.junit-report=" + junitPath,
	}
}

func resolveHyperShiftV2Target(ctx context.Context, client dynamic.Interface, resourceID string) (types.NamespacedName, error) {
	clusters, err := client.Resource(schema.GroupVersionResource{
		Group: "hypershift.openshift.io", Version: "v1beta1", Resource: "hostedclusters",
	}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return types.NamespacedName{}, fmt.Errorf("list management HostedClusters for %q: %w", resourceID, err)
	}
	var matches []types.NamespacedName
	for _, cluster := range clusters.Items {
		if strings.EqualFold(cluster.GetAnnotations()[hypershiftv1beta1.ManagedAzureResourceIDAnnotation], resourceID) {
			matches = append(matches, types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()})
		}
	}
	if len(matches) != 1 {
		return types.NamespacedName{}, fmt.Errorf("expected one HostedCluster annotated with Azure resource ID %q, found %d", resourceID, len(matches))
	}
	return matches[0], nil
}

type hyperShiftV2JUnitProperty struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type hyperShiftV2JUnitTestcase struct {
	Name       string                      `xml:"name,attr"`
	Lifecycle  string                      `xml:"lifecycle,attr"`
	Properties []hyperShiftV2JUnitProperty `xml:"properties>property"`
	Skipped    *struct{}                   `xml:"skipped"`
	Failure    *struct{}                   `xml:"failure"`
	Error      *struct{}                   `xml:"error"`
}

func (tc hyperShiftV2JUnitTestcase) isInforming() bool {
	if tc.Lifecycle == hyperShiftV2LifecycleInforming {
		return true
	}
	for _, prop := range tc.Properties {
		if prop.Name == "lifecycle" && prop.Value == hyperShiftV2LifecycleInforming {
			return true
		}
	}
	return false
}

func validateHyperShiftV2JUnit(path string) error {
	report, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open HyperShift v2 JUnit report: %w", err)
	}
	defer report.Close()
	decoder := xml.NewDecoder(report)

	var (
		rootSeen     bool
		hasTestsuite bool
		total        int
		passed       int
	)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decode HyperShift v2 JUnit report: %w", err)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !rootSeen {
			rootSeen = true
			switch start.Name.Local {
			case "testsuite":
				hasTestsuite = true
			case "testsuites":
			default:
				return fmt.Errorf("malformed HyperShift v2 JUnit report %s: unexpected root element %q", path, start.Name.Local)
			}
			continue
		}
		if start.Name.Local == "testsuite" {
			hasTestsuite = true
			continue
		}
		if start.Name.Local != "testcase" {
			continue
		}
		var testcase hyperShiftV2JUnitTestcase
		if err := decoder.DecodeElement(&testcase, &start); err != nil {
			return fmt.Errorf("decode HyperShift v2 testcase: %w", err)
		}
		if strings.TrimSpace(testcase.Name) == "" {
			return fmt.Errorf("malformed HyperShift v2 testcase without a name in %s", path)
		}
		total++
		if testcase.Failure != nil || testcase.Error != nil {
			if !testcase.isInforming() {
				return fmt.Errorf("blocking HyperShift v2 testcase %q failed; see %s", testcase.Name, path)
			}
			continue
		}
		if testcase.Skipped != nil {
			continue
		}
		passed++
	}
	if !rootSeen || !hasTestsuite {
		return fmt.Errorf("malformed HyperShift v2 JUnit report %s: missing testsuite element", path)
	}
	if total == 0 {
		return fmt.Errorf("empty HyperShift v2 JUnit report %s", path)
	}
	if passed == 0 {
		return fmt.Errorf("no passing HyperShift v2 testcases in %s", path)
	}
	return nil
}
