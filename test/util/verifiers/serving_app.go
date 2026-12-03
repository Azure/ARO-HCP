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
	"crypto/tls"
	"crypto/x509"
	"embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	configv1 "github.com/openshift/api/config/v1"
	configclient "github.com/openshift/client-go/config/clientset/versioned"

	"github.com/Azure/ARO-HCP/test/util/framework"
)

//go:embed artifacts
var staticFiles embed.FS

// ingressReadinessTimeout bounds the two gates before the DNS wait: 25m, above
// the 20m03s throttled router-default LB ensure measured in ARO-29937. The DNS
// wait keeps DNSResolutionTimeout — the record follows the LB IP in seconds.
const ingressReadinessTimeout = 25 * time.Minute

type verifySimpleWebApp struct {
	namespaceName string
	nodeSelector  map[string]string
	placement     *servingPodPlacement
}

type servingPodPlacement struct {
	nodeName string
	nodeUID  types.UID
}

func (p servingPodPlacement) check(ctx context.Context, client kubernetes.Interface, namespace string) error {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=agnhost"})
	if err != nil {
		return fmt.Errorf("list serving pods in %s: %w", namespace, err)
	}
	if len(pods.Items) != 1 {
		return fmt.Errorf("expected one serving pod in %s, got %d", namespace, len(pods.Items))
	}
	pod := pods.Items[0]
	if pod.Status.Phase != corev1.PodRunning || pod.Spec.NodeName != p.nodeName {
		return fmt.Errorf("expected serving pod %s/%s Running on %q, got phase %q on %q", namespace, pod.Name, p.nodeName, pod.Status.Phase, pod.Spec.NodeName)
	}
	node, err := client.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get bound node %q for serving pod %s/%s: %w", pod.Spec.NodeName, namespace, pod.Name, err)
	}
	if node.UID == "" || node.UID != p.nodeUID {
		return fmt.Errorf("expected bound node %q UID %q, got %q", node.Name, p.nodeUID, node.UID)
	}
	return nil
}

func (v verifySimpleWebApp) Name() string {
	return "VerifySimpleWebApp"
}

func (v verifySimpleWebApp) Verify(ctx context.Context, adminRESTConfig *rest.Config) error {
	logger := ginkgo.GinkgoLogr
	defer func() {
		if err := v.cleanup(ctx, adminRESTConfig); err != nil {
			logger.Error(err, "Error cleaning up resources")
		}
	}()

	app, err := framework.DeploySampleApp(ctx, adminRESTConfig, v.nodeSelector)
	if err != nil {
		return err
	}
	v.namespaceName = app.Namespace

	// The route's DNS record is published by the ingress operator only after it reaches Available
	// and the router-default load balancer has an external IP. Wait for those gates before entering
	// the DNS wait so a not-yet-forming ingress is reported as a readiness gate rather than a
	// "DNS did not resolve" failure that points investigators at DNS instead of ingress readiness.
	if err := waitForClusterOperatorCondition(ctx, adminRESTConfig, "ingress",
		configv1.OperatorAvailable, ingressReadinessTimeout, DefaultPollInterval); err != nil {
		return fmt.Errorf("waiting for ingress ClusterOperator to become Available before DNS: %w", err)
	}
	if err := waitForRouterDefaultExternalIP(ctx, adminRESTConfig, ingressReadinessTimeout, DefaultPollInterval); err != nil {
		return fmt.Errorf("waiting for openshift-ingress/router-default load balancer external IP before DNS: %w", err)
	}

	url := "https://" + app.RouteHost

	if err := framework.WaitForDNSResolution(ctx, app.RouteHost, framework.DNSResolutionTimeout); err != nil {
		logRouterDefaultState(ctx, adminRESTConfig)
		return fmt.Errorf("DNS for route host %s did not resolve: %w", app.RouteHost, err)
	}

	// First wait for app reachability using InsecureSkipVerify.
	// Cert provisioning (OneCert -> Key Vault -> ACM -> IngressController) has
	// variable latency, so this proves app availability independently of trust.
	insecureTransport := http.DefaultTransport.(*http.Transport).Clone()
	insecureTransport.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true,
	}
	if err := waitForRouteReachability(ctx, &http.Client{Transport: insecureTransport}, url, 25*time.Minute, "insecure reachability"); err != nil {
		return err
	}
	if v.placement != nil {
		client, err := kubernetes.NewForConfig(adminRESTConfig)
		if err != nil {
			return fmt.Errorf("create client for serving pod placement: %w", err)
		}
		if err := v.placement.check(ctx, client, app.Namespace); err != nil {
			return err
		}
	}

	// Then require strict TLS verification on the same route reachability check.
	if framework.IsDevelopmentEnvironment() {
		ginkgo.GinkgoWriter.Printf("Skipping strict TLS route reachability in development environment\n")
		return nil
	}
	secureTransport := http.DefaultTransport.(*http.Transport).Clone()
	if err := waitForRouteReachability(ctx, &http.Client{Transport: secureTransport}, url, 10*time.Minute, "strict TLS verification"); err != nil {
		printTLSErrorDetails("strict TLS verification", err)
		printNegotiatedCertificate(ctx, "strict TLS verification", app.RouteHost)
		return err
	}

	return nil
}

