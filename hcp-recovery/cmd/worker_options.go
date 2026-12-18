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
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"k8s.io/client-go/kubernetes"

	"github.com/Azure/ARO-HCP/hcp-recovery/pkg/worker"
)

type RawWorkerOptions struct {
	Kubeconfig   string
	Namespace    string
	Container    string
	Deadline     time.Duration
	ResultPath   string
	LogVerbosity int
}

func defaultWorkerOptions(deadline time.Duration) RawWorkerOptions {
	return RawWorkerOptions{Deadline: deadline, ResultPath: "/dev/termination-log"}
}

func (o *RawWorkerOptions) BindFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&o.Kubeconfig, "kubeconfig", o.Kubeconfig, "Optional path to a kubeconfig.")
	cmd.Flags().StringVar(&o.Namespace, "namespace", o.Namespace, "Control-plane namespace containing the target pods.")
	cmd.Flags().StringVar(&o.Container, "container", o.Container, "Container to exec into in each target pod.")
	cmd.Flags().DurationVar(&o.Deadline, "deadline", o.Deadline, "Overall deadline, including retries and exec streams.")
	cmd.Flags().StringVar(&o.ResultPath, "result-path", o.ResultPath, "Path to write the successful JSON result.")
	cmd.Flags().IntVar(&o.LogVerbosity, "log-verbosity", o.LogVerbosity,
		"Verbosity of the JSON logs; 0 is INFO and higher values are more verbose.")
}

// setupLogging installs the JSON logger before the command does anything else, so that
// client-go's own output while resolving the kubeconfig, and any failure in Validate or
// Complete, land in the same format as the controller's logs. It necessarily runs on the
// unvalidated verbosity; validate() rejects a negative value immediately afterwards.
func (o *RawWorkerOptions) setupLogging(ctx context.Context) context.Context {
	return SetupLogging(ctx, o.LogVerbosity)
}

func (o *RawWorkerOptions) validate() error {
	if o.Namespace == "" || o.Container == "" {
		return fmt.Errorf("namespace and container are required")
	}
	if o.Deadline <= 0 {
		return fmt.Errorf("deadline must be positive")
	}
	if !filepath.IsAbs(o.ResultPath) {
		return fmt.Errorf("result-path must be absolute")
	}
	if o.LogVerbosity < 0 {
		return fmt.Errorf("--log-verbosity must be a value >= 0")
	}
	return nil
}

type completedWorkerOptions struct {
	client     kubernetes.Interface
	executor   worker.PodExecutor
	deadline   time.Duration
	resultPath string
}

func (o *RawWorkerOptions) complete() (*completedWorkerOptions, error) {
	config, err := buildKubeConfig(o.Kubeconfig)
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create worker Kubernetes client: %w", err)
	}
	return &completedWorkerOptions{
		client: client, executor: worker.NewPodExecutor(config, client.CoreV1().RESTClient()),
		deadline: o.Deadline, resultPath: o.ResultPath,
	}, nil
}

// runWorker expects a context that setupWorkerLogging has already prepared, so that
// client-go's own output and any Validate/Complete failure are JSON too.
func runWorker[Result any](ctx context.Context, options *completedWorkerOptions, run func(context.Context) (Result, error)) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, options.deadline)
	defer cancel()
	result, err := run(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode worker result: %w", err)
	}
	if err := os.WriteFile(options.resultPath, data, 0o600); err != nil {
		return fmt.Errorf("write worker result: %w", err)
	}
	return nil
}
