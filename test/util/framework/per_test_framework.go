// Copyright 2025 Microsoft Corporation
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

package framework

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"k8s.io/apimachinery/pkg/util/rand"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/yaml"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	armauthorization "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/authorization/armauthorization/v3"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/keyvault/armkeyvault/v2"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armsubscriptions"

	graphutil "github.com/Azure/ARO-HCP/internal/graph/util"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20251223preview "github.com/Azure/ARO-HCP/test/sdk/v20251223preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260630preview "github.com/Azure/ARO-HCP/test/sdk/v20260630preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20260901preview "github.com/Azure/ARO-HCP/test/sdk/v20260901preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20261001 "github.com/Azure/ARO-HCP/test/sdk/v20261001/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpsdk20270201 "github.com/Azure/ARO-HCP/test/sdk/v20270201/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/config"
	"github.com/Azure/ARO-HCP/test/util/timing"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/pipeline"
)

// PerItOrDescribeTestContext aliases the per-spec context so helpers outside this package can name the type.
type PerItOrDescribeTestContext = perItOrDescribeTestContext

type perItOrDescribeTestContext struct {
	perBinaryInvocationTestContext *perBinaryInvocationTestContext
	// armTestTransport, when set by a test, installs an offline transport on every ARM client built through this context.
	armTestTransport policy.Transporter

	// miEnvAssigned is true when ASSIGNED_MI_CONTAINERS was accepted for this
	// test. When true, leasing, release, and debug collection use
	// miEnvAssignedContainers and do not consult the file-based pool.
	miEnvAssigned bool
	// miEnvAssignedContainers holds the MI container resource group names
	// parsed from ASSIGNED_MI_CONTAINERS for this test, in lease order.
	miEnvAssignedContainers []string
	// miEnvAssignedIdx is the index of the next unleased container in
	// miEnvAssignedContainers.
	miEnvAssignedIdx int

	pendingVMRunCommandDeletions  []vmRunCommandDeletion
	contextLock                   sync.RWMutex
	knownResourceGroups           []string
	knownAppRegistrations         []graphutil.ApplicationCleanupTarget
	createdRoleAssignmentIDs      []string
	pooledLeasedIdentityLeases    []leasedIdentityLease
	subscriptionID                string
	clientFactory20240610         *hcpsdk20240610preview.ClientFactory
	clientFactory20251223         *hcpsdk20251223preview.ClientFactory
	clientFactory20260630         *hcpsdk20260630preview.ClientFactory
	clientFactory20260901         *hcpsdk20260901preview.ClientFactory
	clientFactory20261001         *hcpsdk20261001.ClientFactory
	clientFactory20270201         *hcpsdk20270201.ClientFactory
	armComputeClientFactory       *armcompute.ClientFactory
	armResourcesClientFactory     *armresources.ClientFactory
	armSubscriptionsClientFactory *armsubscriptions.ClientFactory
	armNetworkClientFactory       *armnetwork.ClientFactory
	graphClient                   *graphutil.Client

	LogDirPath     string
	azureLogFile   *os.File
	timingMetadata timing.SpecTimingMetadata
	// phaseSpanIndexes maps each phase to its span in timingMetadata.Steps, or -1 when it has none.
	phaseSpanIndexes []int
	// specGeneration increments for every spec that reuses this context.
	specGeneration   uint64
	knownDeployments []deploymentInfo
	timingFinalized  bool
	hcpAdminConfigs  map[string]*rest.Config
}

type deploymentInfo struct {
	resourceGroupName string
	deploymentName    string
}

// Create log directory for the test in ${ARTIFACT_DIR}/<test-name>/
func setupTestLogDir(artifactDir string) string {
	if len(artifactDir) == 0 {
		return ""
	}

	report := ginkgo.CurrentSpecReport()
	testName := sanitizeTestName(append(report.ContainerHierarchyTexts, report.LeafNodeText))
	logDirPath := filepath.Join(artifactDir, testName)

	if err := os.MkdirAll(logDirPath, 0755); err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to create azure log file")
		return ""
	}

	return logDirPath
}

// Set up Azure SDK logging to a file so it doesn't pollute test output but is
// available for debugging. The log file is written to ${ARTIFACT_DIR}/<test-name>/azure.log.
func setupAzureLogging(logDirPath string) *os.File {
	if len(logDirPath) == 0 {
		return nil
	}

	azureLogFile, err := os.Create(filepath.Join(logDirPath, "azure.log"))
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to create azure log file")
		return nil
	}

	azureLogger := logr.FromSlogHandler(slog.NewJSONHandler(azureLogFile, &slog.HandlerOptions{}))
	SetupAzureGlobalLoggerWithLogrLogger(azureLogger)

	return azureLogFile
}

// SetupAzureGlobalLoggerWithLogrLogger performs the following:
// 1. Sets up Azure Go SDK global logger to log its log events to the given logrLogger.
// 2. Configures Azure Go SDK global logger to only log specific event types to reduce noise. See within the function for the list of event types.
func SetupAzureGlobalLoggerWithLogrLogger(logrLogger logr.Logger) {
	log.SetListener(func(event log.Event, msg string) {
		logrLogger.Info(msg, "event", event)
	})
	// There are other options to log, but they are really noisy.  If we must we can enable them.
	log.SetEvents(log.EventRequest, log.EventResponse, log.EventResponseError, log.EventRetryPolicy, log.EventLRO)
}

// activeTestContext tracks the spec running in this process so package-level helpers can record spans.
// A process runs one spec at a time, so a single pointer is unambiguous.
var activeTestContext atomic.Pointer[perItOrDescribeTestContext]

// operationRecorder records spans on the spec that started an operation, even if it returns later.
type operationRecorder struct {
	tc         *perItOrDescribeTestContext
	generation uint64
	testBody   bool
}

// beginOperation captures the spec running now so a late return cannot attribute work to a later spec.
func beginOperation() operationRecorder {
	tc := activeTestContext.Load()
	if tc == nil {
		return operationRecorder{}
	}
	tc.contextLock.RLock()
	generation := tc.specGeneration
	inCleanup := tc.timingMetadata.CleanupStartedAt != ""
	tc.contextLock.RUnlock()
	return operationRecorder{tc: tc, generation: generation, testBody: !inCleanup}
}

// Record records the finished operation on the spec that started it.
func (r operationRecorder) Record(kind, name string, startedAt, finishedAt time.Time, operationErr error) {
	r.RecordID(kind, "", name, startedAt, finishedAt, operationErr)
}

// RecordID records the finished operation tagged with a step ID.
func (r operationRecorder) RecordID(kind, id, name string, startedAt, finishedAt time.Time, operationErr error) {
	if r.tc == nil {
		return
	}
	r.tc.recordOperationFromGeneration(r.generation, id, kind, name, startedAt, finishedAt, operationErr)
}

// testBodyOperation reports whether the operation started before framework cleanup.
func (r operationRecorder) testBodyOperation() bool {
	return r.testBody
}

// NewTestContext creates a test context and registers its setup and lifecycle cleanup.
func NewTestContext() *perItOrDescribeTestContext {
	logDirPath := setupTestLogDir(artifactDir())
	azureLogFile := setupAzureLogging(logDirPath)

	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: invocationContext(),
		LogDirPath:                     logDirPath,
		azureLogFile:                   azureLogFile,
		hcpAdminConfigs:                make(map[string]*rest.Config),
		timingMetadata: timing.SpecTimingMetadata{
			Steps:       make([]timing.StepTimingMetadata, 0),
			Deployments: make(map[string]map[string][]timing.Operation),
		},
	}

	// this construct allows us to be called before or after the test has started and still properly register cleanup.
	if !ginkgo.GetSuite().InRunPhase() {
		ginkgo.BeforeEach(tc.BeforeEach, AnnotatedLocation("set up test context"))
	} else {
		tc.BeforeEach(context.TODO())
	}

	return tc
}

// sanitizeTestName creates a filesystem-safe directory name from a test's hierarchy of texts.
func sanitizeTestName(parts []string) string {
	name := strings.Join(parts, "_")
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			return '_'
		}
		if r == ' ' {
			return '_'
		}
		return r
	}, name)
	// Truncate to a reasonable length for filesystem paths
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

// BeforeEach starts timing at the running spec's setup boundary and registers FILO cleanup.
func (tc *perItOrDescribeTestContext) BeforeEach(ctx context.Context) {
	report := ginkgo.CurrentSpecReport()
	startedAt := report.StartTime
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	tc.contextLock.Lock()
	// A reused context must not inherit a partially released pool from the previous spec. The shared pool
	// tracks failed busy identities there, and each spec retries their cleanup in teardown.
	tc.pooledLeasedIdentityLeases = nil
	// The running report includes the It node even for contexts created during tree discovery.
	// Snapshot once here so later By nodes cannot change the artifact identifier.
	if report.LeafNodeText != "" {
		tc.timingMetadata.Identifier = append(slices.Clone(report.ContainerHierarchyTexts), report.LeafNodeText)
	}
	tc.timingFinalized = false
	// A reused context serves a new spec, so recorders from the previous one must stop appending.
	tc.specGeneration++
	tc.timingMetadata.StartedAt = startedAt.Format(time.RFC3339Nano)
	tc.timingMetadata.FinishedAt = ""
	tc.timingMetadata.CleanupStartedAt = ""
	tc.timingMetadata.Outcome = ""
	tc.timingMetadata.Steps = make([]timing.StepTimingMetadata, 0)
	tc.timingMetadata.Phases = []timing.StepTimingMetadata{{
		Kind:      "test-work",
		Name:      "Setup and test execution",
		StartedAt: startedAt.Format(time.RFC3339Nano),
	}}
	tc.phaseSpanIndexes = []int{-1}
	tc.contextLock.Unlock()
	activeTestContext.Store(tc)

	// DeferCleanup, in contrast to AfterEach, triggers execution in
	// first-in-last-out order. This ensures that the framework instance
	// remains valid as long as possible.
	//
	// In addition, AfterEach will not be called if a test never gets here.
	// We are doing this because there's a serious bug.  I haven't got an ETA on a fix, but if we fail to correct it, we definitely need to know.
	// If we haven't fixed the deletion timeout after Labor Day, this intentional time bomb will explode and start failing again.
	cleanupTimeout := 45 * time.Minute
	if time.Now().Before(Must(time.Parse(time.RFC3339, "2025-09-02T15:04:05Z"))) {
		cleanupTimeout = 90 * time.Minute
	}
	// Registered first so serialization survives failures and timeouts in later cleanup nodes.
	ginkgo.DeferCleanup(tc.commitTimingMetadata, AnnotatedLocation("dump final timing info"))
	ginkgo.DeferCleanup(tc.closeAzureLogFile, AnnotatedLocation("close azure log file"))
	ginkgo.DeferCleanup(func(ctx context.Context) {
		tc.runTimingPhase(ctx, "resource-cleanup", "Resource cleanup and identity release", tc.deleteCreatedResources)
	}, AnnotatedLocation("tear down test context"), ginkgo.NodeTimeout(cleanupTimeout))

	ginkgo.DeferCleanup(func(ctx context.Context) {
		tc.runTimingPhase(ctx, "debug-collection", "Debug collection", tc.collectDebugInfo)
	}, AnnotatedLocation("dump debug info"), ginkgo.NodeTimeout(45*time.Minute))

	// Harvest deployment evidence before resource cleanup deletes its Azure records.
	ginkgo.DeferCleanup(func(ctx context.Context) {
		tc.runTimingPhase(ctx, "arm-metadata-harvest", "ARM metadata harvest", tc.harvestDeploymentOperations)
	}, AnnotatedLocation("harvest deployment timing info"), ginkgo.NodeTimeout(45*time.Minute))

	// A separate cleanup node fails the spec without preventing the remaining
	// debug collection, resource deletion, and identity-release nodes from running.
	ginkgo.DeferCleanup(tc.validateCreatedHCPJobTags, AnnotatedLocation("validate HCP resource job tags"), ginkgo.NodeTimeout(5*time.Minute))

	// Registered last so it runs first in the FILO cleanup order, marking the
	// boundary between the test body and cleanup.
	ginkgo.DeferCleanup(tc.logTestEndAndCleanupStart, AnnotatedLocation("log test end and cleanup start"))

	ginkgo.GinkgoLogr.Info("===== TEST CASE BEGAN =====")
}

