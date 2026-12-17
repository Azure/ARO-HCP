// Copyright 2025 Microsoft Corporation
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

package testrunner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	batchv1 "k8s.io/api/batch/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/Azure/ARO-HCP/tooling/helmtest/internal"
)

// flagEffect classifies how a HyperShift operator install flag or environment
// variable affects worker node configuration.
type flagEffect int

const (
	// flagSafe indicates the flag does not affect worker node configuration.
	// It controls operator-level behavior only (webhooks, monitoring, CRD
	// management) and will be silently ignored by this test.
	flagSafe flagEffect = iota

	// flagNodeAffecting indicates the flag affects worker node configuration
	// and is tracked in a dedicated NodeRolloutConfig field. Changes to these
	// flags will appear in the golden fixture diff.
	flagNodeAffecting
)

// flagCategories is the single source of truth for classifying HyperShift
// operator install flags that are known to be safe or node-affecting. Every
// flag passed to `hypershift install` should either be classified here or be
// intentionally left unclassified so it surfaces in AdditionalInstallArgs in
// the golden fixture for explicit review.
//
// To determine whether a flag is safe or node-affecting, review the HyperShift
// install command source code and verify:
//  1. The flag does not modify any NodePool, Machine, or MachineSet spec
//  2. The flag does not change container images used by worker nodes
//  3. The flag does not alter registry overrides or image pull configuration
//
// If uncertain, do NOT add the flag here -- leaving it unclassified causes the
// test to surface it for review, which is the safer default.
var flagCategories = map[string]flagEffect{
	// Safe: only affect operator-level behavior, no node impact
	"--enable-conversion-webhook":              flagSafe,
	"--managed-service":                        flagSafe,
	"--aro-hcp-key-vault-users-client-id":      flagSafe,
	"--platform-monitoring":                    flagSafe,
	"--enable-size-tagging":                    flagSafe,
	"--limit-crd-install":                      flagSafe,
	"--hypershift-image":                       flagSafe,
	"--install-scope":                          flagSafe, // phase selector (crds vs resources), does not affect node config
	"--disable-capi-migration":                 flagSafe,
	"--control-plane-release-pull-secret-name": flagSafe, // names the operator-side Secret used for control plane release image lookups, never for data plane content

	// Node-affecting: tracked in dedicated NodeRolloutConfig fields
	"--registry-overrides": flagNodeAffecting,
}

// envVarCategories is the single source of truth for classifying HyperShift
// operator environment variables set via --additional-operator-env-vars.
// Same classification rules as flagCategories.
var envVarCategories = map[string]flagEffect{
	// Safe: only affect operator-level behavior, no node impact
	"SHARED_INGRESS_AZURE_PIP_IP_TAGS": flagSafe,

	// Safe: this is only the operator default for worker NodePool HAProxy.
	// HyperShift prefers the NodePool annotation hypershift.openshift.io/haproxy-image,
	// which Clusters Service sets from clustersService.dataPlaneHAProxyImage.
	"IMAGE_SHARED_INGRESS_HAPROXY": flagSafe,
}

// nodeAffectingDigestPaths lists dotted config paths whose digest values affect
// worker node configuration. These paths are excluded from placeholder
// replacement during helm rendering so the golden fixture contains the real
// digest and any change surfaces as a diff requiring explicit review.
var nodeAffectingDigestPaths = []string{
	"clustersService.dataPlaneHAProxyImage.digest",
}

type NodeRolloutConfig struct {
	RegistryOverrides      []string `json:"registryOverrides" yaml:"registryOverrides"`
	DataPlaneHAProxyDigest string   `json:"dataPlaneHAProxyDigest,omitempty" yaml:"dataPlaneHAProxyDigest,omitempty"`
	AdditionalInstallArgs  []string `json:"additionalInstallArgs,omitempty" yaml:"additionalInstallArgs,omitempty"`
}

const nodeRolloutWarningHeader = `# WARNING: Changes to this file indicate HyperShift operator install flag
# changes that WILL trigger customer worker node replacements across all
# hosted clusters in affected regions.
#
# Before updating:
# 1. Document impact analysis in your PR description
# 2. Coordinate rollout scheduling with SRE
# 3. Run: UPDATE_NODE_ROLLOUT_FIXTURE=true go test -run TestNodeRolloutConfig -count=1 ./...
`

const nodeRolloutDiffMessage = `Node rollout configuration has changed!

Changes to these values will trigger customer worker node replacement
across all hosted clusters in affected regions.

Before updating, document the impact in your PR description and coordinate with SRE.
If this change is intentional, re-run with: UPDATE_NODE_ROLLOUT_FIXTURE=true go test -run TestNodeRolloutConfig -count=1 ./...`

