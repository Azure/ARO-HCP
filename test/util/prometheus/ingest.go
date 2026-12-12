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

package prometheus

import (
	"context"
	"fmt"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
)

const prometheusMetricsStream = "Microsoft-PrometheusMetrics"

// PrometheusIngest is a dedicated DCE + DCR that remote-writes Prometheus
// samples into a customer Azure Monitor workspace. Names are not the
// managed MA_* DCR Azure creates for AKS addons.
type PrometheusIngest struct {
	DCEName        string
	DCRName        string
	DCRResourceID  string
	RemoteWriteURL string
}

// CreatePrometheusIngest creates a Linux DCE and DCR in the customer resource
// group, pointed at workspaceResourceID, and returns the remote-write URL.
func CreatePrometheusIngest(ctx context.Context, cred azcore.TokenCredential, subscriptionID, resourceGroup, location, workspaceResourceID, dceName, dcrName string) (*PrometheusIngest, error) {
	dceClient, err := armmonitor.NewDataCollectionEndpointsClient(subscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create data collection endpoints client: %w", err)
	}
	_, err = dceClient.Create(ctx, resourceGroup, dceName, &armmonitor.DataCollectionEndpointsClientCreateOptions{
		Body: &armmonitor.DataCollectionEndpointResource{
			Location: to.Ptr(location),
			Kind:     to.Ptr(armmonitor.KnownDataCollectionEndpointResourceKindLinux),
			Properties: &armmonitor.DataCollectionEndpointResourceProperties{
				Description: to.Ptr("ARO-HCP customer AMW spike DCE"),
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create data collection endpoint %s: %w", dceName, err)
	}

	var dce *armmonitor.DataCollectionEndpointResource
	deadline := time.Now().Add(10 * time.Minute)
	for {
		got, getErr := dceClient.Get(ctx, resourceGroup, dceName, nil)
		if getErr == nil && got.ID != nil && got.Properties != nil && got.Properties.MetricsIngestion != nil && got.Properties.MetricsIngestion.Endpoint != nil && *got.Properties.MetricsIngestion.Endpoint != "" {
			dce = &got.DataCollectionEndpointResource
			break
		}
		if time.Now().After(deadline) {
			if getErr != nil {
				return nil, fmt.Errorf("data collection endpoint %s never became ready: %w", dceName, getErr)
			}
			return nil, fmt.Errorf("data collection endpoint %s never exposed a metrics ingestion endpoint", dceName)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for data collection endpoint %s: %w", dceName, ctx.Err())
		case <-time.After(10 * time.Second):
		}
	}

	promStream := armmonitor.KnownDataFlowStreams(prometheusMetricsStream)
	dcrClient, err := armmonitor.NewDataCollectionRulesClient(subscriptionID, cred, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create data collection rules client: %w", err)
	}
	_, err = dcrClient.Create(ctx, resourceGroup, dcrName, &armmonitor.DataCollectionRulesClientCreateOptions{
		Body: &armmonitor.DataCollectionRuleResource{
			Location: to.Ptr(location),
			Kind:     to.Ptr(armmonitor.KnownDataCollectionRuleResourceKindLinux),
			Properties: &armmonitor.DataCollectionRuleResourceProperties{
				DataCollectionEndpointID: dce.ID,
				Description:              to.Ptr("ARO-HCP customer AMW spike DCR"),
				DataFlows: []*armmonitor.DataFlow{
					{
						Destinations: []*string{to.Ptr("MonitoringAccount1")},
						Streams:      []*armmonitor.KnownDataFlowStreams{&promStream},
					},
				},
				DataSources: &armmonitor.DataCollectionRuleDataSources{
					PrometheusForwarder: []*armmonitor.PrometheusForwarderDataSource{
						{
							Name: to.Ptr("PrometheusDataSource"),
							Streams: []*armmonitor.KnownPrometheusForwarderDataSourceStreams{
								to.Ptr(armmonitor.KnownPrometheusForwarderDataSourceStreamsMicrosoftPrometheusMetrics),
							},
						},
					},
				},
				Destinations: &armmonitor.DataCollectionRuleDestinations{
					MonitoringAccounts: []*armmonitor.MonitoringAccountDestination{
						{
							AccountResourceID: to.Ptr(workspaceResourceID),
							Name:              to.Ptr("MonitoringAccount1"),
						},
					},
				},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create data collection rule %s: %w", dcrName, err)
	}

	var dcr *armmonitor.DataCollectionRuleResource
	deadline = time.Now().Add(10 * time.Minute)
	for {
		got, getErr := dcrClient.Get(ctx, resourceGroup, dcrName, nil)
		if getErr == nil && got.ID != nil && got.Properties != nil && got.Properties.ImmutableID != nil && *got.Properties.ImmutableID != "" {
			dcr = &got.DataCollectionRuleResource
			break
		}
		if time.Now().After(deadline) {
			if getErr != nil {
				return nil, fmt.Errorf("data collection rule %s never became ready: %w", dcrName, getErr)
			}
			return nil, fmt.Errorf("data collection rule %s never exposed an immutable ID", dcrName)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for data collection rule %s: %w", dcrName, ctx.Err())
		case <-time.After(10 * time.Second):
		}
	}

	ingestEndpoint := *dce.Properties.MetricsIngestion.Endpoint
	remoteWriteURL := fmt.Sprintf("%s/dataCollectionRules/%s/streams/%s/api/v1/write?api-version=2023-04-24", ingestEndpoint, *dcr.Properties.ImmutableID, prometheusMetricsStream)
	return &PrometheusIngest{
		DCEName:        dceName,
		DCRName:        dcrName,
		DCRResourceID:  *dcr.ID,
		RemoteWriteURL: remoteWriteURL,
	}, nil
}
