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

package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/config"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/setup"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/updater"
	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/upgrade"
)

// RawUpdateOptions contains the raw command-line input
type RawUpdateOptions struct {
	ConfigPath         string
	DryRun             bool
	ForceUpdate        bool
	Components         string
	Groups             string
	ExcludeComponents  string
	OutputFile         string
	OutputFormat       string
	UpdateTags         bool
	UpdateRepositories bool

	out io.Writer
	err io.Writer
}

// ValidatedUpdateOptions contains validated configuration and inputs
type ValidatedUpdateOptions struct {
	*validatedUpdateOptions
}

type validatedUpdateOptions struct {
	*RawUpdateOptions
}

// CompletedUpdateOptions holds the loaded configuration and prepared updater.
type CompletedUpdateOptions struct {
	*validatedUpdateOptions
	Config  *config.Config
	updater *updater.Updater
}

// DefaultUpdateOptions returns a new RawUpdateOptions with defaults
func DefaultUpdateOptions() *RawUpdateOptions {
	return &RawUpdateOptions{
		OutputFormat: "table",
		out:          os.Stdout,
		err:          os.Stderr,
	}
}

// BindUpdateOptions binds command-line flags to the raw options
func BindUpdateOptions(opts *RawUpdateOptions, cmd *cobra.Command) error {
	cmd.Flags().StringVar(&opts.ConfigPath, "config", "", "Path to image-updater configuration file")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Show what would be updated without making changes")
	cmd.Flags().BoolVar(&opts.ForceUpdate, "force", false, "Force update even if digests match (useful for regenerating version tag comments)")
	cmd.Flags().StringVar(&opts.Components, "components", "", "Update only specified components (comma-separated, e.g., 'hypershift,secretSyncController'). If not specified, all components will be updated")
	cmd.Flags().StringVar(&opts.Groups, "groups", "", "Update only components in specified groups (comma-separated, e.g., 'hypershift-stack,velero'). Can be combined with --components (union)")
	cmd.Flags().StringVar(&opts.ExcludeComponents, "exclude-components", "", "Exclude specified components from update (comma-separated, e.g., 'hypershift,secretSyncController'). Applied after --components/--groups filtering")
	cmd.Flags().StringVar(&opts.OutputFile, "output-file", "", "Write update results to specified file instead of stdout")
	cmd.Flags().StringVar(&opts.OutputFormat, "output-format", "table", "Output format: table, markdown, or json (default: table)")
	cmd.Flags().BoolVarP(&opts.UpdateTags, "tags", "t", false, "Update image tags/digests (mutually exclusive with --repositories)")
	cmd.Flags().BoolVarP(&opts.UpdateRepositories, "repositories", "r", false, "Check and update repository version upgrades")
	cmd.MarkFlagsMutuallyExclusive("tags", "repositories")

	if err := cmd.MarkFlagRequired("config"); err != nil {
		return fmt.Errorf("mark --config required: %w", err)
	}

	return nil
}

// Validate checks the raw input before any file or network access.
func (o *RawUpdateOptions) Validate(_ context.Context) (*ValidatedUpdateOptions, error) {
	if !o.UpdateTags && !o.UpdateRepositories {
		return nil, fmt.Errorf("specify --tags or --repositories")
	}
	if o.UpdateRepositories && (o.Components != "" || o.Groups != "" || o.ExcludeComponents != "") {
		return nil, fmt.Errorf("--components, --groups, and --exclude-components cannot be used with --repositories")
	}
	if o.OutputFormat == "" {
		o.OutputFormat = "table"
	}
	for _, format := range []string{"table", "markdown", "json"} {
		if o.OutputFormat == format {
			return &ValidatedUpdateOptions{validatedUpdateOptions: &validatedUpdateOptions{RawUpdateOptions: o}}, nil
		}
	}
	return nil, fmt.Errorf("invalid output format '%s': must be one of: table, markdown, json", o.OutputFormat)
}

