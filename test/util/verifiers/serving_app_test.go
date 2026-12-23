// Copyright 2025 Microsoft Corporation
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
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/Azure/ARO-HCP/test/util/framework"
)

func TestServingPodPoolObservation(t *testing.T) {
	const poolName = "autonode-e2e"
	const nodeName = "aks-autonode-e2e-82psc"

	readyPoolNode := func() *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				UID:    "uid-1",
				Labels: map[string]string{framework.KarpenterNodePoolLabel: poolName},
			},
			Spec: corev1.NodeSpec{ProviderID: "azure:///subscriptions/test/virtualMachines/" + nodeName},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
	}

	for _, tc := range []struct {
		name      string
		body      string
		phase     corev1.PodPhase
		count     int
		noBinding bool
		noNode    bool
		node      *corev1.Node
		nodeError error
		permanent bool
		wantError string
	}{
		{name: "response names the running pod on a pool node", body: "pod-0\n", phase: corev1.PodRunning, count: 1, node: readyPoolNode()},
		{name: "a second pool node is as valid as the first", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			node.Name = "aks-autonode-e2e-lgbmg"
			node.Spec.ProviderID = "azure:///subscriptions/test/virtualMachines/" + node.Name
			return node
		}()},
		{name: "body from a different responder is not accepted", body: "other-9", phase: corev1.PodRunning, count: 1, node: readyPoolNode(),
			wantError: `does not name the only serving pod`},
		{name: "ambiguous pod set is not accepted", body: "pod-0", phase: corev1.PodRunning, count: 2, node: readyPoolNode(),
			wantError: "got 2"},
		{name: "no serving pod yet", body: "pod-0", phase: corev1.PodRunning, count: 0, node: readyPoolNode(),
			wantError: "got 0"},
		{name: "pending pod is not accepted", body: "pod-0", phase: corev1.PodPending, count: 1, node: readyPoolNode(),
			wantError: `is in phase "Pending", not Running`},
		{name: "unbound pod is not accepted", body: "pod-0", phase: corev1.PodRunning, count: 1, noBinding: true, node: readyPoolNode(),
			wantError: "no node binding"},
		{name: "missing bound node is retried", body: "pod-0", phase: corev1.PodRunning, count: 1, noNode: true,
			wantError: "does not exist"},
		{name: "throttled node read is retried", body: "pod-0", phase: corev1.PodRunning, count: 1,
			nodeError: apierrors.NewTooManyRequests("throttled", 1), wantError: "throttled"},
		{name: "internal node read error is retried", body: "pod-0", phase: corev1.PodRunning, count: 1,
			nodeError: apierrors.NewInternalError(errors.New("server failure")), wantError: "server failure"},
		{name: "node read timeout is retried", body: "pod-0", phase: corev1.PodRunning, count: 1,
			nodeError: &net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}, wantError: "read tcp: context deadline exceeded"},
		{name: "unauthorized node read fails permanently", body: "pod-0", phase: corev1.PodRunning, count: 1,
			nodeError: apierrors.NewUnauthorized("invalid credentials"), permanent: true, wantError: "invalid credentials"},
		{name: "forbidden node read fails permanently", body: "pod-0", phase: corev1.PodRunning, count: 1,
			nodeError: apierrors.NewForbidden(corev1.Resource("nodes"), nodeName, errors.New("access denied")), permanent: true, wantError: "access denied"},
		{name: "terminating node is retried", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			now := metav1.Now()
			node.DeletionTimestamp = &now
			return node
		}(), wantError: "terminating"},
		{name: "pod outside the pool fails permanently", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			node.Labels = map[string]string{framework.KarpenterNodePoolLabel: "some-other-pool"}
			return node
		}(), permanent: true, wantError: `expected a node of Karpenter NodePool "autonode-e2e"`},
		{name: "unlabeled node fails permanently", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			node.Labels = nil
			return node
		}(), permanent: true, wantError: `expected a node of Karpenter NodePool "autonode-e2e"`},
		{name: "unready node is retried", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			node.Status.Conditions[0].Status = corev1.ConditionFalse
			return node
		}(), wantError: "not Ready+schedulable"},
		{name: "unlinked node is retried", body: "pod-0", phase: corev1.PodRunning, count: 1, node: func() *corev1.Node {
			node := readyPoolNode()
			node.Spec.ProviderID = ""
			return node
		}(), wantError: "Spec.ProviderID is still empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := nodeName
			node := tc.node
			if tc.noNode {
				node = nil
			}
			if node != nil {
				binding = node.Name
			}
			if tc.noBinding {
				binding = ""
			}
			objects := []runtime.Object{}
			if node != nil {
				objects = append(objects, node)
			}
			for i := range tc.count {
				objects = append(objects, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Namespace: "app", Labels: map[string]string{"app": "agnhost"}},
					Spec:       corev1.PodSpec{NodeName: binding},
					Status:     corev1.PodStatus{Phase: tc.phase},
				})
			}
			pool := &servingPodPool{nodePoolName: poolName}
			client := fake.NewClientset(objects...)
			if tc.nodeError != nil {
				client.PrependReactor("get", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.nodeError
				})
			}
			satisfied, err := pool.observe(t.Context(), client, "app", tc.body)
			if tc.wantError == "" {
				require.NoError(t, err, "a pool node with a matching response must satisfy the observation")
				require.True(t, satisfied, "the observation must report satisfaction without an error")
				require.Equal(t, "pod-0", pool.observedPodName, "the observed pod name must be recorded for logging")
				require.NotEmpty(t, pool.observedNodeName, "the observed node name must be recorded for logging")
				require.NotEmpty(t, pool.observedProviderID, "the observed provider ID must be recorded for logging")
				return
			}
			require.ErrorContains(t, err, tc.wantError, "the failure must name the missing pool condition")
			var permanent permanentObservationError
			if tc.permanent {
				require.ErrorAs(t, err, &permanent, "invalid placement or denied node access must fail the verifier immediately")
			} else {
				require.NotErrorAs(t, err, &permanent, "a transient condition must stay retryable")
			}
		})
	}
}

