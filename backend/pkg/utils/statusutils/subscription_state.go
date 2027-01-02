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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

const (
	// SubscriptionStateValidConditionType reports whether the Azure subscription
	// that owns the resource is in a state that permits normal operation.
	//
	// The specific ARM subscription state is carried in Reason, so a single condition
	// type covers every state rather than one type per state.
	//
	// The fault domain is customer-owned: a False here is something the customer
	// resolves with Azure, not an ARO HCP actionable platform fault.
	SubscriptionStateValidConditionType = "SubscriptionStateValid"

	// Ref: https://github.com/cloud-and-ai-microsoft/resource-provider-contract/blob/master/v1.0/subscription-lifecycle-api-reference.md
	// SubscriptionStateValidConditionReasonValid represents a subscription that has been
	// successfully registered and is ready to be used.
	SubscriptionStateValidConditionReasonValid = "Valid"
	// SubscriptionStateValidConditionReasonWarned represents a Warned subscription.
	// A subscription may be in this state if its past due, canceled by a user or if
	// the subscription is expired.
	// Resources can be retrieved or deleted (GET/DELETE), but not managed (PUT/PATCH/POST).
	// A subscription in this state can be recovered and returned to a Valid state.
	// If the warning isn't addressed after a certain period, the subscription will be suspended.
	SubscriptionStateValidConditionReasonWarned = "Warned"
	// SubscriptionStateValidConditionReasonSuspended represents a suspended or disabled subscription.
	// Resources can be retrieved or deleted (GET/DELETE), but not managed (PUT/PATCH/POST).
	// Resources may be degraded due to disablement of certain features/services.
	// A subscription in this state can be recovered and returned to a Valid state.
	// If not recovered by a certain period, the subscription will be deleted.
	SubscriptionStateValidConditionReasonSuspended = "Suspended"
	// SubscriptionStateValidConditionReasonUnregistered represents an Unregistered subscription, which
	// means either the customer has not yet chosen to use the resource provider or has decided to stop using it.
	// Only GETs are permitted.
	// In the case of formerly registered subscriptions, all existing tracked resources would
	// have been deleted by the end user explicitly.
	SubscriptionStateValidConditionReasonUnregistered = "Unregistered"
	// SubscriptionStateValidConditionReasonDeleted means the subscription has been deleted.
	// All existing tracked resources will be cleaned up. Subscriptions in this state
	// cannot be recovered.
	SubscriptionStateValidConditionReasonDeleted = "Deleted"
	// SubscriptionStateValidConditionReasonStateUnknown represents a subscription state we
	// have not observed or do not recognise.
	SubscriptionStateValidConditionReasonStateUnknown = "StateUnknown"
)

// SubscriptionStateValidCondition maps an ARM subscription state onto the single
// SubscriptionStateValid condition that the subscription-state controllers write.
//
// The mapping is total: every state in coreapi.ValidSubscriptionStates has a row,
// and anything else (including the empty string, i.e. a subscription document we
// have not observed a state on) maps to Status=Unknown/Reason=StateUnknown. A
// complete mapping keeps the condition a faithful reflection of subscription
// state with no "sometimes absent" special case to reason about.
//
// Reasons are the bare ARM state names because the condition type already
// carries the subject.
//
// Note that in the Unregistered and Deleted states the frontend rejects every
// method including GET, so a customer cannot read the condition there. It is
// still mapped, but the value is for internal consistency.
func SubscriptionStateValidCondition(state coreapi.SubscriptionState) metav1.Condition {
	switch state {
	case coreapi.SubscriptionStateRegistered:
		return metav1.Condition{
			Type:    SubscriptionStateValidConditionType,
			Status:  metav1.ConditionTrue,
			Reason:  SubscriptionStateValidConditionReasonValid,
			Message: "",
		}

	case coreapi.SubscriptionStateWarned:
		return metav1.Condition{
			Type:   SubscriptionStateValidConditionType,
			Status: metav1.ConditionFalse,
			Reason: SubscriptionStateValidConditionReasonWarned,
			Message: "The Azure subscription has been warned." +
				"Create and update operations are rejected until the subscription returns to a Valid state." +
				"If the warning isn't addressed after a certain period, the subscription will be suspended.",
		}

	case coreapi.SubscriptionStateSuspended:
		return metav1.Condition{
			Type:   SubscriptionStateValidConditionType,
			Status: metav1.ConditionFalse,
			Reason: SubscriptionStateValidConditionReasonSuspended,
			Message: "The Azure subscription is suspended." +
				"Create and update operations are rejected until the subscription returns to a Valid state." +
				"Resources may be degraded due to disablement of certain features/services." +
				"If not recovered by a certain period, the subscription will be deleted.",
		}

	case coreapi.SubscriptionStateUnregistered:
		return metav1.Condition{
			Type:    SubscriptionStateValidConditionType,
			Status:  metav1.ConditionFalse,
			Reason:  SubscriptionStateValidConditionReasonUnregistered,
			Message: "The Azure subscription is not registered with the resource provider.",
		}

	case coreapi.SubscriptionStateDeleted:
		return metav1.Condition{
			Type:    SubscriptionStateValidConditionType,
			Status:  metav1.ConditionFalse,
			Reason:  SubscriptionStateValidConditionReasonDeleted,
			Message: "The Azure subscription has been deleted. All underlying resources will be cleaned up.",
		}

	default:
		return metav1.Condition{
			Type:    SubscriptionStateValidConditionType,
			Status:  metav1.ConditionUnknown,
			Reason:  SubscriptionStateValidConditionReasonStateUnknown,
			Message: "The state of the Azure subscription is not recognised.",
		}
	}
}