func logRouterDefaultState(ctx context.Context, adminRESTConfig *rest.Config) {
	if err := ctx.Err(); err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] skipping router-default diagnostics: caller context already done: %v\n", err)
		return
	}
	if adminRESTConfig == nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] skipping router-default diagnostics: admin REST config is nil\n")
		return
	}
	diagnosticCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	config := rest.CopyConfig(adminRESTConfig)
	config.Timeout = 10 * time.Second

	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] failed to create guest Kubernetes client: %v\n", err)
		return
	}
	service, err := getRouterDefaultService(diagnosticCtx, kubeClient)
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] failed to get openshift-ingress/router-default Service: %v\n", err)
	} else {
		annotations := map[string]string{}
		for key, value := range service.Annotations {
			if strings.Contains(key, "load-balancer") || strings.Contains(key, "loadbalancer") || strings.HasPrefix(key, "service.beta.kubernetes.io/azure-") {
				annotations[key] = value
			}
		}
		ginkgo.GinkgoWriter.Printf("[route DNS] openshift-ingress/router-default Service: type=%s loadBalancer.ingress=%+v externalIPs=%v loadBalancerAnnotations=%v\n",
			service.Spec.Type, service.Status.LoadBalancer.Ingress, service.Spec.ExternalIPs, annotations,
		)
	}

	events, err := kubeClient.CoreV1().Events(routerDefaultNamespace).List(diagnosticCtx, metav1.ListOptions{FieldSelector: "involvedObject.name=" + routerDefaultServiceName})
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] failed to list openshift-ingress events for router-default: %v\n", err)
	} else {
		ginkgo.GinkgoWriter.Printf("[route DNS] openshift-ingress events for router-default: count=%d\n", len(events.Items))
		for _, event := range events.Items {
			ginkgo.GinkgoWriter.Printf("[route DNS] router-default event: kind=%s type=%s reason=%s source=%s reportingController=%s count=%d lastTimestamp=%s message=%s\n",
				event.InvolvedObject.Kind, event.Type, event.Reason, event.Source.Component, event.ReportingController, event.Count, event.LastTimestamp, event.Message,
			)
		}
	}

	configClient, err := configclient.NewForConfig(config)
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] skipping ingress ClusterOperator diagnostics: failed to create guest config client: %v\n", err)
		return
	}
	operator, err := configClient.ConfigV1().ClusterOperators().Get(diagnosticCtx, "ingress", metav1.GetOptions{})
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[route DNS] failed to get ingress ClusterOperator: %v\n", err)
		return
	}
	for _, condition := range operator.Status.Conditions {
		switch condition.Type {
		case configv1.OperatorAvailable, configv1.OperatorDegraded, configv1.OperatorProgressing:
			ginkgo.GinkgoWriter.Printf("[route DNS] ingress ClusterOperator: condition=%s status=%s reason=%s message=%s\n",
				condition.Type, condition.Status, condition.Reason, condition.Message,
			)
		}
	}
}