func TestVerifyDefaultIngressCertificate(test *testing.T) {
	for _, testCase := range []struct {
		name       string
		selfSigned bool
		mutate     func(*tls.ConnectionState)
		wantError  string
	}{
		{name: "trusted wildcard certificate"},
		{name: "Self issuer with no verified chains and reserved CN", selfSigned: true, mutate: func(state *tls.ConnectionState) { state.VerifiedChains = nil }},
		{name: "unverified chain", mutate: func(state *tls.ConnectionState) { state.VerifiedChains = nil }, wantError: "no verified TLS certificate chain"},
		{name: "missing peer", mutate: func(state *tls.ConnectionState) { state.PeerCertificates = nil }, wantError: "no TLS leaf certificate"},
		{name: "Self issuer missing peer", selfSigned: true, mutate: func(state *tls.ConnectionState) { state.PeerCertificates = nil }, wantError: "no TLS leaf certificate"},
		{name: "wrong hostname", mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].DNSNames = []string{"*.other.example.com"} }, wantError: "does not cover route"},
		{name: "route-specific certificate", mutate: func(state *tls.ConnectionState) {
			state.PeerCertificates[0].DNSNames = []string{"app.apps.cluster.example.com"}
		}, wantError: "do not contain"},
		{name: "empty subject", mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].Subject.CommonName = "" }},
		{name: "Self issuer wrong SAN", selfSigned: true, mutate: func(state *tls.ConnectionState) {
			state.PeerCertificates[0].DNSNames = []string{"reserved.example.com"}
		}, wantError: "does not cover route"},
		{name: "Self issuer expired", selfSigned: true, mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].NotAfter = time.Now().Add(-time.Minute) }, wantError: "validity"},
		{name: "Self issuer not yet valid", selfSigned: true, mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].NotBefore = time.Now().Add(time.Minute) }, wantError: "validity"},
		{name: "missing serial", mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].SerialNumber = nil }, wantError: "serial number"},
		{name: "zero serial", mutate: func(state *tls.ConnectionState) { state.PeerCertificates[0].SerialNumber = big.NewInt(0) }, wantError: "serial number"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			certificate := &x509.Certificate{
				Subject:      pkix.Name{CommonName: "reserved.example.com"},
				DNSNames:     []string{"*.apps.cluster.example.com"},
				SerialNumber: big.NewInt(1),
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(time.Hour),
			}
			state := tls.ConnectionState{PeerCertificates: []*x509.Certificate{certificate}, VerifiedChains: [][]*x509.Certificate{{certificate}}}
			if testCase.mutate != nil {
				testCase.mutate(&state)
			}
			err := verifyDefaultIngressCertificate(state, "app.apps.cluster.example.com", "*.apps.cluster.example.com", testCase.selfSigned)
			if testCase.wantError == "" {
				require.NoError(test, err)
			} else {
				require.ErrorContains(test, err, testCase.wantError)
			}
		})
	}
}

