// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

const (
	compilerSetup        = "github/gh-aw-actions/setup"
	copilotSetupAction   = "github/gh-aw-actions/setup-cli"
	copilotSetupWorkflow = ".github/workflows/copilot-setup-steps.yml"
)

type compilerPin struct {
	version, sha string
}

// Verifies the compiler cache and generated setup references at a commit or staged tree.
func readCompilerPin(ctx context.Context, ref string) (compilerPin, error) {
	versions, err := orchestration.CompilerVersions(ctx, ref, orchestration.RunGit)
	if err != nil {
		return compilerPin{}, fmt.Errorf("read compiler provenance at %s: %w", ref, err)
	}
	if len(versions) != 1 {
		return compilerPin{}, fmt.Errorf("mixed compiler versions at %s: %s", ref, strings.Join(versions, ", "))
	}
	version := versions[0]
	data, err := runPreparationCommand(ctx, nil, "git", "show", ref+":"+compilerCache)
	if err != nil {
		return compilerPin{}, fmt.Errorf("read compiler cache at %s: %w", ref, err)
	}
	value, err := policy.DecodeEvidence(data)
	if err != nil {
		return compilerPin{}, fmt.Errorf("parse %s at %s: %w", compilerCache, ref, err)
	}
	cache, _ := value.(map[string]any)
	entries, _ := cache["entries"].(map[string]any)
	key := compilerSetup + "@" + version
	entry, _ := entries[key].(map[string]any)
	sha, _ := entry["sha"].(string)
	if entry["repo"] != compilerSetup || entry["version"] != version || !repository.IsCommit(sha) {
		return compilerPin{}, fmt.Errorf("%s at %s: expected %s with a full SHA", compilerCache, ref, key)
	}

	data, err = runPreparationCommand(ctx, nil, "git", "grep", "-n", "-E", `^[[:space:]]*(-[[:space:]]+)?uses:[[:space:]]*['"]?`+compilerSetup+`@`, ref, "--", ":(glob).github/workflows/**/*.lock.yml")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return compilerPin{}, fmt.Errorf("no generated %s references at %s", compilerSetup, ref)
		}
		return compilerPin{}, fmt.Errorf("read generated setup references at %s: %w", ref, err)
	}
	want := compilerSetup + "@" + sha
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		location, value, _ := strings.Cut(line, "uses:")
		fields := strings.Fields(value)
		if len(fields) != 3 || strings.Trim(fields[0], `"'`) != want || fields[1] != "#" || fields[2] != version {
			return compilerPin{}, fmt.Errorf("%sexpected %s # %s", location, want, version)
		}
	}
	return compilerPin{version: version, sha: sha}, nil
}

// Finds the single Copilot setup step and its CLI version.
func copilotSetupNodes(data []byte) (uses, version yaml.Node, err error) {
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses yaml.Node
				With struct{ Version yaml.Node }
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		return uses, version, fmt.Errorf("parse Copilot setup YAML: %w", err)
	}
	for job, details := range workflow.Jobs {
		for _, step := range details.Steps {
			if !strings.HasPrefix(step.Uses.Value, copilotSetupAction+"@") {
				continue
			}
			if job != "copilot-setup-steps" || uses.Kind != 0 {
				return uses, version, errors.New("expected exactly one setup-cli step in the copilot-setup-steps job")
			}
			uses, version = step.Uses, step.With.Version
		}
	}
	if uses.Kind != yaml.ScalarNode || version.Kind != yaml.ScalarNode || uses.Line == version.Line {
		return uses, version, errors.New("expected one setup-cli step with its own with.version")
	}
	return uses, version, nil
}

// Verifies the executable pins and reports whether the release comment needs repair.
func verifyCopilotSetup(ctx context.Context, ref string, pin compilerPin) (bool, error) {
	data, err := runPreparationCommand(ctx, nil, "git", "show", ref+":"+copilotSetupWorkflow)
	if err != nil {
		return false, fmt.Errorf("read %s at %s: %w", copilotSetupWorkflow, ref, err)
	}
	uses, version, err := copilotSetupNodes(data)
	if err != nil {
		return false, fmt.Errorf("%s at %s: %w", copilotSetupWorkflow, ref, err)
	}
	want := copilotSetupAction + "@" + pin.sha
	if uses.Value != want || version.Value != pin.version {
		return false, fmt.Errorf("%s at %s: expected %s with version %s, got %s with version %s", copilotSetupWorkflow, ref, want, pin.version, uses.Value, version.Value)
	}
	return copilotReleaseTag(uses) != pin.version, nil
}

// Reads the informational release tag beside the Copilot action pin.
func copilotReleaseTag(uses yaml.Node) string {
	return strings.TrimSpace(strings.TrimPrefix(uses.LineComment, "#"))
}

// Changes only the two scalars and the action's version comment, without re-encoding the workflow.
func rewriteCopilotSetup(data []byte, pin compilerPin) ([]byte, error) {
	uses, version, err := copilotSetupNodes(data)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(data), "\n")
	for _, change := range []struct {
		node  yaml.Node
		value string
	}{
		{uses, copilotSetupAction + "@" + pin.sha},
		{version, pin.version},
	} {
		node := change.node
		old, next := node.Value, change.value
		var quote string
		switch node.Style {
		case 0:
		case yaml.SingleQuotedStyle:
			quote = "'"
		case yaml.DoubleQuotedStyle:
			quote = `"`
		default:
			return nil, fmt.Errorf("expected a plain or quoted setup scalar at line %d", node.Line)
		}
		line := lines[node.Line-1]
		offset := 0
		for range node.Column - 1 {
			_, width := utf8.DecodeRuneInString(line[offset:])
			offset += width
		}
		prefix, tail := line[:offset], line[offset:]
		suffix, ok := strings.CutPrefix(tail, quote+old+quote)
		if !ok {
			return nil, fmt.Errorf("cannot rewrite setup scalar at line %d without changing its layout", node.Line)
		}
		if node.Line == uses.Line && copilotReleaseTag(uses) != pin.version {
			suffix = " # " + pin.version
		}
		lines[node.Line-1] = prefix + quote + next + quote + suffix
	}
	return []byte(strings.Join(lines, "\n")), nil
}
