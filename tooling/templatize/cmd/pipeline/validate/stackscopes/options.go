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

package stackscopes

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-Tools/config"
	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/topology"
)

func DefaultStackScopeOptions() *RawStackScopeOptions {
	return &RawStackScopeOptions{}
}

func BindStackScopeOptions(opts *RawStackScopeOptions, cmd *cobra.Command) error {
	cmd.Flags().StringVar(&opts.ServiceConfigFile, "service-config-file", opts.ServiceConfigFile, "Path to the service configuration file.")
	cmd.Flags().StringVar(&opts.ConfigFileOverride, "config-file-override", opts.ConfigFileOverride, "Path to a configuration overlay merged on top of the service configuration, e.g. to add the int/stg/prod environments.")
	cmd.Flags().StringArrayVar(&opts.TopologyFiles, "topology-config-file", opts.TopologyFiles, "Path to a topology configuration file. Can be specified multiple times.")
	for _, flag := range []string{
		"service-config-file",
		"config-file-override",
		"topology-config-file",
	} {
		if err := cmd.MarkFlagFilename(flag); err != nil {
			return fmt.Errorf("failed to mark flag %q as a file: %w", flag, err)
		}
	}
	return nil
}

type RawStackScopeOptions struct {
	ServiceConfigFile  string
	ConfigFileOverride string
	TopologyFiles      []string
}

type validatedStackScopeOptions struct {
	*RawStackScopeOptions
}

type ValidatedStackScopeOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*validatedStackScopeOptions
}

type completedStackScopeOptions struct {
	Topology *topology.CombinedTopology
	Config   config.ConfigProvider
}

type StackScopeOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*completedStackScopeOptions
}

func (o *RawStackScopeOptions) Validate() (*ValidatedStackScopeOptions, error) {
	if o.ServiceConfigFile == "" {
		return nil, fmt.Errorf("the service configuration file must be provided with --service-config-file")
	}
	if len(o.TopologyFiles) == 0 {
		return nil, fmt.Errorf("the topology configuration file must be provided with --topology-config-file")
	}
	return &ValidatedStackScopeOptions{
		validatedStackScopeOptions: &validatedStackScopeOptions{
			RawStackScopeOptions: o,
		},
	}, nil
}

func (o *ValidatedStackScopeOptions) Complete() (*StackScopeOptions, error) {
	t, err := topology.LoadCombined(o.TopologyFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to load topology: %w", err)
	}
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate topology: %w", err)
	}

	var c config.ConfigProvider
	if o.ConfigFileOverride != "" {
		schemaBaseDir := filepath.Dir(o.ServiceConfigFile)
		merged, err := configtypes.MergeRawConfigurationFiles(schemaBaseDir, []string{o.ServiceConfigFile, o.ConfigFileOverride})
		if err != nil {
			return nil, fmt.Errorf("failed to merge configuration files: %w", err)
		}
		if c, err = config.NewConfigProviderFromData(merged, schemaBaseDir); err != nil {
			return nil, fmt.Errorf("failed to load merged configuration: %w", err)
		}
	} else if c, err = config.NewConfigProvider(o.ServiceConfigFile); err != nil {
		return nil, fmt.Errorf("failed to load config file: %w", err)
	}

	return &StackScopeOptions{
		completedStackScopeOptions: &completedStackScopeOptions{
			Topology: t,
			Config:   c,
		},
	}, nil
}
