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

package pipeline

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/kustoctl/cmd/scripts"
)

func runKustoScriptCleanupStep(_ graph.Identifier, step *types.KustoScriptCleanupStep, ctx context.Context, executionTarget ExecutionTarget) error {
	opts, err := kustoScriptCleanupOptions(step, executionTarget)
	if err != nil {
		return err
	}

	return opts.Run(ctx)
}

func kustoScriptCleanupOptions(step *types.KustoScriptCleanupStep, executionTarget ExecutionTarget) (*scripts.RawCleanupOptions, error) {
	opts := scripts.DefaultCleanupOptions()
	enabled, err := strconv.ParseBool(step.Enabled)
	if err != nil {
		return nil, fmt.Errorf("failed to parse enabled flag %q: %w", step.Enabled, err)
	}
	opts.Enabled = enabled
	if !enabled {
		return opts, nil
	}

	opts.SubscriptionID = executionTarget.GetSubscriptionID()
	opts.ResourceGroup = executionTarget.GetResourceGroup()
	opts.ClusterName = step.ClusterName
	opts.DatabaseName = step.DatabaseName
	opts.Scripts = step.Scripts

	if step.Timeout != "" {
		d, err := time.ParseDuration(step.Timeout)
		if err != nil {
			return nil, fmt.Errorf("failed to parse timeout %q: %w", step.Timeout, err)
		}
		opts.Timeout = d
	}

	return opts, nil
}
