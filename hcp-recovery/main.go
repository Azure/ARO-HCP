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

package main

import (
	"context"
	"os"

	"k8s.io/klog/v2"

	"github.com/Azure/ARO-HCP/hcp-recovery/cmd"
)

func main() {
	// Install the JSON logger before anything can fail, so that no exit path falls back
	// to plain text: the subcommands reinstall it once their flags give a verbosity, but
	// an error before that point is still the only evidence the pod leaves behind.
	ctx := cmd.SetupLogging(context.Background(), 0)
	logger := klog.FromContext(ctx)

	rootCmd, err := cmd.NewRootCmd()
	if err != nil {
		logger.Error(err, "failed to create command")
		os.Exit(1)
	}
	// The root command silences cobra's own error and usage output, so the error comes
	// back here to be logged exactly once, as JSON.
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		logger.Error(err, "command failed")
		os.Exit(1)
	}
}
