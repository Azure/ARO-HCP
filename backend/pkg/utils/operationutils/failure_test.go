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

package operationutils

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	clocktesting "k8s.io/utils/clock/testing"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/operationutils/operationtesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/utils"
)

func TestClassificationIsScopedToTheFailedAttempt(t *testing.T) {
	f := operationtesting.NewClusterTestFixture()
	cluster := f.NewCluster(nil)
	op := f.NewOperation(coreapi.OperationRequestCreate)
	op.NotificationURI = "https://example.invalid/notify"
	for _, tc := range []struct {
		name   string
		mutate func(*coreapi.Operation, *coreapi.Cluster)
		want   *coreapi.OperationFailure
	}{
		{name: "notification retry preserves attribution", mutate: func(op *coreapi.Operation, _ *coreapi.Cluster) {
			op.Status = coreapi.ProvisioningStateFailed
			op.Failure = &coreapi.OperationFailure{Class: coreapi.OperationFailureClassService, Reason: "OriginalReason", MappingVersion: 2}
		}, want: &coreapi.OperationFailure{Class: coreapi.OperationFailureClassService, Reason: "OriginalReason", MappingVersion: 2}},
		{name: "notification retry does not backfill legacy operation", mutate: func(op *coreapi.Operation, _ *coreapi.Cluster) {
			op.Status = coreapi.ProvisioningStateFailed
		}},
		{name: "newer operation owns cluster", mutate: func(_ *coreapi.Operation, cluster *coreapi.Cluster) {
			cluster.ServiceProviderProperties.ActiveOperationID = "another-attempt"
		}, want: &coreapi.OperationFailure{Class: coreapi.OperationFailureClassUnknown, Reason: "Unclassified", MappingVersion: 1}},
		{name: "cluster update cannot use create evidence", mutate: func(op *coreapi.Operation, _ *coreapi.Cluster) {
			op.Request = coreapi.OperationRequestUpdate
		}, want: &coreapi.OperationFailure{Class: coreapi.OperationFailureClassUnknown, Reason: "Unclassified", MappingVersion: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
			attempt, target := op.DeepCopy(), cluster.DeepCopy()
			tc.mutate(attempt, target)
			db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{attempt, target})
			require.NoError(t, err)
			ops := db.Operations(operationtesting.TestSubscriptionID)
			current, err := ops.Get(ctx, operationtesting.TestOperationName)
			require.NoError(t, err)
			writer := StatusWriter{
				WriteFailureClassification: true,
				Notify: func(ctx context.Context, notified *coreapi.Operation) error {
					stored, err := ops.Get(ctx, notified.OperationID.Name)
					require.NoError(t, err)
					require.Equal(t, coreapi.ProvisioningStateFailed, stored.Status)
					require.Equal(t, tc.want, stored.Failure, "the classification must be committed before notification")
					return nil
				},
			}
			clock := clocktesting.NewFakePassiveClock(time.Unix(1000, 0))
			require.NoError(t, writer.UpdateOperationStatus(ctx, clock, db, current, coreapi.ProvisioningStateFailed, current.Error, FailurePlacementCapacity))
			got, err := ops.Get(ctx, operationtesting.TestOperationName)
			require.NoError(t, err)
			require.Empty(t, got.NotificationURI)
			require.Equal(t, tc.want, got.Failure, "callback cleanup must preserve the stored attribution")
		})
	}
}

func TestFailureSurvivesStaleWriterAndNotificationRetry(t *testing.T) {
	ctx := utils.ContextWithLogger(t.Context(), testr.New(t))
	f := operationtesting.NewClusterTestFixture()
	op := f.NewOperation(coreapi.OperationRequestCreate)
	op.NotificationURI = "https://example.invalid/notify"
	db, err := corecosmosstoragetesting.NewMockResourcesDBClientWithResources(ctx, []any{op, f.NewCluster(nil)})
	require.NoError(t, err)
	ops := db.Operations(operationtesting.TestSubscriptionID)
	current, err := ops.Get(ctx, operationtesting.TestOperationName)
	require.NoError(t, err)
	clock := clocktesting.NewFakePassiveClock(time.Unix(1000, 0))
	notifications := 0
	writer := StatusWriter{
		WriteFailureClassification: true,
		Notify: func(context.Context, *coreapi.Operation) error {
			notifications++
			return errors.New("callback unavailable")
		},
	}
	publicError := &coreapi.CloudErrorBody{Code: coreapi.CloudErrorCodeCapacityHeavyUse, Message: "Try again later."}
	require.NoError(t, writer.UpdateOperationStatus(ctx, clock, db, current, coreapi.ProvisioningStateFailed, publicError, FailurePlacementCapacity))
	err = writer.UpdateOperationStatus(ctx, clock, db, current, coreapi.ProvisioningStateFailed, nil, FailureUnknown)
	require.True(t, cosmosstorageutils.IsPreconditionFailedError(err), "stale transition should conflict, got %v", err)
	require.Equal(t, 1, notifications)
	retry, err := ops.Get(ctx, operationtesting.TestOperationName)
	require.NoError(t, err)
	require.Equal(t, op.NotificationURI, retry.NotificationURI)
	require.NotNil(t, retry.Failure)
	require.Equal(t, coreapi.OperationFailureClassService, retry.Failure.Class)

	// A compatible rollback stops creating records but must retain existing ones.
	disabled := StatusWriter{Notify: func(context.Context, *coreapi.Operation) error { return nil }}
	require.NoError(t, disabled.UpdateOperationStatus(ctx, clock, db, retry, retry.Status, retry.Error, FailureUnknown))
	got, err := ops.Get(ctx, operationtesting.TestOperationName)
	require.NoError(t, err)
	require.Empty(t, got.NotificationURI)
	require.Equal(t, publicError, got.Error)
	require.Equal(t, retry.Failure, got.Failure)
}
