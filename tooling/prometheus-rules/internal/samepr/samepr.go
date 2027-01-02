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

// Package samepr checks new alert dependencies against deployed recording rules in the same workspace.
package samepr

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Git runs git with the given arguments and returns its standard output.
type Git func(args ...string) (string, error)

// ExecGit returns a Git that runs at the top level of the repository containing dir.
func ExecGit(dir string) (Git, error) {
	top, err := runGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	top = strings.TrimSpace(top)
	return func(args ...string) (string, error) { return runGit(top, args...) }, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// resolveBase returns the base commit, or a message explaining why the check is skipped.
func resolveBase(git Git, getenv func(string) string) (base, skip string, err error) {
	baseRef, jobType := getenv("BASE_REF"), getenv("JOB_TYPE")
	switch {
	case baseRef != "":
		if err := isCommit(git, baseRef); err != nil {
			return "", "", fmt.Errorf("BASE_REF %q is not a commit in this clone: %w", baseRef, err)
		}
		// A BASE_REF such as upstream/main can have advanced past the branch
		// point. Compare with the merge base, which the diffs use too, so
		// that every stage reads files from the same commit.
		mb, err := git("merge-base", baseRef, "HEAD")
		if err != nil {
			return "", "", fmt.Errorf("BASE_REF %q shares no history with HEAD: %w", baseRef, err)
		}
		return strings.TrimSpace(mb), "", nil
	case strings.HasPrefix(getenv("JOB_NAME"), "rehearse-"):
		return "", "alert metric check: SKIP (openshift/release rehearsal " + getenv("JOB_NAME") + ")", nil
	case jobType != "" && jobType != "presubmit":
		return "", "alert metric check: SKIP (JOB_TYPE=" + jobType + ")", nil
	case jobType == "presubmit":
		sha := getenv("PULL_BASE_SHA")
		if sha == "" {
			return "", "", errors.New("JOB_TYPE=presubmit but PULL_BASE_SHA is not set")
		}
		if err := isCommit(git, sha); err != nil {
			return "", "", fmt.Errorf("PULL_BASE_SHA %q is not a commit in this clone: %w", sha, err)
		}
		return sha, "", nil
	}
	out, err := git("merge-base", "HEAD", "origin/main")
	if err != nil {
		return "", fmt.Sprintf("WARNING: alert metric check skipped: no base commit (%v); set BASE_REF to run it", err), nil
	}
	return strings.TrimSpace(out), "", nil
}

func isCommit(git Git, rev string) error {
	_, err := git("cat-file", "-e", rev+"^{commit}")
	return err
}

// Run compares the committed rule corpus at the PR base and HEAD. The corpus test verifies their freshness independently.
func Run(w io.Writer, git Git, getenv func(string) string) error {
	base, skip, err := resolveBase(git, getenv)
	if err != nil {
		return err
	}
	if skip != "" {
		fmt.Fprintln(w, skip)
		return nil
	}
	head, legacy, err := readCorpus(git, "HEAD")
	if err != nil {
		return err
	}
	if legacy {
		return errors.New("HEAD corpus lacks rule dependencies")
	}
	files, err := git("ls-tree", "--name-only", base, "--", corpusPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(files) == "" {
		fmt.Fprintln(w, "alert metric check: SKIP (base predates the recording-rule inventory)")
		return nil
	}
	old, legacy, err := readCorpus(git, base)
	if err != nil {
		return err
	}
	if legacy {
		fmt.Fprintln(w, "alert metric check: SKIP (base predates the recording-rule inventory)")
		return nil
	}
	findings := violations(old, head)
	if len(findings) == 0 {
		fmt.Fprintln(w, "alert metric check: PASS")
		return nil
	}
	for _, finding := range findings {
		fmt.Fprintln(w, finding)
	}
	return fmt.Errorf("please split this PR: land the recording rule first and allow it to reach PROD before introducing the alert dependency")
}

const corpusPath = "test/util/alertdiagnostics/testdata/zz_fixture_TestRepositoryCorpus.yaml"
const ruleDirectory = "dev-infrastructure/modules/metrics/rules/"
const upstreamSource = "observability/alerts/kubernetesControlPlane-prometheusRule.yaml"

// Only the fields used by the gate are decoded. Diagnostic plans belong to alertdiagnostics.
type rule struct {
	Source   string
	Alert    string
	Record   string
	Uses     []string
	Open     bool
	Target   string `json:"-"`
	Upstream bool   `json:"-"`
}

// monitoring.bicep routes these deployed modules to distinct workspaces.
// Authored copies and unclassified deployments cannot establish a dependency.
func workspace(source string) string {
	switch source {
	case ruleDirectory + "generatedHCPRecordingRules.bicep",
		ruleDirectory + "generatedDevHcpsPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedHCPPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedKustoOnlyHCPPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedRPHCPPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedSLHCPPrometheusAlertingRules.bicep":
		return "hcps"
	case ruleDirectory + "generatedRecordingRules.bicep",
		ruleDirectory + "defaultRecordingRuleGroups.bicep",
		ruleDirectory + "generatedDevServicesPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedKustoOnlyServicePrometheusAlertingRules.bicep",
		ruleDirectory + "generatedMsftPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedRPPrometheusAlertingRules.bicep",
		ruleDirectory + "generatedSREServicePrometheusAlertingRules.bicep",
		"dev-infrastructure/modules/metrics/underlay-clusters-metric.bicep":
		return "services"
	default:
		return ""
	}
}

func readCorpus(git Git, rev string) (deployed []rule, legacy bool, err error) {
	content, err := git("show", rev+":"+corpusPath)
	if err != nil {
		return nil, false, err
	}
	var entries []rule
	if err := yaml.Unmarshal([]byte(content), &entries); err != nil {
		return nil, false, fmt.Errorf("%s corpus: %w", rev, err)
	}
	if len(entries) == 0 {
		return nil, false, fmt.Errorf("%s corpus is empty", rev)
	}
	type identity struct{ alert, record string }
	upstream := map[identity]bool{}
	legacyAlerts := 0
	for _, r := range entries {
		if (r.Alert == "") == (r.Record == "") || r.Source == "" {
			return nil, false, fmt.Errorf("%s: invalid corpus rule in %q", rev, r.Source)
		}
		if r.Uses == nil && r.Alert != "" {
			legacyAlerts++
		} else if r.Uses == nil {
			return nil, false, fmt.Errorf("%s: missing uses for %s", rev, r.Record)
		}
		if r.Source == upstreamSource {
			upstream[identity{r.Alert, r.Record}] = true
		}
	}
	if legacyAlerts == len(entries) {
		return nil, true, nil
	}
	if legacyAlerts != 0 {
		return nil, false, fmt.Errorf("%s: incomplete corpus dependency data", rev)
	}
	for _, r := range entries {
		r.Target = workspace(r.Source)
		if r.Target != "" {
			r.Upstream = r.Source == ruleDirectory+"defaultRecordingRuleGroups.bicep" || upstream[identity{r.Alert, r.Record}]
			deployed = append(deployed, r)
		}
	}
	return deployed, false, nil
}

type key struct{ target, name string }
type ruleIndex map[key][]rule

func index(inv []rule) (alerts, records ruleIndex) {
	alerts, records = ruleIndex{}, ruleIndex{}
	for _, r := range inv {
		if r.Record != "" {
			k := key{r.Target, r.Record}
			records[k] = append(records[k], r)
		} else if r.Alert != "" {
			k := key{r.Target, r.Alert}
			alerts[k] = append(alerts[k], r)
		}
	}
	return alerts, records
}

// dependencies records one shortest path to each selected name, including raw metrics.
// At base, follow every possible producer so ambiguity cannot turn an old use into a new one.
// At HEAD, follow only unambiguous, existing recording rules. A new output terminates a path.
func dependencies(roots []rule, records, baseRecords ruleIndex) (map[string][]string, bool) {
	type step struct {
		rule rule
		path []string
	}
	var queue []step
	for _, root := range roots {
		queue = append(queue, step{rule: root})
	}
	paths := map[string][]string{}
	open := false
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		open = open || current.rule.Open
		for _, name := range current.rule.Uses {
			if _, seen := paths[name]; seen {
				continue
			}
			path := append(slices.Clone(current.path), name)
			paths[name] = path
			k := key{current.rule.Target, name}
			producers := records[k]
			if baseRecords != nil && (len(baseRecords[k]) == 0 || len(producers) != 1 || producers[0].Upstream) {
				continue
			}
			for _, producer := range producers {
				queue = append(queue, step{producer, path})
			}
		}
	}
	return paths, open
}

func violations(old, head []rule) []string {
	oldAlerts, oldRecords := index(old)
	_, records := index(head)
	var findings []string
	for _, alert := range head {
		if alert.Alert == "" || alert.Upstream {
			continue
		}
		previous, uncertain := dependencies(oldAlerts[key{alert.Target, alert.Alert}], oldRecords, nil)
		if uncertain {
			continue
		}
		current, _ := dependencies([]rule{alert}, records, oldRecords)
		for _, name := range slices.Sorted(maps.Keys(current)) {
			k := key{alert.Target, name}
			if _, used := previous[name]; used || len(oldRecords[k]) != 0 || len(records[k]) != 1 || records[k][0].Upstream {
				continue
			}
			chain := []string{fmt.Sprintf("%s (%s)", alert.Alert, alert.Source)}
			for _, via := range current[name] {
				chain = append(chain, fmt.Sprintf("%s (%s)", via, records[key{alert.Target, via}][0].Source))
			}
			findings = append(findings, fmt.Sprintf("ERROR [%s]: %s (new recording rule)", alert.Target, strings.Join(chain, " -> ")))
		}
	}
	slices.Sort(findings)
	return slices.Compact(findings)
}
