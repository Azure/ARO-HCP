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
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/yaml"

	configtypes "github.com/Azure/ARO-Tools/config/types"
	"github.com/Azure/ARO-Tools/pipelines/graph"
	"github.com/Azure/ARO-Tools/pipelines/topology"
	"github.com/Azure/ARO-Tools/pipelines/types"

	"github.com/Azure/ARO-HCP/tooling/templatize/bicep"
	"github.com/Azure/ARO-HCP/tooling/templatize/pkg/junit"
)

func mustStamp(v string) graph.Stamp {
	s, err := graph.NewStamp(v)
	if err != nil {
		panic(err)
	}
	return s
}

func TestPipelineDiagnosticsCompletion(t *testing.T) {
	t.Setenv("COMPRESS_TIMING_METADATA", "false")
	for _, testCase := range []struct {
		name string
		// stepFails makes the step return an error, which cancels the consumer context in runGraph.
		stepFails bool
		// interrupted cancels the caller's context (e.g. SIGINT), which diagnostics must honor.
		interrupted bool
	}{
		{name: "succeeded"},
		{name: "failed", stepFails: true},
		{name: "interrupted", stepFails: true, interrupted: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(logr.NewContext(t.Context(), testr.New(t)))
			defer cancel()
			pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
				ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
				Steps:             []types.Step{&types.ARMStep{StepMeta: types.StepMeta{Name: "deployment"}}},
			}}}
			entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			outputDir := t.TempDir()
			timingFile, junitFile := filepath.Join(outputDir, "timing.yaml"), filepath.Join(outputDir, "junit.xml")
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("pipeline did not finish during cleanup")
				}
			})
			primaryErr := errors.New("synthetic deployment failure")
			expected := &ExecutionDetails{ARM: &ARMExecutionDetails{}}
			var executionState *ExecutionState
			var identifier graph.Identifier
			var detailsCtxErr error
			executor := func(id graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
				executionState, identifier = state, id
				var stepErr error
				if testCase.stepFails {
					stepErr = primaryErr
				}
				if testCase.interrupted {
					cancel()
				}
				return nil, func(detailsCtx context.Context) (*ExecutionDetails, error) {
					close(entered)
					select {
					case <-release:
					case <-time.After(5 * time.Second):
						return nil, errors.New("diagnostics were not released")
					}
					logr.FromContextOrDiscard(detailsCtx).Info("synthetic diagnostics finished")
					if detailsCtxErr = detailsCtx.Err(); detailsCtxErr != nil {
						return nil, detailsCtxErr
					}
					return expected, errors.New("synthetic diagnostics error")
				}, stepErr
			}
			var runErr error
			go func() {
				_, runErr = RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
					TimingOutputFile:      timingFile,
					JUnitOutputFile:       junitFile,
					Concurrency:           1,
					SubsciptionLookupFunc: func(context.Context, string) (string, error) { return "subscription", nil },
					TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
				}, executor)
				close(finished)
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("diagnostics did not start")
			}
			select {
			case <-finished:
				t.Fatal("pipeline returned before diagnostics finished")
			default:
			}
			for _, file := range []string{timingFile, junitFile} {
				_, statErr := os.Stat(file)
				assert.ErrorIs(t, statErr, os.ErrNotExist, "%s must only be written after diagnostics complete", file)
			}
			close(release)
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("pipeline did not finish")
			}
			if testCase.stepFails {
				assert.EqualError(t, runErr, "errors occurred during execution: [synthetic deployment failure]")
			} else {
				require.NoError(t, runErr)
			}

			// diagnostics must outlive the consumer cancellation a failed step triggers, but not the caller's
			if testCase.interrupted {
				assert.ErrorIs(t, detailsCtxErr, context.Canceled)
				assert.Nil(t, executionState.Details[identifier])
				return
			}
			assert.NoError(t, detailsCtxErr)
			assert.Same(t, expected, executionState.Details[identifier])
			timingData, err := os.ReadFile(timingFile)
			require.NoError(t, err)
			var timing []NodeInfo
			require.NoError(t, yaml.Unmarshal(timingData, &timing))
			require.Len(t, timing, 1)
			assert.Equal(t, expected, timing[0].Details)

			// errors collecting diagnostics must be part of the step's log, which is what ends up in JUnit
			report, err := os.ReadFile(junitFile)
			require.NoError(t, err)
			var suites junit.TestSuites
			require.NoError(t, xml.Unmarshal(report, &suites))
			require.Len(t, suites.Suites, 1)
			require.Len(t, suites.Suites[0].TestCases, 1)
			if testCase.stepFails {
				require.NotNil(t, suites.Suites[0].TestCases[0].FailureOutput)
				output := suites.Suites[0].TestCases[0].FailureOutput.Output
				assert.Contains(t, output, "synthetic diagnostics finished")
				assert.Contains(t, output, "error fetching execution details")
				assert.Contains(t, output, "synthetic diagnostics error")
			}
		})
	}
}

func TestPreemptedStepNamesCause(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		callerFirst  bool
		callerSecond bool
	}{
		{name: "step cancels the run"},
		{name: "caller cancels before the step fails", callerFirst: true},
		{name: "caller cancels after the step fails", callerSecond: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			deadlineCtx, stop := context.WithTimeout(logr.NewContext(t.Context(), testr.New(t)), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(deadlineCtx)
			defer cancel(nil)

			pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
				ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
				Steps: []types.Step{
					&types.ShellStep{StepMeta: types.StepMeta{Name: "failing"}},
					&types.ShellStep{StepMeta: types.StepMeta{Name: "preempted"}},
				},
			}}}
			started := make(chan struct{})
			callerCause := errors.New("synthetic caller interruption")
			executor := func(id graph.Identifier, _ types.Step, stepCtx context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
				if id.Step == "failing" {
					select {
					case <-started:
					case <-stepCtx.Done():
						return nil, nil, errors.New("preempted step never started")
					}
					if testCase.callerFirst {
						cancel(callerCause)
					}
					return nil, nil, errors.New("synthetic failure")
				}
				close(started)
				<-stepCtx.Done()
				if testCase.callerSecond {
					cancel(callerCause)
				}
				return nil, nil, errors.New("signal: killed")
			}
			_, err := RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
				Concurrency:           2,
				SubsciptionLookupFunc: func(context.Context, string) (string, error) { return "subscription", nil },
				TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
			}, executor)
			if testCase.callerFirst {
				require.ErrorContains(t, err, "synthetic failure")
				assert.Contains(t, err.Error(), "signal: killed")
				assert.NotContains(t, err.Error(), "run cancelled:")
			} else {
				assert.EqualError(t, err, "errors occurred during execution: [synthetic failure signal: killed (run cancelled: step test/rg/failing failed)]")
			}
		})
	}
}

