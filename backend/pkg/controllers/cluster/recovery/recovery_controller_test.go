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

package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clocktesting "k8s.io/utils/clock/testing"

	"sigs.k8s.io/yaml"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/fleetapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/corecosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/backend/pkg/controllers/cluster/backups"
	"github.com/Azure/ARO-HCP/backend/pkg/utils/controllerutils"
	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
	"github.com/Azure/ARO-HCP/internal/backup"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/kubeappliercosmosstoragetesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/corelistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/fleetlistertesting"
	"github.com/Azure/ARO-HCP/internal/database/listertesting/kubeapplierlistertesting"
)

func TestRecoveryRecordsStartBeforeRequestingBackupPause(t *testing.T) {
	fixture := newRecoveryFixture(t)
	before := fixture.serviceProviderCluster(t)
	require.Nil(t, fixture.cluster(t).ServiceProviderProperties.ClusterServiceID, "recovery must not require Cluster Service")

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	startedAt := metav1.NewTime(fixture.clock.Now())
	after := fixture.serviceProviderCluster(t)
	require.Len(t, after.Status.Recoveries, 1)
	status := after.Status.Recoveries[0]
	require.Equal(t, 1, status.RecoveryID)
	require.Equal(t, coreapi.RecoveryStatePending, status.State)
	require.NotNil(t, status.StartedAt)
	require.True(t, startedAt.Equal(status.StartedAt), "StartedAt must be the injected clock's exact time")
	require.Nil(t, status.CompletedAt)
	require.Equal(t, before.Spec, after.Spec, "backup pause must be requested in a later reconcile")
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "delivery must wait for backup pause")
}

func TestRecoveryRequestsBackupPauseBeforeDelivery(t *testing.T) {
	fixture := newRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStatePending)
	before := fixture.serviceProviderCluster(t)

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	expected := before.DeepCopy()
	expected.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	after := fixture.serviceProviderCluster(t)
	expected.CosmosMetadata = after.CosmosMetadata
	require.Equal(t, expected, after, "requesting pause must preserve the original start time and pending state")
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "requesting pause is not an observed pause")
}

func TestRecoveryWaitsForObservedBackupPauseBeforeDelivery(t *testing.T) {
	fixture := newRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStatePending)
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	})
	before := fixture.serviceProviderCluster(t)

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	require.Equal(t, before, fixture.serviceProviderCluster(t), "waiting must not rewrite recovery history")
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "no recovery may be delivered before pause is observed")
	_, err = fixture.readDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the recovery observer must not be submitted early either")
}

func TestRecoveryDeliversAfterBackupPauseIsObserved(t *testing.T) {
	fixture := newRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStatePending)
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	})
	fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
	before := fixture.serviceProviderCluster(t)

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	applyDesire := fixture.applyDesire(t, "recovery-1")
	readDesire := fixture.readDesire(t, "recovery-1")
	require.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
	require.Equal(t, applyDesire.Spec.TargetItem, readDesire.Spec.TargetItem, "delivery and observation must target the same recovery")
	expected := before.Status.Recoveries[0]
	expected.State = coreapi.RecoveryStateRecoveryCRCreated
	require.Equal(t, []coreapi.RecoveryStatus{expected}, fixture.serviceProviderCluster(t).Status.Recoveries)
}

func TestRecoveryUnchangedDeliveryDoesNotRewriteDocuments(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
	before := fixture.serviceProviderCluster(t)
	applyBefore := fixture.applyDesire(t, "recovery-1")
	readBefore := fixture.readDesire(t, "recovery-1")

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	require.Equal(t, before, fixture.serviceProviderCluster(t), "unchanged recovery must preserve its ETag")
	require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-1"), "retries must not recreate or rewrite delivery")
	require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"), "retries must not rewrite observation")
}

func TestRecoveryMirrorsObservedOutcome(t *testing.T) {
	completedAt := metav1.NewTime(time.Date(2026, 11, 2, 11, 30, 0, 0, time.UTC))
	for _, testCase := range []struct {
		name                        string
		observedPhase               hcprecoveryv1alpha1.RestoreState
		expectedRecoveryState       coreapi.RecoveryState
		expectedBackupScheduleState coreapi.BackupScheduleState
		expectedCompletedAt         *metav1.Time
	}{
		{
			name: "empty phase records delivery", observedPhase: "",
			expectedRecoveryState: coreapi.RecoveryStateInProgress, expectedBackupScheduleState: coreapi.BackupScheduleStateDisabled,
		},
		{
			name: "preparing keeps backups paused", observedPhase: hcprecoveryv1alpha1.RestoreStatePreparing,
			expectedRecoveryState: coreapi.RecoveryStateInProgress, expectedBackupScheduleState: coreapi.BackupScheduleStateDisabled,
		},
		{
			name: "restoring keeps backups paused", observedPhase: hcprecoveryv1alpha1.RestoreStateRestoring,
			expectedRecoveryState: coreapi.RecoveryStateInProgress, expectedBackupScheduleState: coreapi.BackupScheduleStateDisabled,
		},
		{
			name: "resuming keeps backups paused", observedPhase: hcprecoveryv1alpha1.RestoreStateResuming,
			expectedRecoveryState: coreapi.RecoveryStateInProgress, expectedBackupScheduleState: coreapi.BackupScheduleStateDisabled,
		},
		{
			name: "completion requests backup resume", observedPhase: hcprecoveryv1alpha1.RestoreStateCompleted,
			expectedRecoveryState: coreapi.RecoveryStateInProgress, expectedBackupScheduleState: coreapi.BackupScheduleStateEnabled,
		},
		{
			name: "failure keeps backups paused", observedPhase: hcprecoveryv1alpha1.RestoreStateFailed,
			expectedRecoveryState: coreapi.RecoveryStateFailed, expectedBackupScheduleState: coreapi.BackupScheduleStateDisabled,
			expectedCompletedAt: &completedAt,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: testCase.observedPhase, CompletedAt: &completedAt})
			before := fixture.serviceProviderCluster(t)

			err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

			require.NoError(t, err)
			after := fixture.serviceProviderCluster(t)
			require.Len(t, after.Status.Recoveries, 1)
			status := after.Status.Recoveries[0]
			require.Equal(t, 1, status.RecoveryID)
			require.Equal(t, testCase.expectedRecoveryState, status.State)
			require.Equal(t, before.Status.Recoveries[0].StartedAt, status.StartedAt, "observing an outcome must preserve StartedAt")
			if testCase.expectedCompletedAt == nil {
				require.Nil(t, status.CompletedAt, "nonterminal observations must not set CompletedAt")
			} else {
				require.NotNil(t, status.CompletedAt)
				require.True(t, testCase.expectedCompletedAt.Equal(status.CompletedAt), "preserve the operator's exact completion time")
			}
			require.Equal(t, testCase.expectedBackupScheduleState, after.Spec.BackupScheduleState)

			err = fixture.syncer.SyncOnce(t.Context(), fixture.key)
			require.NoError(t, err)
			require.Equal(t, after, fixture.serviceProviderCluster(t), "unchanged observations must not rewrite history")
		})
	}
}

func TestRecoveryPersistsDeliveryReceiptBeforePurgingApplyDesire(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.acknowledgeApplication(t, "recovery-1")
	fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStatePreparing})
	readBefore := fixture.readDesire(t, "recovery-1")

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	history := fixture.serviceProviderCluster(t)
	require.Equal(t, coreapi.RecoveryStateInProgress, history.Status.Recoveries[0].State)
	require.NotNil(t, fixture.applyDesire(t, "recovery-1"), "the delivery receipt must be persisted in a separate reconcile before purge")

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	_, err := fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "retirement must purge delivery, not convert it to Delete")
	require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"), "retirement must retain the observer")
	require.Equal(t, history, fixture.serviceProviderCluster(t), "purging delivery must not also rewrite history")
}

func TestRecoveryRetirementDoesNotRequireCurrentRequestOrObservation(t *testing.T) {
	for _, state := range []coreapi.RecoveryState{coreapi.RecoveryStateInProgress, coreapi.RecoveryStateCompleted, coreapi.RecoveryStateFailed} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.seedStartedRecovery(t, state)
			fixture.acknowledgeApplication(t, "recovery-1")
			fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.RecoveryRequests = nil
				serviceProviderCluster.Status.HostedClusterNamespace = ""
			})
			history := fixture.serviceProviderCluster(t)
			readBefore := fixture.readDesire(t, "recovery-1")

			err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

			require.NoError(t, err)
			_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
			require.True(t, cosmosstorageutils.IsNotFoundError(err), "the durable receipt is sufficient even after CR observation disappears")
			require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"))
			require.Equal(t, history, fixture.serviceProviderCluster(t))
		})
	}
}