// LogTestEndAndCleanupStart marks the transition from test work to framework cleanup.
func (tc *perItOrDescribeTestContext) logTestEndAndCleanupStart() {
	report := ginkgo.CurrentSpecReport()
	now := time.Now().Format(time.RFC3339Nano)
	tc.contextLock.Lock()
	if tc.timingMetadata.CleanupStartedAt == "" {
		tc.timingMetadata.CleanupStartedAt = now
	}
	if len(tc.timingMetadata.Phases) > 0 && tc.timingMetadata.Phases[0].FinishedAt == "" {
		tc.timingMetadata.Phases[0].FinishedAt = now
		tc.timingMetadata.Phases[0].Incomplete = report.Failed()
	}
	tc.contextLock.Unlock()
	result := "SUCCESS"
	if report.Failed() {
		result = "FAILURE"
	}
	ginkgo.GinkgoLogr.Info(fmt.Sprintf("===== TEST CASE ENDED: %s =====", result))
	ginkgo.GinkgoLogr.Info("===== CLEANUP BEGAN =====")
}

// CloseAzureLogFile closes SDK logging only after all Azure teardown has finished.
func (tc *perItOrDescribeTestContext) closeAzureLogFile() {
	if tc.azureLogFile != nil {
		tc.azureLogFile.Close()
	}
}

// deleteCreatedResources deletes what was created that we know of.
func (tc *perItOrDescribeTestContext) deleteCreatedResources(ctx context.Context) {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStepID(StepIDDeleteCreatedResources, "Delete created resources", startTime, finishTime)
	}()

	// Always release identity containers — they are shared pool resources,
	// not test-created resources subject to skipCleanup.
	defer func() {
		// Unused pooled reservations are released without Azure calls; busy entries retrying cleanup get a bounded extra pass.
		// Any lease still pending after the bound is logged and left busy for the next recovery attempt.
		identityCtx, cancelIdentity := context.WithTimeout(ctx, 5*time.Minute)
		defer cancelIdentity()
		// Pull pending leases from the previous spec into this teardown so retry happens before we report success.
		tc.drainPendingLeasesForSpec()
		if err := tc.releaseLeasedIdentities(identityCtx); err != nil {
			ginkgo.GinkgoLogr.Error(err, "failed to release leased identities")
		}
	}()

	if err := tc.drainPendingVMRunCommandDeletions(ctx, 2*time.Minute); err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to delete pending VM run commands")
	}

	if tc.perBinaryInvocationTestContext.skipCleanup {
		ginkgo.GinkgoLogr.Info("skipping resource cleanup")
		return
	}

	graphClient, err := tc.GetGraphClient(ctx)
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to get Graph client")
		return
	}

	tc.contextLock.RLock()
	resourceGroupNames := slices.Clone(tc.knownResourceGroups)
	appRegistrations := slices.Clone(tc.knownAppRegistrations)
	tc.contextLock.RUnlock()
	ginkgo.GinkgoLogr.Info("deleting created resources")

	opts := CleanupResourceGroupsOptions{
		ResourceGroupNames: resourceGroupNames,
		Timeout:            60 * time.Minute,
		CleanupWorkflow:    CleanupWorkflowStandard,
	}
	errCleanupResourceGroups := tc.CleanupResourceGroups(ctx, opts)
	if errCleanupResourceGroups != nil {
		if !isIgnorableResourceGroupCleanupError(errCleanupResourceGroups) {
			ginkgo.GinkgoLogr.Error(errCleanupResourceGroups, "at least one resource group failed to delete")
		}
	}

	// Remove role assignments only after cluster teardown; deletion path still needs some (e.g. DES Reader).
	if subscriptionID, err := tc.SubscriptionID(ctx); err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to get subscription ID for role assignment cleanup")
	} else if err := tc.cleanupRoleAssignments(ctx, subscriptionID); err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to cleanup role assignments after resource group deletion")
	}

	cleanupApplicationsStart := time.Now()
	// The spec context carries no logger; pass Ginkgo's so the Graph cleanup
	// logs (e.g. a delete Graph did not apply) reach the test output.
	err = graphClient.CleanupApplications(logr.NewContext(ctx, ginkgo.GinkgoLogr), appRegistrations)
	tc.RecordTestStepID(StepIDCleanupAppRegistrations, "Clean up app registrations", cleanupApplicationsStart, time.Now())
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "at least one app registration failed to delete and purge")
	}

	ginkgo.GinkgoLogr.Info("finished deleting created resources")
	// Register error to ginkgo reporter to ensure the test fails if any errors occur except for not found resource group or resource.
	if isIgnorableResourceGroupCleanupError(errCleanupResourceGroups) {
		ginkgo.GinkgoLogr.Info("ignoring not found resource group or resource cleanup error")
	} else {
		gomega.Expect(errCleanupResourceGroups).ToNot(gomega.HaveOccurred())
	}
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
}

// isResourceGroupNotFoundError returns true if the error indicates the resource
// group does not exist (HTTP 404 or ResourceGroupNotFound/ResourceNotFound error
// codes). This is used during cleanup and debug collection to gracefully handle
// resource groups that have already been deleted.
func isResourceGroupNotFoundError(err error) bool {
	var responseErr *azcore.ResponseError
	if errors.As(err, &responseErr) {
		if responseErr.StatusCode == http.StatusNotFound {
			return true
		}

		switch responseErr.ErrorCode {
		case "ResourceGroupNotFound", "ResourceNotFound":
			return true
		}
	}

	return false
}

func isIgnorableResourceGroupCleanupError(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !isIgnorableResourceGroupCleanupError(e) {
				return false
			}
		}
		return true
	}

	return isResourceGroupNotFoundError(err)
}

type FPACredentials struct {
	ClientID string
	CertPath string
}

func (c FPACredentials) IsConfigured() bool {
	return c.ClientID != "" && c.CertPath != ""
}

type CleanupWorkflow string

const (
	CleanupWorkflowStandard CleanupWorkflow = "standard"
	CleanupWorkflowNoRP     CleanupWorkflow = "no-rp"
)

type CleanupResourceGroupsOptions struct {
	ResourceGroupNames []string
	Timeout            time.Duration
	CleanupWorkflow    CleanupWorkflow
	Concurrency        int
	FPACredentials     FPACredentials
}

func (tc *perItOrDescribeTestContext) CleanupResourceGroups(ctx context.Context, opts CleanupResourceGroupsOptions) error {
	var cleanup func(context.Context, string) error
	switch opts.CleanupWorkflow {
	case CleanupWorkflowStandard:
		cleanup = func(ctx context.Context, resourceGroupName string) error {
			return tc.cleanupResourceGroup(ctx, resourceGroupName, opts.Timeout)
		}
	case CleanupWorkflowNoRP:
		cleanup = func(ctx context.Context, resourceGroupName string) error {
			return tc.cleanupResourceGroupNoRP(ctx, resourceGroupName, opts.Timeout, opts.FPACredentials)
		}
	default:
		return fmt.Errorf("unsupported cleanup workflow %q", opts.CleanupWorkflow)
	}

	return runResourceGroupCleanup(ctx, opts.ResourceGroupNames, opts.Concurrency, cleanup)
}

func runResourceGroupCleanup(
	ctx context.Context,
	resourceGroupNames []string,
	concurrency int,
	cleanup func(context.Context, string) error,
) error {
	if len(resourceGroupNames) == 0 {
		return nil
	}

	if concurrency <= 0 || concurrency > len(resourceGroupNames) {
		concurrency = len(resourceGroupNames)
	}

	var group errgroup.Group
	group.SetLimit(concurrency)

	var lock sync.Mutex
	var errs []error
	successful := 0

	for _, resourceGroupName := range resourceGroupNames {
		resourceGroupName := resourceGroupName
		group.Go(func() error {
			var err error
			func() {
				// Preserve the framework's panic logging and crash policy while recording recovered
				// panics as cleanup failures when ReallyCrash is disabled.
				defer utilruntime.HandleCrashWithContext(ctx, func(_ context.Context, recovered any) {
					err = fmt.Errorf("panic during cleanup: %v", recovered)
				})
				err = cleanup(ctx, resourceGroupName)
			}()

			lock.Lock()
			defer lock.Unlock()
			if err != nil {
				errs = append(errs, fmt.Errorf("resource group %q: %w", resourceGroupName, err))
			} else {
				successful++
			}
			return nil
		})
	}

	_ = group.Wait()
	logr.FromContextOrDiscard(ctx).Info(
		"Finished resource group cleanup",
		"total", len(resourceGroupNames),
		"successful", successful,
		"failed", len(errs),
		"concurrency", concurrency,
	)

	return errors.Join(errs...)
}