// Complete loads the configuration, applies the filters and prepares the updater.
func (v *ValidatedUpdateOptions) Complete(_ context.Context) (*CompletedUpdateOptions, error) {
	cfg, err := config.Load(v.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}
	if v.Components != "" || v.Groups != "" {
		included := make(map[string]config.ImageConfig)
		if v.Components != "" {
			components := strings.Split(v.Components, ",")
			for i := range components {
				components[i] = strings.TrimSpace(components[i])
			}
			componentCfg, err := cfg.FilterByComponents(components)
			if err != nil {
				return nil, fmt.Errorf("filter configuration by components: %w", err)
			}
			for name, img := range componentCfg.Images {
				included[name] = img
			}
		}
		if v.Groups != "" {
			groups := strings.Split(v.Groups, ",")
			for i := range groups {
				groups[i] = strings.TrimSpace(groups[i])
			}
			groupCfg, err := cfg.FilterByGroups(groups)
			if err != nil {
				return nil, fmt.Errorf("filter configuration by groups: %w", err)
			}
			for name, img := range groupCfg.Images {
				included[name] = img
			}
		}
		cfg = &config.Config{Images: included}
		if v.ExcludeComponents != "" {
			excludeComponents := strings.Split(v.ExcludeComponents, ",")
			for i := range excludeComponents {
				excludeComponents[i] = strings.TrimSpace(excludeComponents[i])
			}
			cfg, err = cfg.FilterExcludingComponents(excludeComponents)
			if err != nil {
				return nil, fmt.Errorf("exclude components from configuration: %w", err)
			}
		}
	} else if v.ExcludeComponents != "" {
		excludeComponents := strings.Split(v.ExcludeComponents, ",")
		for i := range excludeComponents {
			excludeComponents[i] = strings.TrimSpace(excludeComponents[i])
		}
		cfg, err = cfg.FilterExcludingComponents(excludeComponents)
		if err != nil {
			return nil, fmt.Errorf("exclude components from configuration: %w", err)
		}
	}
	if err := validateConfig(cfg); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	completed := &CompletedUpdateOptions{validatedUpdateOptions: v.validatedUpdateOptions, Config: cfg}
	if v.UpdateRepositories {
		return completed, nil
	}
	prepared, err := setup.BuildUpdater(cfg, v.DryRun, v.ForceUpdate, v.OutputFile, v.OutputFormat, v.out)
	if err != nil {
		return nil, fmt.Errorf("prepare the updater: %w", err)
	}
	completed.updater = prepared
	return completed, nil
}

// Run updates image digests or repository versions from the completed options.
func (c *CompletedUpdateOptions) Run(ctx context.Context) error {
	if c.UpdateRepositories {
		return c.runRepositories(ctx)
	}
	if c.updater == nil {
		return fmt.Errorf("updater was not prepared")
	}
	if err := c.updater.UpdateImages(ctx); err != nil {
		return fmt.Errorf("update images: %w", err)
	}
	return nil
}

// runRepositories checks and applies repository version upgrades.
func (c *CompletedUpdateOptions) runRepositories(ctx context.Context) error {
	checker := upgrade.NewChecker(c.Config)
	results, err := checker.CheckAll(ctx)
	if err != nil {
		return fmt.Errorf("check repository versions: %w", err)
	}
	output, err := upgrade.FormatResults(results, c.OutputFormat)
	if err != nil {
		return fmt.Errorf("format repository results: %w", err)
	}
	if c.OutputFile != "" {
		if err := os.WriteFile(c.OutputFile, []byte(output), 0o644); err != nil {
			return fmt.Errorf("write output file %s: %w", c.OutputFile, err)
		}
	} else {
		fmt.Fprint(c.out, output)
	}
	if !upgrade.HasUpgrades(results) {
		return nil
	}
	if c.DryRun {
		return nil
	}
	if err := upgrade.ApplyUpgrades(results, c.ConfigPath, c.Config); err != nil {
		return fmt.Errorf("apply repository upgrades: %w", err)
	}
	fmt.Fprintln(c.err, "Config files updated successfully.")
	return nil
}

// validateConfig ensures the configuration is complete and valid
func validateConfig(cfg *config.Config) error {
	if len(cfg.Images) == 0 {
		return fmt.Errorf("no images configured")
	}

	for name, img := range cfg.Images {
		if img.Source.Image == "" {
			return fmt.Errorf("image %s: source image is required", name)
		}

		if len(img.Targets) == 0 {
			return fmt.Errorf("image %s: at least one target is required", name)
		}

		for _, target := range img.Targets {
			if target.JsonPath == "" {
				return fmt.Errorf("image %s: target jsonPath is required", name)
			}
			if target.FilePath == "" {
				return fmt.Errorf("image %s: target filePath is required", name)
			}
		}
	}

	return nil
}
