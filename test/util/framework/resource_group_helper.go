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

package framework

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v6"
)

// GetPrivateKASInternalIP finds the private IP address of the internal load
// balancer created by HyperShift for the KAS in a private cluster. The KAS LB
// is identified by two checks, both verified against a real cluster:
//   - LB name starts with "int-" (HyperShift's naming convention for the KAS LB)
//   - frontend IP has a load balancing rule named "kube-apiserver"
//
// Using both checks together makes the lookup robust even when multiple
// internal LBs exist (e.g. a private ingress LB in a fully-private cluster).
func GetPrivateKASInternalIP(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, managedResourceGroup string) (string, error) {
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get subscription ID: %w", err)
	}

	azCreds, err := tc.AzureCredential()
	if err != nil {
		return "", fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	lbClient, err := armnetwork.NewLoadBalancersClient(subscriptionID, azCreds, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create load balancers client: %w", err)
	}

	pager := lbClient.NewListPager(managedResourceGroup, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to list load balancers in %q: %w", managedResourceGroup, err)
		}
		for _, lb := range page.Value {
			if lb.Name == nil || !strings.HasPrefix(*lb.Name, "int-") {
				continue
			}
			if lb.Properties == nil || lb.Properties.FrontendIPConfigurations == nil {
				continue
			}
			for _, fip := range lb.Properties.FrontendIPConfigurations {
				if fip.Properties == nil || fip.Properties.PrivateIPAddress == nil || fip.Properties.PublicIPAddress != nil {
					continue
				}
				for _, rule := range fip.Properties.LoadBalancingRules {
					if rule.ID != nil && strings.HasSuffix(*rule.ID, "/kube-apiserver") {
						return *fip.Properties.PrivateIPAddress, nil
					}
				}
			}
		}
	}

	return "", fmt.Errorf("no KAS internal load balancer found in managed resource group %q", managedResourceGroup)
}

// NodeOutboundLoadBalancerState summarizes the node-outbound-facing load
// balancer(s) in a managed resource group — i.e. every LB except the
// "int-"-prefixed internal KAS/ingress LBs, which are unrelated to node
// egress. In practice this is the single shared LB (named after the
// cluster's infraID) that CS pre-creates and the CCM also manages for public
// ingress.
type NodeOutboundLoadBalancerState struct {
	// OutboundRuleCount is the total count of OutboundRules across the
	// matched load balancer(s). CS creates exactly one outbound rule (plus
	// 9 egress public IPs) when outboundType=LoadBalancer, and none when
	// outboundType=UserDefinedRouting.
	OutboundRuleCount int
	// FrontendIPConfigCount is the total count of FrontendIPConfigurations
	// across the matched load balancer(s). Under LoadBalancer outbound type
	// this is 10 (9 egress + 1 ingress) once ingress comes up; under
	// UserDefinedRouting it is at most 1 (the CCM-created ingress frontend).
	FrontendIPConfigCount int
}

// GetNodeOutboundLoadBalancerState lists load balancers in the managed
// resource group and sums OutboundRules/FrontendIPConfigurations across every
// non-internal one. Use this to assert that UserDefinedRouting actually
// suppressed CS's egress-rule and egress-IP provisioning, rather than relying
// on NAT Gateway subnet precedence to mask the absence of that assertion —
// NAT Gateway outranks LB outbound rules on the same subnet, so an egress-IP
// check alone cannot distinguish UserDefinedRouting from LoadBalancer.
func GetNodeOutboundLoadBalancerState(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, managedResourceGroup string) (NodeOutboundLoadBalancerState, error) {
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return NodeOutboundLoadBalancerState{}, fmt.Errorf("failed to get subscription ID: %w", err)
	}

	azCreds, err := tc.AzureCredential()
	if err != nil {
		return NodeOutboundLoadBalancerState{}, fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	lbClient, err := armnetwork.NewLoadBalancersClient(subscriptionID, azCreds, nil)
	if err != nil {
		return NodeOutboundLoadBalancerState{}, fmt.Errorf("failed to create load balancers client: %w", err)
	}

	var state NodeOutboundLoadBalancerState
	pager := lbClient.NewListPager(managedResourceGroup, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return NodeOutboundLoadBalancerState{}, fmt.Errorf("failed to list load balancers in %q: %w", managedResourceGroup, err)
		}
		for _, lb := range page.Value {
			if lb.Name == nil || strings.HasPrefix(*lb.Name, "int-") {
				continue
			}
			if lb.Properties == nil {
				continue
			}
			state.OutboundRuleCount += len(lb.Properties.OutboundRules)
			state.FrontendIPConfigCount += len(lb.Properties.FrontendIPConfigurations)
		}
	}

	return state, nil
}

