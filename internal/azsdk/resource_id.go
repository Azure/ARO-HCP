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

package azsdk

import (
	"strings"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
)

// Same behavior as ParseResourceID from the azure-sdk-for-go sdk,
// except that this implementation works for collection paths as well.
func ParseResourceIDAllowCollection(path string) (*azcorearm.ResourceID, error) {
	id, err := azcorearm.ParseResourceID(path)
	if err != nil {
		// Collection paths omit the trailing resource name, which leads to a parse error.
		// Assuming this could be a case, we try again with a fake resource name.
		var newErr error
		id, newErr = azcorearm.ParseResourceID(strings.TrimSuffix(path, "/") + "/-")
		if newErr != nil {
			// and return the initial error, in case the parsing still fails
			return id, err
		}
		return id, nil
	}
	return id, err
}