const (
	// routerDefaultNamespace and routerDefaultServiceName identify the ingress
	// router Service whose load balancer publishes the wildcard DNS record.
	routerDefaultNamespace   = "openshift-ingress"
	routerDefaultServiceName = "router-default"
)

// getRouterDefaultService fetches the openshift-ingress/router-default Service,
// shared by the external-IP readiness gate and the router-default diagnostics dump.
func getRouterDefaultService(ctx context.Context, kubeClient kubernetes.Interface) (*corev1.Service, error) {
	return kubeClient.CoreV1().Services(routerDefaultNamespace).Get(ctx, routerDefaultServiceName, metav1.GetOptions{})
}

// waitForRouterDefaultExternalIP polls until the openshift-ingress/router-default Service reports
// a load-balancer ingress IP, so a pending load balancer surfaces as a readiness gate rather than
// as a DNS failure when the route is polled.
func waitForRouterDefaultExternalIP(ctx context.Context, adminRESTConfig *rest.Config, timeout time.Duration, interval time.Duration) error {
	if adminRESTConfig == nil {
		return errors.New("openshift-ingress/router-default external IP readiness wait: admin REST config is nil")
	}
	if interval <= 0 {
		return fmt.Errorf("openshift-ingress/router-default external IP readiness wait: interval must be > 0, got %s", interval)
	}
	kubeClient, err := kubernetes.NewForConfig(readyRESTConfig(adminRESTConfig))
	if err != nil {
		return fmt.Errorf("failed to create guest Kubernetes client: %w", err)
	}

	// On timeout, dump the same router-default state the DNS failure path collects,
	// so the gate timeout names which component was holding out.
	diagnose := func(ctx context.Context, restConfig *rest.Config) string {
		logRouterDefaultState(ctx, restConfig)
		return ""
	}

	return pollUntilReady(ctx, "VerifyRouterDefaultExternalIP", timeout, interval, adminRESTConfig, DefaultDiagnoseTimeout, diagnose, func(ctx context.Context) error {
		service, err := getRouterDefaultService(ctx, kubeClient)
		if err != nil {
			// A request failing while the poll's context has ended is an
			// interruption whose error may not wrap the context error; report the
			// context error so pollUntilReady keeps the last real observation.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("failed to get openshift-ingress/router-default Service: %w", err)
		}
		// A nonempty ingress list does not guarantee an assigned IP: an entry can come back
		// with every field unset, or with only a hostname, while the DNS record the route
		// publishes still needs that IP.
		var withIP int
		for _, ingressEntry := range service.Status.LoadBalancer.Ingress {
			if ingressEntry.IP != "" {
				withIP++
			}
		}
		switch {
		case withIP > 0:
			return nil
		case len(service.Status.LoadBalancer.Ingress) == 0:
			return errors.New("openshift-ingress/router-default Service has no external load balancer ingress IPs yet")
		default:
			return fmt.Errorf("openshift-ingress/router-default Service has %d external load balancer ingress entries but none has an assigned external IP yet", len(service.Status.LoadBalancer.Ingress))
		}
	})
}

var routeReachabilityPollInterval = 10 * time.Second

