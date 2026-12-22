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

package capacityreporting

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	clienttesting "k8s.io/client-go/testing"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/envtest"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hypershiftinformers "github.com/openshift/hypershift/client/informers/externalversions"

	capacityreportv1alpha1 "github.com/Azure/ARO-HCP/mgmt-agent/pkg/apis/capacityreport/v1alpha1"
	capacityreportclient "github.com/Azure/ARO-HCP/mgmt-agent/pkg/generated/clientset/versioned"
)

// Exercise status replacement through the API server with the shipped CRD.
func TestCapacityReportStatusApply(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("set KUBEBUILDER_ASSETS with make -s envtest-setup")
	}
	env := &envtest.Environment{
		BinaryAssetsDirectory: assets,
		UseExistingCluster:    ptr.To(false),
		CRDDirectoryPaths:     []string{"../../../deploy/templates/capacityreport-crd.yaml"},
		ErrorIfCRDPathMissing: true,
	}
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	cfg, err := env.Start()
	require.NoError(t, err)
	client, err := capacityreportclient.NewForConfig(cfg)
	require.NoError(t, err)
	kube := kubeinformers.NewSharedInformerFactory(nil, 0)
	hs := hypershiftinformers.NewSharedInformerFactory(nil, 0)
	hcpInformer := hs.Hypershift().V1beta1().HostedControlPlanes()
	hcInformer := hs.Hypershift().V1beta1().HostedClusters()
	metrics := metricsfake.NewSimpleClientset()
	var collectionErr error
	metrics.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &metricsv1beta1.PodMetricsList{}, collectionErr
	})
	now := time.Now().UTC().Truncate(time.Second)
	c := &CapacityReportController{
		nodeLister: kube.Core().V1().Nodes().Lister(), podLister: kube.Core().V1().Pods().Lister(),
		namespaceLister: kube.Core().V1().Namespaces().Lister(),
		hcpLister:       hcpInformer.Lister(), hcLister: hcInformer.Lister(),
		metricsClient: metrics, capacityReportClient: client, nowFunc: func() time.Time { return now },
	}
	ctx := t.Context()
	require.NoError(t, c.ensureCapacityReport(ctx))
	status := func() capacityreportv1alpha1.CapacityReportStatus {
		t.Helper()
		report, err := client.MgmtagentV1alpha1().CapacityReports().Get(ctx, capacityReportResourceName, metav1.GetOptions{})
		require.NoError(t, err)
		return report.Status
	}
	var hcps []*hypershiftv1beta1.HostedControlPlane
	for _, size := range []string{"small", "medium"} {
		hcp := newHostedControlPlane(size, size, true)
		hcp.Annotations = map[string]string{"hypershift.openshift.io/cluster": "clusters/" + size}
		hcps = append(hcps, hcp)
		require.NoError(t, hcpInformer.Informer().GetIndexer().Add(hcp))
		require.NoError(t, hcInformer.Informer().GetIndexer().Add(&hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{
			Namespace: "clusters", Name: size, Labels: map[string]string{hypershiftv1beta1.HostedClusterSizeLabel: size},
		}}))
		require.NoError(t, kube.Core().V1().Namespaces().Informer().GetIndexer().Add(newAnnotatedNamespace(size, size)))
	}
	require.NoError(t, c.syncOnce(ctx))
	first := status()
	require.Len(t, first.HostedControlPlanes.ByClusterSizingConfiguration, 2)
	require.Equal(t, []string{"medium", "small"}, first.HostedControlPlanes.ReadyResourceIDs)
	now = now.Add(time.Minute)
	require.NoError(t, hcpInformer.Informer().GetIndexer().Delete(hcps[0]))
	collectionErr = errors.New("metrics unavailable")
	require.ErrorIs(t, c.syncOnce(ctx), collectionErr)
	failed := status()
	require.Equal(t, first.HostedControlPlanes, failed.HostedControlPlanes)
	require.Equal(t, first.LastReportedAt, failed.LastReportedAt)
	require.Len(t, failed.Conditions, 1)
	require.Equal(t, metav1.ConditionFalse, failed.Conditions[0].Status)
	require.Equal(t, capacityreportv1alpha1.ReasonDataCollectionFailed, failed.Conditions[0].Reason)
	collectionErr = nil
	require.NoError(t, c.syncOnce(ctx))
	remaining := status().HostedControlPlanes
	require.Len(t, remaining.ByClusterSizingConfiguration, 1)
	require.Equal(t, "medium", remaining.ByClusterSizingConfiguration[0].Size)
	require.Equal(t, []string{"medium"}, remaining.ReadyResourceIDs)
	require.NoError(t, hcpInformer.Informer().GetIndexer().Delete(hcps[1]))
	require.NoError(t, c.syncOnce(ctx))
	empty := status().HostedControlPlanes
	require.Empty(t, empty.ByClusterSizingConfiguration)
	require.Empty(t, empty.ReadyResourceIDs)
}
