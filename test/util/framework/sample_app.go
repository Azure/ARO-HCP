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
	"embed"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	sigyaml "sigs.k8s.io/yaml"
)

//go:embed artifacts/serving_app
var servingAppFiles embed.FS

// SampleAppDeployment holds the resources created by DeploySampleApp.
type SampleAppDeployment struct {
	Namespace string
	RouteHost string
}

// DeploySampleApp creates a simple web app (agnhost serve-hostname) with a
// Service and Route in a new namespace on the given cluster. It returns the
// namespace name and the route host once the route is assigned a hostname.
// The nodeSelector parameter is optional; if provided, the first map is applied
// to the deployment's pod template.
func DeploySampleApp(ctx context.Context, adminRESTConfig *rest.Config, nodeSelector ...map[string]string) (*SampleAppDeployment, error) {
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	namespace, err := kubeClient.CoreV1().Namespaces().Create(
		ctx,
		&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "e2e-sample-app-",
			},
		},
		metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to create namespace: %w", err)
	}
	nsName := namespace.Name

	dynamicClient, err := dynamic.NewForConfig(adminRESTConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	deploymentYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/deployment.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to read deployment.yaml: %w", err)
	}

	if len(nodeSelector) > 0 && nodeSelector[0] != nil {
		deploymentYAML, err = injectNodeSelector(deploymentYAML, nodeSelector[0])
		if err != nil {
			return nil, err
		}
	}

	serviceYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/service.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to read service.yaml: %w", err)
	}
	routeYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/route.yaml")
	if err != nil {
		return nil, fmt.Errorf("failed to read route.yaml: %w", err)
	}

	deployment, err := createResource(ctx, dynamicClient, nsName, deploymentYAML)
	if err != nil {
		return nil, fmt.Errorf("failed to create deployment: %w", err)
	}
	service, err := createResource(ctx, dynamicClient, nsName, serviceYAML)
	if err != nil {
		return nil, fmt.Errorf("failed to create service: %w", err)
	}
	route, err := createResource(ctx, dynamicClient, nsName, routeYAML)
	if err != nil {
		return nil, fmt.Errorf("failed to create route: %w", err)
	}
	klog.InfoS("created sample app resources",
		"namespace", nsName,
		"deployment", deployment.GetName(),
		"service", service.GetName(),
		"route", route.GetName(),
	)

	routeGVR := schema.GroupVersionResource{Group: "route.openshift.io", Version: "v1", Resource: "routes"}

	// Wait for route to get a hostname
	var host string
	var lastErr error
	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		currRoute, err := dynamicClient.Resource(routeGVR).
			Namespace(nsName).Get(ctx, route.GetName(), metav1.GetOptions{})
		if err != nil {
			lastErr = err
			return false, nil
		}
		host, _, _ = unstructured.NestedString(currRoute.Object, "spec", "host")
		return len(host) > 0, nil
	})
	if err != nil {
		if lastErr != nil {
			return nil, fmt.Errorf("timed out waiting for route host to be assigned: %w", lastErr)
		}
		return nil, fmt.Errorf("timed out waiting for route host to be assigned: %w", err)
	}

	return &SampleAppDeployment{
		Namespace: nsName,
		RouteHost: host,
	}, nil
}

// injectNodeSelector adds a nodeSelector to a Deployment YAML's pod template.
// It rejects a manifest without the spec.template.spec path, so a fixture
// change cannot silently drop the selector again.
func injectNodeSelector(deploymentYAML []byte, nodeSelector map[string]string) ([]byte, error) {
	var deploymentMap map[string]any
	if err := sigyaml.Unmarshal(deploymentYAML, &deploymentMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal deployment YAML: %w", err)
	}
	// NestedFieldNoCopy returns the actual nested map, not a copy, so the
	// selector assignment below mutates deploymentMap.
	templateSpecValue, found, err := unstructured.NestedFieldNoCopy(deploymentMap, "spec", "template", "spec")
	if err != nil {
		return nil, fmt.Errorf("failed to read the deployment pod template: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("deployment YAML has no spec.template.spec path to carry a nodeSelector")
	}
	templateSpec, ok := templateSpecValue.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("deployment pod template spec is not a map")
	}
	templateSpec["nodeSelector"] = nodeSelector
	return sigyaml.Marshal(deploymentMap)
}

// SampleAppManifests returns the serving app's Deployment, Service, and Route
// as a multi-document YAML string with each resource's namespace set to the
// given value. This is the same set of resources created by DeploySampleApp,
// but in a form suitable for `kubectl apply -f -` (e.g. from a VM when KAS
// is not directly reachable from the test runner).
func SampleAppManifests(namespace string) (string, error) {
	deploymentYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/deployment.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to read deployment.yaml: %w", err)
	}
	serviceYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/service.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to read service.yaml: %w", err)
	}
	routeYAML, err := servingAppFiles.ReadFile("artifacts/serving_app/route.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to read route.yaml: %w", err)
	}

	// Inject namespace into each document by unmarshalling, setting namespace,
	// and remarshalling.
	var docs []string
	for _, raw := range [][]byte{deploymentYAML, serviceYAML, routeYAML} {
		obj := &unstructured.Unstructured{}
		if err := sigyaml.Unmarshal(raw, obj); err != nil {
			return "", fmt.Errorf("failed to unmarshal manifest: %w", err)
		}
		obj.SetNamespace(namespace)
		patched, err := sigyaml.Marshal(obj.Object)
		if err != nil {
			return "", fmt.Errorf("failed to marshal manifest: %w", err)
		}
		docs = append(docs, string(patched))
	}

	return strings.Join(docs, "---\n"), nil
}

// createResource unmarshals YAML into an unstructured object and creates it
// via the dynamic client.
func createResource(ctx context.Context, dynamicClient dynamic.Interface, namespace string, resourceBytes []byte) (*unstructured.Unstructured, error) {
	desiredObj := &unstructured.Unstructured{}
	if err := sigyaml.Unmarshal(resourceBytes, desiredObj); err != nil {
		return nil, err
	}
	desiredObj.SetNamespace(namespace)

	gvk := desiredObj.GroupVersionKind()
	gvr, _ := meta.UnsafeGuessKindToResource(gvk)

	return dynamicClient.Resource(gvr).Namespace(namespace).Create(ctx, desiredObj, metav1.CreateOptions{})
}
