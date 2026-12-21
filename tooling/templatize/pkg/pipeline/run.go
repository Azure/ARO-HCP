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

package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/yaml"

	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/topology"
	"github.com/Azure/ARO-Tools/pipelines/types"
	"github.com/Azure/ARO-Tools/tools/cmdutils"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	"github.com/Azure/ARO-HCP/tooling/templatize/bicep"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/junit"
)

var DefaultDeploymentTimeoutSeconds = 30 * 6

// defaultStepContextTimeout is the outer sanity timeout for a pipeline step when
// the step definition does not specify a type-specific override.
const defaultStepContextTimeout = 30 * time.Minute

// executionDetailsTimeout bounds how long we spend collecting ARM operations for a single step after it finished.
const executionDetailsTimeout = 2 * time.Minute

func compressTimingMetadata() bool {
	ret, _ := strconv.ParseBool(os.Getenv("COMPRESS_TIMING_METADATA"))
	return ret
}

type PipelineRunOptions struct {
	BaseRunOptions

	Step                  string
	Region                string
	Environment           string
	Stamp                 string
	SubsciptionLookupFunc SubscriptionLookup

	TopoDirLookupFunc TopoDirLookup
	Concurrency       int

	TimingOutputFile string
	JUnitOutputFile  string

	AbortIfRegionalExist bool
	RegionRGNames        []string // Specific RG names to check for concurrent execution prevention

	StampConfigs   map[graph.Stamp]configtypes.Configuration
	StampPipelines map[graph.Stamp]map[string]*types.Pipeline
}

type BaseRunOptions struct {
	Cloud                    string
	Configuration            configtypes.Configuration
	NoPersist                bool
	DeploymentTimeoutSeconds int
	StepCacheDir             string
	BicepClient              *bicep.LSPClient

	// ResourceGroupTags are set in full on resource groups this run creates;
	// on pre-existing groups they only replace keys already present, so
	// shared groups never gain a run-scoped tag.
	ResourceGroupTags map[string]string

	SkipBicepparamValidation bool

	// SubscriptionIdToAzureConfigDirectory maps a subscription ID to a logged-in Azure CLI config
	// directory. These are read-only templates: each Shell step runs against its own private copy.
	SubscriptionIdToAzureConfigDirectory map[string]string
}

type StepRunOptions struct {
	BaseRunOptions
	PipelineDirectory string
	RetryAttempt      int // 0 for first attempt, >0 for retries
	Environment       string
	Stamp             string
}

type Output interface {
	GetValue(key string) (*OutPutValue, error)
}

type OutPutValue struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type ArmOutput map[string]any

func (o ArmOutput) GetValue(key string) (*OutPutValue, error) {
	if v, ok := o[key]; ok {
		if innerValue, innerConversionOk := v.(map[string]any); innerConversionOk {
			returnValue := OutPutValue{
				Type:  innerValue["type"].(string),
				Value: innerValue["value"],
			}
			return &returnValue, nil
		}
	}
	return nil, fmt.Errorf("key %q not found", key)
}

type ShellOutput string

func (o ShellOutput) GetValue(_ string) (*OutPutValue, error) {
	return &OutPutValue{
		Type:  "string",
		Value: string(o),
	}, nil
}

// Outputs stores output values indexed by service group, resource group and step name.
type Outputs map[string]map[string]map[string]Output

type Executor func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error)
type DetailsProducer func(ctx context.Context) (*ExecutionDetails, error)

type ExecutionState struct {
	*sync.RWMutex

	Executed     sets.Set[graph.Identifier]
	Queued       sets.Set[graph.Identifier]
	outputs      Outputs
	stampOutputs map[graph.Stamp]Outputs

	Timing  map[graph.Identifier]*ExecutionInfo
	Details map[graph.Identifier]*ExecutionDetails
	Logging map[graph.Identifier][]byte
}

func NewExecutionState() *ExecutionState {
	return &ExecutionState{
		RWMutex:      &sync.RWMutex{},
		Executed:     sets.Set[graph.Identifier]{},
		Queued:       sets.Set[graph.Identifier]{},
		Timing:       make(map[graph.Identifier]*ExecutionInfo),
		Details:      make(map[graph.Identifier]*ExecutionDetails),
		Logging:      make(map[graph.Identifier][]byte),
		outputs:      make(Outputs),
		stampOutputs: make(map[graph.Stamp]Outputs),
	}
}

// RecordOutput stores step output in the correct layer.
// Stamped nodes write to stampOutputs[stamp], unstamped to outputs.
// Caller must hold state.Lock() (write lock).
func (s *ExecutionState) RecordOutput(node graph.Identifier, output Output) {
	target := s.outputs
	if node.Stamp.IsSet() {
		if s.stampOutputs[node.Stamp] == nil {
			s.stampOutputs[node.Stamp] = Outputs{}
		}
		target = s.stampOutputs[node.Stamp]
	}

	if target[node.ServiceGroup] == nil {
		target[node.ServiceGroup] = map[string]map[string]Output{}
	}
	if target[node.ServiceGroup][node.ResourceGroup] == nil {
		target[node.ServiceGroup][node.ResourceGroup] = map[string]Output{}
	}
	target[node.ServiceGroup][node.ResourceGroup][node.Step] = output
}

// GetOutputs returns a snapshot of outputs for the given stamp.
// For stamped nodes, the stamp layer is merged over the base layer (stamp wins on conflict).
// During concurrent execution, caller must hold state.RLock() or state.Lock().
func (s *ExecutionState) GetOutputs(stamp graph.Stamp) Outputs {
	merged := Outputs{}
	for sg, rgMap := range s.outputs {
		merged[sg] = map[string]map[string]Output{}
		for rg, stepMap := range rgMap {
			merged[sg][rg] = map[string]Output{}
			maps.Copy(merged[sg][rg], stepMap)
		}
	}
	if !stamp.IsSet() {
		return merged
	}
	if stampOutputs, ok := s.stampOutputs[stamp]; ok {
		for sg, rgMap := range stampOutputs {
			if merged[sg] == nil {
				merged[sg] = map[string]map[string]Output{}
			}
			for rg, stepMap := range rgMap {
				if merged[sg][rg] == nil {
					merged[sg][rg] = map[string]Output{}
				}
				maps.Copy(merged[sg][rg], stepMap)
			}
		}
	}
	return merged
}