// collectDebugInfo collects information and saves it in artifact dir
func (tc *perItOrDescribeTestContext) collectDebugInfo(ctx context.Context) {
	startedAt := time.Now()
	defer func() {
		tc.recordTestSpan(StepIDCollectDebugInfo, timing.KindTestStep, "Collect debug info", "", startedAt, time.Now())
	}()
	ginkgo.GinkgoLogr.Info("collecting debug info")
	tc.contextLock.RLock()
	createdResourceGroups := slices.Clone(tc.knownResourceGroups)
	tc.contextLock.RUnlock()
	collector := mustGatherCollector{
		getenv:         os.Getenv,
		lookPath:       exec.LookPath,
		serviceConfig:  config.GetServiceConfig,
		subscriptionID: tc.SubscriptionID,
		run: func(ctx context.Context, binary string, args ...string) error {
			return exec.CommandContext(ctx, binary, args...).Run()
		},
		logger: ginkgo.GinkgoLogr,
	}
	collector.collect(ctx, ginkgo.CurrentSpecReport().Failed(), createdResourceGroups, tc.LogDirPath)

	leasedContainers, err := tc.leasedIdentityContainers()
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "failed to get leased identity containers")
		return
	}

	// deletion takes a while, it's worth it to do this in parallel
	waitGroup, ctx := errgroup.WithContext(ctx)
	tc.contextLock.RLock()
	resourceGroups := append(
		append([]string(nil), tc.knownResourceGroups...),
		leasedContainers...,
	)
	tc.contextLock.RUnlock()
	for _, resourceGroupName := range resourceGroups {
		currResourceGroupName := resourceGroupName
		waitGroup.Go(func() error {
			// prevent a stray panic from exiting the process. Don't do this generally because ginkgo/gomega rely on panics to function.
			defer utilruntime.HandleCrashWithContext(ctx)

			return tc.collectDebugInfoForResourceGroup(ctx, currResourceGroupName)
		})
	}
	waitGroup.Go(func() error {
		defer utilruntime.HandleCrashWithContext(ctx)
		tc.collectHCPInspectData(ctx)
		return nil
	})
	if err := waitGroup.Wait(); err != nil {
		// remember that Wait only shows the first error, not all the errors.
		if !isResourceGroupNotFoundError(err) {
			ginkgo.GinkgoLogr.Error(err, "at least one resource group failed to collect")
		}
	}

	ginkgo.GinkgoLogr.Info("finished collecting debug info")
}

func (tc *perItOrDescribeTestContext) NewResourceGroup(ctx context.Context, resourceGroupPrefix, location string) (*armresources.ResourceGroup, error) {
	// Use a wide random suffix. Some resources created inside the group derive
	// their globally-unique names deterministically from the resource group id
	// (e.g. the customer Key Vault name in customer-infra.bicep is
	// cust-kv-${uniqueString(resourceGroup().id, ...)}). Because Azure Key Vault
	// soft-delete holds a not-yet-purged name for up to 90 days, a repeated
	// resource-group suffix within that window causes a VaultAlreadyExists
	// collision on the next run. The 12-character suffix is the always-on
	// primary defense (a repeat is highly unlikely across the retention
	// window); the best-effort teardown purge below additionally frees the
	// name immediately whenever the identity is permitted to purge. Both are
	// best-effort layers rather than hard guarantees. (SuffixName only
	// preserves the full suffix while prefix+suffix stays within maxLen; if it
	// ever truncates, effective entropy drops to a 32-bit hash — the short
	// prefixes used here never trigger that path.)
	suffix := rand.String(12)
	resourceGroupName := SuffixName(resourceGroupPrefix, suffix, 64)
	func() {
		tc.contextLock.Lock()
		defer tc.contextLock.Unlock()
		tc.knownResourceGroups = append(tc.knownResourceGroups, resourceGroupName)
	}()
	ginkgo.GinkgoLogr.Info("creating resource group", "resourceGroup", resourceGroupName)

	if len(tc.perBinaryInvocationTestContext.sharedDir) > 0 {
		resourceGroupCleanupFilename := filepath.Join(tc.perBinaryInvocationTestContext.sharedDir, "tracked-resource-group_"+resourceGroupName)
		if err := os.WriteFile(resourceGroupCleanupFilename, []byte{}, 0644); err != nil {
			ginkgo.GinkgoLogr.Error(err, "failed writing resource group cleanup file", "resourceGroup", resourceGroupName)
		}
	}

	resourceGroup, err := CreateResourceGroup(ctx, tc.GetARMResourcesClientFactoryOrDie(ctx).NewResourceGroupsClient(), resourceGroupName, location, StandardResourceGroupExpiration, 20*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource group %q: %w", resourceGroupName, err)
	}

	return resourceGroup, nil
}

func (tc *perItOrDescribeTestContext) findManagedResourceGroups(ctx context.Context, ResourceGroupName string) ([]string, error) {
	managedResourceGroups := []string{}
	clientFactory, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		return nil, err
	}

	pager := clientFactory.NewResourceGroupsClient().NewListPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list resource groups while discovering managed groups: %w", err)
		}
		for _, rg := range page.Value {
			if rg.ManagedBy == nil {
				continue
			}

			// Match managed resource groups whose owner is an HCP resource in the parent resource group
			if strings.Contains(
				strings.ToLower(*rg.ManagedBy),
				strings.ToLower("/resourceGroups/"+ResourceGroupName+"/providers/Microsoft.RedHatOpenshift/hcpOpenShiftClusters/"),
			) {
				managedResourceGroups = append(managedResourceGroups, *rg.Name)
			}
		}
	}
	return managedResourceGroups, nil
}

// waitForManagedResourceGroupsDeletion polls findManagedResourceGroups until no deletable managed
// resource groups remain for the given parent resource group. This handles the case where managed
// RGs are still being deleted (e.g. because the HCP cluster was already in a deleting state prior
// to cleanup). Managed groups locked by a system-protected deny assignment are re-checked on every
// poll and never counted as pending: they can never be deleted from our side, so waiting for them
// would only burn the timeout even after the deletable groups are gone. Returns the deletable
// (non-locked) managed resource groups still present (empty if all deletable ones were deleted).
func (tc *perItOrDescribeTestContext) waitForManagedResourceGroupsDeletion(ctx context.Context, resourceGroupName string, timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timeout '%f' minutes exceeded waiting for managed resource groups in %s to be deleted", timeout.Minutes(), resourceGroupName))
	defer cancel()

	var previousPending []string
	for {
		select {
		case <-ctx.Done():
			remaining, _ := tc.findManagedResourceGroups(context.Background(), resourceGroupName)
			_, pending := tc.partitionDenyAssignmentLockedResourceGroups(context.Background(), remaining)
			return pending, fmt.Errorf("timed out waiting for managed resource groups in %q to be deleted, caused by: %w, error: %w", resourceGroupName, context.Cause(ctx), ctx.Err())
		case <-time.After(StandardPollInterval):
		}

		managedResourceGroups, err := tc.findManagedResourceGroups(ctx, resourceGroupName)
		if err != nil {
			return nil, fmt.Errorf("failed to search for managed resource groups while waiting for deletion: %w", err)
		}

		_, pendingManagedResourceGroups := tc.partitionDenyAssignmentLockedResourceGroups(ctx, managedResourceGroups)
		if len(pendingManagedResourceGroups) == 0 {
			ginkgo.GinkgoLogr.Info("all deletable managed resource groups deleted",
				"resourceGroup", resourceGroupName)
			return nil, nil
		}

		// delta-only logging: only emit when the set of pending groups changes between polls
		if !slices.Equal(pendingManagedResourceGroups, previousPending) {
			ginkgo.GinkgoLogr.Info("waiting for managed resource group deletion",
				"resourceGroup", resourceGroupName, "remaining", pendingManagedResourceGroups)
			previousPending = pendingManagedResourceGroups
		}
	}
}

// partitionDenyAssignmentLockedResourceGroups splits managed resource groups into those blocked
// by a system-protected deny assignment (locked: the reaper can never delete them, they need
// RP-side remediation) and the rest. A probe failure is treated as "not locked" so the caller
// falls back to the existing wait-and-report behaviour rather than skipping a group that might
// still be deletable.
func (tc *perItOrDescribeTestContext) partitionDenyAssignmentLockedResourceGroups(ctx context.Context, resourceGroupNames []string) (locked, pending []string) {
	for _, resourceGroupName := range resourceGroupNames {
		isLocked, err := tc.resourceGroupHasSystemProtectedDenyAssignment(ctx, resourceGroupName)
		if err != nil {
			ginkgo.GinkgoLogr.Error(err, "failed to check for a system-protected deny assignment, treating resource group as not locked",
				"resourceGroup", resourceGroupName)
			pending = append(pending, resourceGroupName)
			continue
		}
		if isLocked {
			locked = append(locked, resourceGroupName)
		} else {
			pending = append(pending, resourceGroupName)
		}
	}
	return locked, pending
}

// resourceGroupHasSystemProtectedDenyAssignment reports whether the resource group carries a
// system-protected deny assignment. The RP creates such a deny assignment on the managed
// resource group holding customer infrastructure (isSystemProtected=true), which blocks
// resourceGroups/delete for every principal except the RP first-party service principals. Once
// the parent HCP cluster is gone, the managed resource group is orphaned and the reaper can
// never delete it, so there is no point waiting for it to disappear.
func (tc *perItOrDescribeTestContext) resourceGroupHasSystemProtectedDenyAssignment(ctx context.Context, resourceGroupName string) (bool, error) {
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return false, err
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return false, err
	}
	denyAssignmentsClient, err := armauthorization.NewDenyAssignmentsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return false, err
	}

	pager := denyAssignmentsClient.NewListForResourceGroupPager(resourceGroupName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			if isResourceGroupNotFoundError(err) {
				return false, nil
			}
			return false, fmt.Errorf("failed listing deny assignments for resource group %q: %w", resourceGroupName, err)
		}
		for _, denyAssignment := range page.Value {
			if denyAssignment == nil || denyAssignment.Properties == nil {
				continue
			}
			if denyAssignment.Properties.IsSystemProtected != nil &&
				*denyAssignment.Properties.IsSystemProtected {
				return true, nil
			}
		}
	}
	return false, nil
}