func TestMockedPipelineRun(t *testing.T) {
	pipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
		ResourceGroups: []*types.ResourceGroup{
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg",
					ResourceGroup: "resourceGroup",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "root"},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "second"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "root",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "third"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "second",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "fourth"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg2",
									Step:          "second2",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "fifth"},
					},
				},
			},
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg2",
					ResourceGroup: "resourceGroup2",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "root2"},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "second2"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg2",
									Step:          "root2",
								},
							}},
						}},
					},
				},
			},
		},
	}

	lock := sync.Mutex{}
	var order []types.StepDependency

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		logger, err := logr.FromContext(ctx)
		if err != nil {
			return nil, nil, err
		}
		logger.Info("running step", "resourceGroup", executionTarget.GetResourceGroup(), "step", s.StepName())

		lock.Lock()
		defer lock.Unlock()
		order = append(order, types.StepDependency{ResourceGroup: executionTarget.GetResourceGroup(), Step: s.StepName()})

		return nil, nil, nil
	}

	t.Helper()
	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), testr.New(t))

	logger.Info("starting bicep language server...")
	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	junitOutputFile := filepath.Join(t.TempDir(), "junit.xml")
	if _, err := RunPipeline(&topology.Service{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
	}, pipeline, logr.NewContext(t.Context(), testr.New(t)), &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			BicepClient: lspClient,
		},
		Environment:     "test-env",
		Stamp:           "1",
		JUnitOutputFile: junitOutputFile,
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return "test", nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) {
			return ".", nil
		},
	}, executor); err != nil {
		t.Error(err)
	}

	report, err := os.ReadFile(junitOutputFile)
	if err != nil {
		t.Fatalf("failed to read JUnit report: %v", err)
	}
	var suites junit.TestSuites
	if err := xml.Unmarshal(report, &suites); err != nil {
		t.Fatalf("failed to decode JUnit report: %v", err)
	}
	if assert.Len(t, suites.Suites, 1) {
		assert.Equal(t, "templatize-pipeline", suites.Suites[0].Name)
		assert.Len(t, suites.Suites[0].TestCases, len(order))
		for _, testCase := range suites.Suites[0].TestCases {
			started, err := time.Parse(time.RFC3339, testCase.Timestamp)
			assert.NoError(t, err, "test case %q must carry an RFC 3339 start timestamp", testCase.Name)
			assert.False(t, started.IsZero(), "test case %q has a zero start timestamp", testCase.Name)
		}
	}

	lock.Lock()
	defer lock.Unlock()
	slices.SortFunc(order, graph.CompareStepDependencies)

	if diff := cmp.Diff(order, []types.StepDependency{
		{ResourceGroup: "resourceGroup", Step: "fifth"},
		{ResourceGroup: "resourceGroup", Step: "fourth"},
		{ResourceGroup: "resourceGroup", Step: "root"},
		{ResourceGroup: "resourceGroup", Step: "second"},
		{ResourceGroup: "resourceGroup", Step: "third"},
		{ResourceGroup: "resourceGroup2", Step: "root2"},
		{ResourceGroup: "resourceGroup2", Step: "second2"},
	}); len(diff) != 0 {
		t.Errorf("incorrect step execution order: %s", diff)
	}
}

func TestMockedPipelineRunError(t *testing.T) {
	pipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
		ResourceGroups: []*types.ResourceGroup{
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg",
					ResourceGroup: "resourceGroup",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "root"},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "second"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "root",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "third"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "second",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "fourth"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg2",
									Step:          "second2",
								},
							}},
						}},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "fifth"},
					},
				},
			},
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "rg2",
					ResourceGroup: "resourceGroup2",
					Subscription:  "subscription",
				},
				Steps: []types.Step{
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "root2"},
					},
					&types.ShellStep{
						StepMeta: types.StepMeta{Name: "second2"},
						Variables: []types.Variable{{
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg2",
									Step:          "root2",
								},
							}},
						}, { // since we cancel the context when rg2/second2 fails, if this does not depend on everything, it's not deterministic which will have finished
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "fifth",
								},
							}},
						}, {
							Value: types.Value{Input: &types.Input{
								StepDependency: types.StepDependency{
									ResourceGroup: "rg",
									Step:          "third",
								},
							}},
						}},
					},
				},
			},
		},
	}

	lock := sync.Mutex{}
	var order []types.StepDependency

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		logger, err := logr.FromContext(ctx)
		if err != nil {
			return nil, nil, err
		}
		logger.Info("running step", "resourceGroup", executionTarget.GetResourceGroup(), "step", s.StepName())

		lock.Lock()
		defer lock.Unlock()
		order = append(order, types.StepDependency{ResourceGroup: executionTarget.GetResourceGroup(), Step: s.StepName()})

		if s.StepName() == "second" {
			return nil, nil, fmt.Errorf("oops")
		}

		return nil, nil, nil
	}

	t.Helper()
	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), testr.New(t))

	logger.Info("starting bicep language server...")
	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	if _, err := RunPipeline(&topology.Service{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
	}, pipeline, logr.NewContext(t.Context(), testr.New(t)), &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			BicepClient: lspClient,
		},
		Environment: "test-env",
		Stamp:       "1",
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return "test", nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) {
			return ".", nil
		},
	}, executor); err == nil {
		t.Errorf("expected an error, got none")
	}

	lock.Lock()
	defer lock.Unlock()
	slices.SortFunc(order, graph.CompareStepDependencies)

	if diff := cmp.Diff(order, []types.StepDependency{
		{ResourceGroup: "resourceGroup", Step: "fifth"},
		{ResourceGroup: "resourceGroup", Step: "root"},
		{ResourceGroup: "resourceGroup", Step: "second"},
		{ResourceGroup: "resourceGroup2", Step: "root2"},
	}); len(diff) != 0 {
		t.Errorf("incorrect step execution order: %s", diff)
	}
}

func TestPipelineRun(t *testing.T) {
	pipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
		ResourceGroups: []*types.ResourceGroup{
			{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name:          "test",
					ResourceGroup: "test",
					Subscription:  TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ShellStep{
						StepMeta: types.StepMeta{
							Name:   "step",
							Action: "Shell",
						},
						Command: "echo hello",
					},
				},
			},
		},
	}

	t.Helper()
	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), testr.New(t))

	logger.Info("starting bicep language server...")
	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	state, err := RunPipeline(&topology.Service{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Test",
	}, pipeline, logr.NewContext(t.Context(), testr.New(t)), &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			BicepClient: lspClient,
			SubscriptionIdToAzureConfigDirectory: map[string]string{
				TEST_SUBSCRIPTION_ID: t.TempDir(),
			},
		},
		Environment: "test-env",
		Stamp:       "1",
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return "test", nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) {
			return ".", nil
		},
	}, RunStep)

	assert.NoError(t, err)
	outputs := state.GetOutputs(mustStamp("1"))
	oValue, err := outputs[pipeline.ServiceGroup]["test"]["step"].GetValue("output")
	assert.NoError(t, err)
	assert.Equal(t, oValue.Value, "hello\n")
}