// waitForRouteReachability polls the URL with the provided client until a
// successful HTTP 200 response is observed or timeout is reached. The phase
// string is included in all log messages to distinguish check stages.
func waitForRouteReachability(ctx context.Context, client *http.Client, url string, timeout time.Duration, phase string) error {
	var lastErr error
	startTime := time.Now()
	logged5Min := false
	logged10Min := false
	logged15Min := false

	err := wait.PollUntilContextTimeout(ctx, routeReachabilityPollInterval, timeout, true, func(ctx context.Context) (done bool, err error) {
		elapsed := time.Since(startTime)

		if elapsed >= 15*time.Minute && !logged15Min {
			ginkgo.GinkgoWriter.Printf("[%s] Route check is taking over 15 minutes: url=%s elapsed=%v\n", phase, url, elapsed)
			logged15Min = true
		} else if elapsed >= 10*time.Minute && !logged10Min {
			ginkgo.GinkgoWriter.Printf("[%s] Route check is taking between 10-15 minutes: url=%s elapsed=%v\n", phase, url, elapsed)
			logged10Min = true
		} else if elapsed >= 5*time.Minute && !logged5Min {
			ginkgo.GinkgoWriter.Printf("[%s] Route check is taking between 5-10 minutes: url=%s elapsed=%v\n", phase, url, elapsed)
			logged5Min = true
		}
		resp, err := client.Get(url)
		if err != nil {
			if lastErr == nil || err.Error() != lastErr.Error() {
				var dnsErr *net.DNSError
				if errors.As(err, &dnsErr) {
					ginkgo.GinkgoLogr.Info("DNS error for route",
						"phase", phase,
						"url", url,
						"host", dnsErr.Name,
						"isNotFound", dnsErr.IsNotFound,
						"isTemporary", dnsErr.IsTemporary,
						"dnsError", dnsErr.Err,
						"error", err,
					)
				} else {
					ginkgo.GinkgoLogr.Info("failed to get response from route",
						"phase", phase,
						"url", url,
						"error", err,
					)
				}
			}
			lastErr = err
			return false, nil
		}
		defer resp.Body.Close()

		if resp.StatusCode != 200 {
			statusErr := fmt.Errorf("received non-success status code: %d %s", resp.StatusCode, resp.Status)
			if lastErr == nil || statusErr.Error() != lastErr.Error() {
				ginkgo.GinkgoWriter.Printf("[%s] route returned non-success status code: %s\n", phase, statusErr)
			}
			lastErr = statusErr
			return false, nil
		}

		responseByte, err := httputil.DumpResponse(resp, true)
		if err != nil {
			if lastErr == nil || err.Error() != lastErr.Error() {
				ginkgo.GinkgoLogr.Info("failed to read response from route",
					"phase", phase,
					"url", url,
					"error", err,
				)
			}
			lastErr = err
			return false, nil
		}

		elapsed = time.Since(startTime)
		if elapsed < 5*time.Minute {
			ginkgo.GinkgoWriter.Printf("[%s] Route became available in less than 5 minutes: url=%s elapsed=%v\n", phase, url, elapsed)
		}
		ginkgo.GinkgoWriter.Printf("[%s] got successful response from route: response=%s\n", phase, string(responseByte))
		return true, nil
	})

	switch {
	case err == nil:
		return nil
	case lastErr != nil:
		ginkgo.GinkgoLogr.Error(lastErr, "route check failed",
			"phase", phase,
			"url", url,
		)
		return fmt.Errorf("[%s] route was never reachable: %w", phase, lastErr)
	default:
		return fmt.Errorf("[%s] route was never reachable: %w", phase, err)
	}
}