func TestDefaultIngressCertificateEnvironment(test *testing.T) {
	for _, testCase := range []struct {
		environment string
		selfSigned  bool
	}{
		{environment: "development", selfSigned: true},
		{environment: "Development", selfSigned: true},
		{environment: "integration"},
		{environment: "production"},
		{environment: ""},
	} {
		test.Run(testCase.environment, func(test *testing.T) {
			test.Setenv("AROHCP_ENV", testCase.environment)
			verifier := VerifyDefaultIngressCertificate("app.apps.cluster.example.com", "*.apps.cluster.example.com", time.Minute).(ingressCertificateVerifier)
			require.Equal(test, testCase.selfSigned, verifier.selfSigned)
			require.Equal(test, testCase.selfSigned, verifier.tlsConfig().InsecureSkipVerify)
		})
	}
}

func TestDefaultIngressCertificateTimeout(test *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		verifier := VerifyDefaultIngressCertificate("app.apps.cluster.example.com", "*.apps.cluster.example.com", timeout)
		require.Equal(test, "VerifyDefaultIngressCertificate", verifier.Name())
		require.ErrorContains(test, verifier.Verify(test.Context(), nil), "timeout must be > 0")
	}
}

func TestDefaultIngressCertificateEmptyRouteHost(test *testing.T) {
	verifier := VerifyDefaultIngressCertificate("", "*.apps.cluster.example.com", time.Minute)
	require.ErrorContains(test, verifier.Verify(test.Context(), nil), "route host must not be empty")
}

func TestIngressCertificateTLSHandshake(test *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 4096)
	require.NoError(test, err)
	publicKey := &privateKey.PublicKey
	template := &x509.Certificate{
		Subject:      pkix.Name{CommonName: "reserved.hcp.osadev.cloud"},
		DNSNames:     []string{"*.apps.cluster.example.com"},
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, privateKey)
	require.NoError(test, err)
	certificate, err := x509.ParseCertificate(certificateDER)
	require.NoError(test, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certificateDER}, PrivateKey: privateKey}}}
	server.StartTLS()
	test.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	for _, testCase := range []struct {
		name         string
		selfSigned   bool
		roots        *x509.CertPool
		expectedLeaf *x509.Certificate
		wildcard     string
		wantError    string
	}{
		{name: "Self accepts reserved CN using SANs", selfSigned: true},
		{name: "public issuer rejects untrusted self-signed leaf", wantError: "certificate signed by unknown authority"},
		{name: "Self rejects wrong cluster wildcard", selfSigned: true, wildcard: "*.apps.other.example.com", wantError: "do not contain"},
		{name: "customer roots and exact leaf", roots: roots, expectedLeaf: certificate},
		{name: "customer certificate mismatch", roots: roots, expectedLeaf: &x509.Certificate{Raw: []byte("different")}, wantError: "not serving the customer-specified certificate"},
	} {
		test.Run(testCase.name, func(test *testing.T) {
			wildcard := testCase.wildcard
			if wildcard == "" {
				wildcard = "*.apps.cluster.example.com"
			}
			verifier := ingressCertificateVerifier{routeHost: "app.apps.cluster.example.com", ingressWildcard: wildcard, selfSigned: testCase.selfSigned, roots: testCase.roots, expectedLeaf: testCase.expectedLeaf}
			tlsConfig := verifier.tlsConfig()
			require.Equal(test, testCase.selfSigned, tlsConfig.InsecureSkipVerify)
			tlsConfig.ServerName = verifier.routeHost
			transport := &http.Transport{TLSClientConfig: tlsConfig}
			test.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport}
			response, err := client.Get(server.URL)
			if testCase.wantError != "" {
				require.ErrorContains(test, err, testCase.wantError)
				return
			}
			require.NoError(test, err)
			defer response.Body.Close()
			require.Equal(test, http.StatusOK, response.StatusCode)
			if testCase.selfSigned {
				require.Empty(test, response.TLS.VerifiedChains)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func overridePollInterval(t *testing.T) {
	t.Helper()
	orig := routeReachabilityPollInterval
	routeReachabilityPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { routeReachabilityPollInterval = orig })
}

func okResponse() *http.Response {
	return &http.Response{
		StatusCode:    200,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader("OK")),
		ContentLength: 2,
	}
}

func dnsOpError(host string) *net.OpError {
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &net.DNSError{
			Err:        "no such host",
			Name:       host,
			IsNotFound: true,
		},
	}
}