func TestArmGetValue(t *testing.T) {
	output := ArmOutput{
		"zoneName": map[string]any{
			"type":  "String",
			"value": "test",
		},
	}

	value, err := output.GetValue("zoneName")
	assert.Equal(t, value.Value, "test")
	assert.Equal(t, value.Type, "String")
	assert.NoError(t, err)
}

func TestAddInputVars(t *testing.T) {
	testCases := []struct {
		name          string
		cfg           configtypes.Configuration
		input         Outputs
		stepVariables []types.Variable
		expected      map[string]any
		err           string
	}{
		{
			name: "output chaining",
			input: Outputs{
				"Microsoft.Azure.ARO.Whatever": map[string]map[string]Output{
					"rg": {
						"step1": ArmOutput{
							"output1": map[string]any{
								"type":  "String",
								"value": "bar",
							},
						},
					},
				},
			},
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						Input: &types.Input{
							Name: "output1",
							StepDependency: types.StepDependency{
								ResourceGroup: "rg",
								Step:          "step1",
							},
						},
					},
				},
			},
			expected: map[string]any{"input1": "bar"},
		},
		{
			name: "output chaining missing step",
			input: Outputs{
				"Microsoft.Azure.ARO.Whatever": map[string]map[string]Output{
					"rg": {
						"step1": ArmOutput{
							"output1": map[string]any{
								"type":  "String",
								"value": "bar",
							},
						},
					},
				},
			},
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						Input: &types.Input{
							Name: "output1",
							StepDependency: types.StepDependency{
								ResourceGroup: "rg",
								Step:          "missingstep",
							},
						},
					},
				},
			},
			err: "step missingstep not found in provided outputs",
		},
		{
			name: "output chaining missing variable",
			input: Outputs{
				"Microsoft.Azure.ARO.Whatever": map[string]map[string]Output{
					"rg": {
						"step1": ArmOutput{
							"output1": map[string]any{
								"type":  "String",
								"value": "bar",
							},
						},
					},
				},
			},
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						Input: &types.Input{
							Name: "missingvar",
							StepDependency: types.StepDependency{
								ResourceGroup: "rg",
								Step:          "step1",
							},
						},
					},
				},
			},
			err: "failed to get value for input step1.missingvar: key \"missingvar\" not found",
		},
		{
			name: "value",
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						Value: "bar",
					},
				},
			},
			expected: map[string]any{"input1": "bar"},
		},
		{
			name: "configref",
			cfg: configtypes.Configuration{
				"some": map[string]any{
					"config": "bar",
				},
			},
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						ConfigRef: "some.config",
					},
				},
			},
			expected: map[string]any{"input1": "bar"},
		},
		{
			name: "configref missing",
			cfg: configtypes.Configuration{
				"some": map[string]any{
					"config": "bar",
				},
			},
			stepVariables: []types.Variable{
				{
					Name: "input1",
					Value: types.Value{
						ConfigRef: "some.missing",
					},
				},
			},
			err: "failed to lookup config reference some.missing for input1",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := getInputValues("Microsoft.Azure.ARO.Whatever", tc.stepVariables, tc.cfg, tc.input)
			t.Log(result)
			if tc.err != "" {
				assert.Error(t, err, tc.err)
			} else {
				assert.NoError(t, err)
				assert.Empty(t, cmp.Diff(tc.expected, result))
			}
		})
	}
}

func TestRunEntrypointMultiStamp(t *testing.T) {
	stamped := func() *bool { b := true; return &b }

	parentPipeline := &types.Pipeline{
		ServiceGroup: "Microsoft.Azure.ARO.HCP.Infra",
		ResourceGroups: []*types.ResourceGroup{{
			ResourceGroupMeta: &types.ResourceGroupMeta{
				Name: "infra-rg", ResourceGroup: "infra-rg", Subscription: TEST_SUBSCRIPTION_ID,
			},
			Steps: []types.Step{
				&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
			},
		}},
	}

	topo := &topology.CombinedTopology{
		Topology: topology.Topology{
			Services: []topology.Service{{
				ServiceGroup: "Microsoft.Azure.ARO.HCP.Infra",
				PipelinePath: "infra/pipeline.yaml",
				Purpose:      "infra",
				Children: []topology.Service{{
					ServiceGroup: "Microsoft.Azure.ARO.HCP.Mgmt",
					PipelinePath: "mgmt/pipeline.yaml",
					Purpose:      "mgmt",
					Stamped:      stamped(),
				}},
			}},
			Entrypoints: []topology.Entrypoint{{Identifier: "Microsoft.Azure.ARO.HCP.Infra"}},
		},
	}
	topo.PropagateStamped()

	entrypoint := &topo.Entrypoints[0]
	basePipelines := map[string]*types.Pipeline{
		"Microsoft.Azure.ARO.HCP.Infra": parentPipeline,
		"Microsoft.Azure.ARO.HCP.Mgmt": {
			ServiceGroup: "Microsoft.Azure.ARO.HCP.Mgmt",
			ResourceGroups: []*types.ResourceGroup{{
				ResourceGroupMeta: &types.ResourceGroupMeta{
					Name: "mgmt-rg", ResourceGroup: "mgmt-rg-base", Subscription: TEST_SUBSCRIPTION_ID,
				},
				Steps: []types.Step{
					&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
				},
			}},
		},
	}

	lock := sync.Mutex{}
	var executedSteps []string

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		key := fmt.Sprintf("%s/%s/stamp=%s/rg=%s", id.ServiceGroup, s.StepName(), options.Stamp, executionTarget.GetResourceGroup())
		lock.Lock()
		executedSteps = append(executedSteps, key)
		lock.Unlock()
		return nil, nil, nil
	}

	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)

	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	stampConfigs := map[graph.Stamp]configtypes.Configuration{
		mustStamp("1"): {"stamp": "1"},
		mustStamp("2"): {"stamp": "2"},
		mustStamp("3"): {"stamp": "3"},
	}

	makeStampPipelines := func(stamp string) map[string]*types.Pipeline {
		return map[string]*types.Pipeline{
			"Microsoft.Azure.ARO.HCP.Infra": parentPipeline,
			"Microsoft.Azure.ARO.HCP.Mgmt": {
				ServiceGroup: "Microsoft.Azure.ARO.HCP.Mgmt",
				ResourceGroups: []*types.ResourceGroup{{
					ResourceGroupMeta: &types.ResourceGroupMeta{
						Name: "mgmt-rg", ResourceGroup: "mgmt-rg-" + stamp, Subscription: TEST_SUBSCRIPTION_ID,
						Stamped: true,
					},
					Steps: []types.Step{
						&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
					},
				}},
			},
		}
	}

	_, err = RunEntrypoint(topo, entrypoint, basePipelines, ctx, &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{
			BicepClient: lspClient,
		},
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return TEST_SUBSCRIPTION_ID, nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) { return ".", nil },
		StampConfigs:      stampConfigs,
		StampPipelines: map[graph.Stamp]map[string]*types.Pipeline{
			mustStamp("1"): makeStampPipelines("1"),
			mustStamp("2"): makeStampPipelines("2"),
			mustStamp("3"): makeStampPipelines("3"),
		},
	}, executor)
	assert.NoError(t, err)

	lock.Lock()
	defer lock.Unlock()

	slices.Sort(executedSteps)
	expected := []string{
		"Microsoft.Azure.ARO.HCP.Infra/deploy/stamp=/rg=infra-rg",
		"Microsoft.Azure.ARO.HCP.Mgmt/deploy/stamp=1/rg=mgmt-rg-1",
		"Microsoft.Azure.ARO.HCP.Mgmt/deploy/stamp=2/rg=mgmt-rg-2",
		"Microsoft.Azure.ARO.HCP.Mgmt/deploy/stamp=3/rg=mgmt-rg-3",
	}
	if diff := cmp.Diff(expected, executedSteps); diff != "" {
		t.Errorf("unexpected step execution (-want +got):\n%s", diff)
	}
}

