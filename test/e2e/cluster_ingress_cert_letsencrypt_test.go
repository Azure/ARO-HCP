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
	"errors"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestIsTransientAdmissionWebhookError(t *testing.T) {
	internalWebhookError := func(cause string) error {
		return apierrors.NewInternalError(fmt.Errorf(
			"failed calling webhook \"compatibilityrequirement.operator.openshift.io\": failed to call webhook: Post \"https://compatibility-requirements-controllers-webhook-service.openshift-compatibility-requirements-operator.svc:443/validate-apiextensions-k8s-io-v1-customresourcedefinition?timeout=10s\": %s",
			cause,
		))
	}

	for _, cause := range []string{
		"tls: failed to verify certificate: x509: certificate signed by unknown authority",
		"dial tcp 10.0.10.13:443: connect: connection refused",
		"dial tcp: lookup compatibility-requirements-controllers-webhook-service.openshift-compatibility-requirements-operator.svc: no such host",
		"dial tcp 10.0.10.13:443: i/o timeout",
		"context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
		"tls: handshake timeout",
		"read tcp 10.0.10.13:443->10.0.0.1:52322: connection reset by peer",
	} {
		if !isTransientAdmissionWebhookError(internalWebhookError(cause)) {
			t.Errorf("expected transient webhook error for cause %q", cause)
		}
	}

	nonTransient := map[string]error{
		"not an API error": errors.New("plain error"),
		"policy denial (403)": apierrors.NewForbidden(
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
