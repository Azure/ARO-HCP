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

package forge

import (
	"reflect"
	"testing"
)

// TestForgeIDTypesAreInt64 keeps every GitHub object ID wide enough for the IDs GitHub issues.
func TestForgeIDTypesAreInt64(t *testing.T) {
	for name, got := range map[string]reflect.Kind{
		"Comment.ID":   reflect.TypeOf(Comment{}.ID).Kind(),
		"HoldEvent.ID": reflect.TypeOf(HoldEvent{}.ID).Kind(),
		"Status.ID":    reflect.TypeOf(Status{}.ID).Kind(),
		"Check.ID":     reflect.TypeOf(Check{}.ID).Kind(),
	} {
		if got != reflect.Int64 {
			t.Errorf("%s is %s, want int64", name, got)
		}
	}
}
