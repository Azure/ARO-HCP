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

package prometheus

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/golang/snappy"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// ingestTokenScope matches Prometheus Azure AD remote-write. The Monitor
// resource identifier has a trailing slash, so the audience is
// https://monitor.azure.com//.default (not a single slash before .default).
const ingestTokenScope = "https://monitor.azure.com//.default"

// IngestPrincipalID returns the oid from an ingest-audience token. Role
// assignments for remote-write must match this principal, not the ARM token.
func IngestPrincipalID(ctx context.Context, cred azcore.TokenCredential) (string, error) {
	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{ingestTokenScope},
	})
	if err != nil {
		return "", fmt.Errorf("failed to get Prometheus ingest token: %w", err)
	}
	oid, err := oidFromJWT(token.Token)
	if err != nil {
		return "", fmt.Errorf("failed to read oid from ingest token: %w", err)
	}
	return oid, nil
}

func oidFromJWT(raw string) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("failed to decode JWT payload: %w", err)
	}
	var claims struct {
		OID string `json:"oid"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("failed to parse JWT payload: %w", err)
	}
	if claims.OID == "" {
		return "", fmt.Errorf("oid claim missing from ingest token")
	}
	return claims.OID, nil
}

// RemoteWriteSample sends one Prometheus sample through Azure Monitor remote-write.
// extraLabels must not include __name__; that is set from metricName.
func RemoteWriteSample(ctx context.Context, httpClient *http.Client, cred azcore.TokenCredential, writeURL, metricName string, extraLabels map[string]string, ts time.Time, value float64) error {
	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{ingestTokenScope},
	})
	if err != nil {
		return fmt.Errorf("failed to get Prometheus ingest token: %w", err)
	}

	payload := marshalWriteRequest(metricName, extraLabels, ts, value)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, writeURL, bytes.NewReader(snappy.Encode(nil, payload)))
	if err != nil {
		return fmt.Errorf("failed to create remote-write request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token.Token)
	httpReq.Header.Set("Content-Type", "application/x-protobuf")
	httpReq.Header.Set("Content-Encoding", "snappy")
	httpReq.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("prometheus remote-write request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read remote-write response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("prometheus remote-write returned %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// marshalWriteRequest encodes a Prometheus remote-write v0.1 WriteRequest with
// one timeseries. Kept local so the test module does not import prometheus/prompb
// (not present in the repo vendor tree).
func marshalWriteRequest(metricName string, extraLabels map[string]string, ts time.Time, value float64) []byte {
	keys := make([]string, 0, len(extraLabels))
	for k := range extraLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var series []byte
	series = append(series, encodeLabel("__name__", metricName)...)
	for _, k := range keys {
		series = append(series, encodeLabel(k, extraLabels[k])...)
	}
	series = append(series, encodeSample(ts.UnixMilli(), value)...)

	return encodeBytesField(1, series)
}

func encodeLabel(name, value string) []byte {
	var label []byte
	label = append(label, encodeStringField(1, name)...)
	label = append(label, encodeStringField(2, value)...)
	return encodeBytesField(1, label)
}

func encodeSample(timestampMS int64, value float64) []byte {
	var sample []byte
	sample = append(sample, encodeDoubleField(1, value)...)
	sample = append(sample, encodeVarintField(2, timestampMS)...)
	return encodeBytesField(2, sample)
}

func encodeStringField(field int, s string) []byte {
	return encodeBytesField(field, []byte(s))
}

func encodeBytesField(field int, v []byte) []byte {
	key := encodeVarint(uint64(field<<3 | 2))
	out := append(key, encodeVarint(uint64(len(v)))...)
	return append(out, v...)
}

func encodeDoubleField(field int, v float64) []byte {
	key := encodeVarint(uint64(field<<3 | 1))
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], math.Float64bits(v))
	return append(key, buf[:]...)
}

func encodeVarintField(field int, v int64) []byte {
	key := encodeVarint(uint64(field << 3))
	return append(key, encodeVarint(uint64(v))...)
}

func encodeVarint(v uint64) []byte {
	var buf [10]byte
	n := binary.PutUvarint(buf[:], v)
	return buf[:n]
}