func TestStampOutputIsolation(t *testing.T) {
	stamped := func() *bool { b := true; return &b }

	topo := &topology.CombinedTopology{
		Topology: topology.Topology{
			Services: []topology.Service{{
				ServiceGroup: "SG.Mgmt",
				PipelinePath: "mgmt/pipeline.yaml",
				Purpose:      "mgmt",
				Stamped:      stamped(),
			}},
			Entrypoints: []topology.Entrypoint{{Identifier: "SG.Mgmt"}},
		},
	}
	topo.PropagateStamped()

	makeStampPipelines := func(stamp string) map[string]*types.Pipeline {
		return map[string]*types.Pipeline{
			"SG.Mgmt": {
				ServiceGroup: "SG.Mgmt",
				ResourceGroups: []*types.ResourceGroup{{
					ResourceGroupMeta: &types.ResourceGroupMeta{
						Name: "rg", ResourceGroup: "mgmt-rg-" + stamp, Subscription: "sub-" + stamp,
						Stamped: true,
					},
					Steps: []types.Step{
						&types.ShellStep{StepMeta: types.StepMeta{Name: "step1"}},
						&types.ShellStep{
							StepMeta: types.StepMeta{Name: "step2"},
							Variables: []types.Variable{{
								Name: "FROM_STEP1",
								Value: types.Value{
									Input: &types.Input{
										StepDependency: types.StepDependency{ResourceGroup: "rg", Step: "step1"},
										Name:           "result",
									},
								},
							}},
						},
					},
				}},
			},
		}
	}

	lock := sync.Mutex{}
	inputsPerStamp := map[string]any{}

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		if s.StepName() == "step1" {
			return ArmOutput{"result": map[string]any{"type": "string", "value": "output-from-" + id.Stamp.String()}}, nil, nil
		}
		if s.StepName() == "step2" {
			state.RLock()
			outputs := state.GetOutputs(id.Stamp)
			state.RUnlock()
			vals, err := getInputValues(id.ServiceGroup, s.(*types.ShellStep).Variables, options.Configuration, outputs)
			if err != nil {
				return nil, nil, err
			}
			lock.Lock()
			inputsPerStamp[id.Stamp.String()] = vals["FROM_STEP1"]
			lock.Unlock()
		}
		return nil, nil, nil
	}

	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)

	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	_, err = RunEntrypoint(topo, &topo.Entrypoints[0], makeStampPipelines("1"), ctx, &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{BicepClient: lspClient},
		SubsciptionLookupFunc: func(_ context.Context, subName string) (string, error) {
			return "id-" + subName, nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) { return ".", nil },
		StampConfigs: map[graph.Stamp]configtypes.Configuration{
			mustStamp("1"): {"stamp": "1"},
			mustStamp("2"): {"stamp": "2"},
		},
		StampPipelines: map[graph.Stamp]map[string]*types.Pipeline{
			mustStamp("1"): makeStampPipelines("1"),
			mustStamp("2"): makeStampPipelines("2"),
		},
	}, executor)
	assert.NoError(t, err)

	assert.Equal(t, "output-from-1", inputsPerStamp["1"], "stamp 1 should see its own step1 output")
	assert.Equal(t, "output-from-2", inputsPerStamp["2"], "stamp 2 should see its own step1 output")
}

func TestStampSubscriptionResolution(t *testing.T) {
	stamped := func() *bool { b := true; return &b }

	topo := &topology.CombinedTopology{
		Topology: topology.Topology{
			Services: []topology.Service{{
				ServiceGroup: "SG.Mgmt",
				PipelinePath: "mgmt/pipeline.yaml",
				Purpose:      "mgmt",
				Stamped:      stamped(),
			}},
			Entrypoints: []topology.Entrypoint{{Identifier: "SG.Mgmt"}},
		},
	}
	topo.PropagateStamped()

	makeStampPipelines := func(stamp, subscription string) map[string]*types.Pipeline {
		return map[string]*types.Pipeline{
			"SG.Mgmt": {
				ServiceGroup: "SG.Mgmt",
				ResourceGroups: []*types.ResourceGroup{{
					ResourceGroupMeta: &types.ResourceGroupMeta{
						Name: "rg", ResourceGroup: "mgmt-rg-" + stamp, Subscription: subscription,
						Stamped: true,
					},
					Steps: []types.Step{
						&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
					},
				}},
			},
		}
	}

	lock := sync.Mutex{}
	subscriptionsUsed := map[string]string{}

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		lock.Lock()
		subscriptionsUsed[id.Stamp.String()] = executionTarget.GetSubscriptionID()
		lock.Unlock()
		return nil, nil, nil
	}

	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)

	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	_, err = RunEntrypoint(topo, &topo.Entrypoints[0], makeStampPipelines("1", "sub-alpha"), ctx, &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{BicepClient: lspClient},
		SubsciptionLookupFunc: func(_ context.Context, subName string) (string, error) {
			return "resolved-" + subName, nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) { return ".", nil },
		StampConfigs: map[graph.Stamp]configtypes.Configuration{
			mustStamp("1"): {"stamp": "1"},
			mustStamp("2"): {"stamp": "2"},
		},
		StampPipelines: map[graph.Stamp]map[string]*types.Pipeline{
			mustStamp("1"): makeStampPipelines("1", "sub-alpha"),
			mustStamp("2"): makeStampPipelines("2", "sub-beta"),
		},
	}, executor)
	assert.NoError(t, err)

	assert.Equal(t, "resolved-sub-alpha", subscriptionsUsed["1"], "stamp 1 should resolve sub-alpha")
	assert.Equal(t, "resolved-sub-beta", subscriptionsUsed["2"], "stamp 2 should resolve sub-beta")
}

