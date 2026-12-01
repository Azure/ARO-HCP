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
	"testing"

	. "github.com/onsi/gomega"

	"github.com/google/go-cmp/cmp"
)

func TestBuildCurlProbeCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		apiURL   string
		pinnedIP string
		wantPart string
		wantNot  string
		wantErr  string
	}{
		{
			name:     "When no IP is pinned, it should omit --resolve and target /healthz",
			apiURL:   "https://api.example.aroapp.io:443",
			wantPart: "'https://api.example.aroapp.io:443/healthz'",
			wantNot:  "--resolve",
		},
		{
			name:     "When an IPv4 address is pinned with default HTTPS port, it should add --resolve with port 443",
			apiURL:   "https://api.example.aroapp.io/",
			pinnedIP: "20.30.40.50",
			wantPart: "--resolve 'api.example.aroapp.io:443:20.30.40.50'",
		},
		{
			name:     "When an IPv4 address is pinned with an explicit port, it should preserve the port",
			apiURL:   "https://api.example.aroapp.io:6443",
			pinnedIP: "20.30.40.50",
			wantPart: "--resolve 'api.example.aroapp.io:6443:20.30.40.50'",
		},
		{
			name:     "When an IPv6 address is pinned, it should bracket the IP in --resolve",
			apiURL:   "https://api.example.aroapp.io",
			pinnedIP: "2001:db8::1",
			wantPart: "--resolve 'api.example.aroapp.io:443:[2001:db8::1]'",
		},
		{
			name:    "When the API URL is invalid, it should return an error",
			apiURL:  "not-a-url",
			wantErr: "invalid API URL",
		},
		{
			name:     "When the pinned IP is invalid, it should return an error",
			apiURL:   "https://api.example.aroapp.io",
			pinnedIP: "not-an-ip",
			wantErr:  "invalid pinned IP",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			cmd, err := buildCurlProbeCommand(tt.apiURL, tt.pinnedIP)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "invalid inputs should fail to build a curl probe command")
				return
			}
			g.Expect(err).NotTo(HaveOccurred(), "valid inputs should build a curl probe command")
			g.Expect(cmd).To(ContainSubstring(tt.wantPart), "built curl probe command should include the expected fragment")
			if tt.wantNot != "" {
				g.Expect(cmd).NotTo(ContainSubstring(tt.wantNot), "built curl probe command should not include an unexpected fragment")
			}
		})
	}
}

func TestParseCurlProbeOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		output     string
		want       curlProbeResult
		wantDenial bool
		wantErr    string
	}{
		{
			name:   "When authorized HTTPS succeeds, it should parse TCP/TLS completion and remote IP",
			output: "200|0.012345|0.045678|20.30.40.50|0\n",
			want: curlProbeResult{
				status:       "200",
				tcpConnected: true,
				tlsConnected: true,
				remoteIP:     "20.30.40.50",
				exitCode:     0,
			},
			wantDenial: false,
		},
		{
			name:   "When authorized HTTPS succeeds over IPv6, colons in remote IP should parse cleanly",
			output: "200|0.012345|0.045678|2001:db8::1|0",
			want: curlProbeResult{
				status:       "200",
				tcpConnected: true,
				tlsConnected: true,
				remoteIP:     "2001:db8::1",
				exitCode:     0,
			},
			wantDenial: false,
		},
		{
			name:   "When shared ingress rejects during TLS setup with exit 35, it should count as CIDR denial",
			output: "000|0.008100|0.000000||35",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: true,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     curlExitSSLConnectError,
			},
			wantDenial: true,
		},
		{
			name:   "When shared ingress resets during TLS setup with exit 56, it should count as CIDR denial",
			output: "000|0.008100|0.000000||56",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: true,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     curlExitRecvError,
			},
			wantDenial: true,
		},
		{
			name:   "When L3/L4 refuses TCP before connect, it should count as CIDR denial",
			output: "000|0.000000|0.000000||7",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: false,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     curlExitCouldntConnect,
			},
			wantDenial: true,
		},
		{
			name:   "When L3/L4 drops TCP before connect, it should count as CIDR denial",
			output: "000|0.000000|0.000000||28",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: false,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     curlExitOperationTimeout,
			},
			wantDenial: true,
		},
		{
			name:   "When an API completes TLS and then stalls with exit 28, it must not count as CIDR denial",
			output: "000|0.010000|0.040000|20.30.40.50|28",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: true,
				tlsConnected: true,
				remoteIP:     "20.30.40.50",
				exitCode:     curlExitOperationTimeout,
			},
			wantDenial: false,
		},
		{
			name:   "When TCP connects and then stalls with exit 28 instead of rejecting, it must not count as CIDR denial",
			output: "000|0.010000|0.000000||28",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: true,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     curlExitOperationTimeout,
			},
			wantDenial: false,
		},
		{
			name:   "When DNS resolution fails with exit 6, it must not count as CIDR denial",
			output: "000|0.000000|0.000000||6",
			want: curlProbeResult{
				status:       "000",
				tcpConnected: false,
				tlsConnected: false,
				remoteIP:     "",
				exitCode:     6,
			},
			wantDenial: false,
		},
		{
			name:    "When output has too few fields, it should fail to parse",
			output:  "000|7",
			wantErr: "unexpected curl probe output",
		},
		{
			name:    "When time_connect is invalid, it should fail to parse",
			output:  "000|nan|0.000000||7",
			wantErr: "invalid curl time_connect",
		},
		{
			name:    "When exit code is non-numeric, it should fail to parse",
			output:  "000|0.000000|0.000000||abc",
			wantErr: "invalid curl exit code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			got, err := parseCurlProbeOutput(tt.output)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), "malformed curl probe output should return an error")
				return
			}
			g.Expect(err).NotTo(HaveOccurred(), "well-formed curl probe output should parse cleanly")
			g.Expect(got).To(BeComparableTo(tt.want, cmp.AllowUnexported(curlProbeResult{})), "parsed curl probe result should match expected fields")
			g.Expect(got.isCIDRDenial()).To(Equal(tt.wantDenial), "CIDR denial classification should match expected outcome")
		})
	}
}