// CleanupResourceGroup is the standard resource group cleanup. It attempts to
// 1. delete all HCP clusters via the RP and wait for success
// 2. wait for any managed resource groups to be deleted
// 3. delete the resource group
func (tc *perItOrDescribeTestContext) cleanupResourceGroup(ctx context.Context, resourceGroupName string, timeout time.Duration) (operationErr error) {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestOperationID(timing.KindResourceGroupCleanup, StepIDCleanupResourceGroup, fmt.Sprintf("Clean up resource group %s", resourceGroupName), startTime, finishTime, operationErr)
	}()

	resourceClientFactory, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		return err
	}

	networkClientFactory, err := tc.GetARMNetworkClientFactory(ctx)
	if err != nil {
		return err
	}

	hcpClientFactory, err := tc.Get20240610ClientFactory(ctx)
	if err != nil {
		return err
	}

	var nonConformantErr error
	ginkgo.GinkgoLogr.Info("deleting all hcp clusters in resource group", "resourceGroup", resourceGroupName)
	if err := tc.recordCleanupStage(StepIDDeleteHCPClusters, fmt.Sprintf("Delete clusters in %s", resourceGroupName), func() error {
		return tc.DeleteAllHCPClusters20240610(ctx, hcpClientFactory.NewHcpOpenShiftClustersClient(), resourceGroupName, timeout)
	}); err != nil {
		if errors.Is(err, &NonConformingClustersError{}) {
			nonConformantErr = err
		} else if isResourceGroupNotFoundError(err) {
			ginkgo.GinkgoLogr.Info("resource group already deleted, skipping cleanup", "resourceGroup", resourceGroupName)
			return nil
		} else {
			return fmt.Errorf("failed to cleanup resource group: %w", err)
		}
	}

	managedResourceGroups, err := tc.findManagedResourceGroups(ctx, resourceGroupName)
	if err != nil {
		return fmt.Errorf("failed to search for managed resource groups: %w", err)
	}

	if len(managedResourceGroups) > 0 {
		// A managed resource group carrying a system-protected deny assignment (created by the
		// RP to guard customer infrastructure) cannot be deleted by cleanup once its parent HCP
		// cluster is gone: the deny assignment blocks resourceGroups/delete for every principal
		// except the RP first-party service principals. Waiting for such an orphaned group to
		// disappear only burns the timeout on every reaper run and then abandons the deletable
		// parent resource group. Skip the wait for those, record them for RP-side remediation
		// (AROSLSRE-1591), and still delete the parent below to shrink the leak surface.
		lockedManagedResourceGroups, pendingManagedResourceGroups := tc.partitionDenyAssignmentLockedResourceGroups(ctx, managedResourceGroups)

		if len(lockedManagedResourceGroups) > 0 {
			ginkgo.GinkgoLogr.Info("leaving behind managed resource groups locked by a system-protected deny assignment; they cannot be deleted by cleanup and require RP-side remediation (AROSLSRE-1591)",
				"resourceGroup", resourceGroupName, "lockedManagedResourceGroups", lockedManagedResourceGroups)
		}

		if len(pendingManagedResourceGroups) > 0 {
			ginkgo.GinkgoLogr.Info("managed resource groups still present, waiting for deletion",
				"resourceGroup", resourceGroupName, "managedResourceGroups", pendingManagedResourceGroups)
			// waitForManagedResourceGroupsDeletion re-checks deny assignments on every poll and
			// returns only the deletable (non-locked) groups still present, so the deny-locked
			// ones never block the wait. A deletable group still present here is a genuine anomaly.
			var stillPendingManagedResourceGroups []string
			waitErr := tc.recordCleanupStage(StepIDWaitManagedResourceGroup, fmt.Sprintf("Wait for managed resource groups in %s", resourceGroupName), func() error {
				var err error
				stillPendingManagedResourceGroups, err = tc.waitForManagedResourceGroupsDeletion(ctx, resourceGroupName, 10*time.Minute)
				return err
			})
			if waitErr != nil && len(stillPendingManagedResourceGroups) > 0 {
				return fmt.Errorf("found %d managed resource groups left behind HCP clusters in %s: %v: %w", len(stillPendingManagedResourceGroups), resourceGroupName, stillPendingManagedResourceGroups, waitErr)
			}
		}
	} else {
		ginkgo.GinkgoLogr.Info("no left behind managed resource groups found", "resourceGroup", resourceGroupName)
	}

	ginkgo.GinkgoLogr.Info("deleting resource group", "resourceGroup", resourceGroupName)
	if err := tc.recordCleanupStage(StepIDDeleteResourceGroup, fmt.Sprintf("Delete resource group %s", resourceGroupName), func() error {
		return DeleteResourceGroup(ctx, resourceClientFactory.NewResourceGroupsClient(), networkClientFactory, resourceGroupName, false, timeout)
	}); err != nil {
		return fmt.Errorf("failed to cleanup resource group: %w", err)
	}

	// Deleting the resource group only soft-deletes any Key Vaults and Managed HSMs it
	// contained; their globally-unique names stay reserved until purged. Purge them so a
	// later run reusing a colliding vault name does not hit VaultAlreadyExists.
	tc.purgeDeletedVaultsInResourceGroup(ctx, resourceGroupName)

	// we want non-conformant clusters to be visible at the end, without impeding our ability to clean up the resource group
	return nonConformantErr
}

// CleanupResourceGroupNoRP performs cleanup when the resource provider is not available.
// This is used to cleanup personal dev e2e test runs, where the infra is already gone so there's no
// RP to call for HCP deletion.
//  1. discovers any "managed" resource groups whose ManagedBy references a resource in the parent
//     resource group and deletes them (using 'force' to speed up VM/VMSS deletion).
//  2. deletes the parent resource group itself.
func (tc *perItOrDescribeTestContext) cleanupResourceGroupNoRP(ctx context.Context, resourceGroupName string, timeout time.Duration, fpaCredentials FPACredentials) (operationErr error) {
	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestOperationID(timing.KindResourceGroupCleanup, StepIDCleanupResourceGroupNoRP, fmt.Sprintf("Clean up resource group %s (no RP)", resourceGroupName), startTime, finishTime, operationErr)
	}()

	managedResourceGroups, err := tc.findManagedResourceGroups(ctx, resourceGroupName)
	if err != nil {
		return fmt.Errorf("failed to search for managed resource groups: %w", err)
	}

	resourceClientFactory, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		return err
	}

	networkClientFactory, err := tc.GetARMNetworkClientFactory(ctx)
	if err != nil {
		return err
	}

	for _, managedRG := range managedResourceGroups {
		ginkgo.GinkgoLogr.Info("deleting managed resource group", "resourceGroup", managedRG, "parentResourceGroup", resourceGroupName)
		if err := tc.recordCleanupStage(StepIDDeleteManagedResourceGroup, fmt.Sprintf("Delete managed resource group %s", managedRG), func() error {
			return DeleteResourceGroup(ctx, resourceClientFactory.NewResourceGroupsClient(), networkClientFactory, managedRG, true, timeout)
		}); err != nil {
			if isIgnorableResourceGroupCleanupError(err) {
				ginkgo.GinkgoLogr.Info("ignoring not found resource group", "resourceGroup", managedRG)
			} else {
				return fmt.Errorf("failed to cleanup managed resource group %q: %w", managedRG, err)
			}
		}
	}

	if fpaCredentials.IsConfigured() {
		ginkgo.GinkgoLogr.Info("deleting any remaining RedHatOpenShift service association links in resource group", "resourceGroup", resourceGroupName)
		if err := tc.deleteRedHatOpenShiftServiceAssociationLinks(ctx, resourceGroupName, fpaCredentials); err != nil {
			return fmt.Errorf("failed to delete RedHatOpenShift service association links in %q: %w", resourceGroupName, err)
		}
	}

	ginkgo.GinkgoLogr.Info("deleting resource group", "resourceGroup", resourceGroupName)
	if err := tc.recordCleanupStage(StepIDDeleteResourceGroup, fmt.Sprintf("Delete resource group %s", resourceGroupName), func() error {
		return DeleteResourceGroup(ctx, resourceClientFactory.NewResourceGroupsClient(), networkClientFactory, resourceGroupName, false, timeout)
	}); err != nil {
		return fmt.Errorf("failed to cleanup resource group: %w", err)
	}

	// Purge any Key Vaults and Managed HSMs left soft-deleted by the resource group
	// deletion so their globally-unique names are immediately reusable by later runs.
	tc.purgeDeletedVaultsInResourceGroup(ctx, resourceGroupName)

	return nil
}

// purgeDeletedVaultsInResourceGroup purges soft-deleted Key Vaults and Managed HSMs
// concurrently, recording a best-effort cleanup stage for each. Both purges act on
// different resource types, so overlapping their control-plane latency shortens teardown.
func (tc *perItOrDescribeTestContext) purgeDeletedVaultsInResourceGroup(ctx context.Context, resourceGroupName string) {
	var purgeWG sync.WaitGroup
	purgeWG.Add(2)
	go func() {
		defer purgeWG.Done()
		tc.recordBestEffortCleanupStage(StepIDPurgeDeletedKeyVaults, fmt.Sprintf("Purge deleted Key Vaults in %s", resourceGroupName), func() {
			tc.purgeDeletedKeyVaultsInResourceGroup(ctx, resourceGroupName)
		})
	}()
	go func() {
		defer purgeWG.Done()
		tc.recordBestEffortCleanupStage(StepIDPurgeDeletedManagedHSMs, fmt.Sprintf("Purge deleted Managed HSMs in %s", resourceGroupName), func() {
			tc.purgeDeletedManagedHSMsInResourceGroup(ctx, resourceGroupName)
		})
	}()
	purgeWG.Wait()
}

// purgeDeletedKeyVaultsInResourceGroup purges any soft-deleted Key Vaults that
// belonged to the given resource group. Deleting a resource group only places
// its vaults into a recoverable (soft-deleted) state, and Azure keeps the
// globally-unique vault name reserved for the soft-delete retention window (up
// to 90 days). Because the e2e customer Key Vault name is derived
// deterministically from the resource group id
// (cust-kv-${uniqueString(resourceGroup().id, ...)}), a not-yet-purged vault
// would cause a VaultAlreadyExists collision on a later run that reuses the
// name. This is best-effort: failures (including a missing
// Microsoft.KeyVault/locations/deletedVaults/purge/action permission) are
// logged but never fail cleanup.
func (tc *perItOrDescribeTestContext) purgeDeletedKeyVaultsInResourceGroup(ctx context.Context, resourceGroupName string) {
	// Bound the whole best-effort purge so a stuck vault purge or Azure
	// control-plane stall cannot hang teardown indefinitely.
	ctx, cancel := context.WithTimeout(ctx, keyVaultPurgeTimeout)
	defer cancel()

	creds, err := tc.AzureCredential()
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted key vaults: failed to get azure credentials", "resourceGroup", resourceGroupName)
		return
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted key vaults: failed to get subscription id", "resourceGroup", resourceGroupName)
		return
	}
	vaultsClient, err := armkeyvault.NewVaultsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted key vaults: failed to build key vault client", "resourceGroup", resourceGroupName)
		return
	}

	// Soft-deleted vaults expose their original resource id via VaultID; match
	// the resource group segment case-insensitively.
	rgMarker := strings.ToLower("/resourcegroups/" + resourceGroupName + "/")

	pager := vaultsClient.NewListDeletedPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			ginkgo.GinkgoLogr.Error(err, "unable to list soft-deleted key vaults", "resourceGroup", resourceGroupName)
			return
		}
		for _, deleted := range page.Value {
			if deleted == nil || deleted.Name == nil || deleted.Properties == nil ||
				deleted.Properties.VaultID == nil || deleted.Properties.Location == nil {
				continue
			}
			if !strings.Contains(strings.ToLower(*deleted.Properties.VaultID), rgMarker) {
				continue
			}
			if keyVaultPurgeProtected(deleted.Properties) {
				ginkgo.GinkgoLogr.Info("skipping purge of soft-deleted key vault with purge protection enabled",
					"keyVault", *deleted.Name, "resourceGroup", resourceGroupName)
				continue
			}
			ginkgo.GinkgoLogr.Info("purging soft-deleted key vault",
				"keyVault", *deleted.Name, "location", *deleted.Properties.Location, "resourceGroup", resourceGroupName)
			poller, err := vaultsClient.BeginPurgeDeleted(ctx, *deleted.Name, *deleted.Properties.Location, nil)
			if err != nil {
				// A 404 means the vault was already purged or its soft-delete
				// window expired between the list and the purge; that is the
				// desired end state, so treat it as a no-op rather than noise.
				if IsNotFoundError(err) {
					continue
				}
				ginkgo.GinkgoLogr.Error(err, "failed to start purge of soft-deleted key vault; a colliding name may block a later run until it is purged or expires",
					"keyVault", *deleted.Name, "resourceGroup", resourceGroupName)
				continue
			}
			if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: StandardPollInterval}); err != nil {
				if IsNotFoundError(err) {
					continue
				}
				ginkgo.GinkgoLogr.Error(err, "failed to purge soft-deleted key vault; a colliding name may block a later run until it is purged or expires",
					"keyVault", *deleted.Name, "resourceGroup", resourceGroupName)
			}
		}
	}
}

