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

package eligibility

import (
	"reflect"
	"testing"
)

// TestActiveHoldCommentIDIsInt64 keeps hold comment IDs wide enough for the IDs GitHub issues.
func TestActiveHoldCommentIDIsInt64(t *testing.T) {
	if got := reflect.TypeOf(ActiveHold{}.CommentID).Kind(); got != reflect.Int64 {
		t.Errorf("ActiveHold.CommentID is %s, want int64", got)
	}
}
