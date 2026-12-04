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

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	gh "github.com/google/go-github/v69/github"
	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/model"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
	"github.com/Azure/ARO-HCP/tooling/github/prow"
)

// newCompilerVersionsCommand reads metadata without running target-tree code.
func newCompilerVersionsCommand() *cobra.Command {
	ref := ""
	command := &cobra.Command{Use: "compiler-versions", Short: "Read compiled workflow release provenance", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			versions, err := orchestration.CompilerVersions(cmd.Context(), ref, orchestration.RunGit)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(versions)
		}}
	command.Flags().StringVar(&ref, "ref", "", "git revision containing compiled workflows")
	return command
}

// newHoldReleaser binds the shared prow hold guard to the maintenance tokens.
func newHoldReleaser(ctx context.Context, repository string) (orchestration.HoldReleaser, error) {
	token := os.Getenv("GH_TOKEN")
	ciToken := os.Getenv("CI_TOKEN")
	if token == "" || ciToken == "" {
		return nil, fmt.Errorf("GH_TOKEN and CI_TOKEN are required for hold release")
	}
	actor, err := maintenanceActor()
	if err != nil {
		return nil, err
	}
	api := gh.NewClient(nil).WithAuthToken(token)
	client, err := githublib.NewClient(repository, api)
	if err != nil {
		return nil, fmt.Errorf("build the maintenance client: %w", err)
	}
	client, err = client.WithCIReader(gh.NewClient(nil).WithAuthToken(ciToken))
	if err != nil {
		return nil, fmt.Errorf("bind the CI reader: %w", err)
	}
	bound, err := client.WithActor(actor)
	if err != nil {
		return nil, fmt.Errorf("bind the maintenance writer: %w", err)
	}
	releaser, err := prow.New(bound, prow.Config{
		Repository: repository,
		Actors: prow.Actors{
			Writer:      actor,
			RetryBots:   []string{"openshift-merge-bot[bot]"},
			Controllers: []string{"openshift-ci[bot]", "openshift-merge-bot[bot]"},
		},
		BudgetNamespace: "dependency-maintenance",
		RequiredChecks:  []string{"ci/pipeline-gate", "ci/prow/e2e-parallel"},
	})
	if err != nil {
		return nil, fmt.Errorf("build the hold guard: %w", err)
	}
	return releaser, nil
}

// maintenanceActor returns the trusted writer identity for the maintenance App.
func maintenanceActor() (string, error) {
	actor := os.Getenv("DEPCTL_MAINTENANCE_ACTOR")
	if actor == "" {
		actor = "aro-hcp-robot[bot]"
	}
	if strings.TrimSpace(actor) != actor || actor == "" || strings.ContainsAny(actor, "/\r\n\t ") {
		return "", fmt.Errorf("DEPCTL_MAINTENANCE_ACTOR is not a valid actor")
	}
	return actor, nil
}

// newActionCommand binds one fixed-command guarded action.
func newActionCommand(mode string) *cobra.Command {
	action := orchestration.MaintenanceAction{Mode: mode}
	command := &cobra.Command{Use: mode, Short: "Assess current-head evidence and enforce maintenance policy", Args: cli.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := policy.ValidateMaintenanceTarget(action.Repository, action.Number, action.Head); err != nil {
				return cli.Invalid(err)
			}
			if _, err := policy.MaintenanceKinds(action.Kind); err != nil {
				return cli.Invalid(err)
			}
			reader, err := ghapi.NewMaintenance(action.Repository)
			if err != nil {
				return err
			}
			deps := orchestration.Deps{Forge: reader}
			if mode == "release-hold" {
				releaser, err := newHoldReleaser(cmd.Context(), action.Repository)
				if err != nil {
					return err
				}
				deps.HoldReleaser = releaser
			}
			engine := orchestration.New(deps)
			decision, id, err := engine.ExecuteMaintenance(cmd.Context(), action, reader)
			if err != nil {
				return err
			}
			record := inventoryPayload([]model.MaintenanceDecision{decision})[0]
			record.CancellationCommentID = id
			return json.NewEncoder(cmd.OutOrStdout()).Encode(record)
		}}
	command.Flags().StringVar(&action.Repository, "repository", "", "OWNER/REPO")
	command.Flags().IntVar(&action.Number, "number", 0, "pull request number")
	command.Flags().StringVar(&action.Head, "head", "", "expected full lowercase head SHA")
	command.Flags().StringVar(&action.Kind, "kind", "", "upgrade, dependency, tool, or non-compiler")
	command.Flags().StringVar(&action.Evidence, "evidence", "", "diagnosed failure and trusted comparison evidence")
	command.Flags().StringVar(&action.PreviousHead, "previous-head", "", "revision before compiler regeneration")
	return command
}
