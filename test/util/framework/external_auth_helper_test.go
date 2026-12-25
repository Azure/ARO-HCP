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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onsi/gomega/format"
	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"

	graphutil "github.com/Azure/ARO-HCP/internal/graph/util"
	hcpsdk20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp"
	hcpfake20240610preview "github.com/Azure/ARO-HCP/test/sdk/v20240610preview/resourcemanager/redhatopenshifthcp/armredhatopenshifthcp/fake"
)

func TestBuildEntraExternalAuth20240610Defaults(t *testing.T) {
	params := NewDefaultExternalAuthParams20240610()
	require.Equal(t, ExternalAuthParams20240610{
		PrefixPolicy:   hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix,
		SubjectPrefix:  "prefix-",
		UsernameClaim:  "sub",
		GroupsClaim:    "groups",
		IncludeClients: true,
	}, params)

	props := buildEntraExternalAuth20240610("tenant", "app", params).Properties
	require.Equal(t, &hcpsdk20240610preview.TokenIssuerProfile{
		URL:       to.Ptr("https://login.microsoftonline.com/tenant/v2.0"),
		Audiences: []*string{to.Ptr("app")},
	}, props.Issuer)
	require.Equal(t, &hcpsdk20240610preview.UsernameClaimProfile{
		Claim:        to.Ptr("sub"),
		PrefixPolicy: to.Ptr(hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix),
		Prefix:       to.Ptr("prefix-"),
	}, props.Claim.Mappings.Username)
	require.Equal(t, to.Ptr("groups"), props.Claim.Mappings.Groups.Claim)
	require.Len(t, props.Clients, 2)
	for i, want := range []struct {
		name       string
		clientType hcpsdk20240610preview.ExternalAuthClientType
	}{
		{"console", hcpsdk20240610preview.ExternalAuthClientTypeConfidential},
		{"cli", hcpsdk20240610preview.ExternalAuthClientTypePublic},
	} {
		client := props.Clients[i]
		require.Equal(t, to.Ptr("app"), client.ClientID)
		require.Equal(t, to.Ptr(want.name), client.Component.Name)
		require.Equal(t, to.Ptr("openshift-console"), client.Component.AuthClientNamespace)
		require.Equal(t, to.Ptr(want.clientType), client.Type)
	}
}

func TestBuildEntraExternalAuth20240610NoPrefix(t *testing.T) {
	params := NewDefaultExternalAuthParams20240610()
	params.PrefixPolicy = hcpsdk20240610preview.UsernameClaimPrefixPolicyNoPrefix
	username := buildEntraExternalAuth20240610("tenant", "app", params).Properties.Claim.Mappings.Username
	require.Equal(t, to.Ptr(hcpsdk20240610preview.UsernameClaimPrefixPolicyNoPrefix), username.PrefixPolicy)
	require.Nil(t, username.Prefix)
}

func TestBuildEntraExternalAuth20240610CustomClaimsWithoutClients(t *testing.T) {
	params := NewDefaultExternalAuthParams20240610()
	params.UsernameClaim = "oid"
	params.SubjectPrefix = "entra:"
	params.GroupsClaim = "roles"
	params.IncludeClients = false
	props := buildEntraExternalAuth20240610("tenant", "app", params).Properties
	require.Equal(t, to.Ptr("oid"), props.Claim.Mappings.Username.Claim)
	require.Equal(t, to.Ptr("entra:"), props.Claim.Mappings.Username.Prefix)
	require.Equal(t, to.Ptr("roles"), props.Claim.Mappings.Groups.Claim)
	require.Nil(t, props.Clients)
}

