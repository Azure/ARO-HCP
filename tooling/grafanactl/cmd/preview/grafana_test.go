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

package preview

import (
	"testing"

	"github.com/Azure/ARO-Tools/tools/grafanactl/cmd/folder"
)

// TestValidatedFolderOptionsShareTheRawUID pins the behavior
// grafanaFolderOptions rests on: the validated and completed folder options
// read the UID back out of the raw options they were built from.
//
// grafanaFolderOptions completes the folder command once and sets the UID
// before each call, which saves a credential exchange and an endpoint lookup
// per folder.
// Were the UID copied at validation time instead, every call would address an
// empty UID and the command would delete nothing.
func TestValidatedFolderOptionsShareTheRawUID(t *testing.T) {
	raw := folder.BuildDefaultFolderOptions()
	raw.SubscriptionID = testSubscriptionID
	raw.ResourceGroup = testResourceGroup
	raw.GrafanaName = testGrafanaName

	validated, err := raw.ValidateGetList(t.Context())
	if err != nil {
		t.Fatalf("ValidateGetList: %v", err)
	}

	for _, uid := range []string{"pr-1", "pr-4242", ""} {
		raw.UID = uid
		if validated.UID != uid {
			t.Errorf("after setting the raw UID to %q, the validated options read %q", uid, validated.UID)
		}
	}
}
