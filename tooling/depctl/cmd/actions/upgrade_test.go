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

package actions

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/actions"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
)

func TestActionsUpgradeValidate(t *testing.T) {
	root := t.TempDir()
	compiler := filepath.Join(root, "compiler")
	if err := os.WriteFile(compiler, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		options rawActionsUpgradeOptions
		want    string
	}{
		{
			name:    "repository is required",
			options: rawActionsUpgradeOptions{},
			want:    "--repository",
		},
		{
			name:    "family must be a repository",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", families: []string{"checkout"}},
			want:    "--family",
		},
		{
			name:    "dry run rejects publication",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", dryRun: true, publish: true},
			want:    "--publish",
		},
		{
			name:    "publication requires a prepared report",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", publish: true},
			want:    "--input",
		},
		{
			name:    "prepared report requires publication",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", input: "prepared.json"},
			want:    "--publish",
		},
		{
			name:    "publication rejects compiler options",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", publish: true, input: "prepared.json", compiler: compiler},
			want:    "preparation options",
		},
		{
			name:    "publication accepts a report without preparation tools",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", publish: true, input: "prepared.json"},
		},
		{
			name:    "upgrade requires a work directory",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", compiler: compiler},
			want:    "--work-dir",
		},
		{
			name:    "upgrade requires a compiler",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", workDir: root},
			want:    "--compiler",
		},
		{
			name:    "compiler must be executable",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", workDir: root, compiler: filepath.Join(root, "missing")},
			want:    "executable",
		},
		{
			name:    "dry run resolves without consumers",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", root: root, dryRun: true},
		},
		{
			name:    "upgrade accepts executable consumers",
			options: rawActionsUpgradeOptions{repository: "Azure/ARO-HCP", root: root, workDir: root, compiler: compiler},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.options.Validate()
			switch {
			case test.want == "" && err != nil:
				t.Fatalf("unexpected rejection: %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("wanted %q, got %v", test.want, err)
			}
		})
	}
}

// TestActionsUpgradeRejectsWrongReportRepository checks the destination before credentials are needed.
func TestActionsUpgradeRejectsWrongReportRepository(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	for _, test := range []struct{ name, field, want string }{
		{name: "missing repository", want: "preparation report must name a repository"},
		{name: "wrong repository", field: `,"repository":"elsewhere/repo"`, want: `preparation report is for "elsewhere/repo", not "Azure/ARO-HCP"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "prepared.json")
			data := `{"schemaVersion":"depctl/v1","kind":"actions-upgrade","records":[]` + test.field + `}`
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			command := newUpgradeCommand()
			command.SetArgs([]string{"--repository", "Azure/ARO-HCP", "--publish", "--input", path})
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			if err := command.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("wanted %q, got %v", test.want, err)
			}
		})
	}
}

// TestActionsUpgradeReportsPartialPublication checks the persisted report and returned error.
func TestActionsUpgradeReportsPartialPublication(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	root := t.TempDir()
	input := filepath.Join(root, "prepared.json")
	output := filepath.Join(root, "result.json")
	report := actionsUpgradeReport{
		SchemaVersion: "depctl/v1", Kind: actionsUpgradeKind, Repository: "Azure/ARO-HCP",
		Records: []actions.Record{
			{Family: "actions/checkout", Status: "updated", Base: "fixture-head", CompilerLag: true},
			{Family: "actions/setup-go", Status: "updated"},
			{Family: "actions/setup-python", Status: "updated"},
			{Family: "actions/cache", Status: "current"},
		},
	}
	if err := cli.EmitRecord(io.Discard, input, report); err != nil {
		t.Fatal(err)
	}
	raw := rawActionsUpgradeOptions{repository: report.Repository, publish: true, input: input, output: output}
	validated, err := raw.Validate()
	if err != nil {
		t.Fatal(err)
	}
	completed, err := validated.Complete(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	publicationErr := errors.New("publication failed")
	const url = "https://github.com/Azure/ARO-HCP/pull/42"
	completed.publish = func(_ context.Context, record *actions.Record) error {
		switch record.Family {
		case "actions/checkout":
			record.Proposal = &actions.Proposal{Status: "published", Number: 42, URL: url}
			return nil
		case "actions/setup-go":
			return publicationErr
		default:
			t.Fatalf("unexpected publication for %s", record.Family)
			return nil
		}
	}
	if err := completed.Run(t.Context()); !errors.Is(err, publicationErr) || !strings.Contains(err.Error(), "actions/setup-go") {
		t.Fatalf("expected the failed family's publication error, got %v", err)
	}
	var result actionsUpgradeReport
	if err := cli.ReadRecord(output, actionsUpgradeKind, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Records) != 4 {
		t.Fatalf("expected four recorded families, got %+v", result.Records)
	}
	for index, want := range []*actions.Proposal{
		{Status: "published", Number: 42, URL: url}, {Status: "error"}, {Status: "not_attempted"}, nil,
	} {
		got := result.Records[index].Proposal
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("%s: got %+v, want %+v", result.Records[index].Family, got, want)
		}
	}
}

func TestActionsUpgradeWorkflowSuppressesDispatchOnPartialPublication(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("workflow uses jq")
	}
	content, err := os.ReadFile("../../../../.github/workflows/depctl-actions-upgrade.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ ID, Run string } }
	}
	if err := yaml.Unmarshal(content, &workflow); err != nil {
		t.Fatal(err)
	}
	var publish string
	for _, step := range workflow.Jobs["upgrade"].Steps {
		if step.ID == "publish" {
			publish = step.Run
		}
	}
	if publish == "" {
		t.Fatal("missing publication step")
	}
	for _, tc := range []struct {
		name, exit, lastStatus, want string
	}{
		{name: "successful sweep requests reconciliation", exit: "0", lastStatus: "published", want: "compiler-lag=true\n"},
		{name: "partial publication fails without requesting reconciliation", exit: "6", lastStatus: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "output")
			if err := os.WriteFile(output, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// A failed depctl publish can still emit a report with one published family.
			cmd := exec.CommandContext(t.Context(), "bash", "-c", `fixture_depctl() { printf '%s\n' "$REPORT" > "${@: -1}"; return "$PUBLISH_EXIT"; }`+"\n"+publish)
			cmd.Env = append(os.Environ(), "DEPCTL_BINARY=fixture_depctl", "REPO=Azure/ARO-HCP", "RUNNER_TEMP="+dir,
				"GITHUB_OUTPUT="+output, "GITHUB_SHA=fixture-head", "PUBLISH_EXIT="+tc.exit,
				`REPORT={"records":[{"base":"fixture-head","compiler_lag":true,"proposal":{"status":"published"}},{"base":"fixture-head","proposal":{"status":"`+tc.lastStatus+`"}}]}`)
			log, err := cmd.CombinedOutput()
			if tc.exit == "0" && err != nil {
				t.Fatalf("publication step: %v: %s", err, log)
			}
			if tc.exit == "6" {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 6 {
					t.Fatalf("publication step did not fail with depctl's exit code: %v: %s", err, log)
				}
			}
			got, err := os.ReadFile(output)
			if err != nil || string(got) != tc.want {
				t.Fatalf("workflow output %q, want %q: %v", got, tc.want, err)
			}
		})
	}
}
