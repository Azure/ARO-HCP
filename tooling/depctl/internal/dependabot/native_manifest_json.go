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

package dependabot

import (
	"context"
	"encoding/json"
	"regexp"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
)

// NativeReadFunc reads a fixed official release GET through the caller's authenticated proxy.
type NativeReadFunc func(context.Context, string, bool, bool) (json.RawMessage, error)

// NativeReject creates a Dependabot policy rejection.
func nativeReject(reason string) error { return &policy.EvidenceRejection{Reason: reason} }

var nativeSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// NativeInteger accepts exact decoded JSON integers only.
func nativeInteger(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	integer, err := number.Int64()
	return integer, err == nil
}
