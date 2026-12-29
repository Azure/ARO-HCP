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
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

type decodedSeries struct {
	labels      map[string]string
	timestampMS int64
	value       float64
}

type scopeCredential struct {
	scopes []string
}

func (c *scopeCredential) GetToken(_ context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.scopes = append([]string(nil), options.Scopes...)
	return azcore.AccessToken{Token: "fake-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func testJWTWithOID(oid string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"oid":%q}`, oid)))
	return "eyJhbGciOiJub25lIn0." + payload + ".sig"
}

func TestOidFromJWT(t *testing.T) {
	const oid = "11111111-2222-3333-4444-555555555555"
	got, err := oidFromJWT(testJWTWithOID(oid))
	if err != nil {
		t.Fatalf("oidFromJWT returned unexpected error: %v", err)
	}
	if got != oid {
		t.Errorf("oidFromJWT = %q, want %q", got, oid)
	}
}

func TestIngestPrincipalID(t *testing.T) {
	const oid = "11111111-2222-3333-4444-555555555555"
	cred := jwtCredential{token: testJWTWithOID(oid)}
	got, err := IngestPrincipalID(context.Background(), cred)
	if err != nil {
		t.Fatalf("IngestPrincipalID returned unexpected error: %v", err)
	}
	if got != oid {
		t.Errorf("IngestPrincipalID = %q, want %q", got, oid)
	}
}

type jwtCredential struct {
	token string
}

func (c jwtCredential) GetToken(_ context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: c.token, ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestMarshalWriteRequest(t *testing.T) {
	ts := time.UnixMilli(1_700_000_000_123)
	payload := marshalWriteRequest("aro_hcp_customer_amw_spike", map[string]string{
		"zone":   "z1",
		"run_id": "abc123",
	}, ts, 1)

	got, err := decodeWriteRequest(payload)
	if err != nil {
		t.Fatalf("independent protobuf decode failed: %v", err)
	}
	if got.labels["__name__"] != "aro_hcp_customer_amw_spike" {
		t.Errorf("expected __name__=aro_hcp_customer_amw_spike, got %q", got.labels["__name__"])
	}
	if got.labels["run_id"] != "abc123" {
		t.Errorf("expected run_id=abc123, got %q", got.labels["run_id"])
	}
	if got.labels["zone"] != "z1" {
		t.Errorf("expected zone=z1, got %q", got.labels["zone"])
	}
	if got.timestampMS != ts.UnixMilli() {
		t.Errorf("expected timestamp %d, got %d", ts.UnixMilli(), got.timestampMS)
	}
	if got.value != 1 {
		t.Errorf("expected value 1, got %v", got.value)
	}
}

func TestRemoteWriteSample(t *testing.T) {
	ts := time.UnixMilli(1_700_000_000_123)

	t.Run("success headers and payload", func(t *testing.T) {
		var gotAuth, gotCT, gotCE, gotVer string
		var body []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotCE = r.Header.Get("Content-Encoding")
			gotVer = r.Header.Get("X-Prometheus-Remote-Write-Version")
			body, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		cred := &scopeCredential{}
		err := RemoteWriteSample(context.Background(), server.Client(), cred, server.URL, "aro_hcp_customer_amw_spike", map[string]string{"run_id": "abc123"}, ts, 1)
		if err != nil {
			t.Fatalf("RemoteWriteSample returned unexpected error: %v", err)
		}
		const wantIngestScope = "https://monitor.azure.com//.default"
		if ingestTokenScope != wantIngestScope {
			t.Errorf("ingestTokenScope is %q, want %q", ingestTokenScope, wantIngestScope)
		}
		if len(cred.scopes) != 1 || cred.scopes[0] != wantIngestScope {
			t.Errorf("expected ingest scope %q, got %v", wantIngestScope, cred.scopes)
		}
		if gotAuth != "Bearer fake-token" {
			t.Errorf("expected bearer token header, got %q", gotAuth)
		}
		if gotCT != "application/x-protobuf" {
			t.Errorf("expected protobuf content type, got %q", gotCT)
		}
		if gotCE != "snappy" {
			t.Errorf("expected snappy content encoding, got %q", gotCE)
		}
		if gotVer != "0.1.0" {
			t.Errorf("expected remote-write version 0.1.0, got %q", gotVer)
		}

		decoded, err := snappy.Decode(nil, body)
		if err != nil {
			t.Fatalf("snappy decode failed: %v", err)
		}
		got, err := decodeWriteRequest(decoded)
		if err != nil {
			t.Fatalf("independent protobuf decode failed: %v", err)
		}
		if got.labels["__name__"] != "aro_hcp_customer_amw_spike" || got.labels["run_id"] != "abc123" {
			t.Errorf("unexpected labels: %v", got.labels)
		}
		if got.timestampMS != ts.UnixMilli() {
			t.Errorf("expected timestamp %d, got %d", ts.UnixMilli(), got.timestampMS)
		}
		if got.value != 1 {
			t.Errorf("expected value 1, got %v", got.value)
		}
	})

	t.Run("non-2xx status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("bad remote-write"))
		}))
		defer server.Close()

		err := RemoteWriteSample(context.Background(), server.Client(), fakeCredential{}, server.URL, "aro_hcp_customer_amw_spike", map[string]string{"run_id": "abc123"}, ts, 1)
		if err == nil {
			t.Fatal("expected an error for non-2xx response, got nil")
		}
		if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "bad remote-write") {
			t.Errorf("expected error to include status code and body, got: %v", err)
		}
	})
}

