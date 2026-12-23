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
	"errors"
	"net/http"

	"github.com/go-logr/logr"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

// LogAuthorizationFailure reports a denied ARM operation at its read boundary.
func LogAuthorizationFailure(logger logr.Logger, operation string, err error) bool {
	var responseErr *azcore.ResponseError
	if !errors.As(err, &responseErr) || responseErr.StatusCode != http.StatusForbidden || responseErr.ErrorCode != "AuthorizationFailed" {
		return false
	}
	logger.Info("ARM read denied; skipping observation until the next resync", "operation", operation, "code", responseErr.ErrorCode)
	return true
}
