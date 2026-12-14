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

// Package samepr checks new alert dependencies against generator-selected recording rules.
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

	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/pkg/ruleinventory"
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

// Run compares committed inventories. The corpus test verifies their freshness independently.
func Run(w io.Writer, git Git, getenv func(string) string) error {
	base, skip, err := resolveBase(git, getenv)
	if err != nil {
		return err
	}
	if skip != "" {
		fmt.Fprintln(w, skip)
		return nil
	}
	head, err := readInventory(git, "HEAD")
	if err != nil {
		return err
	}
	files, err := git("ls-tree", "--name-only", base, "--", ruleinventory.Path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(files) == "" {
		fmt.Fprintln(w, "alert metric check: SKIP (base predates the recording-rule inventory)")
		return nil
	}
	old, err := readInventory(git, base)
	if err != nil {
		return err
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

func readInventory(git Git, rev string) (ruleinventory.Inventory, error) {
	var inv ruleinventory.Inventory
	content, err := git("show", rev+":"+ruleinventory.Path)
	if err != nil {
		return inv, err
	}
	if err := yaml.UnmarshalStrict([]byte(content), &inv); err != nil {
		return inv, fmt.Errorf("%s inventory: %w", rev, err)
	}
	if inv.Version != 1 {
		return inv, fmt.Errorf("%s: unsupported inventory version %d", rev, inv.Version)
	}
	return inv, nil
}

type key struct{ target, name string }
type ruleIndex map[key][]ruleinventory.Rule

func index(inv ruleinventory.Inventory) (alerts, records ruleIndex) {
	alerts, records = ruleIndex{}, ruleIndex{}
	for _, r := range inv.Rules {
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
func dependencies(roots []ruleinventory.Rule, records, baseRecords ruleIndex) (map[string][]string, bool) {
	type step struct {
		rule ruleinventory.Rule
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
			if baseRecords != nil && (len(baseRecords[k]) == 0 || len(producers) != 1) {
				continue
			}
			for _, producer := range producers {
				queue = append(queue, step{producer, path})
			}
		}
	}
	return paths, open
}

func violations(old, head ruleinventory.Inventory) []string {
	oldAlerts, oldRecords := index(old)
	_, records := index(head)
	var findings []string
	for _, alert := range head.Rules {
		if alert.Alert == "" {
			continue
		}
		previous, uncertain := dependencies(oldAlerts[key{alert.Target, alert.Alert}], oldRecords, nil)
		if uncertain {
			continue
		}
		current, _ := dependencies([]ruleinventory.Rule{alert}, records, oldRecords)
		for _, name := range slices.Sorted(maps.Keys(current)) {
			k := key{alert.Target, name}
			if _, used := previous[name]; used || len(oldRecords[k]) != 0 || len(records[k]) != 1 {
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
