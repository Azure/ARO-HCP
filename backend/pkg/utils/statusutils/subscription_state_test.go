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

package statusutils

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

// armConditionReasonPattern is the @pattern the ARM condition reason field
// carries in the published spec. Reasons that violate it would be rejected if
// and when this condition is projected onto the user-facing API.
var armConditionReasonPattern = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9])?$`)

func TestSubscriptionStateValidCondition(t *testing.T) {
	tests := []struct {
		name        string
		state       coreapi.SubscriptionState
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage bool
	}{
		{
			name:        "Registered is the only good state",
			state:       coreapi.SubscriptionStateRegistered,
			wantStatus:  metav1.ConditionTrue,
			wantReason:  SubscriptionStateValidConditionReasonValid,
			wantMessage: false,
		},
		{
			name:        "Warned",
			state:       coreapi.SubscriptionStateWarned,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  SubscriptionStateValidConditionReasonWarned,
			wantMessage: true,
		},
		{
			name:        "Suspended",
			state:       coreapi.SubscriptionStateSuspended,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  SubscriptionStateValidConditionReasonSuspended,
			wantMessage: true,
		},
		{
			name:        "Unregistered",
			state:       coreapi.SubscriptionStateUnregistered,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  SubscriptionStateValidConditionReasonUnregistered,
			wantMessage: true,
		},
		{
			name:        "Deleted",
			state:       coreapi.SubscriptionStateDeleted,
			wantStatus:  metav1.ConditionFalse,
			wantReason:  SubscriptionStateValidConditionReasonDeleted,
			wantMessage: true,
		},
		{
			name:        "unobserved state",
			state:       "",
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  SubscriptionStateValidConditionReasonStateUnknown,
			wantMessage: true,
		},
		{
			name:        "unrecognised state",
			state:       coreapi.SubscriptionState("SomethingARMInventedLater"),
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  SubscriptionStateValidConditionReasonStateUnknown,
			wantMessage: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SubscriptionStateValidCondition(tc.state)

			assert.Equal(t, SubscriptionStateValidConditionType, got.Type, "type")
			assert.Equal(t, tc.wantStatus, got.Status, "status")
			assert.Equal(t, tc.wantReason, got.Reason, "reason")
			if tc.wantMessage {
				assert.NotEmpty(t, got.Message, "message must explain a non-Registered state")
			} else {
				assert.Empty(t, got.Message, "the good path carries no message")
			}
			assert.Regexp(t, armConditionReasonPattern, got.Reason, "reason must satisfy the ARM condition reason pattern")
		})
	}
}

// TestSubscriptionStateValidCondition_CoversEveryARMState fails if ARM gains a
// state that the mapping has not been taught, rather than letting it fall
// silently into the Unknown default.
func TestSubscriptionStateValidCondition_CoversEveryARMState(t *testing.T) {
	for _, state := range coreapi.ValidSubscriptionStates.UnsortedList() {
		got := SubscriptionStateValidCondition(state)
		assert.NotEqual(t, SubscriptionStateValidConditionReasonStateUnknown, got.Reason,
			"state %q fell through to the Unknown default; add a row for it", state)
		assert.NotEqual(t, metav1.ConditionUnknown, got.Status,
			"state %q fell through to the Unknown default; add a row for it", state)
	}
}