func TestWaitForRouteReachability_ImmediateSuccess(t *testing.T) {
	overridePollInterval(t)
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return okResponse(), nil
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://example.com", 5*time.Second, "test", nil)
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
}

func TestWaitForRouteReachability_SuccessAfterNon200(t *testing.T) {
	overridePollInterval(t)
	attempts := 0
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts < 3 {
				return &http.Response{
					StatusCode:    503,
					Status:        "503 Service Unavailable",
					Proto:         "HTTP/1.1",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        make(http.Header),
					Body:          io.NopCloser(strings.NewReader("unavailable")),
					ContentLength: 11,
				}, nil
			}
			return okResponse(), nil
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://example.com", 5*time.Second, "test", nil)
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	if attempts < 3 {
		t.Fatalf("expected at least 3 attempts, got %d", attempts)
	}
}

func TestWaitForRouteReachability_DNSErrorClassification(t *testing.T) {
	overridePollInterval(t)
	attempts := 0
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts < 3 {
				return nil, dnsOpError(req.URL.Hostname())
			}
			return okResponse(), nil
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://test.example.com", 5*time.Second, "test", nil)
	if err != nil {
		t.Fatalf("expected success after DNS retries, got: %v", err)
	}
	if attempts < 3 {
		t.Fatalf("expected at least 3 attempts, got %d", attempts)
	}
}

func TestWaitForRouteReachability_DNSErrorThenNonDNSError(t *testing.T) {
	overridePollInterval(t)
	attempts := 0
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			switch {
			case attempts <= 2:
				return nil, dnsOpError(req.URL.Hostname())
			case attempts <= 4:
				return nil, fmt.Errorf("connection reset")
			default:
				return okResponse(), nil
			}
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://test.example.com", 5*time.Second, "test", nil)
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if attempts < 5 {
		t.Fatalf("expected at least 5 attempts, got %d", attempts)
	}
}

func TestWaitForRouteReachability_TimeoutReturnsLastError(t *testing.T) {
	overridePollInterval(t)
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    503,
				Status:        "503 Service Unavailable",
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        make(http.Header),
				Body:          io.NopCloser(strings.NewReader("unavailable")),
				ContentLength: 11,
			}, nil
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://example.com", 100*time.Millisecond, "test", nil)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "route was never reachable") {
		t.Fatalf("expected 'route was never reachable' in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected last status error wrapped, got: %v", err)
	}
}

func TestWaitForRouteReachability_DNSTimeoutReturnsLastError(t *testing.T) {
	overridePollInterval(t)
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, dnsOpError(req.URL.Hostname())
		}),
	}

	err := waitForRouteReachability(context.Background(), client, "https://test.example.com", 100*time.Millisecond, "test", nil)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "route was never reachable") {
		t.Fatalf("expected 'route was never reachable' in error, got: %v", err)
	}
}

func TestWaitForRouteReachability_Observation(t *testing.T) {
	overridePollInterval(t)
	wrongPool := permanentObservationError{fmt.Errorf("serving pod runs outside the expected pool")}
	for _, tc := range []struct {
		name         string
		firstError   error
		wantRequests int
		wantError    error
	}{
		{"transient failure retries the request", fmt.Errorf("response names another pod"), 2, nil},
		{"permanent failure stops the poll", wrongPool, 1, wrongPool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := []string{"first-pod", "second-pod"}
			requests := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				require.Less(t, requests, len(bodies), "unexpected extra route request")
				body := bodies[requests]
				requests++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			var observed []string
			observe := func(_ context.Context, body string) (bool, error) {
				observed = append(observed, body)
				if body == bodies[0] {
					return false, tc.firstError
				}
				return true, nil
			}

			err := waitForRouteReachability(t.Context(), client, "https://example.com", 5*time.Second, "placement", observe)
			require.Equal(t, tc.wantRequests, requests)
			require.Equal(t, bodies[:tc.wantRequests], observed)
			if tc.wantError != nil {
				require.ErrorIs(t, err, tc.wantError)
				require.ErrorContains(t, err, "[placement] route check failed")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
