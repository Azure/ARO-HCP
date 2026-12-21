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
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/ARO-HCP/hcp-recovery/pkg/worker"
)

func NewCheckEtcdHealthCommand() (*cobra.Command, error) {
	options := DefaultCheckEtcdHealthOptions()
	command := &cobra.Command{
		Use:   "check-etcd-health",
		Short: "Wait for restored etcd members to form one healthy cluster",
		Args:  cobra.NoArgs,
		// This runs as a one-shot pod whose container logs are its termination message,
		// of which kubelet keeps only the last 2048 bytes for the controller to put in a
		// condition. Cobra prints usage after the error, so usage would be the part that
		// survives. main.go already prints the error itself.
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

type RawCheckEtcdHealthOptions struct {
	RawWorkerOptions
	Pod             string
	Endpoints       []string
	ExpectedMembers int
	CACert          string
	Cert            string
	Key             string
	MinRevision     int64
}

func DefaultCheckEtcdHealthOptions() *RawCheckEtcdHealthOptions {
	return &RawCheckEtcdHealthOptions{RawWorkerOptions: defaultWorkerOptions(10 * time.Minute)}
}

func (o *RawCheckEtcdHealthOptions) BindFlags(command *cobra.Command) {
	o.RawWorkerOptions.BindFlags(command)
	command.Flags().StringVar(&o.Pod, "pod", o.Pod, "Etcd pod to exec etcdctl in.")
	command.Flags().StringSliceVar(&o.Endpoints, "endpoints", o.Endpoints, "Comma-separated etcd client endpoints.")
	command.Flags().IntVar(&o.ExpectedMembers, "expected-members", o.ExpectedMembers, "Expected number of voting etcd members.")
	command.Flags().StringVar(&o.CACert, "cacert", o.CACert, "Absolute CA certificate path in the etcd container.")
	command.Flags().StringVar(&o.Cert, "cert", o.Cert, "Absolute client certificate path in the etcd container.")
	command.Flags().StringVar(&o.Key, "key", o.Key, "Absolute client key path in the etcd container.")
	command.Flags().Int64Var(&o.MinRevision, "min-revision", o.MinRevision, "Minimum acceptable post-restore revision on every endpoint.")
}

type validatedCheckEtcdHealthOptions struct {
	*RawCheckEtcdHealthOptions
}

type ValidatedCheckEtcdHealthOptions struct {
	*validatedCheckEtcdHealthOptions
}

func (o *RawCheckEtcdHealthOptions) Validate() (*ValidatedCheckEtcdHealthOptions, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	if o.Pod == "" {
		return nil, fmt.Errorf("pod is required")
	}
	if o.ExpectedMembers <= 0 || len(o.Endpoints) != o.ExpectedMembers {
		return nil, fmt.Errorf("expected-members must be positive and match the number of endpoints")
	}
	seen := make(map[string]bool, len(o.Endpoints))
	for _, endpoint := range o.Endpoints {
		address, err := url.Parse(endpoint)
		if err != nil || address.Scheme != "https" || address.Host == "" || seen[endpoint] {
			return nil, fmt.Errorf("endpoints must be distinct HTTPS URLs: %q", endpoint)
		}
		seen[endpoint] = true
	}
	if !filepath.IsAbs(o.CACert) || !filepath.IsAbs(o.Cert) || !filepath.IsAbs(o.Key) {
		return nil, fmt.Errorf("cacert, cert and key must be absolute paths")
	}
	if o.MinRevision <= 0 {
		return nil, fmt.Errorf("min-revision must be positive")
	}
	return &ValidatedCheckEtcdHealthOptions{&validatedCheckEtcdHealthOptions{o}}, nil
}

type completedCheckEtcdHealthOptions struct {
	*completedWorkerOptions
	command worker.CheckEtcdHealth
}

type CheckEtcdHealthOptions struct {
	*completedCheckEtcdHealthOptions
}

func (o *ValidatedCheckEtcdHealthOptions) Complete() (*CheckEtcdHealthOptions, error) {
	completed, err := o.complete()
	if err != nil {
		return nil, err
	}
	return &CheckEtcdHealthOptions{&completedCheckEtcdHealthOptions{
		completedWorkerOptions: completed,
		command: worker.CheckEtcdHealth{
			Executor: completed.executor, Namespace: o.Namespace, Pod: o.Pod, Container: o.Container,
			Endpoints: slices.Clone(o.Endpoints), ExpectedMembers: o.ExpectedMembers,
			CACert: o.CACert, Cert: o.Cert, Key: o.Key, MinRevision: o.MinRevision,
		},
	}}, nil
}

func (o *CheckEtcdHealthOptions) Run(ctx context.Context) error {
	return runWorker(ctx, o.completedWorkerOptions, o.command.Run)
}
