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

package validationutils

import (
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
)

func TestRouteTableJoinMissingClearedWhenRecordingIsOff(t *testing.T) {
	result := ValidationResult{routeTableJoinMissing: &metav1.Condition{
		Type: coreapi.RouteTableJoinMissingConditionType, Status: metav1.ConditionTrue, Reason: coreapi.RouteTableJoinMissingReasonOnlyMissingPermission,
	}}
	status := &coreapi.ServiceProviderClusterStatus{}
	(&ControlPlaneIdentitiesPermissionsClusterValidation{recordRouteTableJoin: true}).RecordResult(result, status)
	require.Len(t, status.FailureAttributionConditions, 1)
	(&ControlPlaneIdentitiesPermissionsClusterValidation{}).RecordResult(result, status)
	require.Empty(t, status.FailureAttributionConditions, "a later check can't tell what happened while recording was off")
}
