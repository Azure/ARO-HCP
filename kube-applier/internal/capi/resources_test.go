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

package capi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var (
	preferredGVR = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "clusters"}
	legacyGVR    = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "clusters"}
)

func TestListReturnsClientForSelectedVersion(t *testing.T) {
	for _, tc := range []struct {
		name         string
		preferredErr error
		wantVersion  schema.GroupVersionResource
	}{
		{name: "preferred version", wantVersion: preferredGVR},
		{
			name:         "unserved endpoint",
			preferredErr: apierrors.NewNotFound(preferredGVR.GroupResource(), ""),
			wantVersion:  legacyGVR,
		},
		{
			name:         "no matching API",
			preferredErr: &apimeta.NoResourceMatchError{PartialResource: preferredGVR},
			wantVersion:  legacyGVR,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cluster := &unstructured.Unstructured{}
			cluster.SetGroupVersionKind(tc.wantVersion.GroupVersion().WithKind("Cluster"))
			cluster.SetNamespace("control-plane")
			cluster.SetName("test-cluster")
			cluster.SetFinalizers([]string{"cluster.cluster.x-k8s.io"})
			client := newTestClient(cluster)
			client.PrependReactor("list", "clusters", func(action clienttesting.Action) (bool, runtime.Object, error) {
				return action.GetResource() == preferredGVR && tc.preferredErr != nil, nil, tc.preferredErr
			})

			items, endpoint, err := List(ctx, client, "control-plane", "clusters")
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, cluster.GetAPIVersion(), items[0].GetAPIVersion())
			items[0].SetFinalizers(nil)
			updated, err := endpoint.Update(ctx, &items[0], metav1.UpdateOptions{})
			require.NoError(t, err)
			require.Empty(t, updated.GetFinalizers())

			actions := client.Actions()
			if tc.wantVersion == legacyGVR {
				require.Len(t, actions, 3)
			} else {
				require.Len(t, actions, 2)
			}
			require.Equal(t, preferredGVR, actions[0].GetResource())
			require.Equal(t, tc.wantVersion, actions[len(actions)-2].GetResource())
			require.Equal(t, tc.wantVersion, actions[len(actions)-1].GetResource())
			require.Equal(t, "update", actions[len(actions)-1].GetVerb())
		})
	}
}

func TestListDoesNotFallBackOnOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "server error", err: apierrors.NewInternalError(context.DeadlineExceeded)},
		{name: "namespace missing", err: apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "control-plane")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			client.PrependReactor("list", "clusters", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, tc.err
			})
			items, endpoint, err := List(context.Background(), client, "control-plane", "clusters")
			require.ErrorIs(t, err, tc.err)
			require.Nil(t, items)
			require.Nil(t, endpoint)
			require.Len(t, client.Actions(), 1)
			require.Equal(t, preferredGVR, client.Actions()[0].GetResource())
		})
	}
}

func TestListPaginationStaysOnSelectedVersion(t *testing.T) {
	for _, secondPageFails := range []bool{false, true} {
		name := "complete list"
		if secondPageFails {
			name = "failed continuation"
		}
		t.Run(name, func(t *testing.T) {
			client := newTestClient()
			notFound := apierrors.NewNotFound(preferredGVR.GroupResource(), "")
			client.PrependReactor("list", "clusters", func(action clienttesting.Action) (bool, runtime.Object, error) {
				page := &unstructured.UnstructuredList{}
				page.SetGroupVersionKind(preferredGVR.GroupVersion().WithKind("ClusterList"))
				item := &unstructured.Unstructured{}
				item.SetGroupVersionKind(preferredGVR.GroupVersion().WithKind("Cluster"))
				options := action.(clienttesting.ListActionImpl).GetListOptions()
				require.Equal(t, int64(500), options.Limit)
				if options.Continue == "" {
					page.SetContinue("next")
					item.SetName("first")
				} else {
					require.Equal(t, "next", options.Continue)
					if secondPageFails {
						return true, nil, notFound
					}
					item.SetName("second")
				}
				page.Items = []unstructured.Unstructured{*item}
				return true, page, nil
			})

			items, endpoint, err := List(context.Background(), client, "control-plane", "clusters")
			require.Len(t, client.Actions(), 2)
			for _, action := range client.Actions() {
				require.Equal(t, preferredGVR, action.GetResource())
			}
			if secondPageFails {
				require.ErrorIs(t, err, notFound)
				require.Nil(t, items)
				require.Nil(t, endpoint)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 2)
			require.Equal(t, "first", items[0].GetName())
			require.Equal(t, "second", items[1].GetName())
		})
	}
}

func newTestClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{preferredGVR: "ClusterList", legacyGVR: "ClusterList"}, objects...)
}
