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

// Package ruleinventory defines the on-disk contract between alertdiagnostics and the PR check.
package ruleinventory

const Path = "test/util/alertdiagnostics/testdata/zz_fixture_RuleDependencies.yaml"

type Inventory struct {
	Version int
	Rules   []Rule
}

// Open marks an expression with a selector whose metric name is uncertain.
type Rule struct {
	Target string
	Source string
	Group  string
	Alert  string   `yaml:"alert,omitempty" json:"alert,omitempty"`
	Record string   `yaml:"record,omitempty" json:"record,omitempty"`
	Uses   []string `yaml:"uses,omitempty" json:"uses,omitempty"`
	Open   bool     `yaml:"open,omitempty" json:"open,omitempty"`
}
