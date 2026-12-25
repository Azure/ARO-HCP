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

package verifiers

import (
	"context"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"

	"k8s.io/client-go/rest"

	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	"github.com/Azure/ARO-HCP/test/util/framework"
)

func probeConsole(ctx context.Context, url string) error {
	if err := framework.TestHTTPSConnectivity(ctx, url, 10*time.Second, true); err != nil {
		return fmt.Errorf("console %q is unreachable: %w", url, err)
	}
	return nil
}

type verifyConsoleAvailable struct {
	client        *hcpsdk20240610preview.HcpOpenShiftClustersClient
	resourceGroup string
	clusterName   string
	timeout       time.Duration
	URL           string
}

// VerifyConsoleAvailable waits for the ARM-published console URL to answer an
// HTTPS request. On success, URL holds the endpoint for subsequent probes.
func VerifyConsoleAvailable(client *hcpsdk20240610preview.HcpOpenShiftClustersClient, resourceGroup, clusterName string, timeout time.Duration) *verifyConsoleAvailable {
	return &verifyConsoleAvailable{client: client, resourceGroup: resourceGroup, clusterName: clusterName, timeout: timeout}
}

func (v *verifyConsoleAvailable) Name() string { return "VerifyConsoleAvailable" }

func (v *verifyConsoleAvailable) Verify(ctx context.Context, config *rest.Config) error {
	return pollUntilReady(ctx, v.Name(), v.timeout, DefaultPollInterval, config, 0, nil, func(ctx context.Context) error {
		cluster, err := framework.GetHCPCluster20240610(ctx, v.client, v.resourceGroup, v.clusterName)
		if err != nil {
			return fmt.Errorf("get cluster %q for console URL: %w", v.clusterName, err)
		}
		if cluster.Properties == nil || cluster.Properties.Console == nil || cluster.Properties.Console.URL == nil || *cluster.Properties.Console.URL == "" {
			return fmt.Errorf("cluster %q has not published a console URL", v.clusterName)
		}
		url := *cluster.Properties.Console.URL
		if err := probeConsole(ctx, url); err != nil {
			return err
		}
		v.URL = url
		ginkgo.GinkgoLogr.Info("Console is reachable", "url", url)
		return nil
	})
}

type verifyConsoleReachable struct{ url string }

// VerifyConsoleReachable probes the given console URL once.
func VerifyConsoleReachable(url string) HostedClusterVerifier {
	return verifyConsoleReachable{url: url}
}

func (v verifyConsoleReachable) Name() string { return "VerifyConsoleReachable" }

func (v verifyConsoleReachable) Verify(ctx context.Context, _ *rest.Config) error {
	return probeConsole(ctx, v.url)
}

type verifyConsoleReachableUntil struct {
	url      string
	done     <-chan struct{}
	timeout  time.Duration
	interval time.Duration
}

// VerifyConsoleReachableUntil fails on the first unsuccessful probe while the
// operation is in progress. The caller closes done when the operation returns.
func VerifyConsoleReachableUntil(url string, done <-chan struct{}, timeout time.Duration) HostedClusterVerifier {
	return verifyConsoleReachableUntil{url: url, done: done, timeout: timeout, interval: DefaultPollInterval}
}

func (v verifyConsoleReachableUntil) Name() string { return "VerifyConsoleReachableUntil" }

func (v verifyConsoleReachableUntil) Verify(ctx context.Context, _ *rest.Config) error {
	if v.timeout <= 0 {
		return fmt.Errorf("%s: timeout must be > 0, got %s", v.Name(), v.timeout)
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	start := time.Now()
	for ctx.Err() == nil {
		select {
		case <-v.done:
			logVerifierTiming(v.Name(), "succeeded", time.Since(start))
			return nil
		default:
		}
		if err := probeConsole(ctx, v.url); err != nil {
			return fmt.Errorf("after %s: %w", time.Since(start).Round(time.Second), err)
		}
		select {
		case <-ctx.Done():
		case <-v.done:
		case <-time.After(v.interval):
		}
	}
	return fmt.Errorf("monitoring console %q after %s: %w", v.url, time.Since(start).Round(time.Second), ctx.Err())
}