func TestUnstampedOutputVisibleToStampedSteps(t *testing.T) {
	stamped := func() *bool { b := true; return &b }

	topo := &topology.CombinedTopology{
		Topology: topology.Topology{
			Services: []topology.Service{{
				ServiceGroup: "SG.Infra",
				PipelinePath: "infra/pipeline.yaml",
				Purpose:      "infra",
				Children: []topology.Service{{
					ServiceGroup: "SG.Mgmt",
					PipelinePath: "mgmt/pipeline.yaml",
					Purpose:      "mgmt",
					Stamped:      stamped(),
				}},
			}},
			Entrypoints: []topology.Entrypoint{{Identifier: "SG.Infra"}},
		},
	}
	topo.PropagateStamped()

	infraPipeline := &types.Pipeline{
		ServiceGroup: "SG.Infra",
		ResourceGroups: []*types.ResourceGroup{{
			ResourceGroupMeta: &types.ResourceGroupMeta{
				Name: "infra-rg", ResourceGroup: "infra-rg", Subscription: TEST_SUBSCRIPTION_ID,
			},
			Steps: []types.Step{
				&types.ShellStep{StepMeta: types.StepMeta{Name: "setup"}},
			},
		}},
	}

	makeStampPipelines := func(stamp string) map[string]*types.Pipeline {
		return map[string]*types.Pipeline{
			"SG.Infra": infraPipeline,
			"SG.Mgmt": {
				ServiceGroup: "SG.Mgmt",
				ResourceGroups: []*types.ResourceGroup{{
					ResourceGroupMeta: &types.ResourceGroupMeta{
						Name: "mgmt-rg", ResourceGroup: "mgmt-rg-" + stamp, Subscription: TEST_SUBSCRIPTION_ID,
						Stamped: true,
					},
					Steps: []types.Step{
						&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
					},
				}},
			},
		}
	}

	lock := sync.Mutex{}
	infraOutputSeen := map[string]string{}

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		if s.StepName() == "setup" {
			return ArmOutput{"endpoint": map[string]any{"type": "string", "value": "https://infra.example.com"}}, nil, nil
		}
		if s.StepName() == "deploy" {
			state.RLock()
			outputs := state.GetOutputs(id.Stamp)
			state.RUnlock()
			if sg, ok := outputs["SG.Infra"]; ok {
				if rg, ok := sg["infra-rg"]; ok {
					if step, ok := rg["setup"]; ok {
						val, _ := step.GetValue("endpoint")
						lock.Lock()
						infraOutputSeen[id.Stamp.String()] = val.Value.(string)
						lock.Unlock()
					}
				}
			}
		}
		return nil, nil, nil
	}

	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)

	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	_, err = RunEntrypoint(topo, &topo.Entrypoints[0], makeStampPipelines("1"), ctx, &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{BicepClient: lspClient},
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return TEST_SUBSCRIPTION_ID, nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) { return ".", nil },
		StampConfigs: map[graph.Stamp]configtypes.Configuration{
			mustStamp("1"): {"stamp": "1"},
			mustStamp("2"): {"stamp": "2"},
		},
		StampPipelines: map[graph.Stamp]map[string]*types.Pipeline{
			mustStamp("1"): makeStampPipelines("1"),
			mustStamp("2"): makeStampPipelines("2"),
		},
	}, executor)
	assert.NoError(t, err)

	assert.Equal(t, "https://infra.example.com", infraOutputSeen["1"], "stamp 1 should see unstamped infra output")
	assert.Equal(t, "https://infra.example.com", infraOutputSeen["2"], "stamp 2 should see unstamped infra output")
}

func TestMultiStampErrorPropagation(t *testing.T) {
	stamped := func() *bool { b := true; return &b }

	topo := &topology.CombinedTopology{
		Topology: topology.Topology{
			Services: []topology.Service{{
				ServiceGroup: "SG.Mgmt",
				PipelinePath: "mgmt/pipeline.yaml",
				Purpose:      "mgmt",
				Stamped:      stamped(),
			}},
			Entrypoints: []topology.Entrypoint{{Identifier: "SG.Mgmt"}},
		},
	}
	topo.PropagateStamped()

	makeStampPipelines := func(stamp string) map[string]*types.Pipeline {
		return map[string]*types.Pipeline{
			"SG.Mgmt": {
				ServiceGroup: "SG.Mgmt",
				ResourceGroups: []*types.ResourceGroup{{
					ResourceGroupMeta: &types.ResourceGroupMeta{
						Name: "rg", ResourceGroup: "mgmt-rg-" + stamp, Subscription: TEST_SUBSCRIPTION_ID,
						Stamped: true,
					},
					Steps: []types.Step{
						&types.ShellStep{StepMeta: types.StepMeta{Name: "deploy"}},
					},
				}},
			},
		}
	}

	var executor Executor = func(id graph.Identifier, s types.Step, ctx context.Context, executionTarget ExecutionTarget, options *StepRunOptions, state *ExecutionState) (Output, DetailsProducer, error) {
		if id.Stamp.String() == "2" {
			return nil, nil, fmt.Errorf("deployment failed for stamp 2")
		}
		return nil, nil, nil
	}

	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)

	lspClient, err := bicep.StartJSONRPCServer(ctx, logger, false)
	if err != nil {
		t.Fatalf("failed to start bicep language server: %v", err)
	}

	_, err = RunEntrypoint(topo, &topo.Entrypoints[0], makeStampPipelines("1"), ctx, &PipelineRunOptions{
		BaseRunOptions: BaseRunOptions{BicepClient: lspClient},
		SubsciptionLookupFunc: func(_ context.Context, _ string) (string, error) {
			return TEST_SUBSCRIPTION_ID, nil
		},
		TopoDirLookupFunc: func(_ string) (string, error) { return ".", nil },
		StampConfigs: map[graph.Stamp]configtypes.Configuration{
			mustStamp("1"): {"stamp": "1"},
			mustStamp("2"): {"stamp": "2"},
		},
		StampPipelines: map[graph.Stamp]map[string]*types.Pipeline{
			mustStamp("1"): makeStampPipelines("1"),
			mustStamp("2"): makeStampPipelines("2"),
		},
	}, executor)

	assert.Error(t, err, "RunEntrypoint should return error when a stamp fails")
	assert.Contains(t, err.Error(), "stamp 2", "error should contain stamp context")
}

