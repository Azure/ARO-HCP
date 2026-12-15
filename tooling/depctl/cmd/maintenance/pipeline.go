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
	"errors"
	"io"
	"strings"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/cli"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/forge/ghapi"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/orchestration"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

type rawPipelineDispatchOptions struct {
	Repository string
	Number     int
	Head       string
	Kind       string
	Reason     string
}

type validatedPipelineDispatchOptions struct {
	action orchestration.MaintenanceDispatchAction
}

type pipelineDispatchOptions struct {
	action     orchestration.MaintenanceDispatchAction
	engine     *orchestration.Engine
	dispatcher orchestration.PipelineDispatcher
}

// Validate checks dispatch flags before credentials or clients are prepared.
func (o *rawPipelineDispatchOptions) Validate(_ context.Context) (*validatedPipelineDispatchOptions, error) {
	if o.Number < 0 {
		return nil, cli.Invalid(errors.New("--number must be positive"))
	}
	if o.Number == 0 && o.Head != "" {
		return nil, cli.Invalid(errors.New("--head requires --number"))
	}
	number, head := o.Number, o.Head
	if number == 0 {
		number, head = 1, strings.Repeat("0", 40)
	}
	if err := policy.ValidateMaintenanceTarget(o.Repository, number, head); err != nil {
		return nil, cli.Invalid(err)
	}
	if _, err := policy.MaintenanceKinds(o.Kind); err != nil {
		return nil, cli.Invalid(err)
	}
	if strings.ContainsAny(o.Reason, "\r\n@<>") {
		return nil, cli.Invalid(errors.New("--reason must be a single line without mentions or markers"))
	}
	reason := strings.TrimSpace(o.Reason)
	if reason != "" && (len(reason) < 20 || len(reason) > 4000 || strings.HasPrefix(reason, "/")) {
		return nil, cli.Invalid(errors.New("--reason must be 20-4000 characters without commands"))
	}
	return &validatedPipelineDispatchOptions{action: orchestration.MaintenanceDispatchAction{
		Repository: o.Repository, Number: o.Number, Head: o.Head, Kind: o.Kind, Reason: reason,
	}}, nil
}

// Complete binds validated dispatch options to the maintenance reader and writer.
func (o *validatedPipelineDispatchOptions) Complete(_ context.Context) (*pipelineDispatchOptions, error) {
	dispatcher, err := newPipelineDispatcher(o.action.Repository)
	if err != nil {
		return nil, err
	}
	reader, err := ghapi.NewMaintenance(o.action.Repository)
	if err != nil {
		return nil, err
	}
	return &pipelineDispatchOptions{
		action: o.action, engine: orchestration.New(orchestration.Deps{Forge: reader}), dispatcher: dispatcher,
	}, nil
}

// Run emits per-proposal results and preserves operational failures as incomplete execution.
func (o *pipelineDispatchOptions) Run(ctx context.Context, out io.Writer) error {
	results, err := o.engine.ExecutePipelineDispatch(ctx, o.action, o.dispatcher)
	if encodeErr := json.NewEncoder(out).Encode(results); encodeErr != nil {
		return encodeErr
	}
	var batch orchestration.BatchError
	if errors.As(err, &batch) {
		return cli.Incomplete("%v", batch)
	}
	return err
}