// printTLSErrorDetails unwraps TLS certificate verification errors and logs
// the specific x509 error type and details to aid debugging.
func printTLSErrorDetails(phase string, err error) {
	var unknownAuthErr x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthErr) {
		if cert := unknownAuthErr.Cert; cert != nil {
			ginkgo.GinkgoWriter.Printf("[%s] x509.UnknownAuthorityError: untrusted cert subject=%v issuer=%v isCA=%v\n",
				phase, cert.Subject, cert.Issuer, cert.IsCA,
			)
		} else {
			ginkgo.GinkgoWriter.Printf("[%s] x509.UnknownAuthorityError: cert=nil\n", phase)
		}
		return
	}
	var certInvalidErr x509.CertificateInvalidError
	if errors.As(err, &certInvalidErr) {
		if cert := certInvalidErr.Cert; cert != nil {
			ginkgo.GinkgoWriter.Printf("[%s] x509.CertificateInvalidError: reason=%d cert subject=%v issuer=%v\n",
				phase, certInvalidErr.Reason, cert.Subject, cert.Issuer,
			)
		} else {
			ginkgo.GinkgoWriter.Printf("[%s] x509.CertificateInvalidError: reason=%d cert=nil\n", phase, certInvalidErr.Reason)
		}
		return
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		if cert := hostnameErr.Certificate; cert != nil {
			ginkgo.GinkgoWriter.Printf("[%s] x509.HostnameError: host=%s cert subject=%v dnsNames=%v\n",
				phase, hostnameErr.Host, cert.Subject, cert.DNSNames,
			)
		} else {
			ginkgo.GinkgoWriter.Printf("[%s] x509.HostnameError: host=%s cert=nil\n", phase, hostnameErr.Host)
		}
		return
	}
	ginkgo.GinkgoWriter.Printf("[%s] TLS error (no x509 details extracted): %v\n", phase, err)
}

// printNegotiatedCertificate logs the full peer certificate chain currently
// negotiated for host to aid strict TLS reachability diagnostics.
func printNegotiatedCertificate(ctx context.Context, phase string, host string) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config:    &tls.Config{InsecureSkipVerify: true},
	}
	conn, err := dialer.DialContext(dialCtx, "tcp", host+":443")
	if err != nil {
		ginkgo.GinkgoWriter.Printf("[%s] failed to dial host to print negotiated certificate: host=%s err=%v\n", phase, host, err)
		return
	}
	defer conn.Close()

	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		ginkgo.GinkgoWriter.Printf("[%s] no certificates served by %s\n", phase, host)
		return
	}
	ginkgo.GinkgoWriter.Printf("[%s] Peer certificate chain for %s (%d certificate(s)):\n", phase, host, len(certs))
	for i, cert := range certs {
		ginkgo.GinkgoWriter.Printf("  [%d] subject=%v issuer=%v dnsNames=%v notBefore=%v notAfter=%v isCA=%v\n",
			i,
			cert.Subject,
			cert.Issuer,
			cert.DNSNames,
			cert.NotBefore,
			cert.NotAfter,
			cert.IsCA,
		)
	}
}

func (v verifySimpleWebApp) cleanup(ctx context.Context, adminRESTConfig *rest.Config) error {
	if len(v.namespaceName) == 0 {
		return nil
	}
	kubeClient, err := kubernetes.NewForConfig(adminRESTConfig)
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	err = kubeClient.CoreV1().Namespaces().Delete(ctx, v.namespaceName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to delete namespace %q: %w", v.namespaceName, err)
	}

	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, false,
		func(ctx context.Context) (bool, error) {
			_, err := kubeClient.CoreV1().Namespaces().Get(ctx, v.namespaceName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				ginkgo.GinkgoLogr.Error(err, "failed to get namespace", "namespace", v.namespaceName)
			}
			return false, nil
		})
	if err != nil {
		return fmt.Errorf("failed to cleanup namespace %q: %w", v.namespaceName, err)
	}

	return nil
}

func VerifySimpleWebApp(nodeSelector ...map[string]string) HostedClusterVerifier {
	var ns map[string]string
	if len(nodeSelector) > 0 {
		ns = nodeSelector[0]
	}
	return VerifySimpleWebAppWithOptions(ns)
}

type ServingAppOption func(*verifySimpleWebApp)

func WithServingPodPlacementCheck(expectedNodeName string, expectedNodeUID types.UID) ServingAppOption {
	return func(v *verifySimpleWebApp) {
		v.placement = &servingPodPlacement{nodeName: expectedNodeName, nodeUID: expectedNodeUID}
	}
}

func VerifySimpleWebAppWithOptions(nodeSelector map[string]string, options ...ServingAppOption) HostedClusterVerifier {
	v := verifySimpleWebApp{nodeSelector: nodeSelector}
	for _, opt := range options {
		opt(&v)
	}
	return v
}
