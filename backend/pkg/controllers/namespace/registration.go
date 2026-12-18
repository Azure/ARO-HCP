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

package namespace

import (
	"strings"

	"github.com/Azure/ARO-HCP/backend/pkg/controllers/controllerconfig"
)

func registerHostedClusterNamespaceController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateHostedClusterNamespaceController, true),
	}
}

func instantiateHostedClusterNamespaceController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return NewHostedClusterNamespaceController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.MaestroSourceEnvironmentIdentifier,
	), nil
}

func registerControlPlaneNamespaceController() controllerconfig.ControllerRegistration {
	return controllerconfig.ControllerRegistration{
		Workers:     20,
		Instantiate: controllerconfig.WithCacheSyncs(instantiateControlPlaneNamespaceController, true),
	}
}

func instantiateControlPlaneNamespaceController(controllerContext controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
	return NewControlPlaneNamespaceController(
		controllerContext.ResourcesDBClient,
		controllerContext.KubeApplierDBClients,
		controllerContext.BackendInformers,
		controllerContext.UnionKubeApplierInformers,
		controllerContext.MaestroSourceEnvironmentIdentifier,
	), nil
}

func Register(registry map[string]controllerconfig.ControllerRegistration) {
	registry[strings.ToLower(HostedClusterNamespaceControllerName)] = registerHostedClusterNamespaceController()
	registry[strings.ToLower(ControlPlaneNamespaceControllerName)] = registerControlPlaneNamespaceController()
}
