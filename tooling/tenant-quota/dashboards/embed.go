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

// Package dashboards holds the dashboard definitions deployed by the
// tenant-quota collector's dashboards command.
package dashboards

import (
	"embed"
	"io/fs"
)

//go:embed ci-health/spec.json ci-health/params.json ci-health/notice.md all:ci-health/base ci-health/kql
var ciHealth embed.FS

// CIHealth returns the definition of the CI Health dashboard.
func CIHealth() fs.FS {
	sub, err := fs.Sub(ciHealth, "ci-health")
	if err != nil {
		panic(err) // the prefix is a compile-time constant of the embed pattern
	}
	return sub
}