// keyVaultPurgeProtected reports whether a soft-deleted vault has purge
// protection enabled, meaning the purge API will reject any purge attempt.
func keyVaultPurgeProtected(props *armkeyvault.DeletedVaultProperties) bool {
	return props != nil && props.PurgeProtectionEnabled != nil && *props.PurgeProtectionEnabled
}

func deletedMHSMBelongsToResourceGroup(deleted *armkeyvault.DeletedManagedHsm, subscriptionID, resourceGroupName string) bool {
	if deleted == nil || deleted.Name == nil || *deleted.Name == "" || deleted.Properties == nil ||
		deleted.Properties.MhsmID == nil || subscriptionID == "" || resourceGroupName == "" {
		return false
	}
	expectedID := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.KeyVault/managedHSMs/%s",
		subscriptionID, resourceGroupName, *deleted.Name)
	return strings.EqualFold(*deleted.Properties.MhsmID, expectedID)
}

// purgeDeletedManagedHSMsInResourceGroup purges any soft-deleted Managed HSMs that belonged to the given resource group, mirroring purgeDeletedKeyVaultsInResourceGroup for the separate Managed HSM resource type whose globally-unique name is likewise reserved until purged. Best-effort: failures are logged but never fail cleanup.
func (tc *perItOrDescribeTestContext) purgeDeletedManagedHSMsInResourceGroup(ctx context.Context, resourceGroupName string) {
	ctx, cancel := context.WithTimeout(ctx, keyVaultPurgeTimeout)
	defer cancel()

	creds, err := tc.AzureCredential()
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted managed HSMs: failed to get azure credentials", "resourceGroup", resourceGroupName)
		return
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted managed HSMs: failed to get subscription id", "resourceGroup", resourceGroupName)
		return
	}
	hsmsClient, err := armkeyvault.NewManagedHsmsClient(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "unable to purge soft-deleted managed HSMs: failed to build managed HSM client", "resourceGroup", resourceGroupName)
		return
	}

	pager := hsmsClient.NewListDeletedPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			ginkgo.GinkgoLogr.Error(err, "unable to list soft-deleted managed HSMs", "resourceGroup", resourceGroupName)
			return
		}
		for _, deleted := range page.Value {
			if deleted == nil || deleted.Name == nil || deleted.Properties == nil ||
				deleted.Properties.MhsmID == nil || deleted.Properties.Location == nil {
				continue
			}
			if !deletedMHSMBelongsToResourceGroup(deleted, subscriptionID, resourceGroupName) {
				continue
			}
			if deleted.Properties.PurgeProtectionEnabled != nil && *deleted.Properties.PurgeProtectionEnabled {
				ginkgo.GinkgoLogr.Info("skipping purge of soft-deleted managed HSM with purge protection enabled",
					"managedHSM", *deleted.Name, "resourceGroup", resourceGroupName)
				continue
			}
			ginkgo.GinkgoLogr.Info("purging soft-deleted managed HSM",
				"managedHSM", *deleted.Name, "location", *deleted.Properties.Location, "resourceGroup", resourceGroupName)
			poller, err := hsmsClient.BeginPurgeDeleted(ctx, *deleted.Name, *deleted.Properties.Location, nil)
			if err != nil {
				if IsNotFoundError(err) {
					continue
				}
				ginkgo.GinkgoLogr.Error(err, "failed to start purge of soft-deleted managed HSM; a colliding name may block a later run until it is purged or expires",
					"managedHSM", *deleted.Name, "resourceGroup", resourceGroupName)
				continue
			}
			if _, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: StandardPollInterval}); err != nil {
				if IsNotFoundError(err) {
					continue
				}
				ginkgo.GinkgoLogr.Error(err, "failed to purge soft-deleted managed HSM; a colliding name may block a later run until it is purged or expires",
					"managedHSM", *deleted.Name, "resourceGroup", resourceGroupName)
			}
		}
	}
}

// IsNotFoundError reports whether err is an Azure 404 (Not Found) response.
func IsNotFoundError(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

func (tc *perItOrDescribeTestContext) collectDebugInfoForResourceGroup(ctx context.Context, resourceGroupName string) error {
	// TODO shift to only collect failed once we're confident it runs and works.
	//if !ginkgo.CurrentSpecReport().Failed() {
	//	// only collect data if we failed
	//	return nil
	//}

	startTime := time.Now()
	defer func() {
		finishTime := time.Now()
		tc.RecordTestStep(fmt.Sprintf("Collect debug info for resource group %s", resourceGroupName), startTime, finishTime)
	}()

	errs := []error{}

	armResourceClient, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		return fmt.Errorf("failed to get ARM resource client: %w", err)
	}

	ginkgo.GinkgoLogr.Info("collecting deployments", "resourceGroup", resourceGroupName)
	allDeployments, err := ListAllDeployments(ctx, armResourceClient.NewDeploymentsClient(), resourceGroupName, 10*time.Minute)
	if err != nil {
		if isResourceGroupNotFoundError(err) {
			ginkgo.GinkgoLogr.Info("resource group not found, skipping debug info collection", "resourceGroup", resourceGroupName)
			return nil
		}
		return fmt.Errorf("failed to list deployments in %q: %w", resourceGroupName, err)
	}
	fullDeploymentListPath := filepath.Join(tc.perBinaryInvocationTestContext.artifactDir, "resourcegroups", resourceGroupName, "deployments.yaml")
	if err := os.MkdirAll(filepath.Dir(fullDeploymentListPath), 0755); err != nil {
		return fmt.Errorf("failed to create directory %q: %w", filepath.Dir(fullDeploymentListPath), err)
	}
	allDeploymentsYaml, err := yaml.Marshal(allDeployments)
	if err != nil {
		return fmt.Errorf("failed to marshal deployments: %w", err)
	}
	if err := os.WriteFile(fullDeploymentListPath, allDeploymentsYaml, 0644); err != nil {
		return fmt.Errorf("failed to write deployments to %q: %w", fullDeploymentListPath, err)
	}

	for _, deployment := range allDeployments {
		ginkgo.GinkgoLogr.Info("collecting operations", "resourceGroup", resourceGroupName, "deployment", *deployment.Name)
		allOperations, err := ListAllOperations(ctx, armResourceClient.NewDeploymentOperationsClient(), resourceGroupName, *deployment.Name, 10*time.Minute)
		if err != nil {
			return fmt.Errorf("failed to list operations in %q: %w", *deployment.Name, err)
		}
		fullOperationsListPath := filepath.Join(tc.perBinaryInvocationTestContext.artifactDir, "resourcegroups", resourceGroupName, fmt.Sprintf("deployment-operations-%s.yaml", *deployment.Name))
		if err := os.MkdirAll(filepath.Dir(fullOperationsListPath), 0755); err != nil {
			return fmt.Errorf("failed to create directory %q: %w", filepath.Dir(fullOperationsListPath), err)
		}
		allOperationsYaml, err := yaml.Marshal(allOperations)
		if err != nil {
			return fmt.Errorf("failed to marshal operations: %w", err)
		}
		if err := os.WriteFile(fullOperationsListPath, allOperationsYaml, 0644); err != nil {
			return fmt.Errorf("failed to write operations to %q: %w", fullOperationsListPath, err)
		}
	}

	return errors.Join(errs...)
}

func (tc *perItOrDescribeTestContext) collectHCPInspectData(ctx context.Context) {
	if !ginkgo.CurrentSpecReport().Failed() {
		// only collect data if we failed the current spec. This saves disk space, as oc adm inspect
		// output can be large.
		return
	}

	if tc.LogDirPath == "" {
		return
	}

	if _, err := exec.LookPath("oc"); err != nil {
		ginkgo.GinkgoLogr.Info("oc not found in PATH, skipping HCP inspect data collection")
		return
	}

	tc.contextLock.RLock()
	configs := make(map[string]*rest.Config, len(tc.hcpAdminConfigs))
	for k, v := range tc.hcpAdminConfigs {
		configs[k] = v
	}
	tc.contextLock.RUnlock()

	if len(configs) == 0 {
		return
	}

	inspectGroup, inspectCtx := errgroup.WithContext(ctx)
	for clusterKey, restConfig := range configs {
		currKey := clusterKey
		currConfig := restConfig
		inspectGroup.Go(func() error {
			defer utilruntime.HandleCrashWithContext(inspectCtx)
			tc.runOCAdmInspect(inspectCtx, currKey, currConfig)
			return nil
		})
	}
	_ = inspectGroup.Wait()
}