type ExecutionInfo struct {
	QueuedAt   string `json:"queuedAt"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	Preempted  bool   `json:"preempted"`
	RunCount   int    `json:"runCount"`
	State      string `json:"state"`
}
type NodeInfo struct {
	Identifier Identifier        `json:"identifier"`
	Info       ExecutionInfo     `json:"info"`
	Details    *ExecutionDetails `json:"details,omitempty"`
}

type ExecutionDetails struct {
	ARM *ARMExecutionDetails `json:"arm,omitempty"`
}

type ARMExecutionDetails struct {
	Operations []Operation `json:"operations,omitempty"`
}

type Identifier struct {
	ServiceGroup  string `json:"serviceGroup"`
	ResourceGroup string `json:"resourceGroup"`
	Step          string `json:"step"`
}

func (i Identifier) String() string {
	return fmt.Sprintf("%s/%s/%s", i.ServiceGroup, i.ResourceGroup, i.Step)
}

// precheckResourceGroups checks if any target resource groups already exist.
// If abortOnExisting is true and any target RG exists, returns an error.
// This is used to prevent concurrent executions from interfering with each other.
func precheckResourceGroups(ctx context.Context, logger logr.Logger, executionGraph *graph.Graph, subscriptionLookup SubscriptionLookup, abortOnExisting bool, regionRGNames []string) error {
	if !abortOnExisting || len(regionRGNames) == 0 {
		return nil
	}

	logger.Info("Running resource group existence precheck", "targetRGs", regionRGNames)

	cred, err := cmdutils.GetAzureTokenCredentials()
	if err != nil {
		return fmt.Errorf("failed to get credentials for precheck: %w", err)
	}

	// Build a set of target RG names for quick lookup
	targetRGs := sets.New[string](regionRGNames...)

	existingRGs := []string{}

	for rgName, resourceGroup := range executionGraph.ResourceGroups {
		// Only check resource groups that are in our target list
		if !targetRGs.Has(resourceGroup.ResourceGroup) {
			logger.V(4).Info("Skipping resource group precheck (not a target RG)",
				"logicalName", rgName,
				"resourceGroup", resourceGroup.ResourceGroup)
			continue
		}

		subscriptionID, err := subscriptionLookup(ctx, resourceGroup.Subscription)
		if err != nil {
			return fmt.Errorf("failed to lookup subscription ID for %q: %w",
				resourceGroup.Subscription, err)
		}

		rgClient, err := armresources.NewResourceGroupsClient(subscriptionID, cred, nil)
		if err != nil {
			return fmt.Errorf("failed to create resource group client: %w", err)
		}

		_, err = rgClient.Get(ctx, resourceGroup.ResourceGroup, nil)
		if err == nil {
			logger.Info("Detected existing resource group",
				"logicalName", rgName,
				"resourceGroup", resourceGroup.ResourceGroup,
				"subscription", resourceGroup.Subscription)
			existingRGs = append(existingRGs, resourceGroup.ResourceGroup)
		}
	}

	if len(existingRGs) > 0 {
		return fmt.Errorf("aborting deployment: detected %d existing resource group(s) "+
			"(possible concurrent execution): %v", len(existingRGs), existingRGs)
	}

	logger.Info("Resource group precheck passed: no existing resource groups detected")
	return nil
}

func RunPipeline(service *topology.Service, pipeline *types.Pipeline, ctx context.Context, options *PipelineRunOptions, executor Executor) (*ExecutionState, error) {
	logger, err := logr.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	if options.TopoDirLookupFunc == nil {
		return nil, errors.New("TopoDirLookupFunc is required in PipelineRunOptions")
	}

	// Execute build step if defined
	if pipeline.BuildStep != nil {
		topologyDir, err := options.TopoDirLookupFunc(service.ServiceGroup)
		if err != nil {
			return nil, fmt.Errorf("failed to get topology dir for %s: %w", service.ServiceGroup, err)
		}
		pipelineDir := filepath.Join(topologyDir, filepath.Dir(service.PipelinePath))
		logger.Info("Running build step.", "serviceGroup", service.ServiceGroup, "directory", pipelineDir)
		if err := runBuildStep(ctx, *pipeline.BuildStep, service.ServiceGroup, pipelineDir); err != nil {
			return nil, fmt.Errorf("build step execution failed for %s: %w", service.ServiceGroup, err)
		}
	}

	logger.Info("Generating execution graph.")
	executionGraph, err := graph.ForPipeline(service, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to generate execution graph: %w", err)
	}

	if err := precheckResourceGroups(ctx, logger, executionGraph,
		options.SubsciptionLookupFunc, options.AbortIfRegionalExist, options.RegionRGNames); err != nil {
		return nil, err
	}

	return runGraph(ctx, logger, executionGraph, options, executor)
}

func RunStampedPipeline(service *topology.Service, pipeline *types.Pipeline, ctx context.Context, options *PipelineRunOptions, executor Executor) (*ExecutionState, error) {
	logger, err := logr.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	if options.TopoDirLookupFunc == nil {
		return nil, errors.New("TopoDirLookupFunc is required in PipelineRunOptions")
	}

	// Execute build step if defined
	if pipeline.BuildStep != nil {
		topologyDir, err := options.TopoDirLookupFunc(service.ServiceGroup)
		if err != nil {
			return nil, fmt.Errorf("failed to get topology dir for %s: %w", service.ServiceGroup, err)
		}
		pipelineDir := filepath.Join(topologyDir, filepath.Dir(service.PipelinePath))
		logger.Info("Running build step.", "serviceGroup", service.ServiceGroup, "directory", pipelineDir)
		if err := runBuildStep(ctx, *pipeline.BuildStep, service.ServiceGroup, pipelineDir); err != nil {
			return nil, fmt.Errorf("build step execution failed for %s: %w", service.ServiceGroup, err)
		}
	}

	logger.Info("Generating stamped execution graph.")
	executionGraph, err := graph.ForStampedPipeline(service, options.StampPipelines)
	if err != nil {
		return nil, fmt.Errorf("failed to generate stamped execution graph: %w", err)
	}

	executor = stampConfigExecutor(options.StampConfigs, executor)

	if err := precheckResourceGroups(ctx, logger, executionGraph,
		options.SubsciptionLookupFunc, options.AbortIfRegionalExist, options.RegionRGNames); err != nil {
		return nil, err
	}

	return runGraph(ctx, logger, executionGraph, options, executor)
}

func RunEntrypoint(topo *topology.CombinedTopology, entrypoint *topology.Entrypoint, pipelines map[string]*types.Pipeline, ctx context.Context, options *PipelineRunOptions, executor Executor) (*ExecutionState, error) {
	logger, err := logr.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	if options.TopoDirLookupFunc == nil {
		return nil, errors.New("TopoDirLookupFunc is required in PipelineRunOptions")
	}

	// Execute build steps for all pipelines in the service tree
	service, err := topo.Lookup(entrypoint.Identifier)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup service group %s: %w", entrypoint.Identifier, err)
	}
	if err := runBuildStepsForService(ctx, service, options.TopoDirLookupFunc, pipelines); err != nil {
		return nil, err
	}

	logger.Info("Generating stamped execution graph.")
	executionGraph, err := graph.ForStampedEntrypoints(&topo.Topology, []*topology.Entrypoint{entrypoint}, options.StampPipelines)
	if err != nil {
		return nil, fmt.Errorf("failed to generate stamped execution graph: %w", err)
	}

	// Stamps execute concurrently; execution order is still enforced by the graph’s dependency edges (including unstamped parents).
	executor = stampConfigExecutor(options.StampConfigs, executor)

	if err := precheckResourceGroups(ctx, logger, executionGraph,
		options.SubsciptionLookupFunc, options.AbortIfRegionalExist, options.RegionRGNames); err != nil {
		return nil, err
	}

	return runGraph(ctx, logger, executionGraph, options, executor)
}

// runBuildStepsForService recursively executes build steps for all pipelines in the service tree.
func runBuildStepsForService(ctx context.Context, service *topology.Service, topoDirLookup TopoDirLookup, pipelines map[string]*types.Pipeline) error {
	logger := logr.FromContextOrDiscard(ctx)
	pipe, ok := pipelines[service.ServiceGroup]
	if ok && pipe.BuildStep != nil {
		topologyDir, err := topoDirLookup(service.ServiceGroup)
		if err != nil {
			return fmt.Errorf("failed to get topology dir for service group %s: %w", service.ServiceGroup, err)
		}
		pipelineDir := filepath.Join(topologyDir, filepath.Dir(service.PipelinePath))
		logger.Info("Running build step.", "serviceGroup", service.ServiceGroup, "directory", pipelineDir)
		if err := runBuildStep(ctx, *pipe.BuildStep, service.ServiceGroup, pipelineDir); err != nil {
			return fmt.Errorf("build step execution failed for %s: %w", service.ServiceGroup, err)
		}
	}

	for _, child := range service.Children {
		if err := runBuildStepsForService(ctx, &child, topoDirLookup, pipelines); err != nil {
			return err
		}
	}
	return nil
}

// runBuildStep executes a single build step command.
func runBuildStep(ctx context.Context, buildStep types.BuildStep, serviceGroup, workingDirectory string) error {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, buildStep.Command, buildStep.Args...)
	cmd.Dir = workingDirectory
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to execute build step '%s %s' for %s in directory '%s': %w\nstdout: %s\nstderr: %s",
			buildStep.Command, strings.Join(buildStep.Args, " "), serviceGroup, workingDirectory, err, stdout.String(), stderr.String())
	}

	return nil
}

type stepFailureCancellation struct {
	step graph.Identifier
}

func (c *stepFailureCancellation) Error() string {
	return fmt.Sprintf("step %s failed", c.step)
}

func runGraph(ctx context.Context, logger logr.Logger, executionGraph *graph.Graph, options *PipelineRunOptions, executor Executor) (*ExecutionState, error) {
	if options.StepCacheDir != "" {
		if err := os.MkdirAll(options.StepCacheDir, 0755); err != nil {
			return nil, err
		}
	}

	state := NewExecutionState()

	if options.TimingOutputFile != "" {
		if err := os.MkdirAll(filepath.Dir(options.TimingOutputFile), 0755); err != nil {
			return nil, fmt.Errorf("failed to create timing output dir: %w", err)
		}
		defer func() {
			state.RLock()
			timing := state.Timing
			details := state.Details
			state.RUnlock()
			var times []NodeInfo
			for id, info := range timing {
				times = append(times, NodeInfo{
					Identifier: Identifier{
						ServiceGroup:  id.ServiceGroup,
						ResourceGroup: id.ResourceGroup,
						Step:          id.Step,
					},
					Info:    *info,
					Details: details[id],
				})
			}
			encodedTiming, err := yaml.Marshal(times)
			if err != nil {
				logger.Error(err, "error marshalling timing")
			}

			var outputData []byte
			outputFile := options.TimingOutputFile
			compressed := compressTimingMetadata()

			if compressed {
				// Gzip the encoded data
				var gzipBuffer bytes.Buffer
				gzipWriter := gzip.NewWriter(&gzipBuffer)
				if _, err := gzipWriter.Write(encodedTiming); err != nil {
					logger.Error(err, "Failed to gzip timing metadata")
					return
				}
				if err := gzipWriter.Close(); err != nil {
					logger.Error(err, "Failed to close gzip writer")
					return
				}
				outputData = gzipBuffer.Bytes()
				// Change file extension to .yaml.gz if not already
				if strings.HasSuffix(outputFile, ".yaml") {
					outputFile = outputFile + ".gz"
				}
			} else {
				outputData = encodedTiming
			}

			logger.Info("Writing timing report.", "file", outputFile, "size", len(outputData), "compressed", compressed)
			if err := os.WriteFile(outputFile, outputData, 0644); err != nil {
				logger.Error(err, "error writing timing")
			}
		}()
	}

	if options.JUnitOutputFile != "" {
		if err := os.MkdirAll(filepath.Dir(options.JUnitOutputFile), 0755); err != nil {
			return nil, fmt.Errorf("failed to create jUnit output dir: %w", err)
		}
		suiteStart := time.Now()
		defer func() {
			suiteEnd := time.Now()
			state.RLock()
			timing := state.Timing
			logging := state.Logging
			state.RUnlock()
			suites := &junit.TestSuites{
				Suites: []*junit.TestSuite{
					{
						Name: "templatize-pipeline",
					},
				},
			}
			suite := suites.Suites[0]
			for id, info := range timing {
				thisLogger := logger.WithValues("id", id.String())
				// Skip steps that were never started or finished (empty timestamps).
				// This typically happens when a step was queued but not executed due to
				// earlier failures or context cancellation. Without this check, time.Parse()
				// would fail with: parsing time "" as "2006-01-02T15:04:05Z07:00": cannot parse "" as "2006"
				if info.StartedAt == "" || info.FinishedAt == "" {
					thisLogger.Info("Skipping JUnit report entry for step that was not executed",
						"state", info.State, "preempted", info.Preempted,
						"startedAt", info.StartedAt, "finishedAt", info.FinishedAt)
					continue
				}
				startedAt, err := time.Parse(time.RFC3339, info.StartedAt)
				if err != nil {
					thisLogger.Error(err, "error parsing started at")
					continue
				}
				finishedAt, err := time.Parse(time.RFC3339, info.FinishedAt)
				if err != nil {
					thisLogger.Error(err, "error parsing finished at")
					continue
				}

				testCase := &junit.TestCase{
					Name:      fmt.Sprintf("Run pipeline step %s", id.String()),
					Timestamp: startedAt.UTC().Format(time.RFC3339),
					Duration:  finishedAt.Sub(startedAt).Seconds(),
				}
				if info.State == "failed" {
					log := string(logging[id])
					if info.Preempted {
						testCase.SkipMessage = &junit.SkipMessage{Message: log}
					} else {
						testCase.FailureOutput = &junit.FailureOutput{Output: string(logging[id])}
					}
				}

				for _, test := range []*junit.TestCase{testCase} {
					switch {
					case test.FailureOutput != nil:
						suite.NumFailed++
					case test.SkipMessage != nil:
						suite.NumSkipped++
					}
					suite.NumTests++
					suite.TestCases = append(suite.TestCases, test)
				}
			}
			suite.Duration = suiteEnd.Sub(suiteStart).Seconds()

			logger.Info("Writing jUnit report.", "file", options.JUnitOutputFile)
			if err := junit.Write(options.JUnitOutputFile, suites); err != nil {
				logger.Error(err, "error writing jUnit")
			}
		}()
	}

	state.Lock()
	for _, node := range executionGraph.Nodes {
		state.Timing[node.Identifier] = &ExecutionInfo{}
	}
	state.Unlock()

	queue := make(chan graph.Identifier, len(executionGraph.Nodes))
	checkForStepsToExecute := make(chan struct{}, len(executionGraph.Nodes))
	errs := make(chan error, len(executionGraph.Nodes))
	producerWg := &sync.WaitGroup{}
	producerWg.Add(1)
	// producer routine checks to see if we can queue more steps when we finish executing one
	go func() {
		defer utilruntime.HandleCrash()
		thisLogger := logger.WithValues("routine", "producer")
		defer func() {
			close(queue)
			producerWg.Done()
			thisLogger.V(4).Info("Producer thread shutting down.")
		}()
		for {
			select {
			case _, open := <-checkForStepsToExecute:
				if !open {
					thisLogger.V(4).Info("Done channel closed.")
					return
				}
				thisLogger.V(4).Info("Processing queue after step finished executing.")
				state.RLock()
				for _, node := range executionGraph.Nodes {
					if state.Queued.Has(node.Identifier) {
						continue
					}
					if state.Executed.HasAll(node.Parents...) {
						thisLogger.V(4).Info("Queueing step to run.", "serviceGroup", node.ServiceGroup, "resourceGroup", node.ResourceGroup, "step", node.Step)
						state.Queued.Insert(node.Identifier)
						state.Timing[node.Identifier].QueuedAt = time.Now().Format(time.RFC3339)
						queue <- node.Identifier
					}
				}
				thisLogger.V(4).Info("Execution status.", "nodes", len(executionGraph.Nodes), "queued", len(state.Queued), "executed", len(state.Executed))
				if len(state.Queued) == len(executionGraph.Nodes) {
					thisLogger.V(4).Info("Queued all nodes.")
					state.RUnlock()
					return
				}
				state.RUnlock()
			case <-ctx.Done():
				thisLogger.V(4).Info("Context cancelled.")
				return
			}
		}
	}()
	// consumer routines pop steps off the execution queue and signal that they finished
	// consumers have a couple different conditions on which they'll exit:
	// - if the producer has finished queueing, and consumers hit the end of the queue
	// - if any consumer hits an error, the context is cancelled
	// - if the parent context is cancelled
	consumerWg := &sync.WaitGroup{}
	consumerCtx, consumerCancel := context.WithCancelCause(ctx)
	defer consumerCancel(nil)
	cancelForStepFailure := func(step graph.Identifier, err error) {
		// Report the original error before waking the steps this failure preempts.
		errs <- err
		consumerCancel(&stepFailureCancellation{step: step})
	}
	maxConcurrency := options.Concurrency
	if maxConcurrency == 0 {
		maxConcurrency = runtime.NumCPU()
	}
	for i := 0; i < maxConcurrency; i++ {
		consumerWg.Add(1)
		go func() {
			defer utilruntime.HandleCrash()
			thisLogger := logger.WithValues("routine", fmt.Sprintf("consumer-%d", i))
			defer func() {
				consumerWg.Done()
				thisLogger.V(4).Info("Consumer thread shutting down.")
			}()
			for {
				select {
				case step, open := <-queue:
					if !open {
						thisLogger.V(4).Info("Queue channel closed.")
						return
					}
					originalSink := thisLogger.GetSink()
					stepLogs := &lockedBuffer{}
					stepHandler := logr.FromSlogHandler(slog.NewTextHandler(stepLogs, &slog.HandlerOptions{}))
					sink := multiSink{sinks: []logr.LogSink{originalSink, stepHandler.GetSink()}}
					stepLogger := thisLogger.WithSink(&sink).WithValues("serviceGroup", step.ServiceGroup, "resourceGroup", step.ResourceGroup, "step", step.Step)
					if step.Stamp.IsSet() {
						stepLogger = stepLogger.WithValues("stamp", step.Stamp.String())
					}
					stepLogger.V(4).Info("Executing step.")
					state.Lock()
					state.Timing[step].StartedAt = time.Now().Format(time.RFC3339)
					state.Unlock()
					stepDef, stepExists := executionGraph.GetStep(step)
					if !stepExists {
						cancelForStepFailure(step, fmt.Errorf("could not find step definition for %v", step))
						return
					}
					stepTimeoutDuration, stepTimeoutErr := stepOuterTimeout(stepDef)
					if stepTimeoutErr != nil {
						cancelForStepFailure(step, fmt.Errorf("step %v: %w", step, stepTimeoutErr))
						return
					}
					stepTimeoutCause := errors.New("exceeded the single-step timeout for sanity")
					if stepTimeoutDuration != defaultStepContextTimeout {
						stepTimeoutCause = fmt.Errorf("exceeded the step timeout of %s (including retries)", stepTimeoutDuration)
					}
					stepCtx, stepCtxCancel := context.WithTimeoutCause(consumerCtx, stepTimeoutDuration, stepTimeoutCause)
					details, runCount, err := executeNode(stepLogger, executor, executionGraph, step, stepCtx, options, state)
					// Capture the step's first cancellation cause before cleaning up its context.
					cause, cancelledByStep := context.Cause(stepCtx).(*stepFailureCancellation)
					preempted := consumerCtx.Err() != nil
					stepCtxCancel()
					// A cause inherited from the caller does not belong to this run.
					if err != nil && cancelledByStep && context.Cause(ctx) != cause {
						if err == cause {
							// Cancellation during a retry delay already returns the cause.
							err = fmt.Errorf("run cancelled: %w", err)
						} else {
							err = fmt.Errorf("%w (run cancelled: %v)", err, cause)
						}
					}
					if details != nil {
						consumerWg.Add(1)
						go func(step graph.Identifier, logger logr.Logger, stepFailed bool) {
							defer utilruntime.HandleCrash()
							defer consumerWg.Done()
							logger.V(4).Info("Fetching execution details.")
							// Derived from the outer ctx, not consumerCtx: a failing step cancels consumerCtx, which
							// would cancel the very ARM calls that explain the failure. The outer ctx is only cancelled
							// by the caller (e.g. SIGINT/SIGTERM), which we do want to honor.
							detailsCtx, cancel := context.WithTimeout(logr.NewContext(ctx, logger), executionDetailsTimeout)
							defer cancel()
							d, err := details(detailsCtx)
							if err != nil {
								logger.Error(err, "error fetching execution details")
							}
							if stepFailed {
								// An operation can fail even when the deployment succeeds overall.
								logFailedARMOperations(logger, d)
							}
							logger.V(4).Info("Finished fetching execution details.")
							state.Lock()
							state.Details[step] = d
							// The consumer snapshotted the step log before we finished; refresh it so that the
							// diagnostics (and their errors) end up in the JUnit output.
							state.Logging[step] = stepLogs.Snapshot()
							state.Unlock()
						}(step, stepLogger, err != nil)
					}
					if err != nil {
						stepLogger.V(4).Error(err, "Step errored.")
					} else {
						stepLogger.V(4).Info("Finished step.")
					}
					state.Lock()
					state.Logging[step] = stepLogs.Snapshot()
					state.Timing[step].FinishedAt = time.Now().Format(time.RFC3339)
					state.Timing[step].RunCount = runCount
					if preempted {
						state.Timing[step].Preempted = true
					}
					s := "succeeded"
					if err != nil {
						s = "failed"
					}
					state.Timing[step].State = s
					state.Unlock()
					if err != nil {
						cancelForStepFailure(step, err)
						return
					}
					checkForStepsToExecute <- struct{}{}
				case <-consumerCtx.Done():
					thisLogger.V(4).Info("Context cancelled.")
					return
				}
			}
		}()
	}

	// bootstrap the process with a signal to queue
	checkForStepsToExecute <- struct{}{}

	logger.V(4).Info("Waiting for consumers to finish.")
	consumerWg.Wait()

	close(checkForStepsToExecute)
	close(errs)

	logger.V(4).Info("Waiting for execution to finish.")
	producerWg.Wait()
	logger.V(4).Info("Execution finished.")
	var executionErrors []error
	for err := range errs {
		if err != nil {
			executionErrors = append(executionErrors, err)
		}
	}
	if len(executionErrors) > 0 {
		return nil, fmt.Errorf("errors occurred during execution: %v", executionErrors)
	}
	return state, nil
}

func stampConfigExecutor(
	stampConfigs map[graph.Stamp]configtypes.Configuration,
	baseExecutor Executor,
) Executor {
	return func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		if id.Stamp.IsSet() {
			cfg, ok := stampConfigs[id.Stamp]
			if !ok {
				return nil, nil, fmt.Errorf("no configuration for stamp %q", id.Stamp)
			}
			stampOpts := *options
			stampOpts.Configuration = cfg
			stampOpts.Stamp = id.Stamp.String()
			return baseExecutor(id, s, ctx, executionTarget, &stampOpts, state)
		}
		return baseExecutor(id, s, ctx, executionTarget, options, state)
	}
}

// waitForRetry waits for the specified duration, respecting context cancellation.
// If the timer fires normally, it returns nil. If the context is cancelled first,
// it stops and drains the timer, then returns context.Cause(ctx) to preserve the
// cancellation reason (e.g., a configured step timeout).
func waitForRetry(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	select {
	case <-timer.C:
		// Timer fired normally, retry delay complete
		return nil
	case <-ctx.Done():
		// Context cancelled before timer fired, stop and drain the timer
		if !timer.Stop() {
			// Timer just fired (race condition), drain it
			<-timer.C
		}
		return context.Cause(ctx)
	}
}

func executeNode(logger logr.Logger, executor Executor, graphCtx *graph.Graph, node graph.Identifier, ctx context.Context, options *PipelineRunOptions, state *ExecutionState) (DetailsProducer, int, error) {
	state.RLock()
	alreadyDone := state.Executed.Has(node)
	state.RUnlock()
	if alreadyDone {
		logger.V(4).Info("Skipping execution, as it has already happened.")
		// our graph may converge, where many children need one parent - no need to re-execute then
		return nil, 0, nil
	}

	resourceGroup, exists := graphCtx.ResourceGroups[node.ResourceGroupKey()]
	if !exists {
		return nil, 0, fmt.Errorf("could not find resource group for node %s", node)
	}

	step, exists := graphCtx.GetStep(node)
	if !exists {
		return nil, 0, fmt.Errorf("could not find step %s", node)
	}

	subscriptionID, err := options.SubsciptionLookupFunc(ctx, resourceGroup.Subscription)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to lookup subscription ID for %q: %w", resourceGroup.Subscription, err)
	}
	target := &executionTargetImpl{
		subscriptionName: resourceGroup.Subscription,
		subscriptionID:   subscriptionID,
		region:           options.Region,
		resourceGroup:    resourceGroup.ResourceGroup,
	}

	var output Output
	var details DetailsProducer
	var stepRunErr error
	var runCount = 0
	if options.Step != "" && step.StepName() != options.Step {
		// skip steps that don't match the specified step name
		output = nil
		stepRunErr = nil
	} else {
		var pipelineDirectory string
		topoDir, err := options.TopoDirLookupFunc(node.ServiceGroup)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to get topology dir for %s: %w", node.ServiceGroup, err)
		}
		pipelineDirectory = filepath.Join(topoDir, filepath.Dir(graphCtx.Services[node.ServiceGroup].PipelinePath))
		for shouldExecuteStep(step, runCount) {
			stepTimeoutDuration, stepTimeoutErr := stepAttemptTimeout(step)
			if stepTimeoutErr != nil {
				return nil, 0, fmt.Errorf("step %s: %w", step.StepName(), stepTimeoutErr)
			}
			stepTimeoutCause := errors.New("exceeded the single-step timeout for sanity")
			if stepTimeoutDuration != defaultStepContextTimeout {
				stepTimeoutCause = fmt.Errorf("exceeded the step timeout of %s", stepTimeoutDuration)
			}
			attemptCtx, attemptCancel := context.WithTimeoutCause(ctx, stepTimeoutDuration, stepTimeoutCause)
			output, details, stepRunErr = executor(node, step, logr.NewContext(attemptCtx, logger), target, &StepRunOptions{
				BaseRunOptions:    options.BaseRunOptions,
				PipelineDirectory: pipelineDirectory,
				RetryAttempt:      runCount,
				Environment:       options.Environment,
				Stamp:             options.Stamp,
			}, state)
			attemptCancel()
			runCount++
			// Checked first so a step without retries never reaches shouldExecuteStep, which
			// would dereference them. The wait applies only when another attempt follows: after
			// the final one a backoff would only delay the failure and could replace the step's
			// error with a context-deadline error the outer step budget did not allocate for.
			retryMatched := shouldRetryError(step, stepRunErr)
			if retryMatched && shouldExecuteStep(step, runCount) {
				// The logger already carries serviceGroup/resourceGroup/step from the consumer;
				// logr appends duplicate keys rather than deduplicating them.
				logger.Info("Retrying step", "error", stepErrorForReporting(step, stepRunErr, subscriptionID).Error())
				duration, err := time.ParseDuration(step.AutomatedRetries().DurationBetweenRetries)
				if err != nil {
					return nil, 0, fmt.Errorf("failed to parse duration between retries: %w", err)
				}
				if err := waitForRetry(ctx, duration); err != nil {
					return details, runCount, err
				}
				continue
			}
			if stepRunErr != nil {
				logStepNotRetried(logger, step, retryMatched, runCount, subscriptionID)
			}
			break
		}
	}
	if stepRunErr != nil {
		stepRunErr = stepErrorForReporting(step, stepRunErr, subscriptionID)
		if node.Stamp.IsSet() {
			return details, runCount, fmt.Errorf("stamp %s: %w", node.Stamp, stepRunErr)
		}
		return details, runCount, stepRunErr
	}

	state.Lock()
	if output != nil {
		logger.V(4).Info("Recording step output.")
		state.RecordOutput(node, output)
	}
	state.Executed.Insert(node)
	state.Unlock()
	return details, runCount, nil
}

// declaredStepTimeout returns the timeout declared on the step definition for
// step types whose executor enforces it (the Helm rollout wait, the Istio
// upgrade operation, and the ARMStack delete). It returns 0 when the step type
// has no enforced timeout or the timeout is unset.
func declaredStepTimeout(step types.Step) (time.Duration, error) {
	var timeout, kind string
	switch s := step.(type) {
	case *types.HelmStep:
		timeout, kind = s.Timeout, "helm"
	case *types.IstioUpgradeStep:
		timeout, kind = s.Timeout, "istio upgrade"
	case *types.ARMStackStep:
		if !s.IsDelete() {
			return 0, nil
		}
		timeout, kind = s.Timeout, "ARM stack delete"
	default:
		return 0, nil
	}
	if timeout == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(timeout)
	if err != nil {
		return 0, fmt.Errorf("failed to parse %s step timeout %q: %w", kind, timeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s step timeout must be positive, got %q", kind, timeout)
	}
	return d, nil
}

// stepAttemptTimeout is the context budget for a single attempt of a step.
// A declared timeout above the flat sanity timeout wins; anything else keeps
// the sanity timeout. The Helm deployer grants the declared timeout to each
// wait operation separately (the rollout wait and every hook get the full
// budget), so a single attempt can legitimately span several multiples of the
// declared timeout and must not shrink below the old flat cap.
func stepAttemptTimeout(step types.Step) (time.Duration, error) {
	declared, err := declaredStepTimeout(step)
	if err != nil {
		return 0, err
	}
	if declared > defaultStepContextTimeout {
		return declared, nil
	}
	return defaultStepContextTimeout, nil
}

// stepOuterTimeout is the context budget for an entire step execution,
// including automated retries and the backoffs between them. Sizing the outer
// budget for a single attempt would cancel a late retry mid-wait and prevent
// later attempts from starting, defeating the configured retry count. This
// applies to every retried step, whether or not it declares a timeout: the
// outer budget is derived from the attempt budget, which falls back to the
// flat sanity timeout for steps without an enforced one. Exactly
// MaximumRetryCount-1 backoffs can occur, because executeNode does not wait
// once no attempt remains.
func stepOuterTimeout(step types.Step) (time.Duration, error) {
	outer, err := stepAttemptTimeout(step)
	if err != nil {
		return 0, err
	}
	retries := step.AutomatedRetries()
	if retries == nil || retries.MaximumRetryCount <= 1 {
		return outer, nil
	}
	outer *= time.Duration(retries.MaximumRetryCount)
	// Best-effort: an unparseable backoff duration surfaces as an error
	// when the first retry is attempted, matching existing behavior.
	if d, err := time.ParseDuration(retries.DurationBetweenRetries); err == nil && d > 0 {
		outer += d * time.Duration(retries.MaximumRetryCount-1)
	}
	return outer, nil
}

func shouldExecuteStep(step types.Step, runCount int) bool {
	// Default, no retries, execute the step
	if step.AutomatedRetries() == nil && runCount == 0 {
		return true
	}
	return runCount < step.AutomatedRetries().MaximumRetryCount
}

// shouldRetryError matches ErrorContainsAny case-insensitively, per the field's documented
// contract. The repo's rules mix casings for the same Azure failure class ("500 Internal
// Server Error" in the service pipelines and the mgmt/svc deploy steps, "Internal server
// error" in opstool, geography, svc and mgmt, with region's kusto and infra steps carrying
// both spellings in one list), so case-sensitive matching silently dropped whichever casing
// did not appear — the same inertness logStepNotRetried exists to surface. Case-insensitivity
// is by lowercasing both sides: ASCII-equivalent to the contract, but not Unicode case folding
// (a rule quoting `Σ` does not match `ς`); every rule in this repo is an ASCII error signature.
func shouldRetryError(step types.Step, err error) bool {
	if step.AutomatedRetries() == nil || err == nil {
		return false
	}
	errText := strings.ToLower(err.Error())
	for _, retry := range step.AutomatedRetries().ErrorContainsAny {
		if strings.Contains(errText, strings.ToLower(retry)) {
			return true
		}
	}
	return false
}

// Reasons a failed step is terminal. Kept to a closed set so logs stay greppable and aggregatable.
const (
	noRetryReasonNotConfigured = "no automated retry configured"
	noRetryReasonNoRules       = "retry configured without rules"
	noRetryReasonNoRuleMatched = "no retry rule matched the error"
	noRetryReasonBudgetSpent   = "retry budget exhausted"
)

func noRetryReason(step types.Step, retryMatched bool) string {
	retries := step.AutomatedRetries()
	switch {
	case retries == nil:
		return noRetryReasonNotConfigured
	case len(retries.ErrorContainsAny) == 0:
		return noRetryReasonNoRules
	case !retryMatched:
		return noRetryReasonNoRuleMatched
	default:
		return noRetryReasonBudgetSpent
	}
}

// logStepNotRetried records why a failed step will not run again and which rules were tested.
// Rules are redacted like reported errors because they may quote text containing an ID.
func logStepNotRetried(logger logr.Logger, step types.Step, retryMatched bool, attempts int, subscriptionID string) {
	values := []any{
		"reason", noRetryReason(step, retryMatched),
		"attempts", attempts,
	}
	if retries := step.AutomatedRetries(); retries != nil {
		known := []string{subscriptionID}
		rules := make([]string, 0, len(retries.ErrorContainsAny))
		for _, rule := range retries.ErrorContainsAny {
			rules = append(rules, redactSubscriptionIDs(rule, known))
		}
		values = append(values,
			"retryRules", rules,
			"maximumRetryCount", retries.MaximumRetryCount,
		)
	}
	logger.Info("Step failed; not retrying", values...)
}

// Render ARM errors only after retry matching, which must see the original error text. Both step
// logs (including JUnit) and callers of the runner can publish the final error.
func stepErrorForReporting(step types.Step, err error, subscriptionID string) error {
	if _, ok := step.(*types.ARMStep); ok {
		return redactSubscriptionError(err, []string{subscriptionID})
	}
	return err
}

// logFailedARMOperations reports the operation errors that explain ARM's generic DeploymentFailed.
func logFailedARMOperations(logger logr.Logger, details *ExecutionDetails) {
	if details == nil || details.ARM == nil {
		return
	}
	for _, failed := range FailedOperations(details.ARM.Operations) {
		op := failed.Operation
		values := []any{
			"deploymentPath", strings.Join(failed.DeploymentPath, "/"),
			"operationType", op.OperationType,
			"provisioningState", op.ProvisioningState,
			"statusCode", op.StatusCode,
			"startTimestamp", op.StartTimestamp,
			"duration", op.Duration,
		}
		if op.Resource != nil {
			values = append(values, "resourceType", op.Resource.ResourceType, "resourceGroup", op.Resource.ResourceGroup, "resourceName", op.Resource.Name)
		}
		if op.Error != nil {
			values = append(values, "errorCodes", strings.Join(op.Error.innermostCodes(), ","), "error", op.Error.String())
		}
		logger.Info("ARM deployment operation failed.", values...)
	}
}

// lockedBuffer is a bytes.Buffer that is safe to write to from the step goroutine and the execution-details
// goroutine while the consumer loop (or the final snapshot) reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// Snapshot returns a copy of everything written so far.
func (b *lockedBuffer) Snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

func RunStep(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
	logger := logr.FromContextOrDiscard(ctx)
	logger.Info("Running step.", "description", s.Description())

	switch step := s.(type) {
	case *types.ImageMirrorStep:
		var buf bytes.Buffer

		if step.CopyFrom == "oci-layout" {
			logger.Info("OCI layout image copy is not supported for run step, skipping")
			return nil, nil, nil
		}

		err := runImageMirrorStep(id, ctx, step, options, state, &buf)
		if err != nil {
			return nil, nil, fmt.Errorf("error running Image Mirror Step, %v", err)
		}
		output := buf.String()
		fmt.Println(output)
		return ShellOutput(output), nil, nil
	case *types.ShellStep:
		var buf bytes.Buffer

		kubeconfigFile, err := KubeConfig(ctx, executionTarget.GetSubscriptionID(), executionTarget.GetResourceGroup(), step.AKSCluster)
		if kubeconfigFile != "" {
			defer func() {
				if err := os.Remove(kubeconfigFile); err != nil {
					logger.V(5).Error(err, "failed to delete kubeconfig file", "kubeconfig", kubeconfigFile)
				}
			}()
		} else if err != nil {
			return nil, nil, fmt.Errorf("failed to prepare kubeconfig: %w", err)
		}

		azureConfigDir, exists := options.SubscriptionIdToAzureConfigDirectory[executionTarget.GetSubscriptionID()]
		if !exists {
			return nil, nil, fmt.Errorf("azure client not configured for subscription: %s", executionTarget.GetSubscriptionID())
		}

		err = runShellStep(id, step, ctx, azureConfigDir, kubeconfigFile, options, state, &buf)
		if err != nil {
			return nil, nil, fmt.Errorf("error running Shell Step, %v", err)
		}
		output := buf.String()
		fmt.Println(output)
		return ShellOutput(output), nil, nil
	case *types.SecretSyncStep:
		if err := runSecretSyncStep(step, ctx, options); err != nil {
			return nil, nil, fmt.Errorf("error running secret sync Step, %v", err)
		}
		return nil, nil, nil
	case *types.ProviderFeatureRegistrationStep:
		if err := runRegistrationStep(step, ctx, options, executionTarget); err != nil {
			return nil, nil, fmt.Errorf("error running provider and feature registration Step, %v", err)
		}
		return nil, nil, nil
	case *types.HelmStep:
		if err := runHelmStep(id, step, ctx, options, executionTarget, state); err != nil {
			return nil, nil, fmt.Errorf("error running Helm release deployment Step, %v", err)
		}
		return nil, nil, nil
	case *types.ProwJobStep:
		if err := runProwJobStep(step, ctx, options, executionTarget); err != nil {
			return nil, nil, fmt.Errorf("error running Prow Job Step, %v", err)
		}
		return nil, nil, nil
	case *types.GrafanaDashboardsStep:
		if err := runGrafanaDashboardsStep(id, step, ctx, options, executionTarget, state); err != nil {
			return nil, nil, fmt.Errorf("error running Grafana Dashboard Upsert Step, %v", err)
		}
		return nil, nil, nil
	case *types.GrafanaDatasourcesStep:
		if err := runGrafanaDatasourcesStep(id, step, ctx, options, executionTarget, state); err != nil {
			return nil, nil, fmt.Errorf("error running Grafana Datasources Step, %v", err)
		}
		return nil, nil, nil
	case *types.GrafanaManageStep:
		if err := runGrafanaManageStep(id, step, ctx, options, executionTarget, state); err != nil {
			return nil, nil, fmt.Errorf("error running Grafana Manage Step: %w", err)
		}
		return nil, nil, nil
	case *types.KustoEntityGroupsStep:
		if err := runKustoEntityGroupsStep(id, step, ctx); err != nil {
			return nil, nil, fmt.Errorf("error running Kusto Entity Groups Step: %w", err)
		}
		return nil, nil, nil
	case *types.KustoScriptCleanupStep:
		if err := runKustoScriptCleanupStep(step, ctx, executionTarget); err != nil {
			return nil, nil, fmt.Errorf("error running Kusto Script Cleanup Step: %w", err)
		}
		return nil, nil, nil
	case *types.ARMStep:
		a, err := newArmClient(executionTarget.GetSubscriptionID(), executionTarget.GetRegion(), options.BicepClient)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create ARM clients: %w", err)
		}
		output, details, err := a.runArmStep(ctx, options, executionTarget.GetResourceGroup(), id, step, state)
		if err != nil {
			return nil, details, fmt.Errorf("failed to run ARM step: %w", err)
		}
		return output, details, nil
	case *types.ARMStackStep:
		if step.IsDelete() {
			if err := runArmStackDeleteStep(ctx, id, step, options, executionTarget, state); err != nil {
				return nil, nil, fmt.Errorf("failed to run ARM stack delete step: %w", err)
			}
			return nil, nil, nil
		}
		output, details, err := runArmStackStep(ctx, options, executionTarget, id, step, state, options.Environment, id.Stamp.String())
		if err != nil {
			return nil, nil, fmt.Errorf("failed to run ARM step: %w", err)
		}
		return output, details, nil
	case *types.IstioUpgradeStep:
		if err := runIstioUpgradeStep(id, step, ctx, options, executionTarget, state); err != nil {
			return nil, nil, fmt.Errorf("failed to run istio upgrade step: %w", err)
		}
		return nil, nil, nil
	case *types.CreateCertificateStep:
		if err := runCreateCertificateStep(ctx, step, options, id, state); err != nil {
			return nil, nil, fmt.Errorf("error running Create Certificate Step: %w", err)
		}
		return nil, nil, nil
	default:
		logger.Info("No implementation for action type - skip", "actionType", s.ActionType())
		return nil, nil, nil
	}
}

func getInputValues(serviceGroup string, configuredVariables []types.Variable, cfg configtypes.Configuration, inputs Outputs) (map[string]any, error) {
	values := make(map[string]any)
	for _, i := range configuredVariables {
		if i.Input != nil {
			value, err := resolveInput(serviceGroup, *i.Input, inputs)
			if err != nil {
				return nil, err
			}
			values[i.Name] = value
		} else if i.ConfigRef != "" {
			value, err := cfg.GetByPath(i.ConfigRef)
			if err != nil {
				return nil, fmt.Errorf("variable %s invalid: failed to lookup config reference %s for %s: %w", i.Name, i.ConfigRef, i.Name, err)
			}
			values[i.Name] = value
		} else {
			values[i.Name] = i.Value.Value
		}
	}
	return values, nil
}

func resolveInput(serviceGroup string, input types.Input, outputs Outputs) (any, error) {
	sg, exists := outputs[serviceGroup]
	if !exists {
		return nil, fmt.Errorf("variable invalid: refers to missing service group %q", serviceGroup)
	}
	group, exists := sg[input.ResourceGroup]
	if !exists {
		return nil, fmt.Errorf("variable invalid: refers to missing group %q", input.ResourceGroup)
	}
	if v, found := group[input.Step]; found {
		value, err := v.GetValue(input.Name)
		if err != nil {
			return nil, fmt.Errorf("variable invalid: failed to get value for input %s.%s: %w", input.Step, input.Name, err)
		}
		return value.Value, nil
	} else {
		return nil, fmt.Errorf("variable invalid: resource group %s has no step %s", input.ResourceGroup, input.Step)
	}
}

func resolveValue(v types.Value, cfg configtypes.Configuration, outputs Outputs, serviceGroup string) (string, error) {
	if v.Input != nil {
		val, err := resolveInput(serviceGroup, types.Input{
			StepDependency: v.Input.StepDependency,
			Name:           v.Input.Name,
		}, outputs)
		if err != nil {
			return "", err
		}
		s, ok := val.(string)
		if !ok {
			return "", fmt.Errorf("input value is not a string: %T", val)
		}
		return s, nil
	}
	if v.ConfigRef != "" {
		val, err := cfg.GetByPath(v.ConfigRef)
		if err != nil {
			return "", fmt.Errorf("failed to resolve config reference %q: %w", v.ConfigRef, err)
		}
		s, ok := val.(string)
		if !ok {
			return "", fmt.Errorf("config value for %q is not a string: %T", v.ConfigRef, val)
		}
		return s, nil
	}
	if v.Value != nil {
		s, ok := v.Value.(string)
		if !ok {
			return "", fmt.Errorf("value is not a string: %T", v.Value)
		}
		return s, nil
	}
	return "", fmt.Errorf("value has no source (value, configRef, or input)")
}

// multiSink implements logr.Sink and sends logs to multiple sinks
type multiSink struct {
	sinks []logr.LogSink
}

var _ logr.LogSink = (*multiSink)(nil)

// Enabled checks if logging is enabled for any sink
func (m *multiSink) Enabled(level int) bool {
	for _, s := range m.sinks {
		if s.Enabled(level) {
			return true
		}
	}
	return false
}

// Info logs an info message to all sinks
func (m *multiSink) Info(level int, msg string, keysAndValues ...interface{}) {
	for _, s := range m.sinks {
		s.Info(level, msg, keysAndValues...)
	}
}

// Error logs an error message to all sinks
func (m *multiSink) Error(err error, msg string, keysAndValues ...interface{}) {
	for _, s := range m.sinks {
		s.Error(err, msg, keysAndValues...)
	}
}

// Init initializes all sinks
func (m *multiSink) Init(info logr.RuntimeInfo) {
	for _, s := range m.sinks {
		s.Init(info)
	}
}

// WithValues adds key-value pairs to all sinks
func (m *multiSink) WithValues(keysAndValues ...interface{}) logr.LogSink {
	newSinks := make([]logr.LogSink, len(m.sinks))
	for i, s := range m.sinks {
		newSinks[i] = s.WithValues(keysAndValues...)
	}
	return &multiSink{sinks: newSinks}
}

// WithName adds a name to all sinks
func (m *multiSink) WithName(name string) logr.LogSink {
	newSinks := make([]logr.LogSink, len(m.sinks))
	for i, s := range m.sinks {
		newSinks[i] = s.WithName(name)
	}
	return &multiSink{sinks: newSinks}
}

func ResolvePipelineSubscriptions(ctx context.Context, lookup SubscriptionLookup, pipelines ...*types.Pipeline) ([]string, error) {
	names := sets.New[string]()
	for _, p := range pipelines {
		for _, rg := range p.ResourceGroups {
			names.Insert(rg.Subscription)
		}
	}
	subscriptionIDs := sets.New[string]()
	for _, name := range names.UnsortedList() {
		id, err := lookup(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("failed to lookup subscription ID for %q: %w", name, err)
		}
		subscriptionIDs.Insert(id)
	}
	return subscriptionIDs.UnsortedList(), nil
}

func GetAllRequiredAzureClients(ctx context.Context, subscriptionIDs []string) (map[string]string, error) {
	subscriptionIdToAzureConfigDirectory := make(map[string]string)
	for _, subscriptionID := range subscriptionIDs {
		azureConfigDir, err := configureAzureCLILogin(ctx, subscriptionID)
		if err != nil {
			return nil, fmt.Errorf("failed to setup Azure CLI config directory: %w", err)
		}
		subscriptionIdToAzureConfigDirectory[subscriptionID] = azureConfigDir
	}
	return subscriptionIdToAzureConfigDirectory, nil
}