func RunTestNodeRolloutConfig(t *testing.T, settingsPath string) {
	settings, err := internal.LoadSettings(settingsPath)
	assert.NoError(t, err)
	assert.NotNil(t, settings)

	runRolloutConfigTest(t, settings, "hypershift", extractNodeRolloutConfig, true)
	runRolloutConfigTest(t, settings, "cluster-service", extractDataPlaneHAProxyImage, false)
}

// runRolloutConfigTest renders every helm step for releaseName and records the
// worker node configuration inputs it exposes. missingIsFailure decides whether
// finding no step is an error, which keeps the HyperShift operator required
// while allowing topologies that do not deploy Clusters Service.
func runRolloutConfigTest(t *testing.T, settings *internal.Settings, releaseName string, extract func(string, map[string]any) (*NodeRolloutConfig, error), missingIsFailure bool) {
	helmSteps, err := internal.FindHelmStepsByReleaseName(settings.TopologyDir, settings.ConfigPath, releaseName)
	assert.NoError(t, err)
	if len(helmSteps) == 0 {
		if missingIsFailure {
			t.Fatalf("no %s helm steps found; if the service was renamed or moved, update the release name filter in this test", releaseName)
		}
		t.Logf("no %s helm steps found in this topology, skipping", releaseName)
		return
	}

	for _, helmStep := range helmSteps {
		testName := fmt.Sprintf("%s-%s", helmStep.AKSCluster, helmStep.HelmStep.ReleaseName)
		testCase := internal.TestCase{
			Name:         testName,
			Namespace:    helmStep.HelmStep.ReleaseNamespace,
			Values:       helmStep.ValuesFileFromRoot(settings.TopologyDir),
			HelmChartDir: helmStep.ChartDirFromRoot(settings.TopologyDir),
			TestData:     map[string]any{},
			Implicit:     true,
		}

		t.Run(testName, func(t *testing.T) {
			manifest, err := runTest(t.Context(), settings, testCase, withDigestSkipPaths(nodeAffectingDigestPaths))
			assert.NoError(t, err)

			cfg, err := internal.LoadConfigAndMerge(settings.ConfigPath, testCase.TestData)
			if err != nil {
				t.Fatalf("failed to load configuration: %v", err)
			}
			cfg = internal.ReplaceImageDigestExcluding(cfg, nodeAffectingDigestPaths)

			config, err := extract(manifest, cfg)
			if err != nil {
				t.Fatalf("failed to extract node rollout config: %v", err)
			}

			configYAML, err := sigsyaml.Marshal(config)
			if err != nil {
				t.Fatalf("failed to marshal node rollout config: %v", err)
			}

			output := nodeRolloutWarningHeader + string(configYAML)
			outputDir := filepath.Join(settings.TopologyDir, filepath.Dir(helmStep.PipelinePath))
			CompareWithFixture(t, output,
				WithGoldenDir(outputDir),
				WithUpdateEnv("UPDATE_NODE_ROLLOUT_FIXTURE"),
			)

			if t.Failed() {
				t.Log(nodeRolloutDiffMessage)
			}
		})
	}
}

func extractNodeRolloutConfig(manifest string, _ map[string]any) (*NodeRolloutConfig, error) {
	script, err := extractInstallScript(manifest)
	if err != nil {
		return nil, err
	}

	config := &NodeRolloutConfig{}

	if overrides, ok := extractFlag(script, "registry-overrides"); ok {
		entries := strings.Split(overrides, ",")
		sort.Strings(entries)
		config.RegistryOverrides = entries
	}

	additional := collectUnknownFlags(script)
	if len(additional) > 0 {
		sort.Strings(additional)
		config.AdditionalInstallArgs = additional
	}

	return config, nil
}

func extractInstallScript(manifest string) (string, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(manifest)), 4096)
	for {
		var job batchv1.Job
		if err := decoder.Decode(&job); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		if job.Kind != "Job" || job.Name != "install-hypershift" {
			continue
		}
		if len(job.Spec.Template.Spec.Containers) == 0 {
			return "", fmt.Errorf("install-hypershift Job has no containers")
		}
		cmd := job.Spec.Template.Spec.Containers[0].Command
		if len(cmd) < 3 {
			return "", fmt.Errorf("install-hypershift Job command has fewer than 3 elements")
		}
		return cmd[2], nil
	}
	return "", fmt.Errorf("install-hypershift Job not found in rendered manifest")
}