func (tc *perItOrDescribeTestContext) runOCAdmInspect(ctx context.Context, clusterKey string, restConfig *rest.Config) {
	parts := strings.SplitN(clusterKey, "/", 2)
	if len(parts) != 2 {
		ginkgo.GinkgoLogr.Error(fmt.Errorf("invalid cluster key %q", clusterKey), "skipping oc adm inspect")
		return
	}
	clusterName := parts[1]
	logger := ginkgo.GinkgoLogr.WithValues("cluster", clusterKey)
	logger.Info("starting oc adm inspect for HCP cluster")

	startTime := time.Now()
	defer func() {
		tc.RecordTestStepID(StepIDOCAdmInspect, fmt.Sprintf("oc adm inspect %s", clusterKey), startTime, time.Now())
	}()

	kubeconfigContent, err := GenerateKubeconfig(restConfig)
	if err != nil {
		logger.Error(err, "failed to generate kubeconfig for HCP inspect, skipping")
		return
	}

	kubeconfigFile, err := os.CreateTemp("", fmt.Sprintf("inspect-kubeconfig-%s-*.yaml", clusterName))
	if err != nil {
		logger.Error(err, "failed to create temp kubeconfig file, skipping")
		return
	}
	defer os.Remove(kubeconfigFile.Name())
	defer kubeconfigFile.Close()

	if _, err := kubeconfigFile.WriteString(kubeconfigContent); err != nil {
		logger.Error(err, "failed to write temp kubeconfig file, skipping")
		return
	}
	if err := kubeconfigFile.Close(); err != nil {
		logger.Error(err, "failed to flush temp kubeconfig file, skipping")
		return
	}

	inspectDir := filepath.Join(tc.LogDirPath, fmt.Sprintf("inspect-%s", clusterName))

	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(inspectCtx, "oc", "adm", "inspect",
		"--kubeconfig", kubeconfigFile.Name(),
		"--dest-dir", inspectDir,
		// Cluster Operators (config.openshift.io). Specifying a cluster operator
		// ensd up including not only the information of the clusteroperator resource itself, but also all the
		// information of the resources that are specified in the clusteroperators's .status.relatedObjects.
		"clusteroperator/console",
		"clusteroperator/csi-snapshot-controller",
		"clusteroperator/dns",
		"clusteroperator/image-registry",
		"clusteroperator/ingress",
		"clusteroperator/monitoring",
		"clusteroperator/network",
		"clusteroperator/service-ca",
		"clusteroperator/storage",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		logger.Error(err, "oc adm inspect failed", "output", string(output))
		if mkdirErr := os.MkdirAll(inspectDir, 0755); mkdirErr == nil {
			_ = os.WriteFile(filepath.Join(inspectDir, "inspect-error.log"), output, 0644)
		}
		return
	}

	logger.Info("oc adm inspect completed successfully", "outputDir", inspectDir)
}

func (tc *perItOrDescribeTestContext) NewAppRegistrationWithServicePrincipal(ctx context.Context) (*graphutil.Application, *graphutil.ServicePrincipal, error) {
	appName := fmt.Sprintf("%s%d", graphutil.AppRegistrationPrefix, rand.Int())
	ginkgo.GinkgoLogr.Info("creating app registration", "appName", appName)

	graphClient, err := tc.GetGraphClient(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get graph client: %w", err)
	}

	app, err := graphClient.CreateApplication(ctx, appName, []string{})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create app registration: %w", err)
	}

	tc.contextLock.Lock()
	targetIndex := len(tc.knownAppRegistrations)
	tc.knownAppRegistrations = append(tc.knownAppRegistrations, graphutil.ApplicationCleanupTarget{
		ApplicationObjectID: app.ID,
	})
	tc.contextLock.Unlock()

	sp, err := graphClient.CreateServicePrincipal(ctx, app.AppID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create service principal: %w", err)
	}

	tc.contextLock.Lock()
	tc.knownAppRegistrations[targetIndex].ServicePrincipalObjectID = sp.ID
	tc.contextLock.Unlock()

	return app, sp, nil
}

func (tc *perItOrDescribeTestContext) GetARMResourcesClientFactoryOrDie(ctx context.Context) *armresources.ClientFactory {
	return Must(tc.GetARMResourcesClientFactory(ctx))
}

func (tc *perItOrDescribeTestContext) GetARMComputeClientFactoryOrDie(ctx context.Context) *armcompute.ClientFactory {
	return Must(tc.GetARMComputeClientFactory(ctx))
}