// staleServiceProviderClusterCache points the syncer's cache-first gate at a
// snapshot that disagrees with Cosmos. Work the gate performs would read the
// live record and act on it, so a test that observes nothing happening has
// proven the gate short-circuited before the live read.
func (fixture *recoveryFixture) staleServiceProviderClusterCache(t *testing.T, change func(*coreapi.ServiceProviderCluster)) {
	t.Helper()
	cached := fixture.serviceProviderCluster(t).DeepCopy()
	change(cached)
	fixture.syncer.serviceProviderClusterLister = &corelistertesting.SliceServiceProviderClusterLister{
		ServiceProviderClusters: []*coreapi.ServiceProviderCluster{cached},
	}
}

func TestRecoverySkipsClusterWithNoCachedRecoveryWork(t *testing.T) {
	fixture := newRecoveryFixture(t)
	// Cosmos holds an actionable recovery request; the cache does not. Reaching
	// the live read would start the recovery, so a no-op proves the gate ran first.
	fixture.staleServiceProviderClusterCache(t, func(cached *coreapi.ServiceProviderCluster) {
		cached.Spec.RecoveryRequests = nil
	})
	before := fixture.serviceProviderCluster(t)

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	require.Equal(t, before, fixture.serviceProviderCluster(t), "a cluster with no cached recovery work must not be read live or written")
	_, err := fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the gate must skip before any desire is created")
	_, err = fixture.readDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the gate must skip before any desire is created")
}

func TestRecoveryGateAdmitsDeletionEvenWithEmptyCache(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.markClusterDeleting(t)
	// Deletion must never be gated on recovery state: the desires to clean up
	// outlive every field the cache could report.
	fixture.staleServiceProviderClusterCache(t, func(cached *coreapi.ServiceProviderCluster) {
		cached.Spec.RecoveryRequests = nil
		cached.Status.Recoveries = nil
	})

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	require.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, fixture.applyDesire(t, "recovery-1").Spec.Type,
		"deletion must reach deleteRecoveryDesires regardless of cached recovery state")
}

func TestRecoveryGateAdmitsCachedActiveRequestAndLiveStateGoverns(t *testing.T) {
	fixture := newRecoveryFixture(t)
	// The cache only decides whether to look; the live record decides what to do.
	// Here the cache is behind on StartedAt, so the gate admits and the live read
	// still drives the first transition.
	fixture.staleServiceProviderClusterCache(t, func(cached *coreapi.ServiceProviderCluster) {
		cached.Status.Recoveries = nil
	})

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	after := fixture.serviceProviderCluster(t)
	require.Len(t, after.Status.Recoveries, 1)
	require.Equal(t, coreapi.RecoveryStatePending, after.Status.Recoveries[0].State)
	require.NotNil(t, after.Status.Recoveries[0].StartedAt, "an admitted cluster must be driven by the live record")
}

func TestRecoveryGateTracksUnretiredDeliveryAfterRequestIsGone(t *testing.T) {
	for _, state := range []coreapi.RecoveryState{coreapi.RecoveryStateInProgress, coreapi.RecoveryStateCompleted, coreapi.RecoveryStateFailed} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.seedStartedRecovery(t, state)
			fixture.acknowledgeApplication(t, "recovery-1")
			// Status.Recoveries never shrinks, so the un-purged receipt is the
			// only thing that may keep a cluster eligible once its request is gone.
			fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.RecoveryRequests = nil
			})

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

			_, err := fixture.applyDesires.Get(t.Context(), "recovery-1")
			require.True(t, cosmosstorageutils.IsNotFoundError(err), "an un-purged receipt must keep the cluster eligible for retirement")

			// With the receipt purged, nothing is left and the cluster goes cold.
			history := fixture.serviceProviderCluster(t)
			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			require.Equal(t, history, fixture.serviceProviderCluster(t), "a retired recovery must not keep the cluster hot forever")
		})
	}
}

// Exercised directly rather than through SyncOnce: the outer gate would skip a
// cluster whose only work is this retirement, so only a direct call can show
// that the retire loop itself consults the cache before reading live. The live
// case this protects is a cluster with an active request (which the outer gate
// admits) that still carries an older recovery's receipt.
func TestRecoveryRetirementDefersToApplyDesireCacheCatchUp(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStateInProgress)
	fixture.acknowledgeApplication(t, "recovery-1")
	history := fixture.serviceProviderCluster(t)
	applyBefore := fixture.applyDesire(t, "recovery-1")
	// A cache that has not yet seen the delivery must not cost a live read.
	fixture.syncer.applyDesireLister = &kubeapplierlistertesting.SliceApplyDesireLister{}

	retired, err := fixture.syncer.retireDeliveredRecovery(t.Context(), fixture.key, history, fixture.applyDesires)

	require.NoError(t, err)
	require.False(t, retired, "a cold cache must defer the purge, not perform it")
	require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-1"), "a cold cache must leave the delivery untouched")

	// The ApplyDesire delta that populates the cache also enqueues this cluster.
	fixture.syncer.applyDesireLister = &kubeapplierlistertesting.SliceApplyDesireLister{
		Desires: []*kubeapplierapi.ApplyDesire{applyBefore},
	}

	retired, err = fixture.syncer.retireDeliveredRecovery(t.Context(), fixture.key, history, fixture.applyDesires)

	require.NoError(t, err)
	require.True(t, retired, "the purge must happen once the cache catches up")
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the purge must happen once the cache catches up")
	require.Equal(t, history, fixture.serviceProviderCluster(t), "purging delivery must not rewrite history")
}

func TestRecoveryDisappearedResourceIsNotReplayedWithStaleCaches(t *testing.T) {
	for _, state := range []coreapi.RecoveryState{coreapi.RecoveryStateInProgress, coreapi.RecoveryStateCompleted, coreapi.RecoveryStateFailed} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newRecoveryFixture(t)
			fixture.seedStartedRecovery(t, state)
			fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
			})
			fixture.seedRecoveryObserver(t)
			fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
			readDesire := fixture.readDesire(t, "recovery-1")
			readDesire.Status.Conditions = successfulObservation()
			readDesire.Status.KubeContent = nil
			_, err := fixture.readDesires.Replace(t.Context(), readDesire, nil)
			require.NoError(t, err)
			fixture.syncer.applyDesireLister = &kubeapplierlistertesting.SliceApplyDesireLister{}
			fixture.syncer.readDesireLister = &kubeapplierlistertesting.SliceReadDesireLister{Desires: []*kubeapplierapi.ReadDesire{
				readDesire, fixture.readDesire(t, backup.BackupScheduleDesireNamePrefix+"10min"),
			}}
			history := fixture.serviceProviderCluster(t)
			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			after := fixture.serviceProviderCluster(t)
			if state == coreapi.RecoveryStateInProgress {
				expected := history.DeepCopy()
				expected.CosmosMetadata = after.CosmosMetadata
				expected.Status.Recoveries[0].State = coreapi.RecoveryStateFailed
				completedAt := metav1.NewTime(fixture.clock.Now())
				require.NotNil(t, after.Status.Recoveries[0].CompletedAt)
				require.True(t, completedAt.Equal(after.Status.Recoveries[0].CompletedAt), "disappearance must record the controller clock's exact time")
				expected.Status.Recoveries[0].CompletedAt = after.Status.Recoveries[0].CompletedAt
				require.Equal(t, expected, after, "confirmed disappearance must fail the acknowledged recovery")
			} else {
				require.Equal(t, history, after, "terminal recovery history must remain unchanged")
			}

			for _, attempt := range []string{"first retry after CR disappearance", "repeated retry with unchanged caches"} {
				t.Run(attempt, func(t *testing.T) {
					err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

					require.NoError(t, err)
					_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
					require.True(t, cosmosstorageutils.IsNotFoundError(err), "a persisted delivery receipt must prevent replay")
					require.Equal(t, after, fixture.serviceProviderCluster(t), "retries must preserve recovery history and its ETag")
				})
			}
		})
	}
}

