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

package azure

import (
	"net/http"

	"github.com/go-logr/logr"

	"github.com/Azure/ARO-HCP/internal/azure"
)

// LogAuthorizationFailure reports a denied ARM operation at its read boundary.
func LogAuthorizationFailure(logger logr.Logger, err error) bool {
	response := azure.AuthorizationFailedResponse(err)
	if response == nil || response.StatusCode != http.StatusForbidden {
		return false
	}
	logger.Info("ARM read denied; skipping observation until the next resync", "error", err.Error())
	return true
}