func TestARMErrorRedactionPreservesRetryMatching(t *testing.T) {
	const temporaryFailure = "temporary failure in "
	const permanentFailure = "permanent failure in "
	var logs lockedBuffer
	ctx := logr.NewContext(t.Context(), testr.NewWithInterface(&bufferT{T: t, out: &logs}, testr.Options{}))
	step := &types.ARMStep{StepMeta: types.StepMeta{
		Name: "deployment",
		AutomatedRetry: &types.AutomatedRetry{
			// The retry must match the raw error, not the redacted version that is reported.
			ErrorContainsAny:       []string{temporaryFailure + syntheticSubscription},
			MaximumRetryCount:      2,
			DurationBetweenRetries: "0s",
		},
	}}
	pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
		ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
		Steps:             []types.Step{step},
	}}}
	var attempts []int
	executor := func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, options *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		attempts = append(attempts, options.RetryAttempt)
		if options.RetryAttempt == 0 {
			return nil, nil, errors.New(temporaryFailure + syntheticSubscription)
		}
		return nil, nil, errors.New(permanentFailure + syntheticSubscription)
	}
	junitFile := filepath.Join(t.TempDir(), "junit.xml")
	_, err := RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
		Concurrency:           1,
		JUnitOutputFile:       junitFile,
		SubsciptionLookupFunc: func(context.Context, string) (string, error) { return syntheticSubscription, nil },
		TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
	}, executor)
	require.Equal(t, []int{0, 1}, attempts)
	require.ErrorContains(t, err, permanentFailure+"<redacted>")
	assert.NotContains(t, err.Error(), syntheticSubscription)

	report, err := os.ReadFile(junitFile)
	require.NoError(t, err)
	var suites junit.TestSuites
	require.NoError(t, xml.Unmarshal(report, &suites))
	require.Len(t, suites.Suites, 1)
	require.Len(t, suites.Suites[0].TestCases, 1)
	failure := suites.Suites[0].TestCases[0].FailureOutput
	require.NotNil(t, failure)
	for name, output := range map[string]string{"run log": string(logs.Snapshot()), "JUnit": failure.Output} {
		assert.Contains(t, output, "Retrying step", name)
		assert.Contains(t, output, temporaryFailure+"<redacted>", name)
		assert.Contains(t, output, permanentFailure+"<redacted>", name)
		assert.NotContains(t, output, syntheticSubscription, name)
	}
}

func TestShouldRetryError(t *testing.T) {
	testCases := []struct {
		name     string
		step     types.Step
		err      error
		expected bool
	}{
		{
			name: "should retry",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						ErrorContainsAny: []string{"error"},
					},
				},
			},
			err:      fmt.Errorf("error"),
			expected: true,
		},
		{
			name: "should not retry",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						ErrorContainsAny: []string{"this is broken"},
					},
				},
			},
			err:      fmt.Errorf("other error"),
			expected: false,
		},
		{
			name: "matches case-insensitively per the documented contract",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						ErrorContainsAny: []string{"500 Internal Server Error"},
					},
				},
			},
			err:      fmt.Errorf("500 Internal server error"),
			expected: true,
		},
		{
			name: "matches case-insensitively in the other direction",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						ErrorContainsAny: []string{"internal server error"},
					},
				},
			},
			err:      fmt.Errorf("500 Internal Server Error"),
			expected: true,
		},
		{
			name: "no retries",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: nil,
				},
			},
			err:      fmt.Errorf("other error"),
			expected: false,
		},
		{
			name: "nil error",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						ErrorContainsAny: []string{"this is broken"},
					},
				},
			},
			err:      nil,
			expected: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := shouldRetryError(tc.step, tc.err)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestShouldExecuteStep(t *testing.T) {
	testCases := []struct {
		name     string
		step     types.Step
		runCount int
		expected bool
	}{
		{
			name: "should execute",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: &types.AutomatedRetry{
						MaximumRetryCount: 1,
					},
				},
			},
			runCount: 0,
			expected: true,
		},
		{
			name: "default, no retries",
			step: &types.ShellStep{
				StepMeta: types.StepMeta{
					AutomatedRetry: nil,
				},
			},
			runCount: 0,
			expected: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := shouldExecuteStep(tc.step, tc.runCount)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestNoRetryReason(t *testing.T) {
	withRules := func() types.Step {
		return &types.ShellStep{StepMeta: types.StepMeta{
			AutomatedRetry: &types.AutomatedRetry{
				ErrorContainsAny:  []string{"transient"},
				MaximumRetryCount: 3,
			},
		}}
	}
	testCases := []struct {
		name         string
		step         types.Step
		retryMatched bool
		expected     string
	}{
		{
			name:     "no retries configured",
			step:     &types.ShellStep{StepMeta: types.StepMeta{}},
			expected: noRetryReasonNotConfigured,
		},
		{
			name: "retry configured without rules",
			step: &types.ShellStep{StepMeta: types.StepMeta{
				AutomatedRetry: &types.AutomatedRetry{MaximumRetryCount: 3},
			}},
			expected: noRetryReasonNoRules,
		},
		{
			name:         "rules configured but none matched",
			step:         withRules(),
			retryMatched: false,
			expected:     noRetryReasonNoRuleMatched,
		},
		{
			name:         "rule matched but budget spent",
			step:         withRules(),
			retryMatched: true,
			expected:     noRetryReasonBudgetSpent,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, noRetryReason(tc.step, tc.retryMatched))
		})
	}
}

// A terminal failure must say why it is terminal: without this line a step whose error matched
// none of its rules looks exactly like a step that has no rules at all.
func TestStepNotRetriedIsLogged(t *testing.T) {
	var logs lockedBuffer
	ctx := logr.NewContext(t.Context(), testr.NewWithInterface(&bufferT{T: t, out: &logs}, testr.Options{}))
	step := &types.ShellStep{StepMeta: types.StepMeta{
		Name: "failing",
		AutomatedRetry: &types.AutomatedRetry{
			ErrorContainsAny:       []string{"transient"},
			MaximumRetryCount:      3,
			DurationBetweenRetries: "0s",
		},
	}}
	pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
		ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
		Steps:             []types.Step{step},
	}}}
	executor := func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		return nil, nil, errors.New("permanent failure")
	}
	_, err := RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
		Concurrency:           1,
		SubsciptionLookupFunc: func(context.Context, string) (string, error) { return syntheticSubscription, nil },
		TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
	}, executor)
	require.Error(t, err)

	out := string(logs.Snapshot())
	assert.Contains(t, out, "Step failed; not retrying")
	assert.Contains(t, out, noRetryReasonNoRuleMatched)
	assert.Contains(t, out, "transient", "the rules that were tested should be reported")
	assert.NotContains(t, out, "Retrying step", "a rule that did not match must not announce a retry")
}