func decodeWriteRequest(payload []byte) (decodedSeries, error) {
	out := decodedSeries{labels: map[string]string{}}
	r := bytes.NewReader(payload)
	for r.Len() > 0 {
		field, wire, err := readKey(r)
		if err != nil {
			return out, err
		}
		if field == 1 && wire == 2 {
			msg, err := readLenPrefixed(r)
			if err != nil {
				return out, err
			}
			if err := decodeTimeSeries(msg, &out); err != nil {
				return out, err
			}
			continue
		}
		if err := skipWire(r, wire); err != nil {
			return out, err
		}
	}
	if len(out.labels) == 0 {
		return out, fmt.Errorf("write request contained no labels")
	}
	return out, nil
}

func decodeTimeSeries(msg []byte, out *decodedSeries) error {
	r := bytes.NewReader(msg)
	for r.Len() > 0 {
		field, wire, err := readKey(r)
		if err != nil {
			return err
		}
		switch {
		case field == 1 && wire == 2:
			label, err := readLenPrefixed(r)
			if err != nil {
				return err
			}
			name, value, err := decodeLabel(label)
			if err != nil {
				return err
			}
			out.labels[name] = value
		case field == 2 && wire == 2:
			sample, err := readLenPrefixed(r)
			if err != nil {
				return err
			}
			ts, value, err := decodeSample(sample)
			if err != nil {
				return err
			}
			out.timestampMS = ts
			out.value = value
		default:
			if err := skipWire(r, wire); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeLabel(msg []byte) (string, string, error) {
	var name, value string
	r := bytes.NewReader(msg)
	for r.Len() > 0 {
		field, wire, err := readKey(r)
		if err != nil {
			return "", "", err
		}
		if wire != 2 {
			if err := skipWire(r, wire); err != nil {
				return "", "", err
			}
			continue
		}
		raw, err := readLenPrefixed(r)
		if err != nil {
			return "", "", err
		}
		switch field {
		case 1:
			name = string(raw)
		case 2:
			value = string(raw)
		}
	}
	if name == "" {
		return "", "", fmt.Errorf("label missing name")
	}
	return name, value, nil
}

func decodeSample(msg []byte) (int64, float64, error) {
	var ts int64
	var value float64
	r := bytes.NewReader(msg)
	for r.Len() > 0 {
		field, wire, err := readKey(r)
		if err != nil {
			return 0, 0, err
		}
		switch {
		case field == 1 && wire == 1:
			var buf [8]byte
			if _, err := io.ReadFull(r, buf[:]); err != nil {
				return 0, 0, err
			}
			value = math.Float64frombits(binary.LittleEndian.Uint64(buf[:]))
		case field == 2 && wire == 0:
			n, err := binary.ReadUvarint(r)
			if err != nil {
				return 0, 0, err
			}
			ts = int64(n)
		default:
			if err := skipWire(r, wire); err != nil {
				return 0, 0, err
			}
		}
	}
	return ts, value, nil
}

func readKey(r *bytes.Reader) (int, int, error) {
	key, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, 0, err
	}
	return int(key >> 3), int(key & 7), nil
}

func readLenPrefixed(r *bytes.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func skipWire(r *bytes.Reader, wire int) error {
	switch wire {
	case 0:
		_, err := binary.ReadUvarint(r)
		return err
	case 1:
		_, err := r.Seek(8, io.SeekCurrent)
		return err
	case 2:
		_, err := readLenPrefixed(r)
		return err
	case 5:
		_, err := r.Seek(4, io.SeekCurrent)
		return err
	default:
		return fmt.Errorf("unsupported protobuf wire type %d", wire)
	}
}