// Use the normal registration and cleanup tracking against a local Graph endpoint.
func externalAuthGraphTestContext(t *testing.T, failServicePrincipal bool) *perItOrDescribeTestContext {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /applications":
			_, _ = io.WriteString(w, `{"id":"app-object-id","appId":"client-id","displayName":"test-app"}`)
		case "POST /servicePrincipals":
			if failServicePrincipal {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"error":{"code":"Conflict","message":"test failure"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"sp-object-id","appId":"client-id"}`)
		case "POST /applications/app-object-id/addPassword":
			_, _ = io.WriteString(w, `{"secretText":"unused","keyId":"00000000-0000-0000-0000-000000000001","startDateTime":"2026-01-01T00:00:00Z","endDateTime":"2026-01-02T00:00:00Z"}`)
		default:
			t.Errorf("unexpected Graph request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	tc := &perItOrDescribeTestContext{
		perBinaryInvocationTestContext: &perBinaryInvocationTestContext{
			tenantID:         "tenant",
			azureCredentials: stubTokenCredential{token: unsignedJWT(`{"oid":"test-caller","idtyp":"app"}`)},
		},
	}
	graph, err := tc.GetGraphClient(t.Context())
	require.NoError(t, err)
	sdk := graph.GetGraphClient()
	sdk.RequestAdapter.SetBaseUrl(server.URL)
	sdk.PathParameters["baseurl"] = server.URL
	return tc
}

// The fake LRO completes successfully so setup must check the returned resource's
// provisioning state, just as it does when ARM accepts an operation.
func externalAuthTestClientFactory(t *testing.T, properties *hcpsdk20240610preview.ExternalAuthProperties) *hcpsdk20240610preview.ClientFactory {
	t.Helper()
	result := hcpsdk20240610preview.ExternalAuth{Properties: properties}
	server := hcpfake20240610preview.ExternalAuthsServer{
		BeginCreateOrUpdate: func(context.Context, string, string, string, hcpsdk20240610preview.ExternalAuth, *hcpsdk20240610preview.ExternalAuthsClientBeginCreateOrUpdateOptions) (resp azfake.PollerResponder[hcpsdk20240610preview.ExternalAuthsClientCreateOrUpdateResponse], errResp azfake.ErrorResponder) {
			resp.SetTerminalResponse(http.StatusOK, hcpsdk20240610preview.ExternalAuthsClientCreateOrUpdateResponse{ExternalAuth: result}, nil)
			return
		},
		Get: func(context.Context, string, string, string, *hcpsdk20240610preview.ExternalAuthsClientGetOptions) (resp azfake.Responder[hcpsdk20240610preview.ExternalAuthsClientGetResponse], errResp azfake.ErrorResponder) {
			resp.SetResponse(http.StatusOK, hcpsdk20240610preview.ExternalAuthsClientGetResponse{ExternalAuth: result}, nil)
			return
		},
	}
	factory, err := hcpsdk20240610preview.NewClientFactory(fakeSubscriptionID, &azfake.TokenCredential{}, fakeClientOptions(hcpfake20240610preview.NewExternalAuthsServerTransport(&server)))
	require.NoError(t, err)
	return factory
}

func TestSetupEntraExternalAuth20240610(t *testing.T) {
	succeeded := &hcpsdk20240610preview.ExternalAuthProperties{ProvisioningState: to.Ptr(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded)}
	failed := &hcpsdk20240610preview.ExternalAuthProperties{ProvisioningState: to.Ptr(hcpsdk20240610preview.ExternalAuthProvisioningStateFailed)}
	for _, tt := range []struct {
		name        string
		policy      hcpsdk20240610preview.UsernameClaimPrefixPolicy
		properties  *hcpsdk20240610preview.ExternalAuthProperties
		wantSubject string
		wantError   string
	}{
		{"prefix", hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix, succeeded, "custom-sp-object-id", ""},
		{"no prefix", hcpsdk20240610preview.UsernameClaimPrefixPolicyNoPrefix, succeeded, "sp-object-id", ""},
		{"missing properties", hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix, nil, "", "returned no provisioning state"},
		{"missing state", hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix, &hcpsdk20240610preview.ExternalAuthProperties{}, "", "returned no provisioning state"},
		{"failed", hcpsdk20240610preview.UsernameClaimPrefixPolicyPrefix, failed, "", `provisioning state is "Failed", expected Succeeded`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := externalAuthGraphTestContext(t, false)
			tc.clientFactory20240610 = externalAuthTestClientFactory(t, tt.properties)
			params := NewDefaultExternalAuthParams20240610()
			params.PrefixPolicy = tt.policy
			params.SubjectPrefix = "custom-"
			auth, err := tc.SetupEntraExternalAuth20240610(t.Context(), "rg", "cluster", "auth", params)
			require.Equal(t, []graphutil.ApplicationCleanupTarget{{ApplicationObjectID: "app-object-id", ServicePrincipalObjectID: "sp-object-id"}}, tc.knownAppRegistrations)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Nil(t, auth)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantSubject, auth.Subject)
			require.Equal(t, "client-id/.default", auth.Scope)
		})
	}
}

func TestSetupEntraExternalAuth20240610None(t *testing.T) {
	tc := externalAuthGraphTestContext(t, false)
	tc.clientFactory20240610 = externalAuthTestClientFactory(t, &hcpsdk20240610preview.ExternalAuthProperties{
		ProvisioningState: to.Ptr(hcpsdk20240610preview.ExternalAuthProvisioningStateSucceeded),
	})
	params := ExternalAuthParams20240610{
		PrefixPolicy:  hcpsdk20240610preview.UsernameClaimPrefixPolicyNone,
		UsernameClaim: "sub",
		GroupsClaim:   "groups",
	}
	auth, err := tc.SetupEntraExternalAuth20240610(t.Context(), "rg", "cluster", "auth", params)
	require.NoError(t, err)
	require.Empty(t, auth.Subject)
	require.ErrorContains(t, auth.GrantClusterAdmin(t.Context(), "entra-admins", nil), "resolve the Entra subject")
	require.Equal(t, "sp-object-id", auth.SP.ID)
	require.Equal(t, "client-id/.default", auth.Scope)
}

func TestSetupExternalAuthAccess20240610StopsOnSetupFailure(t *testing.T) {
	tc := externalAuthGraphTestContext(t, true)
	bindingRequests := 0
	admin := &rest.Config{Host: "https://cluster.example.test", Transport: manifestRoundTripper(func(*http.Request) (*http.Response, error) {
		bindingRequests++
		return nil, errors.New("unexpected role-binding request")
	})}
	auth, cfg, err := tc.SetupExternalAuthAccess20240610(t.Context(), "rg", "cluster", "auth", admin)
	require.ErrorContains(t, err, "register Entra app and service principal")
	require.Nil(t, auth)
	require.Nil(t, cfg)
	require.Zero(t, bindingRequests)
	require.Equal(t, []graphutil.ApplicationCleanupTarget{{ApplicationObjectID: "app-object-id"}}, tc.knownAppRegistrations)
}

func TestEntraRESTConfigUsesOnlyExternalCredentials(t *testing.T) {
	admin := &rest.Config{
		Host:    "https://admin:unused@cluster.example.test/proxy?token=unused#unused",
		APIPath: "/api",
		TLSClientConfig: rest.TLSClientConfig{
			ServerName: "cluster.example.test",
			CAData:     []byte("test-ca"), CAFile: "ca-file",
			NextProtos: []string{"h2"},
			KeyData:    []byte("unused"), CertData: []byte("unused"),
			KeyFile: "key-file", CertFile: "cert-file",
		},
		Username: "admin", Password: "unused",
		BearerToken: "unused", BearerTokenFile: "token-file",
		AuthProvider: &clientcmdapi.AuthProviderConfig{Name: "unused"},
		ExecProvider: &clientcmdapi.ExecConfig{Command: "unused"},
		Impersonate:  rest.ImpersonationConfig{UserName: "admin"},
	}
	auth := EntraExternalAuthContext{Scope: "app/.default", Credential: stubTokenCredential{token: "external"}}
	cfg, err := auth.GetRESTConfig(t.Context(), admin)
	require.NoError(t, err)
	require.Equal(t, &rest.Config{
		Host: "https://cluster.example.test/proxy", APIPath: admin.APIPath, BearerToken: "external",
		TLSClientConfig: rest.TLSClientConfig{
			ServerName: admin.ServerName, CAData: admin.CAData, CAFile: admin.CAFile,
			NextProtos: admin.NextProtos,
		},
	}, cfg)
}

type tokenCredentialFunc func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error)

func (f tokenCredentialFunc) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return f(ctx, opts)
}

func TestEntraRESTConfigRetriesUntilToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var attempts []time.Duration
		const scope = "app/.default"
		auth := EntraExternalAuthContext{
			Scope: scope,
			Credential: tokenCredentialFunc(func(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, start.Add(OIDCTokenAcquisitionTimeout), deadline)
				require.Equal(t, []string{scope}, opts.Scopes)
				attempts = append(attempts, time.Since(start))
				switch len(attempts) {
				case 1:
					return azcore.AccessToken{Token: "unusable"}, errors.New("credential pending")
				case 2:
					return azcore.AccessToken{}, nil
				default:
					return azcore.AccessToken{Token: "external"}, nil
				}
			}),
		}
		cfg, err := auth.GetRESTConfig(t.Context(), &rest.Config{Host: "https://cluster.example.test"})
		require.NoError(t, err)
		require.Equal(t, "external", cfg.BearerToken)
		require.Equal(t, []time.Duration{0, 10 * time.Second, 20 * time.Second}, attempts)
	})
}

func TestEntraRESTConfigTokenDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		auth := EntraExternalAuthContext{Credential: stubTokenCredential{}}
		cfg, err := auth.GetRESTConfig(t.Context(), &rest.Config{Host: "https://cluster.example.test"})
		require.Nil(t, cfg)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, OIDCTokenAcquisitionTimeout, time.Since(start))
	})
}

func TestEntraTokenFailureOmitsCredentials(t *testing.T) {
	const marker = "synthetic-sensitive-detail"
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	providerErr := errors.New("provider " + marker)
	auth := EntraExternalAuthContext{
		Credential: tokenCredentialFunc(func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
			cancel(errors.New("caller " + marker))
			return azcore.AccessToken{Token: "token-" + marker}, providerErr
		}),
		ClientSecret: "secret-" + marker,
	}
	config, err := auth.GetRESTConfig(ctx, &rest.Config{Host: "https://cluster.example.test"})
	require.Nil(t, config)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, providerErr)
	require.ErrorContains(t, err, azureFailureError(providerErr))
	require.NotContains(t, format.Object(err, 1), marker)
	require.NotContains(t, format.Object(auth, 1), marker)
	require.NotContains(t, fmt.Sprintf("%+v %#v", auth, auth), marker)
}

func TestExternalAuthRoleBindings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		role   string
		create func(context.Context, *rest.Config) error
	}{
		{"entra-admins", "cluster-admin", func(ctx context.Context, config *rest.Config) error {
			return CreateClusterRoleBinding(ctx, "test-user", config)
		}},
		{"custom-binding", "view", func(ctx context.Context, config *rest.Config) error {
			auth := EntraExternalAuthContext{Subject: "test-user"}
			return auth.GrantClusterRole(ctx, "custom-binding", "view", config)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const marker = "synthetic-response-detail"
			var binding rbacv1.ClusterRoleBinding
			config := &rest.Config{
				Host: "https://cluster.example.test",
				Transport: manifestRoundTripper(func(req *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodPost, req.Method)
					require.Equal(t, "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings", req.URL.Path)
					require.NoError(t, json.NewDecoder(req.Body).Decode(&binding))
					return &http.Response{
						StatusCode: http.StatusConflict,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":409,"reason":"AlreadyExists","message":"synthetic-response-detail"}`)),
					}, nil
				}),
			}
			config.ContentType = "application/json"
			err := tc.create(t.Context(), config)
			require.True(t, apierrors.IsAlreadyExists(err))
			require.NotContains(t, format.Object(err, 1), marker)
			require.Equal(t, tc.name, binding.Name)
			require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: tc.role}, binding.RoleRef)
			require.Equal(t, []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "test-user"}}, binding.Subjects)
		})
	}
}
