// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

const promptRoot = "raw.githubusercontent.com/github/gh-aw/"

var (
	compilerVersionInOutput = regexp.MustCompile(`v[0-9]+\.[0-9]+\.[0-9]+`)
	upstreamPromptRef       = regexp.MustCompile(regexp.QuoteMeta(promptRoot) + `(?:refs/heads/main|main|[0-9a-f]{40})/`)
	anyPromptRef            = regexp.MustCompile(regexp.QuoteMeta(promptRoot) + `(?:refs/heads/)?[^/\s]+/`)
)

// Reads the installed compiler version, including when gh prints it to stderr.
func installedCompiler(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "gh", "aw", "version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("gh aw version failed: %s: %w", strings.TrimSpace(string(output)), err)
	}
	version := compilerVersionInOutput.FindString(string(output))
	if version == "" {
		return "", errors.New("cannot determine installed gh-aw version")
	}
	return version, nil
}

// Pins generated dispatcher prompt URLs to the installed compiler commit.
func (p recompilePreparation) repairAgent(ctx context.Context) error {
	const agent = ".github/agents/agentic-workflows.agent.md"
	const generated = ".github/agents/agentic-workflows.md"
	path := generated
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		path = agent
		info, err = os.Lstat(path)
	}
	if err != nil {
		return fmt.Errorf("gh-aw dispatcher agent is unavailable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("gh-aw dispatcher agent must be a regular file")
	}
	version, err := installedCompiler(ctx)
	if err != nil {
		return err
	}
	value, err := orchestration.RunGH(ctx, "api", "repos/github/gh-aw/commits/"+version, "--jq", ".sha")
	if err != nil {
		return err
	}
	commit := strings.TrimSpace(string(value))
	if !repository.IsCommit(commit) {
		return errors.New("cannot pin gh-aw prompts without a full compiler commit SHA")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read dispatcher agent: %w", err)
	}
	pin := promptRoot + commit + "/"
	updated := upstreamPromptRef.ReplaceAllString(string(body), pin)
	for _, ref := range anyPromptRef.FindAllString(updated, -1) {
		if ref != pin {
			return fmt.Errorf("unrecognized gh-aw prompt reference %q in %s", ref, path)
		}
	}
	if path != agent {
		if err := os.Rename(path, agent); err != nil {
			return fmt.Errorf("move generated dispatcher agent: %w", err)
		}
	}
	if err := os.WriteFile(agent, []byte(updated), info.Mode().Perm()); err != nil {
		return fmt.Errorf("write dispatcher agent: %w", err)
	}
	return nil
}
