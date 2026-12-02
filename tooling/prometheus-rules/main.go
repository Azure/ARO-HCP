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

package main

import (
	"flag"
	"os"
	"strings"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-HCP/tooling/prometheus-rules/pkg/prometheusrules"
)

func main() {
	if os.Getenv("DEBUG") == "true" {
		logrus.SetLevel(logrus.DebugLevel)
	}
	var configFilePath string
	var promtoolPath string
	var correlationMap bool
	var preserveAggregationLabels string
	var verifyAlertMetrics bool
	var baseRef string
	var exemptionsFile string

	flag.CommandLine.StringVar(&configFilePath, "config-file", "", "Path to configuration")
	flag.CommandLine.StringVar(&promtoolPath, "promtool-path", "promtool", "Path to promtool binary ")
	flag.CommandLine.BoolVar(&correlationMap, "correlation-map", false, "Output a YAML correlation map instead of generating Bicep")
	flag.CommandLine.StringVar(&preserveAggregationLabels, "preserve-aggregation-labels", "region", "Comma-separated labels that must survive every aggregation in a rule's PromQL")
	flag.CommandLine.BoolVar(&verifyAlertMetrics, "verify-alert-metrics", false, "Fail when a new or changed alert uses a metric that does not exist on the base branch; rule configs are passed as arguments")
	flag.CommandLine.StringVar(&baseRef, "base-ref", "", "Git revision to compare against with --verify-alert-metrics (default: PULL_BASE_SHA in Prow presubmits, the merge base of HEAD with upstream/main or origin/main locally)")
	flag.CommandLine.StringVar(&exemptionsFile, "exemptions-file", "", "Alert metric exemptions file for --verify-alert-metrics")
	flag.Parse()

	if verifyAlertMetrics {
		if correlationMap {
			logrus.Fatal("--verify-alert-metrics and --correlation-map cannot be combined")
		}
		configs := flag.Args()
		if configFilePath != "" {
			configs = append([]string{configFilePath}, configs...)
		}
		if len(configs) == 0 {
			logrus.Fatal("at least one config file must be provided via --config-file or as arguments")
		}
		passed, err := prometheusrules.VerifyAlertMetrics(prometheusrules.VerifyAlertMetricsOptions{
			ConfigFiles:    configs,
			ExemptionsFile: exemptionsFile,
			BaseRef:        baseRef,
		}, os.Stdout)
		if err != nil {
			logrus.WithError(err).Fatal("alert metric gate could not run")
		}
		if !passed {
			os.Exit(1)
		}
		return
	}

	if correlationMap {
		configs := flag.Args()
		if configFilePath != "" {
			configs = append([]string{configFilePath}, configs...)
		}
		if len(configs) == 0 {
			logrus.Fatal("at least one config file must be provided via --config-file or as arguments")
		}
		entries, err := prometheusrules.GenerateCorrelationMap(configs)
		if err != nil {
			logrus.WithError(err).Fatal("error generating correlation map")
		}
		out, err := yaml.Marshal(entries)
		if err != nil {
			logrus.WithError(err).Fatal("error marshaling correlation map")
		}
		os.Stdout.Write(out)
		return
	}

	if err := prometheusrules.Validate(flag.Args(), configFilePath, promtoolPath); err != nil {
		logrus.WithError(err).Fatal("invalid options")
	}

	if err := prometheusrules.GenerateFromConfig(configFilePath, false, promtoolPath, splitAndTrim(preserveAggregationLabels)); err != nil {
		logrus.WithError(err).Fatal("error running generator")
	}
}

// splitAndTrim splits a comma-separated list, trimming whitespace and dropping empties.
func splitAndTrim(csv string) []string {
	var out []string
	for _, part := range strings.Split(csv, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
