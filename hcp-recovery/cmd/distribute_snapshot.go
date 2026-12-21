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

package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/hcp-recovery/pkg/worker"
)

func NewDistributeSnapshotCommand() (*cobra.Command, error) {
	options := DefaultDistributeSnapshotOptions()
	command := &cobra.Command{
		Use:   "distribute-snapshot",
		Short: "Copy one canonical etcd snapshot to every holder pod and verify it",
		Args:  cobra.NoArgs,
		// See NewCheckEtcdHealthCommand: usage text would crowd the real diagnostic out
		// of the log tail kubelet turns into this pod's termination message.
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := options.setupLogging(command.Context())
			validated, err := options.Validate()
			if err != nil {
				return err
			}
			completed, err := validated.Complete()
			if err != nil {
				return err
			}
			return completed.Run(ctx)
		},
	}
	options.BindFlags(command)
	return command, nil
}

type RawDistributeSnapshotOptions struct {
	RawWorkerOptions
	CanonicalPod    string
	CanonicalMember string
	HolderPods      []string
	SnapshotPath    string
	StagingPath     string
}

func DefaultDistributeSnapshotOptions() *RawDistributeSnapshotOptions {
	return &RawDistributeSnapshotOptions{RawWorkerOptions: defaultWorkerOptions(30 * time.Minute)}
}

func (o *RawDistributeSnapshotOptions) BindFlags(command *cobra.Command) {
	o.RawWorkerOptions.BindFlags(command)
	command.Flags().StringVar(&o.CanonicalPod, "canonical-pod", o.CanonicalPod, "Holder pod containing the canonical snapshot.")
	command.Flags().StringVar(&o.CanonicalMember, "canonical-member", o.CanonicalMember, "Etcd member that produced the canonical snapshot.")
	command.Flags().StringSliceVar(&o.HolderPods, "holder-pods", o.HolderPods, "Comma-separated holder pod names, including the canonical pod.")
	command.Flags().StringVar(&o.SnapshotPath, "snapshot-path", o.SnapshotPath, "Absolute snapshot path in each holder.")
	command.Flags().StringVar(&o.StagingPath, "staging-path", o.StagingPath, "Absolute staging path on the worker's emptyDir.")
}

type validatedDistributeSnapshotOptions struct {
	*RawDistributeSnapshotOptions
}

type ValidatedDistributeSnapshotOptions struct {
	*validatedDistributeSnapshotOptions
}

func (o *RawDistributeSnapshotOptions) Validate() (*ValidatedDistributeSnapshotOptions, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	if o.CanonicalPod == "" || o.CanonicalMember == "" {
		return nil, fmt.Errorf("canonical-pod and canonical-member are required")
	}
	if !slices.Contains(o.HolderPods, o.CanonicalPod) {
		return nil, fmt.Errorf("holder-pods must include canonical-pod")
	}
	seen := make(map[string]bool, len(o.HolderPods))
	for _, pod := range o.HolderPods {
		if pod == "" || seen[pod] {
			return nil, fmt.Errorf("holder-pods must contain distinct nonempty names")
		}
		seen[pod] = true
	}
	if !filepath.IsAbs(o.SnapshotPath) || !filepath.IsAbs(o.StagingPath) {
		return nil, fmt.Errorf("snapshot-path and staging-path must be absolute")
	}
	if filepath.Clean(o.StagingPath) == filepath.Clean(o.ResultPath) {
		return nil, fmt.Errorf("staging-path and result-path must differ")
	}
	return &ValidatedDistributeSnapshotOptions{&validatedDistributeSnapshotOptions{o}}, nil
}

type completedDistributeSnapshotOptions struct {
	*completedWorkerOptions
	command worker.DistributeSnapshot
}

type DistributeSnapshotOptions struct {
	*completedDistributeSnapshotOptions
}

func (o *ValidatedDistributeSnapshotOptions) Complete() (*DistributeSnapshotOptions, error) {
	completed, err := o.complete()
	if err != nil {
		return nil, err
	}
	return &DistributeSnapshotOptions{&completedDistributeSnapshotOptions{
		completedWorkerOptions: completed,
		command: worker.DistributeSnapshot{
			Executor: completed.executor, Client: completed.client,
			Namespace: o.Namespace, Container: o.Container,
			CanonicalPod: o.CanonicalPod, CanonicalMember: o.CanonicalMember,
			HolderPods: slices.Clone(o.HolderPods), SnapshotPath: o.SnapshotPath, StagingPath: o.StagingPath,
		},
	}}, nil
}

func (o *DistributeSnapshotOptions) Run(ctx context.Context) error {
	return runWorker(ctx, o.completedWorkerOptions, o.command.Run)
}