// A retry rule is author-supplied text that may quote an error containing a subscription ID, so
// the rules reported alongside a terminal failure must be redacted like the error itself. The
// rule quotes the ID bare: a labeled form ("subscription <id>") is caught by the generic
// subscription patterns even when the step's own ID never reaches the known list, and only
// the known list redacts the bare form.
func TestStepNotRetriedRedactsRetryRules(t *testing.T) {
	const rulePrefix = "quota exceeded for "
	var logs lockedBuffer
	ctx := logr.NewContext(t.Context(), testr.NewWithInterface(&bufferT{T: t, out: &logs}, testr.Options{}))
	step := &types.ShellStep{StepMeta: types.StepMeta{
		Name: "failing",
		AutomatedRetry: &types.AutomatedRetry{
			ErrorContainsAny:       []string{rulePrefix + syntheticSubscription},
			MaximumRetryCount:      3,
			DurationBetweenRetries: "0s",
		},
	}}
	pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
		ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
		Steps:             []types.Step{step},
	}}}
	executor := func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		return nil, nil, errors.New("permanent failure")
	}
	_, err := RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
		Concurrency:           1,
		SubsciptionLookupFunc: func(context.Context, string) (string, error) { return syntheticSubscription, nil },
		TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
	}, executor)
	require.Error(t, err)

	out := string(logs.Snapshot())
	require.Contains(t, out, "Step failed; not retrying", "the terminal failure should be reported")
	assert.Contains(t, out, rulePrefix+"<redacted>", "the reported rule should be redacted")
	assert.NotContains(t, out, syntheticSubscription, "the raw subscription ID must not reach the log")
}

// A step whose every attempt matches a retry rule must stop at maximumRetryCount without
// announcing a retry it will never run, and without sleeping one last interval before giving up.
// synctest's fake clock advances only for the real waits, so the elapsed time is an exact
// count of them rather than a wall-clock bound that a loaded worker could breach.
func TestRetryBudgetExhaustedStopsWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const transient = "transient failure"
		const interval = 2 * time.Minute
		const maxRetries = 3
		var logs lockedBuffer
		ctx := logr.NewContext(t.Context(), testr.NewWithInterface(&bufferT{T: t, out: &logs}, testr.Options{}))
		step := &types.ShellStep{StepMeta: types.StepMeta{
			Name: "failing",
			AutomatedRetry: &types.AutomatedRetry{
				ErrorContainsAny:       []string{transient},
				MaximumRetryCount:      maxRetries,
				DurationBetweenRetries: interval.String(),
			},
		}}
		pipeline := &types.Pipeline{ServiceGroup: "test", ResourceGroups: []*types.ResourceGroup{{
			ResourceGroupMeta: &types.ResourceGroupMeta{Name: "rg", ResourceGroup: "rg", Subscription: "subscription"},
			Steps:             []types.Step{step},
		}}}
		var attempts []int
		executor := func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, options *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
			attempts = append(attempts, options.RetryAttempt)
			return nil, nil, errors.New(transient)
		}
		start := time.Now()
		_, err := RunPipeline(&topology.Service{ServiceGroup: "test"}, pipeline, ctx, &PipelineRunOptions{
			Concurrency:           1,
			SubsciptionLookupFunc: func(context.Context, string) (string, error) { return syntheticSubscription, nil },
			TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
		}, executor)
		elapsed := time.Since(start)
		require.Error(t, err)
		require.Equal(t, []int{0, 1, 2}, attempts, "every attempt in the budget should run")

		out := string(logs.Snapshot())
		assert.Equal(t, maxRetries-1, strings.Count(out, "Retrying step"),
			"a retry should only be announced when another attempt follows it")
		assert.Contains(t, out, noRetryReasonBudgetSpent)
		// Exactly the gaps between attempts are waited on: maxRetries-1 of them, never one after
		// the final attempt. Equality is only meaningful because the clock is fake.
		assert.Equal(t, (maxRetries-1)*interval, elapsed,
			"the loop should wait between attempts and not after the final one")
	})
}

