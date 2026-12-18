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
	"strings"
	"time"

	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/kustoctl/cmd/cleanpermissions"
)

func runKustoCleanPermissionsStep(step *types.KustoCleanPermissionsStep, ctx context.Context, target ExecutionTarget, options *StepRunOptions) error {
	opts, err := kustoCleanPermissionsOptions(step, target.GetSubscriptionID(), options.Cloud)
	if err != nil {
		return err
	}
	return opts.Run(ctx)
}

func kustoCleanPermissionsOptions(step *types.KustoCleanPermissionsStep, subscriptionID, cloud string) (*cleanpermissions.RawOptions, error) {
	defaults := cleanpermissions.DefaultOptions()
	execute := defaults.Execute
	if step.Execute != "" {
		parsed, err := strconv.ParseBool(strings.TrimSpace(step.Execute))
		if err != nil {
			return nil, fmt.Errorf("failed to parse execute %q: %w", step.Execute, err)
		}
		execute = parsed
	}
	timeout := defaults.Timeout
	if step.Timeout != "" {
		parsed, err := time.ParseDuration(step.Timeout)
		if err != nil {
			return nil, fmt.Errorf("failed to parse timeout %q: %w", step.Timeout, err)
		}
		timeout = parsed
	}
	includeTypes := defaults.IncludeTypes
	if len(step.IncludeTypes) > 0 {
		includeTypes = step.IncludeTypes
	}
	return &cleanpermissions.RawOptions{
		SubscriptionID: subscriptionID,
		Cloud:          cloud,
		Execute:        execute,
		IncludeTypes:   includeTypes,
		EmailDomain:    step.EmailDomain,
		TenantID:       step.TenantID,
		TenantName:     step.TenantName,
		Timeout:        timeout,
	}, nil
}
