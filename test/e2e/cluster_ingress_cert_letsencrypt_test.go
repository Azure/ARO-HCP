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

package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// newWebhookInternalError builds the API server internal error shape produced
// when calling an admission webhook fails, with the given transport cause.
func newWebhookInternalError(cause string) error {
	return apierrors.NewInternalError(fmt.Errorf(
		"failed calling webhook \"compatibilityrequirement.operator.openshift.io\": failed to call webhook: Post \"https://compatibility-requirements-controllers-webhook-service.openshift-compatibility-requirements-operator.svc:443/validate-apiextensions-k8s-io-v1-customresourcedefinition?timeout=10s\": %s",
		cause,
	))
}

func TestIsTransientAdmissionWebhookError(t *testing.T) {
	t.Parallel()

	for _, cause := range []string{
		"tls: failed to verify certificate: x509: certificate signed by unknown authority",
		"dial tcp 10.0.10.13:443: connect: connection refused",
		"dial tcp: lookup compatibility-requirements-controllers-webhook-service.openshift-compatibility-requirements-operator.svc: no such host",
		"dial tcp 10.0.10.13:443: i/o timeout",
		"context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
		"net/http: TLS handshake timeout",
		"read tcp 10.0.10.13:443->10.0.0.1:52322: connection reset by peer",
	} {
		if !isTransientAdmissionWebhookError(newWebhookInternalError(cause)) {
			t.Errorf("expected transient webhook error for cause %q", cause)
		}
	}

	nonTransient := map[string]error{
		"not an API error": apierrors.NewForbidden(
			schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
			"challenges.acme.cert-manager.io",
			errors.New("admission webhook \"compatibilityrequirement.operator.openshift.io\" denied the request: unsupported API")),
		"webhook denial surfaced as internal error": apierrors.NewInternalError(errors.New(
			"failed calling webhook \"compatibilityrequirement.operator.openshift.io\": denied the request")),
		"internal error unrelated to webhooks":      apierrors.NewInternalError(errors.New("etcd server is misbehaving")),
		"unknown authority without webhook context": apierrors.NewInternalError(errors.New("x509: certificate signed by unknown authority")),
	}
	for name, err := range nonTransient {
		if isTransientAdmissionWebhookError(err) {
			t.Errorf("expected non-transient classification for %s", name)
		}
	}
}

// fakeCreateResource fakes the dynamic.ResourceInterface consumed by
// createResourceWithWebhookRetry. Calls to Create return the errors in
// createErrs in order; once the list is exhausted, creates succeed.
type fakeCreateResource struct {
	dynamic.ResourceInterface
	createErrs []error
	calls      int
}

func (f *fakeCreateResource) Create(_ context.Context, obj *unstructured.Unstructured, _ metav1.CreateOptions, _ ...string) (*unstructured.Unstructured, error) {
	var err error
	if f.calls < len(f.createErrs) {
		err = f.createErrs[f.calls]
	}
	f.calls++
	if err != nil {
		return nil, err
	}
	return obj, nil
}

func newWebhookRetryTestObject() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetKind("CustomResourceDefinition")
	obj.SetAPIVersion("apiextensions.k8s.io/v1")
	obj.SetName("challenges.acme.cert-manager.io")
	return obj
}

func TestCreateResourceWithWebhookRetry(t *testing.T) {
	t.Parallel()

	t.Run("recovers after a transient webhook failure", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeCreateResource{createErrs: []error{
				newWebhookInternalError("tls: failed to verify certificate: x509: certificate signed by unknown authority"),
			}}
			require.NoError(t, createResourceWithWebhookRetry(t.Context(), fake, newWebhookRetryTestObject(), logr.Discard()))
			require.Equal(t, 2, fake.calls, "a transient failure must be retried exactly once before succeeding")
		})
	})

	t.Run("stops after the attempt budget is exhausted", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			persistent := newWebhookInternalError("tls: failed to verify certificate: x509: certificate signed by unknown authority")
			fake := &fakeCreateResource{createErrs: []error{persistent, persistent, persistent, persistent}}
			err := createResourceWithWebhookRetry(t.Context(), fake, newWebhookRetryTestObject(), logr.Discard())
			require.ErrorIs(t, err, persistent)
			require.Equal(t, webhookRetryAttempts, fake.calls, "a persistent webhook failure must not be retried beyond the attempt budget")
		})
	})

	t.Run("fails fast on a non-transient error", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			denied := apierrors.NewForbidden(
				schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
				"challenges.acme.cert-manager.io",
				errors.New("admission webhook \"compatibilityrequirement.operator.openshift.io\" denied the request: unsupported API"))
			fake := &fakeCreateResource{createErrs: []error{denied}}
			err := createResourceWithWebhookRetry(t.Context(), fake, newWebhookRetryTestObject(), logr.Discard())
			require.ErrorIs(t, err, denied)
			require.Equal(t, 1, fake.calls, "a policy denial must not be retried")
		})
	})

	t.Run("treats AlreadyExists as success", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			alreadyExists := apierrors.NewAlreadyExists(
				schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
				"challenges.acme.cert-manager.io")
			fake := &fakeCreateResource{createErrs: []error{alreadyExists}}
			require.NoError(t, createResourceWithWebhookRetry(t.Context(), fake, newWebhookRetryTestObject(), logr.Discard()))
			require.Equal(t, 1, fake.calls, "AlreadyExists must not be retried")
		})
	})

	t.Run("returns the context error when canceled during the retry wait", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(webhookRetryInterval/3, cancel)
			fake := &fakeCreateResource{createErrs: []error{
				newWebhookInternalError("dial tcp 10.0.10.13:443: connect: connection refused"),
			}}
			err := createResourceWithWebhookRetry(ctx, fake, newWebhookRetryTestObject(), logr.Discard())
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, fake.calls, "cancellation during the wait must not trigger another attempt")
		})
	})
}