func TestStepAttemptTimeout(t *testing.T) {
	t.Run("helm with small timeout keeps the sanity floor", func(t *testing.T) {
		// Helm grants the declared timeout to each wait operation (rollout
		// wait, every hook) separately, so one attempt can span several
		// multiples of it; the budget must not shrink below the old flat cap.
		d, err := stepAttemptTimeout(&types.HelmStep{Timeout: "10m"})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("helm with large timeout keeps declared timeout", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.HelmStep{Timeout: "60m"})
		assert.NoError(t, err)
		assert.Equal(t, 60*time.Minute, d)
	})

	t.Run("helm unset defaults to 30m", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.HelmStep{})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("shell has no enforced timeout, uses default", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.ShellStep{Timeout: "10m"})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("istio upgrade 60m", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.IstioUpgradeStep{Timeout: "60m"})
		assert.NoError(t, err)
		assert.Equal(t, 60*time.Minute, d)
	})

	t.Run("istio upgrade with small timeout keeps the sanity floor", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.IstioUpgradeStep{Timeout: "10m"})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("istio upgrade unset defaults to 30m", func(t *testing.T) {
		d, err := stepAttemptTimeout(&types.IstioUpgradeStep{})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("invalid duration", func(t *testing.T) {
		_, err := stepAttemptTimeout(&types.HelmStep{Timeout: "not-a-duration"})
		assert.Error(t, err)
		_, err = stepAttemptTimeout(&types.IstioUpgradeStep{Timeout: "not-a-duration"})
		assert.Error(t, err)
	})
}

func TestStepOuterTimeout(t *testing.T) {
	t.Run("covers all attempts and backoffs", func(t *testing.T) {
		step := &types.HelmStep{
			Timeout: "15m",
			StepMeta: types.StepMeta{
				AutomatedRetry: &types.AutomatedRetry{
					MaximumRetryCount:      3,
					DurationBetweenRetries: "1m",
				},
			},
		}
		// attempt = max(15m, 30m sanity floor) = 30m
		d, err := stepOuterTimeout(step)
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout*3+2*time.Minute, d)
	})

	t.Run("small declared timeout budgets the floored attempt per retry", func(t *testing.T) {
		step := &types.HelmStep{
			Timeout: "1m",
			StepMeta: types.StepMeta{
				AutomatedRetry: &types.AutomatedRetry{
					MaximumRetryCount:      2,
					DurationBetweenRetries: "1m",
				},
			},
		}
		d, err := stepOuterTimeout(step)
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout*2+time.Minute, d)
	})

	t.Run("single attempt with small timeout keeps the sanity floor", func(t *testing.T) {
		d, err := stepOuterTimeout(&types.HelmStep{Timeout: "10m"})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("single attempt keeps declared budget", func(t *testing.T) {
		d, err := stepOuterTimeout(&types.HelmStep{Timeout: "60m"})
		assert.NoError(t, err)
		assert.Equal(t, 60*time.Minute, d)
	})

	t.Run("no declared timeout with retries scales the default budget", func(t *testing.T) {
		step := &types.ShellStep{
			StepMeta: types.StepMeta{
				AutomatedRetry: &types.AutomatedRetry{
					MaximumRetryCount:      3,
					DurationBetweenRetries: "1m",
				},
			},
		}
		d, err := stepOuterTimeout(step)
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout*3+2*time.Minute, d)
	})

	t.Run("unparseable backoff does not fail budget computation", func(t *testing.T) {
		step := &types.HelmStep{
			Timeout: "15m",
			StepMeta: types.StepMeta{
				AutomatedRetry: &types.AutomatedRetry{
					MaximumRetryCount:      3,
					DurationBetweenRetries: "not-a-duration",
				},
			},
		}
		d, err := stepOuterTimeout(step)
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout*3, d)
	})

	t.Run("arm stack delete 60m is not capped at the default", func(t *testing.T) {
		d, err := stepOuterTimeout(&types.ARMStackStep{Operation: types.ARMStackOperationDelete, Timeout: "60m"})
		assert.NoError(t, err)
		assert.Equal(t, 60*time.Minute, d)
	})

	t.Run("arm stack delete unset defaults to 30m", func(t *testing.T) {
		d, err := stepOuterTimeout(&types.ARMStackStep{Operation: types.ARMStackOperationDelete})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("arm stack create ignores timeout", func(t *testing.T) {
		d, err := stepOuterTimeout(&types.ARMStackStep{Timeout: "60m"})
		assert.NoError(t, err)
		assert.Equal(t, defaultStepContextTimeout, d)
	})

	t.Run("invalid arm stack delete duration", func(t *testing.T) {
		_, err := stepOuterTimeout(&types.ARMStackStep{Operation: types.ARMStackOperationDelete, Timeout: "soon"})
		assert.ErrorContains(t, err, "ARM stack delete step timeout")
	})

	t.Run("non-positive arm stack delete duration", func(t *testing.T) {
		_, err := stepOuterTimeout(&types.ARMStackStep{Operation: types.ARMStackOperationDelete, Timeout: "0s"})
		assert.ErrorContains(t, err, "must be positive")
	})
}

func TestWaitForRetry(t *testing.T) {
	t.Run("completes normally after duration", func(t *testing.T) {
		ctx := context.Background()
		duration := 20 * time.Millisecond

		start := time.Now()
		err := waitForRetry(ctx, duration)
		elapsed := time.Since(start)

		assert.NoError(t, err, "should return nil on normal timer completion")
		assert.GreaterOrEqual(t, elapsed, duration, "should wait at least the configured duration")
	})

	t.Run("returns context cause on cancellation", func(t *testing.T) {
		cause := fmt.Errorf("step timeout exceeded")
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)

		start := time.Now()
		err := waitForRetry(ctx, 1*time.Second)
		elapsed := time.Since(start)

		assert.Equal(t, cause, err, "should return the context cancellation cause")
		assert.Less(t, elapsed, 100*time.Millisecond, "should cancel immediately without waiting for full duration")
	})

	t.Run("stops timer and returns error on context deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		start := time.Now()
		err := waitForRetry(ctx, 1*time.Second)
		elapsed := time.Since(start)

		assert.NotNil(t, err, "should return an error on context deadline")
		assert.Less(t, elapsed, 200*time.Millisecond, "should cancel without waiting for full duration")
	})
}

// TestExecuteNodeDoesNotWaitAfterFinalAttempt guards the retry-budget
// off-by-one: once the last permitted attempt has run, no backoff may follow.
// stepOuterTimeout budgets MaximumRetryCount-1 backoffs, so waiting after the
// final attempt would overrun the budget and replace the step's error with the
// outer context's deadline.
func TestExecuteNodeDoesNotWaitAfterFinalAttempt(t *testing.T) {
	const (
		serviceGroup  = "Microsoft.Azure.ARO.HCP.Test"
		resourceGroup = "rg"
	)
	step := &types.ShellStep{
		StepMeta: types.StepMeta{
			Name: "transient",
			AutomatedRetry: &types.AutomatedRetry{
				ErrorContainsAny:       []string{"transient failure"},
				MaximumRetryCount:      2,
				DurationBetweenRetries: "10ms",
			},
		},
	}
	id := graph.Identifier{
		ServiceGroup:   serviceGroup,
		StepDependency: types.StepDependency{ResourceGroup: resourceGroup, Step: "transient"},
	}
	executionGraph := &graph.Graph{
		Services: map[string]*topology.Service{
			serviceGroup: {ServiceGroup: serviceGroup, PipelinePath: "pipeline.yaml"},
		},
		ResourceGroups: map[graph.ResourceGroupKey]*types.ResourceGroupMeta{
			{Name: resourceGroup}: {Name: resourceGroup, ResourceGroup: resourceGroup, Subscription: TEST_SUBSCRIPTION_ID},
		},
		Steps: map[graph.Identifier]types.Step{id: step},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	attempts := 0
	var executor Executor = func(_ graph.Identifier, _ types.Step, _ context.Context, _ ExecutionTarget, _ *StepRunOptions, _ *ExecutionState) (Output, DetailsProducer, error) {
		attempts++
		if attempts == step.AutomatedRetries().MaximumRetryCount {
			// Cancel the outer budget as it would be once the final backoff elapses.
			cancel()
		}
		return nil, nil, errors.New("transient failure")
	}

	_, runCount, err := executeNode(testr.New(t), executor, executionGraph, id, ctx, &PipelineRunOptions{
		SubsciptionLookupFunc: func(context.Context, string) (string, error) { return "subscription", nil },
		TopoDirLookupFunc:     func(string) (string, error) { return ".", nil },
	}, NewExecutionState())

	assert.Equal(t, 2, attempts, "the step must run exactly MaximumRetryCount times")
	assert.Equal(t, 2, runCount)
	assert.ErrorContains(t, err, "transient failure", "the step error must not be replaced by the outer context's cancellation")
}