// NodeEffectiveDefaultRoute is the 0.0.0.0/0 route Azure reports as actually in
// effect on a worker node's NIC, as opposed to what a route table says should be
// there. Source distinguishes Azure's built-in route ("Default") from one the
// customer installed via a route table ("User").
type NodeEffectiveDefaultRoute struct {
	// NICName is the NIC the route was read from, for log attribution.
	NICName string
	// Source is the armnetwork EffectiveRouteSource value, e.g. "Default" or "User".
	Source string
	// NextHopType is e.g. "Internet", "VirtualAppliance", "None".
	NextHopType string
	// NextHopIPAddresses is populated for VirtualAppliance next hops.
	NextHopIPAddresses []string
	// State is the armnetwork EffectiveRouteState value: "Active" or "Invalid".
	State string
	// AllDefaultRoutes renders every 0.0.0.0/0 route Azure returned, so a failed
	// assertion reports the whole picture instead of just the one route that was
	// selected. Azure keeps the overridden built-in route in the response rather
	// than dropping it, so this is routinely longer than one entry.
	AllDefaultRoutes []string
}

// GetNodeEffectiveDefaultRoute reads the effective route table of the first NIC
// in the managed resource group that is attached to a VM, and returns the route
// matching 0.0.0.0/0.
//
// This exists because every prior UDR test asserted on what was *deployed*
// (a NAT Gateway was attached, no LB outbound rule was created) and never on
// what the node's data path actually resolved to. Azure always supplies a
// built-in default route, so "a route exists" is not evidence; Source == "User"
// is. All worker NICs in a node pool share one subnet and therefore one
// effective default route, so reading the first is sufficient.
func GetNodeEffectiveDefaultRoute(ctx context.Context, tc interface {
	SubscriptionID(ctx context.Context) (string, error)
	AzureCredential() (azcore.TokenCredential, error)
}, managedResourceGroup string) (NodeEffectiveDefaultRoute, error) {
	subscriptionID, err := tc.SubscriptionID(ctx)
	if err != nil {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to get subscription ID: %w", err)
	}

	azCreds, err := tc.AzureCredential()
	if err != nil {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to get Azure credentials: %w", err)
	}

	nicClient, err := armnetwork.NewInterfacesClient(subscriptionID, azCreds, nil)
	if err != nil {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to create network interfaces client: %w", err)
	}

	var nicName string
	pager := nicClient.NewListPager(managedResourceGroup, nil)
	for pager.More() && nicName == "" {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to list network interfaces in %q: %w", managedResourceGroup, err)
		}
		for _, nic := range page.Value {
			// An unattached NIC has no effective route table; GetEffectiveRouteTable
			// fails on it rather than returning an empty result.
			if nic.Name == nil || nic.Properties == nil || nic.Properties.VirtualMachine == nil {
				continue
			}
			nicName = *nic.Name
			break
		}
	}
	if nicName == "" {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("found no VM-attached network interface in managed resource group %q", managedResourceGroup)
	}

	poller, err := nicClient.BeginGetEffectiveRouteTable(ctx, managedResourceGroup, nicName, nil)
	if err != nil {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to begin reading effective route table for NIC %q: %w", nicName, err)
	}
	result, err := poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: 5 * time.Second})
	if err != nil {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("failed to read effective route table for NIC %q: %w", nicName, err)
	}

	// Azure returns every 0.0.0.0/0 route, not just the one that wins. When a route
	// table overrides the built-in default, the response holds both the user route
	// (State "Active") and the built-in one (State "Invalid"). Selecting by position
	// would therefore report "Default" on a correctly-routed NIC, so select on State
	// and keep the rest for diagnostics.
	var candidates []NodeEffectiveDefaultRoute
	for _, route := range result.Value {
		if route == nil {
			continue
		}
		isDefault := false
		for _, prefix := range route.AddressPrefix {
			if prefix != nil && *prefix == "0.0.0.0/0" {
				isDefault = true
				break
			}
		}
		if !isDefault {
			continue
		}
		effective := NodeEffectiveDefaultRoute{NICName: nicName}
		if route.Source != nil {
			effective.Source = string(*route.Source)
		}
		if route.NextHopType != nil {
			effective.NextHopType = string(*route.NextHopType)
		}
		if route.State != nil {
			effective.State = string(*route.State)
		}
		for _, hop := range route.NextHopIPAddress {
			if hop != nil {
				effective.NextHopIPAddresses = append(effective.NextHopIPAddresses, *hop)
			}
		}
		candidates = append(candidates, effective)
	}
	if len(candidates) == 0 {
		return NodeEffectiveDefaultRoute{}, fmt.Errorf("no 0.0.0.0/0 route found in the effective route table of NIC %q in %q", nicName, managedResourceGroup)
	}

	summary := make([]string, 0, len(candidates))
	for _, c := range candidates {
		summary = append(summary, fmt.Sprintf("{source=%s state=%s nextHopType=%s nextHopIPs=%v}",
			c.Source, c.State, c.NextHopType, c.NextHopIPAddresses))
	}

	// Fall through to the first candidate when nothing is Active so the caller's
	// assertion fails against real data, with the full set attached, rather than
	// against a zero value.
	selected := candidates[0]
	for _, c := range candidates {
		if c.State == string(armnetwork.EffectiveRouteStateActive) {
			selected = c
			break
		}
	}
	selected.AllDefaultRoutes = summary
	return selected, nil
}
