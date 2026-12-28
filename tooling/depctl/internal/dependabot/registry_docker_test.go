// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// TestPlanDocker checks the Azure CLI stage without inferring a channel from the working tree.
func TestPlanDocker(t *testing.T) {
	const name = "image-sync/oc-mirror/Dockerfile"
	const digest = "sha256:32a819682322c5479caff119b47bf5d74ee2c745f779220b719046560c37903a"
	f := newNativeIntegrationFixture(t, func(f *nativeIntegrationFixture) {
		f.write(name, "FROM --platform=linux/amd64 mcr.microsoft.com/azure-cli@"+digest+"\n")
	})
	f.write(name, "FROM scratch\n")
	rows, err := PlanDocker(t.Context(), &repository.Repo{Path: f.root}, f.base, time.Now(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Consumers[0].Manifest != name || rows[0].Package != "mcr.microsoft.com/azure-cli" || rows[0].Consumers[0].Current != digest || rows[0].Status != "blocked" || rows[0].Target != "" || !strings.Contains(rows[0].Reason, "tag") {
		t.Fatalf("unexpected Docker plan: %+v", rows)
	}
}

type dockerManifestHeaders http.Header

// RoundTrip serves only the declared Azure CLI tag.
func (h dockerManifestHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.String() == "https://mcr.microsoft.com/api/v1/catalog/azure-cli/tags?reg=mar" {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(http.Header(h).Get("Catalog")))}, nil
	}
	if req.Method != http.MethodHead || req.URL.String() != "https://mcr.microsoft.com/v2/azure-cli/manifests/2.74.0" {
		return nil, http.ErrNotSupported
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header(h), Body: http.NoBody}, nil
}

// TestCatalogReleaseAge ignores stale digests and timestamps from other tags.
func TestCatalogReleaseAge(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct{ tag, hash, status string }{
		{"2.74.0", digest, "outdated"},
		{"2.74.0", "stale", "blocked"},
		{"other", digest, "blocked"},
	} {
		h := http.Header{}
		h.Set("Docker-Content-Digest", digest)
		h.Set("Catalog", `[{"name":"`+tc.tag+`","digest":"`+tc.hash+`","lastModifiedDate":"2026-12-07T22:58:54.0000000+00:00"}]`)
		row := discovery.Update{Package: "mcr.microsoft.com/azure-cli:2.74.0", Consumers: []discovery.Consumer{{Current: "old"}}}
		err := resolveDockerPin(t.Context(), &http.Client{Transport: dockerManifestHeaders(h)}, &row, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), 7)
		if err != nil || row.Status != tc.status {
			t.Fatalf("%+v: %+v, %v", tc, row, err)
		}
	}
}

// TestResolveDockerPin checks publication evidence at the cooldown boundary.
func TestResolveDockerPin(t *testing.T) {
	current, next := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, digest, published, status, target string
		days                                    uint32
	}{
		{"unchanged", current, "", "current", "", 7},
		{"missing publication", next, "", "blocked", "", 7},
		{"disabled", next, "", "outdated", next, 0},
		{"cooling down", next, "Mon, 21 Dec 2026 00:00:01 GMT", "blocked", "", 7},
		{"eligible", next, "Mon, 21 Dec 2026 00:00:00 GMT", "outdated", next, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("Docker-Content-Digest", tc.digest)
			h.Set("Last-Modified", tc.published)
			h.Set("Catalog", "[]")
			row := discovery.Update{Package: "mcr.microsoft.com/azure-cli:2.74.0", Consumers: []discovery.Consumer{{Current: current}}}
			if err := resolveDockerPin(t.Context(), &http.Client{Transport: dockerManifestHeaders(h)}, &row, now, tc.days); err != nil {
				t.Fatal(err)
			}
			if row.Status != tc.status || row.Target != tc.target {
				t.Fatalf("unexpected Docker update: %+v", row)
			}
		})
	}
}