func (tc *perItOrDescribeTestContext) GetARMSubscriptionsClientFactory() (*armsubscriptions.ClientFactory, error) {
	tc.contextLock.RLock()
	if tc.armSubscriptionsClientFactory != nil {
		defer tc.contextLock.RUnlock()
		return tc.armSubscriptionsClientFactory, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	return tc.getARMSubscriptionsClientFactoryUnlocked()
}

func (tc *perItOrDescribeTestContext) getARMSubscriptionsClientFactoryUnlocked() (*armsubscriptions.ClientFactory, error) {
	if tc.armSubscriptionsClientFactory != nil {
		return tc.armSubscriptionsClientFactory, nil
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}
	clientFactory, err := armsubscriptions.NewClientFactory(creds, tc.ARMClientOptions())
	if err != nil {
		return nil, err
	}
	tc.armSubscriptionsClientFactory = clientFactory

	return tc.armSubscriptionsClientFactory, nil
}

func (tc *perItOrDescribeTestContext) GetARMNetworkClientFactory(ctx context.Context) (*armnetwork.ClientFactory, error) {
	tc.contextLock.RLock()
	if tc.armNetworkClientFactory != nil {
		defer tc.contextLock.RUnlock()
		return tc.armNetworkClientFactory, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	return tc.getARMNetworkClientFactoryUnlocked(ctx)
}

func (tc *perItOrDescribeTestContext) getARMNetworkClientFactoryUnlocked(ctx context.Context) (*armnetwork.ClientFactory, error) {
	if tc.armNetworkClientFactory != nil {
		return tc.armNetworkClientFactory, nil
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}

	// We already hold the lock, so we call the unlocked version
	subscriptionID, err := tc.getSubscriptionIDUnlocked(ctx)
	if err != nil {
		return nil, err
	}

	clientFactory, err := armnetwork.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return nil, err
	}
	tc.armNetworkClientFactory = clientFactory
	return tc.armNetworkClientFactory, nil
}

func (tc *perItOrDescribeTestContext) GetARMResourcesClientFactory(ctx context.Context) (*armresources.ClientFactory, error) {
	tc.contextLock.RLock()
	if tc.armResourcesClientFactory != nil {
		defer tc.contextLock.RUnlock()
		return tc.armResourcesClientFactory, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	return tc.getARMResourcesClientFactoryUnlocked(ctx)
}

func (tc *perItOrDescribeTestContext) GetARMComputeClientFactory(ctx context.Context) (*armcompute.ClientFactory, error) {
	tc.contextLock.RLock()
	if tc.armComputeClientFactory != nil {
		defer tc.contextLock.RUnlock()
		return tc.armComputeClientFactory, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	return tc.getARMComputeClientFactoryUnlocked(ctx)
}

func (tc *perItOrDescribeTestContext) getARMResourcesClientFactoryUnlocked(ctx context.Context) (*armresources.ClientFactory, error) {
	if tc.armResourcesClientFactory != nil {
		return tc.armResourcesClientFactory, nil
	}
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}
	subscriptionID, err := tc.getSubscriptionIDUnlocked(ctx)
	if err != nil {
		return nil, err
	}
	clientFactory, err := armresources.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return nil, err
	}
	tc.armResourcesClientFactory = clientFactory

	return tc.armResourcesClientFactory, nil
}

func (tc *perItOrDescribeTestContext) getARMComputeClientFactoryUnlocked(ctx context.Context) (*armcompute.ClientFactory, error) {
	if tc.armComputeClientFactory != nil {
		return tc.armComputeClientFactory, nil
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}
	subscriptionID, err := tc.getSubscriptionIDUnlocked(ctx)
	if err != nil {
		return nil, err
	}
	clientFactory, err := armcompute.NewClientFactory(subscriptionID, creds, tc.ARMClientOptions())
	if err != nil {
		return nil, err
	}
	tc.armComputeClientFactory = clientFactory

	return tc.armComputeClientFactory, nil
}

// GetSubscriptionIDUnlocked caches the resolved subscription for Azure-independent final serialization.
func (tc *perItOrDescribeTestContext) getSubscriptionIDUnlocked(ctx context.Context) (string, error) {
	if len(tc.subscriptionID) > 0 {
		return tc.subscriptionID, nil
	}

	clientFactory, err := tc.getARMSubscriptionsClientFactoryUnlocked()
	if err != nil {
		return "", fmt.Errorf("failed to get ARM subscriptions client factory: %w", err)
	}

	subscriptionID, err := tc.perBinaryInvocationTestContext.getSubscriptionID(ctx, clientFactory.NewClient())
	if err != nil {
		return "", err
	}
	tc.subscriptionID = subscriptionID
	return subscriptionID, nil
}

func (tc *perItOrDescribeTestContext) GetGraphClient(ctx context.Context) (*graphutil.Client, error) {
	tc.contextLock.RLock()
	if tc.graphClient != nil {
		defer tc.contextLock.RUnlock()
		return tc.graphClient, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()

	return tc.getGraphClientUnlocked(ctx)
}

func (tc *perItOrDescribeTestContext) getGraphClientUnlocked(ctx context.Context) (*graphutil.Client, error) {
	if tc.graphClient != nil {
		return tc.graphClient, nil
	}

	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		return nil, err
	}
	client, err := graphutil.NewClient(ctx, creds)
	if err != nil {
		return nil, err
	}
	tc.graphClient = client
	return tc.graphClient, nil
}

func (tc *perItOrDescribeTestContext) Location() string {
	return tc.perBinaryInvocationTestContext.Location()
}

func (tc *perItOrDescribeTestContext) PullSecretPath() string {
	return tc.perBinaryInvocationTestContext.pullSecretPath
}

// AvailableZones returns the sorted list of non-restricted availability zones
// for the given VM SKU in the current test location, querying the Azure Resource
// SKUs API. Zone-restricted zones (e.g. SkuNotAvailable for the subscription)
// are subtracted from the advertised list, and a SKU that is entirely restricted
// in the location (Location-type restriction) yields no zones, so every returned
// zone is guaranteed to be usable for the SKU. An empty slice means the
// location/SKU combination exposes no usable availability zones. An error is
// returned if the SKU is not present in the location's Resource SKUs response.
func (tc *perItOrDescribeTestContext) AvailableZones(ctx context.Context, vmSize string) ([]string, error) {
	location := tc.Location()
	skus, err := tc.listVirtualMachineResourceSKUs(ctx, location)
	if err != nil {
		return nil, err
	}
	for _, sku := range skus {
		if sku.Name == nil || *sku.Name != vmSize {
			continue
		}
		if skuRestrictedInLocation(sku, location) {
			return nil, nil
		}
		return zonesInLocation(sku, location), nil
	}
	return nil, fmt.Errorf("VM size %q not found in Resource SKUs for location %q", vmSize, location)
}

func (tc *perItOrDescribeTestContext) SubscriptionID(ctx context.Context) (string, error) {
	tc.contextLock.RLock()
	if len(tc.subscriptionID) > 0 {
		defer tc.contextLock.RUnlock()
		return tc.subscriptionID, nil
	}
	tc.contextLock.RUnlock()

	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	return tc.getSubscriptionIDUnlocked(ctx)
}

func (tc *perItOrDescribeTestContext) AzureCredential() (azcore.TokenCredential, error) {
	return tc.perBinaryInvocationTestContext.getAzureCredentials()
}

// ARMClientOptions returns the ARM client options used for e2e ARM clients, including the retry policy for transient subscription throttling.
// A test may install an explicit transport on the context to run against an in-memory ARM endpoint; it never inherits the development proxy settings.
func (tc *perItOrDescribeTestContext) ARMClientOptions() *azcorearm.ClientOptions {
	options := tc.perBinaryInvocationTestContext.getClientFactoryOptions()
	if tc.armTestTransport != nil {
		options.Transport = tc.armTestTransport
	}
	return options
}

func (tc *perItOrDescribeTestContext) TenantID() string {
	return tc.perBinaryInvocationTestContext.tenantID
}

// RecordDeploymentOperationsUnlocked retains harvested ARM operations before their resource group is deleted.
func (tc *perItOrDescribeTestContext) recordDeploymentOperationsUnlocked(resourceGroup, deployment string, operations []timing.Operation) {
	if tc.timingFinalized {
		return
	}
	if tc.timingMetadata.Deployments == nil {
		tc.timingMetadata.Deployments = make(map[string]map[string][]timing.Operation)
	}
	if _, exists := tc.timingMetadata.Deployments[resourceGroup]; !exists {
		tc.timingMetadata.Deployments[resourceGroup] = make(map[string][]timing.Operation)
	}
	tc.timingMetadata.Deployments[resourceGroup][deployment] = operations
}

func (tc *perItOrDescribeTestContext) RecordKnownDeployment(resourceGroup, deployment string) {
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	tc.knownDeployments = append(tc.knownDeployments, deploymentInfo{
		resourceGroupName: resourceGroup,
		deploymentName:    deployment,
	})
}

// RecordTestStep records a generic span without assigning an operation kind or outcome.
func (tc *perItOrDescribeTestContext) RecordTestStep(name string, startTime, finishTime time.Time) {
	tc.recordTestSpan("", "", name, "", startTime, finishTime)
}

// RecordTestStepID records a generic span tagged with a machine-readable step ID.
func (tc *perItOrDescribeTestContext) RecordTestStepID(id, name string, startTime, finishTime time.Time) {
	tc.recordTestSpan(id, "", name, "", startTime, finishTime)
}

// RecordTestOperation records an operation's kind and returned error independently of the spec outcome.
func (tc *perItOrDescribeTestContext) RecordTestOperation(kind, name string, startTime, finishTime time.Time, operationErr error) {
	tc.RecordTestOperationID(kind, "", name, startTime, finishTime, operationErr)
}

// RecordTestOperationID records a typed operation tagged with a step ID.
func (tc *perItOrDescribeTestContext) RecordTestOperationID(kind, id, name string, startTime, finishTime time.Time, operationErr error) {
	outcome := timing.OutcomeSucceeded
	if operationErr != nil {
		outcome = timing.OutcomeFailed
	}
	tc.recordTestSpan(id, kind, name, outcome, startTime, finishTime)
}

// Records an observed span unless its enclosing timing artifact is already finalized.
func (tc *perItOrDescribeTestContext) recordTestSpan(id, kind, name, outcome string, startTime, finishTime time.Time) {
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	if tc.timingFinalized {
		return
	}
	tc.appendTestSpanUnlocked(id, kind, name, outcome, startTime, finishTime)
}

// recordCleanupStage runs one cleanup stage and records its span with the stage outcome.
// The span is pinned to the spec that started the stage, so a stage that returns after
// Ginkgo's timeout cannot land in the next spec's artifact.
func (tc *perItOrDescribeTestContext) recordCleanupStage(id, name string, run func() error) (operationErr error) {
	startedAt := time.Now()
	generation := tc.specGenerationNow()
	defer func() {
		tc.recordOperationFromGeneration(generation, id, "", name, startedAt, time.Now(), operationErr)
	}()
	return run()
}

// recordBestEffortCleanupStage runs a stage that reports no error, recording only its duration.
// Purge helpers log and suppress their failures, so an outcome here would be fabricated.
func (tc *perItOrDescribeTestContext) recordBestEffortCleanupStage(id, name string, run func()) {
	startedAt := time.Now()
	generation := tc.specGenerationNow()
	run()
	tc.recordStageFromGeneration(generation, id, "", name, "", startedAt, time.Now())
}

// specGenerationNow reads the current spec generation.
func (tc *perItOrDescribeTestContext) specGenerationNow() uint64 {
	tc.contextLock.RLock()
	defer tc.contextLock.RUnlock()
	return tc.specGeneration
}

// recordStageFromGeneration appends a span only while the spec that began it is still current.
func (tc *perItOrDescribeTestContext) recordStageFromGeneration(generation uint64, id, kind, name, outcome string, startTime, finishTime time.Time) {
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	if tc.timingFinalized || tc.specGeneration != generation {
		return
	}
	tc.appendTestSpanUnlocked(id, kind, name, outcome, startTime, finishTime)
}

// recordOperationFromGeneration appends a span only while the spec that began it is still current.
func (tc *perItOrDescribeTestContext) recordOperationFromGeneration(generation uint64, id, kind, name string, startTime, finishTime time.Time, operationErr error) {
	outcome := timing.OutcomeSucceeded
	if operationErr != nil {
		outcome = timing.OutcomeFailed
	}
	tc.recordStageFromGeneration(generation, id, kind, name, outcome, startTime, finishTime)
}

// appendTestSpanUnlocked stores one span; the caller holds contextLock.
func (tc *perItOrDescribeTestContext) appendTestSpanUnlocked(id, kind, name, outcome string, startTime, finishTime time.Time) {
	tc.timingMetadata.Steps = append(tc.timingMetadata.Steps, timing.StepTimingMetadata{
		ID:         id,
		Kind:       kind,
		Name:       name,
		Outcome:    outcome,
		StartedAt:  startTime.Format(time.RFC3339Nano),
		FinishedAt: finishTime.Format(time.RFC3339Nano),
	})
}

// RunTimingPhase records a cleanup stage even when Ginkgo interrupts its callback.
func (tc *perItOrDescribeTestContext) runTimingPhase(ctx context.Context, kind, name string, run func(context.Context)) {
	tc.contextLock.Lock()
	startedAt := time.Now().Format(time.RFC3339Nano)
	// Close interrupted phases, including their spans, before chaining the next one.
	for i := range tc.timingMetadata.Phases {
		if tc.timingMetadata.Phases[i].FinishedAt == "" {
			tc.timingMetadata.Phases[i].FinishedAt = startedAt
			tc.timingMetadata.Phases[i].Incomplete = true
			tc.finalizePhaseSpanUnlocked(i, startedAt, true)
		}
	}
	// Chain phases so the framework's own dispatch overhead is not reported as uncovered time.
	if len(tc.timingMetadata.Phases) > 0 {
		if previous := tc.timingMetadata.Phases[len(tc.timingMetadata.Phases)-1].FinishedAt; previous != "" {
			startedAt = previous
		}
	}
	index := len(tc.timingMetadata.Phases)
	tc.timingMetadata.Phases = append(tc.timingMetadata.Phases, timing.StepTimingMetadata{
		Kind:      kind,
		Name:      name,
		StartedAt: startedAt,
	})
	// The phase span exists from the start so a callback that never returns still leaves coverage.
	tc.timingMetadata.Steps = append(tc.timingMetadata.Steps, timing.StepTimingMetadata{
		Kind:      timing.KindTestStep,
		Name:      name,
		StartedAt: startedAt,
	})
	tc.phaseSpanIndexes = append(tc.phaseSpanIndexes, len(tc.timingMetadata.Steps)-1)
	tc.contextLock.Unlock()
	completed := false
	defer func() {
		tc.contextLock.Lock()
		defer tc.contextLock.Unlock()
		// A timed-out callback may return after the next stage or final serialization.
		if tc.timingFinalized || tc.timingMetadata.Phases[index].FinishedAt != "" {
			return
		}
		finishedAt := time.Now().Format(time.RFC3339Nano)
		incomplete := !completed || ctx.Err() != nil
		tc.timingMetadata.Phases[index].FinishedAt = finishedAt
		tc.timingMetadata.Phases[index].Incomplete = incomplete
		tc.finalizePhaseSpanUnlocked(index, finishedAt, incomplete)
	}()
	run(ctx)
	completed = true
}

// finalizePhaseSpanUnlocked closes the open span belonging to a phase.
func (tc *perItOrDescribeTestContext) finalizePhaseSpanUnlocked(phaseIndex int, finishedAt string, incomplete bool) {
	if phaseIndex >= 0 && phaseIndex < len(tc.phaseSpanIndexes) {
		if stepIndex := tc.phaseSpanIndexes[phaseIndex]; stepIndex >= 0 && stepIndex < len(tc.timingMetadata.Steps) {
			tc.closeTimingSpanUnlocked(stepIndex, finishedAt, incomplete)
			return
		}
	}
	// Fixtures that build a test context directly carry no index, so fall back to the phase start.
	startedAt := tc.timingMetadata.Phases[phaseIndex].StartedAt
	for i := range tc.timingMetadata.Steps {
		if tc.timingMetadata.Steps[i].FinishedAt == "" && tc.timingMetadata.Steps[i].StartedAt == startedAt {
			tc.closeTimingSpanUnlocked(i, finishedAt, incomplete)
			return
		}
	}
}

// closeTimingSpanUnlocked closes one recorded span and records whether it completed.
func (tc *perItOrDescribeTestContext) closeTimingSpanUnlocked(index int, finishedAt string, incomplete bool) {
	step := &tc.timingMetadata.Steps[index]
	if step.FinishedAt != "" {
		return
	}
	step.FinishedAt = finishedAt
	step.Incomplete = incomplete
	if incomplete {
		step.Outcome = ""
		return
	}
	step.Outcome = timing.OutcomeSucceeded
}

// trackVMRunCommandDeletion records a submitted VM run command until the inline delete confirms it.
func (tc *perItOrDescribeTestContext) trackVMRunCommandDeletion(client *armcompute.VirtualMachineRunCommandsClient, resourceGroup, vmName, runCommandName string) {
	tc.contextLock.Lock()
	tc.pendingVMRunCommandDeletions = append(tc.pendingVMRunCommandDeletions, vmRunCommandDeletion{
		RunCommandsClient: client,
		ResourceGroup:     resourceGroup,
		VMName:            vmName,
		RunCommandName:    runCommandName,
	})
	tc.contextLock.Unlock()
}

// untrackVMRunCommandDeletion removes a confirmed deletion from teardown tracking.
func (tc *perItOrDescribeTestContext) untrackVMRunCommandDeletion(runCommandName string) {
	tc.contextLock.Lock()
	for i := 0; i < len(tc.pendingVMRunCommandDeletions); i++ {
		if tc.pendingVMRunCommandDeletions[i].RunCommandName != runCommandName {
			continue
		}
		copy(tc.pendingVMRunCommandDeletions[i:], tc.pendingVMRunCommandDeletions[i+1:])
		tc.pendingVMRunCommandDeletions[len(tc.pendingVMRunCommandDeletions)-1] = vmRunCommandDeletion{}
		tc.pendingVMRunCommandDeletions = tc.pendingVMRunCommandDeletions[:len(tc.pendingVMRunCommandDeletions)-1]
		break
	}
	tc.contextLock.Unlock()
}

// drainPendingVMRunCommandDeletions is the teardown belt-and-braces pass: it deletes commands whose inline delete failed.
func (tc *perItOrDescribeTestContext) drainPendingVMRunCommandDeletions(ctx context.Context, budget time.Duration) error {
	tc.contextLock.Lock()
	pending := slices.Clone(tc.pendingVMRunCommandDeletions)
	tc.contextLock.Unlock()
	if len(pending) == 0 {
		return nil
	}
	drainCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var errs []error
	for _, d := range pending {
		delCtx, delCancel := context.WithTimeout(drainCtx, 30*time.Second)
		poller, err := d.RunCommandsClient.BeginDelete(delCtx, d.ResourceGroup, d.VMName, d.RunCommandName, nil)
		if err != nil {
			delCancel()
			if IsNotFoundError(err) {
				tc.untrackVMRunCommandDeletion(d.RunCommandName)
				continue
			}
			errs = append(errs, fmt.Errorf("delete pending VM run command %q on %q/%q: %w", d.RunCommandName, d.ResourceGroup, d.VMName, err))
			continue
		}
		_, err = poller.PollUntilDone(delCtx, nil)
		delCancel()
		if err != nil && !IsNotFoundError(err) {
			errs = append(errs, fmt.Errorf("wait for VM run command %q on %q/%q: %w", d.RunCommandName, d.ResourceGroup, d.VMName, err))
			continue
		}
		tc.untrackVMRunCommandDeletion(d.RunCommandName)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// resolvePendingVMRunCommandDeletions unblocks a retrying caller on the same VM: earlier submitted commands must be gone before another one starts.
// resolvePendingVMRunCommandDeletions best-effort waits for pending VM run command deletions so the next probe does not operate on a stale command.
func (tc *perItOrDescribeTestContext) resolvePendingVMRunCommandDeletions(ctx context.Context, resourceGroup, vmName string) error {
	tc.contextLock.Lock()
	pending := slices.Clone(tc.pendingVMRunCommandDeletions)
	tc.contextLock.Unlock()
	for _, d := range pending {
		if d.VMName != vmName || d.ResourceGroup != resourceGroup {
			continue
		}
		delCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		poller, err := d.RunCommandsClient.BeginDelete(delCtx, d.ResourceGroup, d.VMName, d.RunCommandName, nil)
		if err != nil {
			cancel()
			if IsNotFoundError(err) {
				tc.untrackVMRunCommandDeletion(d.RunCommandName)
				continue
			}
			return fmt.Errorf("resolving pending VM run command %q on VM %q: %w", d.RunCommandName, d.VMName, err)
		}
		_, err = poller.PollUntilDone(delCtx, nil)
		cancel()
		if err != nil && !IsNotFoundError(err) {
			return fmt.Errorf("deleting pending VM run command %q on VM %q: %w", d.RunCommandName, d.VMName, err)
		}
		tc.untrackVMRunCommandDeletion(d.RunCommandName)
	}
	return nil
}

// HarvestDeploymentOperations fetches ARM evidence while deployment resources still exist.
func (tc *perItOrDescribeTestContext) harvestDeploymentOperations(ctx context.Context) {
	startedAt := time.Now()
	defer func() {
		tc.recordTestSpan("", timing.KindTestStep, "Harvest deployment operations", "", startedAt, time.Now())
	}()
	tc.contextLock.RLock()
	deployments := slices.Clone(tc.knownDeployments)
	tc.contextLock.RUnlock()
	if len(deployments) == 0 {
		return
	}
	factory, err := tc.GetARMResourcesClientFactory(ctx)
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("Failed to get ARM resource client factory: %v", err))
	}
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("Failed to get subscription ID: %v", err))
	}
	creds, err := tc.perBinaryInvocationTestContext.getAzureCredentials()
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("Failed to get Azure credentials: %v", err))
	}
	operationsClient := factory.NewDeploymentOperationsClient()
	getOperationsClient := pipeline.NewCachedOperationsClientGetter(
		subscriptionID,
		operationsClient,
		creds,
		tc.ARMClientOptions(),
	)
	for _, info := range deployments {
		resourceGroupName, deploymentName := info.resourceGroupName, info.deploymentName
		ginkgo.GinkgoLogr.Info("Dumping deployment operations.", "deployment", deploymentName, "resourceGroup", resourceGroupName)
		operations, err := fetchOperationsFor(ctx, getOperationsClient, subscriptionID, resourceGroupName, deploymentName)
		if err != nil {
			ginkgo.GinkgoLogr.Error(err, "failed to fetch operations for deployment", "deployment", deploymentName, "resourceGroup", resourceGroupName)
			continue
		}
		tc.contextLock.Lock()
		tc.recordDeploymentOperationsUnlocked(resourceGroupName, deploymentName, operations)
		tc.contextLock.Unlock()
	}
}

