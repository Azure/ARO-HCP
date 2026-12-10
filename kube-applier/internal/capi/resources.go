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

// Package capi selects the Kubernetes API endpoint for Cluster API resources.
package capi

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const group = "cluster.x-k8s.io"

// List returns all objects and the namespaced client used to list them. Use
// that client for subsequent writes to keep them on the same API version.
func List(ctx context.Context, client dynamic.Interface, namespace, resource string) ([]unstructured.Unstructured, dynamic.ResourceInterface, error) {
	// v1beta2 is the storage version on current management clusters, so
	// its writes can succeed while the HyperShift conversion webhook is down.
	gvr := schema.GroupVersionResource{Group: group, Version: "v1beta2", Resource: resource}
	endpoint := client.Resource(gvr).Namespace(namespace)
	options := metav1.ListOptions{Limit: 500}
	page, err := endpoint.List(ctx, options)
	if versionUnserved(err) {
		gvr.Version = "v1beta1"
		endpoint = client.Resource(gvr).Namespace(namespace)
		page, err = endpoint.List(ctx, options)
	}
	if err != nil {
		return nil, nil, err
	}

	items := page.Items
	for page.GetContinue() != "" {
		options.Continue = page.GetContinue()
		page, err = endpoint.List(ctx, options)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, page.Items...)
	}
	return items, endpoint, nil
}

func versionUnserved(err error) bool {
	if apimeta.IsNoMatchError(err) {
		return true
	}
	if !apierrors.IsNotFound(err) {
		return false
	}
	// A named 404 can refer to the namespace rather than the endpoint.
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		details := status.Status().Details
		return details == nil || details.Name == ""
	}
	return true
}
