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

// CiliumChartVersion is the Cilium Helm chart version for InstallCiliumChart.
const CiliumChartVersion = "1.19.2"

// NewCiliumChartValues returns Helm values for a Cilium install that chains
// to Multus through the CiliumCNIConfigMapName conflist and allocates pod
// CIDRs from the cluster pool. Each call returns new maps, so a caller can
// change the values before the install.
func NewCiliumChartValues(podCIDR string, hostPrefix int32, tunnelPort int) map[string]any {
	return map[string]any{
		"debug": map[string]any{
			"enabled": true,
		},
		"k8s": map[string]any{
			"requireIPv4PodCIDR": true,
		},
		"logSystemLoad": true,
		"bpf": map[string]any{
			"preallocateMaps": true,
		},
		"ipv4": map[string]any{
			"enabled": true,
		},
		"ipv6": map[string]any{
			"enabled": false,
		},
		"identityChangeGracePeriod": "0s",
		"ipam": map[string]any{
			"mode": "cluster-pool",
			"operator": map[string]any{
				"clusterPoolIPv4PodCIDRList": podCIDR,
				"clusterPoolIPv4MaskSize":    hostPrefix,
			},
		},
		"endpointRoutes": map[string]any{
			"enabled": true,
		},
		"tunnelPort": tunnelPort,
		"cni": map[string]any{
			"binPath":      "/var/lib/cni/bin",
			"confPath":     "/var/run/multus/cni/net.d",
			"chainingMode": "portmap",
			"configMap":    CiliumCNIConfigMapName,
		},
		"prometheus": map[string]any{
			"serviceMonitor": map[string]any{
				"enabled": false,
			},
		},
		"hubble": map[string]any{
			"tls": map[string]any{
				"enabled": false,
			},
		},
	}
}