// extractDataPlaneHAProxyImage records the worker HAProxy digest Clusters
// Service passes to hosted clusters, which HyperShift applies as the NodePool
// annotation that decides worker node configuration. The rendered argument
// carries the placeholder digest, so the real value comes from the
// configuration the chart was rendered with.
func extractDataPlaneHAProxyImage(manifest string, cfg map[string]any) (*NodeRolloutConfig, error) {
	const (
		argPrefix = "--data-plane-ha-proxy-image="
		digestKey = "clustersService.dataPlaneHAProxyImage.digest"
	)

	if !strings.Contains(manifest, argPrefix) {
		return nil, fmt.Errorf("no container argument %s found in the rendered manifest", argPrefix)
	}

	digest, ok := lookupString(cfg, digestKey)
	if !ok || digest == "" {
		return nil, fmt.Errorf("configuration has no %s", digestKey)
	}

	return &NodeRolloutConfig{DataPlaneHAProxyDigest: digest}, nil
}

// lookupString reads a dotted configuration path, reporting whether it exists.
func lookupString(cfg map[string]any, path string) (string, bool) {
	var current any = cfg
	for _, key := range strings.Split(path, ".") {
		nested, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = nested[key]
		if !ok {
			return "", false
		}
	}
	value, ok := current.(string)
	return value, ok
}

// splitManifestDocuments decodes every YAML document in a rendered manifest so
// each one can be inspected without a typed schema.
func splitManifestDocuments(manifest string) []map[string]any {
	var documents []map[string]any
	for _, document := range strings.Split(manifest, "\n---") {
		if strings.TrimSpace(document) == "" {
			continue
		}
		var decoded map[string]any
		if err := sigsyaml.Unmarshal([]byte(document), &decoded); err != nil {
			continue
		}
		if decoded != nil {
			documents = append(documents, decoded)
		}
	}
	return documents
}

// deploymentArgs returns the container arguments of a rendered Deployment
// document, tolerating fields this test does not consume.
func deploymentArgs(document map[string]any) []string {
	spec, ok := document["spec"].(map[string]any)
	if !ok {
		return nil
	}
	template, ok := spec["template"].(map[string]any)
	if !ok {
		return nil
	}
	podSpec, ok := template["spec"].(map[string]any)
	if !ok {
		return nil
	}
	containers, ok := podSpec["containers"].([]any)
	if !ok {
		return nil
	}

	var args []string
	for _, container := range containers {
		containerMap, ok := container.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"command", "args"} {
			containerArgs, ok := containerMap[key].([]any)
			if !ok {
				continue
			}
			for _, arg := range containerArgs {
				if value, ok := arg.(string); ok {
					args = append(args, value)
				}
			}
		}
	}
	return args
}

func extractFlag(script, flagName string) (string, bool) {
	re := regexp.MustCompile(`--` + regexp.QuoteMeta(flagName) + `\s+"([^"]+)"`)
	if m := re.FindStringSubmatch(script); m != nil {
		return m[1], true
	}
	re = regexp.MustCompile(`--` + regexp.QuoteMeta(flagName) + `[=\s]+(\S+)`)
	if m := re.FindStringSubmatch(script); m != nil {
		val := strings.TrimRight(m[1], `\`)
		return val, true
	}
	return "", false
}

func extractEnvVar(script, envVarName string) string {
	re := regexp.MustCompile(regexp.QuoteMeta(envVarName) + `=(\S+)`)
	if m := re.FindStringSubmatch(script); m != nil {
		val := strings.TrimRight(m[1], `\`)
		return val
	}
	return ""
}

func collectUnknownFlags(script string) []string {
	// Remove line continuations so flags are found regardless of line breaks.
	normalized := strings.ReplaceAll(script, "\\\n", " ")

	flagRe := regexp.MustCompile(`--[a-zA-Z][\w-]*`)
	locs := flagRe.FindAllStringIndex(normalized, -1)
	names := flagRe.FindAllString(normalized, -1)

	var unknown []string
	for i, flagName := range names {
		// Text between the end of this flag name and the start of the next
		// flag (or end of string) contains this flag's value, if any.
		valueStart := locs[i][1]
		var valueEnd int
		if i+1 < len(locs) {
			valueEnd = locs[i+1][0]
		} else {
			valueEnd = len(normalized)
		}
		afterFlag := strings.TrimSpace(normalized[valueStart:valueEnd])

		var value string
		hasEquals := strings.HasPrefix(afterFlag, "=")
		if hasEquals {
			value = strings.TrimSpace(afterFlag[1:])
		} else {
			value = afterFlag
		}

		if flagName == "--additional-operator-env-vars" && value != "" {
			envName := strings.SplitN(value, "=", 2)[0]
			if _, classified := envVarCategories[envName]; classified {
				continue
			}
			unknown = append(unknown, flagName+" "+value)
			continue
		}

		if _, classified := flagCategories[flagName]; classified {
			continue
		}

		if value != "" {
			if hasEquals {
				unknown = append(unknown, flagName+"="+value)
			} else {
				unknown = append(unknown, flagName+" "+value)
			}
		} else {
			unknown = append(unknown, flagName)
		}
	}

	return unknown
}