func TestRecoveryDisappearanceUsesPersistedObservation(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		change        func(*kubeapplierapi.ReadDesire)
		missing       bool
		expectedState coreapi.RecoveryState
		expectedError string
	}{
		{name: "present", expectedState: coreapi.RecoveryStateInProgress},
		{name: "missing observer", missing: true, expectedState: coreapi.RecoveryStateInProgress},
		{
			name: "unacknowledged absence", expectedState: coreapi.RecoveryStateInProgress,
			change: func(desire *kubeapplierapi.ReadDesire) {
				desire.Status = kubeapplierapi.ReadDesireStatus{}
			},
		},
		{
			name: "failed observation", expectedState: coreapi.RecoveryStateInProgress,
			change: func(desire *kubeapplierapi.ReadDesire) {
				desire.Status = kubeapplierapi.ReadDesireStatus{
					Conditions: []metav1.Condition{{Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionFalse}},
				}
			},
		},
		{
			name: "confirmed absence", expectedState: coreapi.RecoveryStateFailed,
			change: func(desire *kubeapplierapi.ReadDesire) {
				desire.Status.KubeContent = nil
			},
		},
		{
			name: "wrong owner", expectedState: coreapi.RecoveryStateInProgress, expectedError: "unexpected observed HCPRecovery identity",
			change: func(desire *kubeapplierapi.ReadDesire) {
				desire.Status.KubeContent = nil
				desire.Tags[kubeapplierapi.TagControllerName] = "OtherController"
			},
		},
		{
			name: "wrong target", expectedState: coreapi.RecoveryStateInProgress, expectedError: "unexpected observed HCPRecovery identity",
			change: func(desire *kubeapplierapi.ReadDesire) {
				desire.Status.KubeContent = nil
				desire.Spec.TargetItem.Name = "other"
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecoveryFixture(t)
			fixture.seedStartedRecovery(t, coreapi.RecoveryStateInProgress)
			fixture.seedRecoveryObserver(t)
			fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStateRestoring})
			observed := fixture.readDesire(t, "recovery-1")
			cached := observed.DeepCopy()
			// Exercise both stale presence and stale absence against persisted state.
			if testCase.change == nil {
				cached.Status.KubeContent = nil
			}
			fixture.syncer.readDesireLister = &kubeapplierlistertesting.SliceReadDesireLister{Desires: []*kubeapplierapi.ReadDesire{cached}}
			if testCase.missing {
				require.NoError(t, fixture.readDesires.Delete(t.Context(), "recovery-1"))
			} else if testCase.change != nil {
				testCase.change(observed)
				_, err := fixture.readDesires.Replace(t.Context(), observed, nil)
				require.NoError(t, err)
			}
			before := fixture.serviceProviderCluster(t)

			err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

			if testCase.expectedError != "" {
				require.ErrorContains(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
			}
			after := fixture.serviceProviderCluster(t)
			require.Equal(t, testCase.expectedState, after.Status.Recoveries[0].State)
			if testCase.expectedState == coreapi.RecoveryStateFailed {
				require.Equal(t, coreapi.BackupScheduleStateDisabled, after.Spec.BackupScheduleState)
				completedAt := metav1.NewTime(fixture.clock.Now())
				require.NotNil(t, after.Status.Recoveries[0].CompletedAt)
				require.True(t, completedAt.Equal(after.Status.Recoveries[0].CompletedAt), "disappearance must record the controller clock's exact time")
			} else {
				require.Equal(t, before, after, "inconclusive or unchanged observations must preserve history")
			}
			_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
			require.True(t, cosmosstorageutils.IsNotFoundError(err), "acknowledged delivery must never be replayed")
		})
	}
}

func TestRecoveryReplacementProceedsAfterAcknowledgedResourceDisappears(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.acknowledgeApplication(t, "recovery-1")
	fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
	fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStateRestoring})
	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	observed := fixture.readDesire(t, "recovery-1")
	observed.Status.KubeContent = nil
	_, err := fixture.readDesires.Replace(t.Context(), observed, nil)
	require.NoError(t, err)

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	failed := fixture.serviceProviderCluster(t).Status.Recoveries[0]
	require.Equal(t, coreapi.RecoveryStateFailed, failed.State)
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.RecoveryRequests = append(serviceProviderCluster.Spec.RecoveryRequests,
			coreapi.RecoveryRequest{RecoveryID: 2, VeleroBackupName: "b2"})
	})

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	history := fixture.serviceProviderCluster(t).Status.Recoveries
	require.Len(t, history, 2)
	require.Equal(t, failed, history[0], "replacement must preserve terminal history")
	require.Equal(t, coreapi.RecoveryStateRecoveryCRCreated, history[1].State)
	require.Equal(t, "hc-ns-2", fixture.applyDesire(t, "recovery-2").Spec.TargetItem.Name)
	require.Equal(t, "hc-ns-2", fixture.readDesire(t, "recovery-2").Spec.TargetItem.Name)
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "replacement must not replay the failed recovery")
}

func TestRecoveryRetirementRequiresDurableReceiptAndOwnedSuccessfulApplication(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		state  coreapi.RecoveryState
		change func(*kubeapplierapi.ApplyDesire)
	}{
		{name: "pending has no receipt", state: coreapi.RecoveryStatePending},
		{name: "submitted has no receipt", state: coreapi.RecoveryStateRecoveryCRCreated},
		{name: "application not acknowledged", state: coreapi.RecoveryStateInProgress, change: func(desire *kubeapplierapi.ApplyDesire) { desire.Status.Conditions = nil }},
		{name: "application belongs to another controller", state: coreapi.RecoveryStateInProgress, change: func(desire *kubeapplierapi.ApplyDesire) {
			desire.Tags[kubeapplierapi.TagControllerName] = "OtherController"
		}},
		{name: "delete intent is not delivery", state: coreapi.RecoveryStateInProgress, change: func(desire *kubeapplierapi.ApplyDesire) { desire.Spec.Type = kubeapplierapi.ApplyDesireTypeDelete }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.seedStartedRecovery(t, testCase.state)
			fixture.acknowledgeApplication(t, "recovery-1")
			desire := fixture.applyDesire(t, "recovery-1")
			if testCase.change != nil {
				testCase.change(desire)
			}
			_, err := fixture.applyDesires.Replace(t.Context(), desire, nil)
			require.NoError(t, err)
			before := fixture.applyDesire(t, "recovery-1")
			history := fixture.serviceProviderCluster(t)

			retired, err := fixture.syncer.retireDeliveredRecovery(t.Context(), fixture.key, history, fixture.applyDesires)

			require.NoError(t, err)
			require.False(t, retired)
			require.Equal(t, before, fixture.applyDesire(t, "recovery-1"), "unconfirmed or unowned delivery must be retained unchanged")
		})
	}
}

type failingRecoveryPurge struct {
	cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
	err error
}

func (client *failingRecoveryPurge) Delete(ctx context.Context, name string) error {
	if client.err != nil {
		return client.err
	}
	return client.ResourceCRUD.Delete(ctx, name)
}

func TestRecoveryFailedPurgeCanRetryAfterObservationDisappears(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStateInProgress)
	fixture.acknowledgeApplication(t, "recovery-1")
	fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStatePreparing})
	history := fixture.serviceProviderCluster(t)
	applyBefore := fixture.applyDesire(t, "recovery-1")
	purgeFailure := errors.New("purge unavailable")
	client := &failingRecoveryPurge{ResourceCRUD: fixture.applyDesires, err: purgeFailure}

	_, err := fixture.syncer.retireDeliveredRecovery(t.Context(), fixture.key, history, client)

	require.ErrorIs(t, err, purgeFailure)
	require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-1"), "failed purge must retain delivery for retry")
	require.Equal(t, history, fixture.serviceProviderCluster(t))

	readDesire := fixture.readDesire(t, "recovery-1")
	readDesire.Status.KubeContent = nil
	readDesire, err = fixture.readDesires.Replace(t.Context(), readDesire, nil)
	require.NoError(t, err)
	client.err = nil

	retired, err := fixture.syncer.retireDeliveredRecovery(t.Context(), fixture.key, history, client)

	require.NoError(t, err)
	require.True(t, retired)
	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "retry must use the persisted receipt rather than require fresh observation")
	require.Equal(t, readDesire, fixture.readDesire(t, "recovery-1"))
	require.Equal(t, history, fixture.serviceProviderCluster(t))
}