// recordTestStepSpans attributes every ginkgo By step and the framework setup to the test-work phase.
func (tc *perItOrDescribeTestContext) recordTestStepSpans(report types.SpecReport) {
	tc.contextLock.RLock()
	phaseStart, startErr := time.Parse(time.RFC3339Nano, tc.timingMetadata.StartedAt)
	phaseEnd := report.StartTime.Add(report.RunTime)
	if len(tc.timingMetadata.Phases) > 0 {
		if encoded := tc.timingMetadata.Phases[0].FinishedAt; encoded != "" {
			if parsed, parseErr := time.Parse(time.RFC3339Nano, encoded); parseErr == nil {
				phaseEnd = parsed
			}
		}
	}
	tc.contextLock.RUnlock()
	if startErr != nil || !phaseEnd.After(phaseStart) {
		return
	}
	for _, span := range deriveTestStepSpans(report, phaseStart, phaseEnd) {
		// A derived step has no per-step result of its own, so its outcome stays unknown.
		tc.recordTestSpan("", timing.KindTestStep, span.name, "", span.startedAt, span.finishedAt)
	}
}

// finalizePhasesUnlocked closes every open phase and its span, and reports the latest phase end.
func (tc *perItOrDescribeTestContext) finalizePhasesUnlocked(finishedAt string) time.Time {
	latest := time.Time{}
	for i := range tc.timingMetadata.Phases {
		if tc.timingMetadata.Phases[i].FinishedAt == "" {
			tc.timingMetadata.Phases[i].FinishedAt = finishedAt
			tc.timingMetadata.Phases[i].Incomplete = true
			tc.finalizePhaseSpanUnlocked(i, finishedAt, true)
		}
		if parsed, err := time.Parse(time.RFC3339Nano, tc.timingMetadata.Phases[i].FinishedAt); err == nil && parsed.After(latest) {
			latest = parsed
		}
	}
	return latest
}

// recordFinalizeSpanUnlocked attributes the interval between the last phase end and serialization.
func (tc *perItOrDescribeTestContext) recordFinalizeSpanUnlocked(lastPhaseEnd, serializedAt time.Time) {
	if !serializedAt.After(lastPhaseEnd) {
		return
	}
	tc.timingMetadata.Steps = append(tc.timingMetadata.Steps, timing.StepTimingMetadata{
		Kind:       timing.KindTestStep,
		Name:       "Finalize timing metadata",
		StartedAt:  lastPhaseEnd.Format(time.RFC3339Nano),
		FinishedAt: serializedAt.Format(time.RFC3339Nano),
		Outcome:    timing.OutcomeSucceeded,
	})
}

// CommitTimingMetadata serializes the final lifecycle using only cached, local state.
func (tc *perItOrDescribeTestContext) commitTimingMetadata() {
	ginkgo.GinkgoLogr.Info("Committing final timing metadata.")
	report := ginkgo.CurrentSpecReport()
	tc.recordTestStepSpans(report)
	activeTestContext.CompareAndSwap(tc, nil)
	tc.contextLock.Lock()
	defer tc.contextLock.Unlock()
	tc.timingFinalized = true
	// Taken under the lock so a concurrent callback cannot close a phase after this instant.
	serializedAt := time.Now()
	finishedAt := serializedAt.Format(time.RFC3339Nano)
	lastPhaseEnd := tc.finalizePhasesUnlocked(finishedAt)
	tc.recordFinalizeSpanUnlocked(lastPhaseEnd, serializedAt)
	tc.timingMetadata.SubscriptionID = tc.subscriptionID
	tc.timingMetadata.FinishedAt = finishedAt
	tc.timingMetadata.Outcome = report.State.String()
	encoded, err := yaml.Marshal(tc.timingMetadata)
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "Failed to marshal timing metadata")
		return
	}

	encodedIdentifier, err := yaml.Marshal(tc.timingMetadata.Identifier)
	if err != nil {
		ginkgo.GinkgoLogr.Error(err, "Failed to marshal timing identifier")
		return
	}
	hash := sha256.New()
	hash.Write(encodedIdentifier)
	hashBytes := hash.Sum(nil)

	var outputData []byte
	var fileExtension string

	if tc.perBinaryInvocationTestContext.compressTimingMetadata {
		// Gzip the encoded data
		var gzipBuffer bytes.Buffer
		gzipWriter := gzip.NewWriter(&gzipBuffer)
		if _, err := gzipWriter.Write(encoded); err != nil {
			ginkgo.GinkgoLogr.Error(err, "Failed to gzip timing metadata")
			return
		}
		if err := gzipWriter.Close(); err != nil {
			ginkgo.GinkgoLogr.Error(err, "Failed to close gzip writer")
			return
		}
		outputData = gzipBuffer.Bytes()
		fileExtension = "yaml.gz"
	} else {
		outputData = encoded
		fileExtension = "yaml"
	}

	for _, dir := range []string{tc.perBinaryInvocationTestContext.sharedDir, filepath.Join(tc.perBinaryInvocationTestContext.artifactDir, "test-timing")} {
		output := filepath.Join(dir, fmt.Sprintf("timing-metadata-%s.%s", hex.EncodeToString(hashBytes), fileExtension))
		if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
			ginkgo.GinkgoLogr.Error(err, "Failed to create directory for timing metadata")
			continue
		}
		if err := os.WriteFile(output, outputData, 0644); err != nil {
			ginkgo.GinkgoLogr.Error(err, "Failed to write timing metadata")
			continue
		}

		ginkgo.GinkgoLogr.Info("Wrote timing metadata", "path", output)
	}
}