func TestRecoveryDoesNotAcknowledgeUnconfirmedOrMismatchedObservation(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		change        func(*kubeapplierapi.ReadDesire)
		expectedError string
	}{
		{name: "read not acknowledged", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.Conditions = nil }},
		{name: "content missing", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.KubeContent = nil }},
		{name: "wrong CR identity", change: func(desire *kubeapplierapi.ReadDesire) {
			desire.Status.KubeContent = &runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"another","namespace":"hcp-recovery"}}`)}
		}, expectedError: "unexpected observed HCPRecovery identity"},
		{name: "wrong read target", change: func(desire *kubeapplierapi.ReadDesire) { desire.Spec.TargetItem.Name = "another" }, expectedError: "unexpected observed HCPRecovery identity"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
			fixture.acknowledgeApplication(t, "recovery-1")
			fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{})
			readDesire := fixture.readDesire(t, "recovery-1")
			testCase.change(readDesire)
			_, err := fixture.readDesires.Replace(t.Context(), readDesire, nil)
			require.NoError(t, err)
			history := fixture.serviceProviderCluster(t)
			applyBefore := fixture.applyDesire(t, "recovery-1")

			err = fixture.syncer.SyncOnce(t.Context(), fixture.key)

			if testCase.expectedError != "" {
				require.ErrorContains(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, history, fixture.serviceProviderCluster(t), "invalid or unconfirmed observations must not record a receipt")
			require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-1"), "application acknowledgement alone must not purge delivery")
		})
	}
}

func TestRecoveryStaleUpdatePreservesConcurrentChanges(t *testing.T) {
	fixture := newRecoveryFixture(t)
	before := fixture.serviceProviderCluster(t)
	stale := before.DeepCopy()
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	})
	latest := fixture.serviceProviderCluster(t)
	stale.Status.Recoveries = []coreapi.RecoveryStatus{{RecoveryID: 1, State: coreapi.RecoveryStatePending}}

	err := fixture.syncer.updateServiceProviderCluster(t.Context(), fixture.key, stale, before)

	require.NoError(t, err)
	require.Equal(t, latest, fixture.serviceProviderCluster(t), "an ETag conflict must preserve another controller's changes")
}

func TestRecoveryDeletionDisarmsDeliveryRegardlessOfHistoryOrEligibility(t *testing.T) {
	for _, state := range []coreapi.RecoveryState{
		coreapi.RecoveryStatePending, coreapi.RecoveryStateInProgress,
		coreapi.RecoveryStateCompleted, coreapi.RecoveryStateFailed,
	} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.seedStartedRecovery(t, state)
			fixture.acknowledgeApplication(t, "recovery-1")
			fixture.markClusterDeleting(t)
			fixture.updateCluster(t, func(cluster *coreapi.Cluster) {
				cluster.CustomerProperties.DNS.BaseDomainPrefix = ""
			})
			fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.RecoveryRequests = nil
				serviceProviderCluster.Status.HostedClusterNamespace = ""
				serviceProviderCluster.Status.ControlPlaneNamespace = ""
			})
			history := fixture.serviceProviderCluster(t)
			originalTarget := fixture.applyDesire(t, "recovery-1").Spec.TargetItem
			readBefore := fixture.readDesire(t, "recovery-1")

			err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

			require.NoError(t, err)
			deleting := fixture.applyDesire(t, "recovery-1")
			require.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, deleting.Spec.Type)
			require.Nil(t, deleting.Spec.ServerSideApply, "deletion must disarm recovery delivery")
			require.Empty(t, deleting.Status.Conditions, "stale application success must not acknowledge deletion")
			require.Equal(t, originalTarget, deleting.Spec.TargetItem, "cleanup must use the persisted target, not missing cluster metadata")
			require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"), "observation must remain until deletion is acknowledged")
			require.Equal(t, history, fixture.serviceProviderCluster(t), "deletion must not advance recovery or reenable backups")
		})
	}
}

func TestRecoveryDeletionWaitsWithoutRewritingDesires(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.markClusterDeleting(t)
	deleting := fixture.applyDesire(t, "recovery-1")
	deleting.Spec.Type = kubeapplierapi.ApplyDesireTypeDelete
	deleting.Spec.ServerSideApply = nil
	deleting.Status.Conditions = successfulObservation()
	_, err := fixture.applyDesires.Replace(t.Context(), deleting, nil)
	require.NoError(t, err)
	applyBefore := fixture.applyDesire(t, "recovery-1")
	readBefore := fixture.readDesire(t, "recovery-1")
	history := fixture.serviceProviderCluster(t)

	err = fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-1"), "application success is not deletion acknowledgement")
	require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"), "keep observation while deletion is pending")
	require.Equal(t, history, fixture.serviceProviderCluster(t))
}

func TestRecoveryDeletionRetiresObserverBeforeAcknowledgedApplyDesire(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.markClusterDeleting(t)
	deleting := fixture.applyDesire(t, "recovery-1")
	deleting.Spec.Type = kubeapplierapi.ApplyDesireTypeDelete
	deleting.Spec.ServerSideApply = nil
	deleting.Status.Conditions = []metav1.Condition{{Type: kubeapplierapi.ConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue}}
	deleting, err := fixture.applyDesires.Replace(t.Context(), deleting, nil)
	require.NoError(t, err)
	history := fixture.serviceProviderCluster(t)

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	_, err = fixture.readDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "retire the observer first so it cannot recreate delete intent")
	require.Equal(t, deleting, fixture.applyDesire(t, "recovery-1"), "observer retirement must not also purge the ApplyDesire")

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "the acknowledged ApplyDesire can now be purged")

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))

	_, err = fixture.applyDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "a deleting cluster must not resubmit its pending request")
	_, err = fixture.readDesires.Get(t.Context(), "recovery-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "cleanup must not recreate observation")
	require.Equal(t, history, fixture.serviceProviderCluster(t), "cleanup and retries must leave recovery history unchanged")
}

func TestRecoveryDeletionPreservesOtherControllersDesires(t *testing.T) {
	fixture := newRecoveryFixture(t)
	fixture.seedRecoveryDesires(t, 3, "OtherController")
	fixture.markClusterDeleting(t)
	applyBefore := fixture.applyDesire(t, "recovery-3")
	readBefore := fixture.readDesire(t, "recovery-3")

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	require.Equal(t, applyBefore, fixture.applyDesire(t, "recovery-3"), "another controller's delivery must not be converted to Delete")
	require.Equal(t, readBefore, fixture.readDesire(t, "recovery-3"), "another controller's observer must not be retired")
}

func TestRecoveryDeletionCreatesDeleteIntentForOrphanedObserver(t *testing.T) {
	fixture := newRecoveryFixture(t)
	fixture.seedRecoveryObserver(t)
	fixture.markClusterDeleting(t)
	readBefore := fixture.readDesire(t, "recovery-1")

	err := fixture.syncer.SyncOnce(t.Context(), fixture.key)

	require.NoError(t, err)
	deleting := fixture.applyDesire(t, "recovery-1")
	require.Equal(t, kubeapplierapi.ApplyDesireTypeDelete, deleting.Spec.Type, "retired delivery still leaves a CR to delete")
	require.Equal(t, readBefore.Spec.TargetItem, deleting.Spec.TargetItem)
	require.Equal(t, RecoveryControllerName, deleting.Tags[kubeapplierapi.TagControllerName])
	require.Nil(t, deleting.Spec.ServerSideApply)
	require.Equal(t, readBefore, fixture.readDesire(t, "recovery-1"), "retain the orphaned observer until deletion is acknowledged")
}

func TestRecoveryDeletionCleansUpAllHistoricalDesires(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.seedRecoveryDesires(t, 2, RecoveryControllerName)
	fixture.markClusterDeleting(t)
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.RecoveryRequests = nil
	})
	history := fixture.serviceProviderCluster(t)

	// Acknowledge whichever deletion is requested; database iteration order is irrelevant.
	for attempt := 0; attempt < 6; attempt++ {
		require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
		for _, recoveryID := range []int{1, 2} {
			desire, err := fixture.applyDesires.Get(t.Context(), backup.RecoveryDesireName(recoveryID))
			if cosmosstorageutils.IsNotFoundError(err) {
				continue
			}
			require.NoError(t, err)
			if desire.Spec.Type == kubeapplierapi.ApplyDesireTypeDelete &&
				!meta.IsStatusConditionTrue(desire.Status.Conditions, kubeapplierapi.ConditionTypeSuccessfullyDeleted) {
				require.NotNil(t, fixture.readDesire(t, desire.ResourceID.Name), "keep observation until deletion is acknowledged")
				desire.Status.Conditions = []metav1.Condition{{Type: kubeapplierapi.ConditionTypeSuccessfullyDeleted, Status: metav1.ConditionTrue}}
				_, err := fixture.applyDesires.Replace(t.Context(), desire, nil)
				require.NoError(t, err)
			}
		}
	}
	for _, recoveryID := range []int{1, 2} {
		name := backup.RecoveryDesireName(recoveryID)
		_, err := fixture.applyDesires.Get(t.Context(), name)
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "historical delivery must be retired")
		_, err = fixture.readDesires.Get(t.Context(), name)
		require.True(t, cosmosstorageutils.IsNotFoundError(err), "historical observation must be retired")
	}
	require.Equal(t, history, fixture.serviceProviderCluster(t))
}

func TestRecoveryDesiresCarryRequestedBackupAndClusterIdentity(t *testing.T) {
	fixture := newRecoveryFixture(t)
	cluster := fixture.cluster(t)
	serviceProviderCluster := fixture.serviceProviderCluster(t)
	request := &coreapi.RecoveryRequest{RecoveryID: 42, VeleroBackupName: "requested-backup"}

	applyDesire, readDesire, err := buildRecoveryDesires(fixture.key, cluster, serviceProviderCluster, request)

	require.NoError(t, err)
	require.Equal(t, "recovery-42", applyDesire.ResourceID.Name)
	require.Equal(t, "recovery-42", readDesire.ResourceID.Name)
	require.Equal(t, kubeapplierapi.ApplyDesireTypeServerSideApply, applyDesire.Spec.Type)
	require.NotNil(t, applyDesire.Spec.ServerSideApply)
	var recovery hcprecoveryv1alpha1.HCPRecovery
	require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &recovery))
	require.Equal(t, hcprecoveryv1alpha1.HCPRecovery{
		TypeMeta:   metav1.TypeMeta{APIVersion: hcprecoveryv1alpha1.SchemeGroupVersion.String(), Kind: "HCPRecovery"},
		ObjectMeta: metav1.ObjectMeta{Name: "hc-ns-42", Namespace: "hcp-recovery"},
		Spec: hcprecoveryv1alpha1.HCPRecoverySpec{
			HcpClusterAzureResourceID: cluster.ResourceID.String(),
			HostedClusterName:         "hosted-cluster",
			HostedClusterNamespace:    "hc-ns",
			ControlPlaneNamespace:     "hc-ns-hosted-cluster",
			VeleroBackupName:          "requested-backup",
		},
	}, recovery)
	expectedTarget := kubeapplierapi.ResourceReference{
		Group: hcprecoveryv1alpha1.SchemeGroupVersion.Group, Version: hcprecoveryv1alpha1.SchemeGroupVersion.Version,
		Resource: hcprecoveryv1alpha1.HCPRecoveryResource, Namespace: "hcp-recovery", Name: "hc-ns-42",
	}
	require.Equal(t, expectedTarget, applyDesire.Spec.TargetItem)
	require.Equal(t, expectedTarget, readDesire.Spec.TargetItem)
	require.Equal(t, serviceProviderCluster.Status.ManagementClusterResourceID, applyDesire.Spec.ManagementCluster)
	require.Equal(t, serviceProviderCluster.Status.ManagementClusterResourceID, readDesire.Spec.ManagementCluster)
	expectedPartitionKey := strings.ToLower(serviceProviderCluster.Status.ManagementClusterResourceID.String())
	require.Equal(t, expectedPartitionKey, applyDesire.PartitionKey)
	require.Equal(t, expectedPartitionKey, readDesire.PartitionKey)
	require.Equal(t, RecoveryControllerName, applyDesire.Tags[kubeapplierapi.TagControllerName])
	require.Equal(t, RecoveryControllerName, readDesire.Tags[kubeapplierapi.TagControllerName])
}

func TestRecoveryPayloadSatisfiesDeployedSchema(t *testing.T) {
	fixture := newRecoveryFixture(t)
	rawSchema, err := os.ReadFile("../../../../../hcp-recovery/deploy/templates/hcprecovery-crd.yaml")
	require.NoError(t, err)
	var definition apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(rawSchema, &definition))
	var schema apiextensions.JSONSchemaProps
	require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(definition.Spec.Versions[0].Schema.OpenAPIV3Schema, &schema, nil))
	validator, _, err := apiservervalidation.NewSchemaValidator(&schema)
	require.NoError(t, err)

	applyDesire, _, err := buildRecoveryDesires(fixture.key, fixture.cluster(t), fixture.serviceProviderCluster(t), &coreapi.RecoveryRequest{RecoveryID: 1, VeleroBackupName: "b1"})

	require.NoError(t, err)
	var content map[string]interface{}
	require.NoError(t, json.Unmarshal(applyDesire.Spec.ServerSideApply.KubeContent.Raw, &content))
	require.Empty(t, apiservervalidation.ValidateCustomResource(field.NewPath(""), content, validator), "submitted recovery must satisfy the deployed CRD")
}

func TestRecoveryRequiresSuccessfulPauseObservation(t *testing.T) {
	paused := pausedSchedule()
	unpaused := paused.DeepCopy()
	unpaused.Spec.Paused = false
	wrongName := paused.DeepCopy()
	wrongName.Name = "other-10min"
	wrongNamespace := paused.DeepCopy()
	wrongNamespace.Namespace = "other"
	for _, testCase := range []struct {
		name           string
		observation    *kubeapplierapi.ReadDesireStatus
		expectedPaused bool
		expectedError  string
	}{
		{name: "missing observation"},
		{
			name:        "schedule is not paused",
			observation: &kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, unpaused)},
		},
		{
			name:        "paused content has not been acknowledged",
			observation: &kubeapplierapi.ReadDesireStatus{KubeContent: marshalRecoveryContent(t, paused)},
		},
		{
			name:        "successful observation has no content",
			observation: &kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation()},
		},
		{
			name: "malformed content reports an error",
			observation: &kubeapplierapi.ReadDesireStatus{
				Conditions: successfulObservation(), KubeContent: &runtime.RawExtension{Raw: []byte(`"not a schedule"`)},
			},
			expectedError: "decode schedule hc-ns-10min",
		},
		{
			name:        "wrong schedule name",
			observation: &kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, wrongName)},
		},
		{
			name:        "wrong schedule namespace",
			observation: &kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, wrongNamespace)},
		},
		{
			name:           "acknowledged paused schedule permits delivery",
			observation:    &kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, paused)},
			expectedPaused: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRecoveryFixture(t)
			// The helper derives the expected pause state from the cluster-level
			// BackupScheduleState, which the delivery path sets to Disabled before
			// it asks whether the pause has landed.
			fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
				serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
			})
			if testCase.observation != nil {
				fixture.seedScheduleObservation(t, *testCase.observation)
			}

			paused, err := fixture.syncer.schedulesMatchDesiredPauseState(t.Context(), fixture.key, fixture.cluster(t), fixture.serviceProviderCluster(t))

			if testCase.expectedError != "" {
				require.ErrorContains(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, testCase.expectedPaused, paused)
		})
	}
}

func TestRecoveryCompletionWaitsForObservedBackupResume(t *testing.T) {
	resumed := pausedSchedule()
	resumed.Spec.Paused = false
	for _, testCase := range []struct {
		name        string
		observation kubeapplierapi.ReadDesireStatus
	}{
		{name: "observation missing"},
		{
			name:        "stale paused observation",
			observation: kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, pausedSchedule())},
		},
		{
			name:        "resume not acknowledged",
			observation: kubeapplierapi.ReadDesireStatus{KubeContent: marshalRecoveryContent(t, resumed)},
		},
		{
			name:        "successful observation has no schedule",
			observation: kubeapplierapi.ReadDesireStatus{Conditions: successfulObservation()},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
			completedAt := metav1.NewTime(fixture.clock.Now())
			fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{
				Phase: hcprecoveryv1alpha1.RestoreStateCompleted, CompletedAt: &completedAt,
			})

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			resuming := fixture.serviceProviderCluster(t)
			require.Equal(t, coreapi.BackupScheduleStateEnabled, resuming.Spec.BackupScheduleState)
			require.Equal(t, coreapi.RecoveryStateInProgress, resuming.Status.Recoveries[0].State, "requesting resume must not complete recovery")
			require.Nil(t, resuming.Status.Recoveries[0].CompletedAt)

			name := backup.BackupScheduleDesireNamePrefix + "10min"
			observation := fixture.readDesire(t, name)
			observation.Status = testCase.observation
			_, err := fixture.readDesires.Replace(t.Context(), observation, nil)
			require.NoError(t, err)
			for attempt := 0; attempt < 2; attempt++ {
				require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
				require.Equal(t, resuming, fixture.serviceProviderCluster(t), "recovery must remain nonterminal while resume is unobserved")
			}

			observation = fixture.readDesire(t, name)
			observation.Status = kubeapplierapi.ReadDesireStatus{
				Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, resumed),
			}
			_, err = fixture.readDesires.Replace(t.Context(), observation, nil)
			require.NoError(t, err)

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			completed := fixture.serviceProviderCluster(t)
			require.Equal(t, coreapi.RecoveryStateCompleted, completed.Status.Recoveries[0].State)
			require.Equal(t, resuming.Status.Recoveries[0].StartedAt, completed.Status.Recoveries[0].StartedAt)
			require.NotNil(t, completed.Status.Recoveries[0].CompletedAt)
			require.True(t, completedAt.Equal(completed.Status.Recoveries[0].CompletedAt), "preserve the operator's completion time")
			require.Equal(t, coreapi.BackupScheduleStateEnabled, completed.Spec.BackupScheduleState)

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			require.Equal(t, completed, fixture.serviceProviderCluster(t), "completion must be stable")
		})
	}
}

// A deployment-wide pause (--backup-schedule-state Disabled, which is how every ci0*
// environment runs) outranks the cluster-level BackupScheduleState this controller sets,
// so ScheduleController keeps writing paused: true after the restore. Completion must key
// off the pause state the schedule controller is actually driving to, not an unqualified
// paused: false that will never be observed, or the recovery is pinned at InProgress
// forever.
func TestRecoveryCompletionUnderDeploymentWidePause(t *testing.T) {
	resumed := pausedSchedule()
	resumed.Spec.Paused = false
	for _, testCase := range []struct {
		name string
		// override is the experimental ARM tag, which lifts the deployment-wide pause.
		override coreapi.BackupScheduleState
		// settled is the schedule observation that must complete the recovery.
		settled *velerov1.Schedule
		// blocking is an observation that must not complete it.
		blocking *velerov1.Schedule
	}{
		{
			name:     "no override keeps schedules paused",
			settled:  pausedSchedule(),
			blocking: resumed,
		},
		{
			name:     "override lifts the deployment-wide pause",
			override: coreapi.BackupScheduleStateEnabled,
			settled:  resumed,
			blocking: pausedSchedule(),
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSubmittedRecoveryFixture(t)
			fixture.syncer.backupConfig.BackupScheduleState = coreapi.BackupScheduleStateDisabled
			if testCase.override != "" {
				fixture.updateCluster(t, func(cluster *coreapi.Cluster) {
					cluster.ServiceProviderProperties.ExperimentalFeatures.BackupScheduleOverride = testCase.override
				})
			}
			fixture.observeSchedule(t, pausedSchedule(), successfulObservation())
			completedAt := metav1.NewTime(fixture.clock.Now())
			fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{
				Phase: hcprecoveryv1alpha1.RestoreStateCompleted, CompletedAt: &completedAt,
			})

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			resuming := fixture.serviceProviderCluster(t)
			require.Equal(t, coreapi.BackupScheduleStateEnabled, resuming.Spec.BackupScheduleState)
			require.Equal(t, coreapi.RecoveryStateInProgress, resuming.Status.Recoveries[0].State)

			name := backup.BackupScheduleDesireNamePrefix + "10min"
			observation := fixture.readDesire(t, name)
			observation.Status = kubeapplierapi.ReadDesireStatus{
				Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, testCase.blocking),
			}
			_, err := fixture.readDesires.Replace(t.Context(), observation, nil)
			require.NoError(t, err)
			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			require.Equal(t, resuming, fixture.serviceProviderCluster(t), "the wrong pause state must not complete recovery")

			observation = fixture.readDesire(t, name)
			observation.Status = kubeapplierapi.ReadDesireStatus{
				Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, testCase.settled),
			}
			_, err = fixture.readDesires.Replace(t.Context(), observation, nil)
			require.NoError(t, err)

			require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
			completed := fixture.serviceProviderCluster(t)
			require.Equal(t, coreapi.RecoveryStateCompleted, completed.Status.Recoveries[0].State,
				"recovery must reach a terminal state under a deployment-wide pause")
			require.True(t, completedAt.Equal(completed.Status.Recoveries[0].CompletedAt))
		})
	}
}

func TestRecoveryCompletionWaitsForEveryBackupScheduleToResume(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.syncer.backupConfig.BackupCadenceProfile = backups.BackupCadenceProduction
	fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStateCompleted})
	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	resuming := fixture.serviceProviderCluster(t)

	for _, config := range fixture.syncer.backupConfig.Schedules() {
		schedule := backups.NewScheduledBackup(fixture.key.GetResourceID().String(), "", "hc-ns", "hc-ns-hosted-cluster", config, config.Name == "weekly")
		resourceID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
			fixture.key.SubscriptionID, fixture.key.ResourceGroupName, fixture.key.HCPClusterName, backup.BackupScheduleDesireNamePrefix+config.Name))
		require.NoError(t, err)
		_, err = fixture.readDesires.Create(t.Context(), &kubeapplierapi.ReadDesire{
			CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(resuming.Status.ManagementClusterResourceID.String())},
			Spec:           kubeapplierapi.ReadDesireSpec{ManagementCluster: resuming.Status.ManagementClusterResourceID},
			Status: kubeapplierapi.ReadDesireStatus{
				Conditions: successfulObservation(), KubeContent: marshalRecoveryContent(t, schedule),
			},
		}, nil)
		require.NoError(t, err)
	}

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	require.Equal(t, resuming, fixture.serviceProviderCluster(t), "one paused schedule must block completion even when the others resumed")

	observation := fixture.readDesire(t, backup.BackupScheduleDesireNamePrefix+"weekly")
	var schedule velerov1.Schedule
	require.NoError(t, json.Unmarshal(observation.Status.KubeContent.Raw, &schedule))
	schedule.Spec.Paused = false
	observation.Status.KubeContent = marshalRecoveryContent(t, &schedule)
	_, err := fixture.readDesires.Replace(t.Context(), observation, nil)
	require.NoError(t, err)

	require.NoError(t, fixture.syncer.SyncOnce(t.Context(), fixture.key))
	require.Equal(t, coreapi.RecoveryStateCompleted, fixture.serviceProviderCluster(t).Status.Recoveries[0].State)
}

func TestRecoveryObservationRequiresMatchingOwnedIdentity(t *testing.T) {
	fixture := newSubmittedRecoveryFixture(t)
	fixture.observeRecovery(t, hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStatePreparing})
	validObservation := fixture.readDesire(t, "recovery-1")
	target := validObservation.Spec.TargetItem
	for _, testCase := range []struct {
		name             string
		change           func(*kubeapplierapi.ReadDesire)
		expectedRecovery *hcprecoveryv1alpha1.HCPRecovery
		expectedError    string
	}{
		{name: "unacknowledged observation", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.Conditions = nil }},
		{name: "missing content", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.KubeContent = nil }},
		{name: "empty content", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.KubeContent = &runtime.RawExtension{} }},
		{name: "malformed content", change: func(desire *kubeapplierapi.ReadDesire) { desire.Status.KubeContent.Raw = []byte(`"not a recovery"`) }, expectedError: "decode observed HCPRecovery"},
		{name: "wrong controller", change: func(desire *kubeapplierapi.ReadDesire) {
			desire.Tags[kubeapplierapi.TagControllerName] = "OtherController"
		}, expectedError: "unexpected observed HCPRecovery identity"},
		{name: "wrong target", change: func(desire *kubeapplierapi.ReadDesire) { desire.Spec.TargetItem.Name = "other" }, expectedError: "unexpected observed HCPRecovery identity"},
		{name: "wrong CR name", change: func(desire *kubeapplierapi.ReadDesire) {
			desire.Status.KubeContent.Raw = []byte(`{"metadata":{"name":"other","namespace":"hcp-recovery"}}`)
		}, expectedError: "unexpected observed HCPRecovery identity"},
		{name: "wrong CR namespace", change: func(desire *kubeapplierapi.ReadDesire) {
			desire.Status.KubeContent.Raw = []byte(`{"metadata":{"name":"hc-ns-1","namespace":"other"}}`)
		}, expectedError: "unexpected observed HCPRecovery identity"},
		{name: "matching owned observation", expectedRecovery: &hcprecoveryv1alpha1.HCPRecovery{
			ObjectMeta: metav1.ObjectMeta{Name: "hc-ns-1", Namespace: "hcp-recovery"},
			Status:     hcprecoveryv1alpha1.HCPRecoveryStatus{Phase: hcprecoveryv1alpha1.RestoreStatePreparing},
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			observation := validObservation.DeepCopy()
			if testCase.change != nil {
				testCase.change(observation)
			}

			recovery, err := observedRecovery(observation, target)

			if testCase.expectedError != "" {
				require.ErrorContains(t, err, testCase.expectedError)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, testCase.expectedRecovery, recovery)
		})
	}
}

func TestRecoveryEligibilityRequiresLivePlacedClusterAndRequest(t *testing.T) {
	fixture := newRecoveryFixture(t)
	deletedAt := metav1.NewTime(fixture.clock.Now())
	for _, testCase := range []struct {
		name           string
		change         func(*coreapi.Cluster, *coreapi.ServiceProviderCluster)
		expectedNeeded bool
	}{
		{name: "eligible without Cluster Service", expectedNeeded: true},
		{name: "resource ID missing", change: func(cluster *coreapi.Cluster, _ *coreapi.ServiceProviderCluster) { cluster.ResourceID = nil }},
		{name: "cluster deleting", change: func(cluster *coreapi.Cluster, _ *coreapi.ServiceProviderCluster) {
			cluster.ServiceProviderProperties.DeletionTimestamp = &deletedAt
		}},
		{name: "placement missing", change: func(_ *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) {
			serviceProviderCluster.Status.ManagementClusterResourceID = nil
		}},
		{name: "hosted namespace missing", change: func(_ *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) {
			serviceProviderCluster.Status.HostedClusterNamespace = ""
		}},
		{name: "control plane namespace missing", change: func(_ *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) {
			serviceProviderCluster.Status.ControlPlaneNamespace = ""
		}},
		{name: "hosted name missing", change: func(cluster *coreapi.Cluster, _ *coreapi.ServiceProviderCluster) {
			cluster.CustomerProperties.DNS.BaseDomainPrefix = ""
		}},
		{name: "request missing", change: func(_ *coreapi.Cluster, serviceProviderCluster *coreapi.ServiceProviderCluster) {
			serviceProviderCluster.Spec.RecoveryRequests = nil
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cluster := fixture.cluster(t)
			serviceProviderCluster := fixture.serviceProviderCluster(t)
			if testCase.change != nil {
				testCase.change(cluster, serviceProviderCluster)
			}

			require.Equal(t, testCase.expectedNeeded, needsWork(cluster, serviceProviderCluster))
		})
	}
}

func TestRecoverySelectsSingleNonterminalRequest(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		requests        []coreapi.RecoveryRequest
		history         []coreapi.RecoveryStatus
		expectedRequest *coreapi.RecoveryRequest
		expectedStatus  *coreapi.RecoveryStatus
		expectedHistory []coreapi.RecoveryStatus
		expectedError   string
	}{
		{name: "no request has no active recovery"},
		{
			name:          "multiple active requests are rejected",
			requests:      []coreapi.RecoveryRequest{{RecoveryID: 1}, {RecoveryID: 2}},
			expectedError: "multiple active",
		},
		{
			name:            "new request receives pending history",
			requests:        []coreapi.RecoveryRequest{{RecoveryID: 1}},
			expectedRequest: &coreapi.RecoveryRequest{RecoveryID: 1},
			expectedStatus:  &coreapi.RecoveryStatus{RecoveryID: 1, State: coreapi.RecoveryStatePending},
			expectedHistory: []coreapi.RecoveryStatus{{RecoveryID: 1, State: coreapi.RecoveryStatePending}},
		},
		{
			name:            "completed request is skipped",
			requests:        []coreapi.RecoveryRequest{{RecoveryID: 1}, {RecoveryID: 2}},
			history:         []coreapi.RecoveryStatus{{RecoveryID: 1, State: coreapi.RecoveryStateCompleted}},
			expectedRequest: &coreapi.RecoveryRequest{RecoveryID: 2},
			expectedStatus:  &coreapi.RecoveryStatus{RecoveryID: 2, State: coreapi.RecoveryStatePending},
			expectedHistory: []coreapi.RecoveryStatus{
				{RecoveryID: 1, State: coreapi.RecoveryStateCompleted},
				{RecoveryID: 2, State: coreapi.RecoveryStatePending},
			},
		},
		{
			name:     "failed and completed requests are inactive",
			requests: []coreapi.RecoveryRequest{{RecoveryID: 1}, {RecoveryID: 2}},
			history: []coreapi.RecoveryStatus{
				{RecoveryID: 1, State: coreapi.RecoveryStateCompleted},
				{RecoveryID: 2, State: coreapi.RecoveryStateFailed},
			},
			expectedHistory: []coreapi.RecoveryStatus{
				{RecoveryID: 1, State: coreapi.RecoveryStateCompleted},
				{RecoveryID: 2, State: coreapi.RecoveryStateFailed},
			},
		},
		{
			name:            "existing active history is reused",
			requests:        []coreapi.RecoveryRequest{{RecoveryID: 1}},
			history:         []coreapi.RecoveryStatus{{RecoveryID: 1, State: coreapi.RecoveryStateInProgress}},
			expectedRequest: &coreapi.RecoveryRequest{RecoveryID: 1},
			expectedStatus:  &coreapi.RecoveryStatus{RecoveryID: 1, State: coreapi.RecoveryStateInProgress},
			expectedHistory: []coreapi.RecoveryStatus{{RecoveryID: 1, State: coreapi.RecoveryStateInProgress}},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			serviceProviderCluster := &coreapi.ServiceProviderCluster{}
			serviceProviderCluster.Spec.RecoveryRequests = testCase.requests
			serviceProviderCluster.Status.Recoveries = testCase.history

			request, status, err := findActiveRecovery(serviceProviderCluster)

			if testCase.expectedError != "" {
				require.ErrorContains(t, err, testCase.expectedError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, testCase.expectedRequest, request)
			require.Equal(t, testCase.expectedStatus, status)
			require.Equal(t, testCase.expectedHistory, serviceProviderCluster.Status.Recoveries)
		})
	}
}

type recoveryFixture struct {
	syncer                  *recoverySyncer
	key                     controllerutils.HCPClusterKey
	clock                   *clocktesting.FakePassiveClock
	clusters                cosmosstorageutils.ResourceCRUD[coreapi.Cluster, *coreapi.Cluster]
	serviceProviderClusters cosmosstorageutils.ResourceCRUD[coreapi.ServiceProviderCluster, *coreapi.ServiceProviderCluster]
	applyDesires            cosmosstorageutils.ResourceCRUD[kubeapplierapi.ApplyDesire, *kubeapplierapi.ApplyDesire]
	readDesires             cosmosstorageutils.ResourceCRUD[kubeapplierapi.ReadDesire, *kubeapplierapi.ReadDesire]
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	key := controllerutils.HCPClusterKey{SubscriptionID: "sub", ResourceGroupName: "rg", HCPClusterName: "cluster"}
	database := corecosmosstoragetesting.NewMockResourcesDBClient()
	clusters := database.HCPClusters(key.SubscriptionID, key.ResourceGroupName)
	cluster := &coreapi.Cluster{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: key.GetResourceID(), PartitionKey: key.SubscriptionID}}
	cluster.CustomerProperties.DNS.BaseDomainPrefix = "hosted-cluster"
	_, err := clusters.Create(t.Context(), cluster, nil)
	require.NoError(t, err)

	managementClusterResourceID, err := fleetapihelpers.ToManagementClusterResourceID("mc1")
	require.NoError(t, err)
	serviceProviderCluster, err := corecosmosstorage.GetOrCreateServiceProviderCluster(t.Context(), database, key.GetResourceID())
	require.NoError(t, err)
	serviceProviderCluster.Status.ManagementClusterResourceID = managementClusterResourceID
	serviceProviderCluster.Status.HostedClusterNamespace = "hc-ns"
	serviceProviderCluster.Status.ControlPlaneNamespace = "hc-ns-hosted-cluster"
	serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateEnabled
	serviceProviderCluster.Spec.RecoveryRequests = []coreapi.RecoveryRequest{{RecoveryID: 1, VeleroBackupName: "b1"}}
	serviceProviderClusters := database.ServiceProviderClusters(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	_, err = serviceProviderClusters.Replace(t.Context(), serviceProviderCluster, nil)
	require.NoError(t, err)

	kubeApplierClient := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClient()
	kubeApplierClients := kubeappliercosmosstoragetesting.NewMockKubeApplierDBClients()
	kubeApplierClients.Register(managementClusterResourceID, kubeApplierClient)
	applyDesires, err := kubeApplierClient.ApplyDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	require.NoError(t, err)
	readDesires, err := kubeApplierClient.ReadDesiresForCluster(key.SubscriptionID, key.ResourceGroupName, key.HCPClusterName)
	require.NoError(t, err)
	managementClusterLister := &fleetlistertesting.SliceManagementClusterLister{
		ManagementClusters: []*fleetapi.ManagementCluster{{CosmosMetadata: coreapi.CosmosMetadata{ResourceID: managementClusterResourceID}}},
	}
	clock := clocktesting.NewFakePassiveClock(time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC))
	return &recoveryFixture{
		key: key, clock: clock, clusters: clusters, serviceProviderClusters: serviceProviderClusters,
		applyDesires: applyDesires, readDesires: readDesires,
		syncer: &recoverySyncer{
			cosmosClient: database, kubeApplierDBClients: kubeApplierClients,
			clusterLister:     &corelistertesting.DBClusterLister{ResourcesDBClient: database},
			applyDesireLister: &kubeapplierlistertesting.DBApplyDesireLister{Clients: kubeApplierClients, Lister: managementClusterLister},
			readDesireLister:  &kubeapplierlistertesting.DBReadDesireLister{Clients: kubeApplierClients, Lister: managementClusterLister},
			// Always-fresh by default, so the cache-first gate is transparent to
			// every case that is not specifically about a stale cache.
			serviceProviderClusterLister: &corelistertesting.DBServiceProviderClusterLister{ResourcesDBClient: database},
			backupConfig:                 &backups.BackupConfig{BackupCadenceProfile: backups.BackupCadenceTesting},
			clock:                        clock,
		},
	}
}

func (fixture *recoveryFixture) cluster(t *testing.T) *coreapi.Cluster {
	t.Helper()
	cluster, err := fixture.clusters.Get(t.Context(), fixture.key.HCPClusterName)
	require.NoError(t, err)
	return cluster
}

func (fixture *recoveryFixture) serviceProviderCluster(t *testing.T) *coreapi.ServiceProviderCluster {
	t.Helper()
	serviceProviderCluster, err := fixture.serviceProviderClusters.Get(t.Context(), coreapi.ServiceProviderClusterResourceName)
	require.NoError(t, err)
	return serviceProviderCluster
}

func (fixture *recoveryFixture) updateCluster(t *testing.T, change func(*coreapi.Cluster)) {
	t.Helper()
	cluster := fixture.cluster(t)
	change(cluster)
	_, err := fixture.clusters.Replace(t.Context(), cluster, nil)
	require.NoError(t, err)
}

func (fixture *recoveryFixture) updateServiceProviderCluster(t *testing.T, change func(*coreapi.ServiceProviderCluster)) {
	t.Helper()
	serviceProviderCluster := fixture.serviceProviderCluster(t)
	change(serviceProviderCluster)
	_, err := fixture.serviceProviderClusters.Replace(t.Context(), serviceProviderCluster, nil)
	require.NoError(t, err)
}

func (fixture *recoveryFixture) seedStartedRecovery(t *testing.T, state coreapi.RecoveryState) {
	t.Helper()
	startedAt := metav1.NewTime(fixture.clock.Now().Add(-time.Hour))
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Status.Recoveries = []coreapi.RecoveryStatus{{RecoveryID: 1, State: state, StartedAt: &startedAt}}
	})
}

func newSubmittedRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	fixture := newRecoveryFixture(t)
	fixture.seedStartedRecovery(t, coreapi.RecoveryStateRecoveryCRCreated)
	fixture.updateServiceProviderCluster(t, func(serviceProviderCluster *coreapi.ServiceProviderCluster) {
		serviceProviderCluster.Spec.BackupScheduleState = coreapi.BackupScheduleStateDisabled
	})
	fixture.seedRecoveryDesires(t, 1, RecoveryControllerName)
	return fixture
}

func (fixture *recoveryFixture) seedRecoveryDesires(t *testing.T, recoveryID int, controllerName string) {
	t.Helper()
	applyDesire, readDesire, err := buildRecoveryDesires(fixture.key, fixture.cluster(t), fixture.serviceProviderCluster(t), &coreapi.RecoveryRequest{RecoveryID: recoveryID, VeleroBackupName: "b1"})
	require.NoError(t, err)
	applyDesire.Tags[kubeapplierapi.TagControllerName] = controllerName
	readDesire.Tags[kubeapplierapi.TagControllerName] = controllerName
	_, err = fixture.applyDesires.Create(t.Context(), applyDesire, nil)
	require.NoError(t, err)
	_, err = fixture.readDesires.Create(t.Context(), readDesire, nil)
	require.NoError(t, err)
}

func (fixture *recoveryFixture) seedRecoveryObserver(t *testing.T) {
	t.Helper()
	_, readDesire, err := buildRecoveryDesires(fixture.key, fixture.cluster(t), fixture.serviceProviderCluster(t), &coreapi.RecoveryRequest{RecoveryID: 1})
	require.NoError(t, err)
	_, err = fixture.readDesires.Create(t.Context(), readDesire, nil)
	require.NoError(t, err)
}

func (fixture *recoveryFixture) applyDesire(t *testing.T, name string) *kubeapplierapi.ApplyDesire {
	t.Helper()
	desire, err := fixture.applyDesires.Get(t.Context(), name)
	require.NoError(t, err)
	return desire
}

func (fixture *recoveryFixture) readDesire(t *testing.T, name string) *kubeapplierapi.ReadDesire {
	t.Helper()
	desire, err := fixture.readDesires.Get(t.Context(), name)
	require.NoError(t, err)
	return desire
}

func (fixture *recoveryFixture) acknowledgeApplication(t *testing.T, name string) {
	t.Helper()
	desire := fixture.applyDesire(t, name)
	desire.Status.Conditions = successfulObservation()
	_, err := fixture.applyDesires.Replace(t.Context(), desire, nil)
	require.NoError(t, err)
}

func successfulObservation() []metav1.Condition {
	return []metav1.Condition{{Type: kubeapplierapi.ConditionTypeSuccessful, Status: metav1.ConditionTrue}}
}

func (fixture *recoveryFixture) observeRecovery(t *testing.T, status hcprecoveryv1alpha1.HCPRecoveryStatus) {
	t.Helper()
	desire := fixture.readDesire(t, "recovery-1")
	recovery := &hcprecoveryv1alpha1.HCPRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: "hc-ns-1", Namespace: "hcp-recovery"},
		Status:     status,
	}
	desire.Status.KubeContent = marshalRecoveryContent(t, recovery)
	desire.Status.Conditions = successfulObservation()
	_, err := fixture.readDesires.Replace(t.Context(), desire, nil)
	require.NoError(t, err)
}

func marshalRecoveryContent(t *testing.T, object interface{}) *runtime.RawExtension {
	t.Helper()
	raw, err := json.Marshal(object)
	require.NoError(t, err)
	return &runtime.RawExtension{Raw: raw}
}

func (fixture *recoveryFixture) observeSchedule(t *testing.T, schedule *velerov1.Schedule, conditions []metav1.Condition) {
	t.Helper()
	status := kubeapplierapi.ReadDesireStatus{Conditions: conditions}
	if schedule != nil {
		status.KubeContent = marshalRecoveryContent(t, schedule)
	}
	fixture.seedScheduleObservation(t, status)
}

func (fixture *recoveryFixture) seedScheduleObservation(t *testing.T, status kubeapplierapi.ReadDesireStatus) {
	t.Helper()
	serviceProviderCluster := fixture.serviceProviderCluster(t)
	resourceID, err := azcorearm.ParseResourceID(kubeapplierapihelpers.ToClusterScopedReadDesireResourceIDString(
		fixture.key.SubscriptionID, fixture.key.ResourceGroupName, fixture.key.HCPClusterName, backup.BackupScheduleDesireNamePrefix+"10min"))
	require.NoError(t, err)
	desire := &kubeapplierapi.ReadDesire{
		CosmosMetadata: coreapi.CosmosMetadata{ResourceID: resourceID, PartitionKey: strings.ToLower(serviceProviderCluster.Status.ManagementClusterResourceID.String())},
		Spec:           kubeapplierapi.ReadDesireSpec{ManagementCluster: serviceProviderCluster.Status.ManagementClusterResourceID},
		Status:         status,
	}
	_, err = fixture.readDesires.Create(t.Context(), desire, nil)
	require.NoError(t, err)
}

func pausedSchedule() *velerov1.Schedule {
	return &velerov1.Schedule{
		ObjectMeta: metav1.ObjectMeta{Name: "hc-ns-10min", Namespace: "velero"},
		Spec:       velerov1.ScheduleSpec{Paused: true},
	}
}

func (fixture *recoveryFixture) markClusterDeleting(t *testing.T) {
	t.Helper()
	deletedAt := metav1.NewTime(fixture.clock.Now())
	fixture.updateCluster(t, func(cluster *coreapi.Cluster) {
		cluster.ServiceProviderProperties.DeletionTimestamp = &deletedAt
	})
}
