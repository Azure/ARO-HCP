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

package clients

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
)

// registryRequest is one request the fake registry received, so a test can
// assert which tags selection actually fetched.
type registryRequest struct {
	method string
	path   string
}

// fakeRegistry serves the Docker Registry V2 endpoints needed by the generic
// client, with single-architecture images whose creation timestamps the test
// controls.
type fakeRegistry struct {
	server    *httptest.Server
	manifests map[string][]byte
	digests   map[string]string
	blobs     map[string][]byte
	mu        sync.Mutex
	requests  []registryRequest
}

// newFakeRegistry builds a registry serving the given tags. Later timestamps
// mark newer builds, so a tag with a newer timestamp must win a tie.
func newFakeRegistry(t *testing.T, createdByTag map[string]string) *fakeRegistry {
	t.Helper()

	registry := &fakeRegistry{
		manifests: map[string][]byte{},
		digests:   map[string]string{},
		blobs:     map[string][]byte{},
	}
	for tag, created := range createdByTag {
		config := []byte(fmt.Sprintf(`{"created":%q,"architecture":"amd64","os":"linux","config":{}}`, created))
		configDigest := digestOf(config)
		registry.blobs[configDigest] = config

		manifest := map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.docker.distribution.manifest.v2+json",
			"config": map[string]any{
				"mediaType": "application/vnd.docker.container.image.v1+json",
				"size":      len(config),
				"digest":    configDigest,
			},
			"layers": []map[string]any{{
				"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip",
				"size":      1,
				"digest":    digestOf([]byte("layer-" + tag)),
			}},
		}
		payload, err := json.Marshal(manifest)
		if err != nil {
			t.Fatalf("marshal manifest for %s: %v", tag, err)
		}
		registry.manifests[tag] = payload
		registry.digests[tag] = digestOf(payload)
	}

	registry.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registry.mu.Lock()
		registry.requests = append(registry.requests, registryRequest{method: r.Method, path: r.URL.Path})
		registry.mu.Unlock()

		switch {
		case strings.HasSuffix(r.URL.Path, "/tags/list"):
			tags := make([]string, 0, len(createdByTag))
			for tag := range createdByTag {
				tags = append(tags, tag)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "test/repo", "tags": tags})
		case strings.Contains(r.URL.Path, "/manifests/"):
			tag := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			payload, ok := registry.manifests[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
			w.Header().Set("Docker-Content-Digest", registry.digests[tag])
			_, _ = w.Write(payload)
		case strings.Contains(r.URL.Path, "/blobs/"):
			blob := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			payload, ok := registry.blobs[blob]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(registry.server.Close)
	return registry
}

// client returns a generic client pointed at the fake registry. The client
// speaks HTTPS to real registries, so the transport downgrades the scheme for
// the loopback server the test controls.
func (r *fakeRegistry) client() *GenericRegistryClient {
	client := NewGenericRegistryClient(strings.TrimPrefix(r.server.URL, "http://"), false)
	client.httpClient = &http.Client{Transport: downgradeToHTTP{next: http.DefaultTransport}}
	return client
}

// fetchedTags returns the tags whose manifests the registry was asked for.
func (r *fakeRegistry) fetchedTags() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	tags := []string{}
	for _, request := range r.requests {
		if !strings.Contains(request.path, "/manifests/") {
			continue
		}
		tags = append(tags, request.path[strings.LastIndex(request.path, "/")+1:])
	}
	return tags
}

// downgradeToHTTP rewrites HTTPS requests to HTTP for a loopback registry.
type downgradeToHTTP struct {
	next http.RoundTripper
}

// RoundTrip rewrites the scheme and delegates to the wrapped transport.
func (d downgradeToHTTP) RoundTrip(request *http.Request) (*http.Response, error) {
	request.URL.Scheme = "http"
	return d.next.RoundTrip(request)
}

// digestOf returns the sha256 digest of the payload in registry form.
func digestOf(payload []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(payload))
}

func TestGetArchSpecificDigestOrdersTiedNumericGroupsByCreationTime(t *testing.T) {
	registry := newFakeRegistry(t, map[string]string{
		"1.24.7.0":   "2026-12-01T00:00:00Z",
		"1.24.007.0": "2026-12-10T00:00:00Z",
	})
	ctx := logr.NewContext(context.Background(), logr.Discard())

	tag, err := registry.client().GetArchSpecificDigest(ctx, "test/repo", `^1\.\d+\.\d+\.\d+$`, "amd64", false, "")
	if err != nil {
		t.Fatalf("GetArchSpecificDigest() error = %v", err)
	}
	if tag.Name != "1.24.007.0" {
		t.Fatalf("selected tag = %q, want %q", tag.Name, "1.24.007.0")
	}
	if want := registry.digests["1.24.007.0"]; tag.Digest != want {
		t.Fatalf("selected digest = %q, want %q", tag.Digest, want)
	}
	for _, fetched := range registry.fetchedTags() {
		if fetched == "1.24.7.0" && tag.Digest == registry.digests["1.24.7.0"] {
			t.Fatalf("selected the older tied tag")
		}
	}
}

func TestGetArchSpecificDigestSkipsOlderGroupsWhenNewestIsUsable(t *testing.T) {
	registry := newFakeRegistry(t, map[string]string{
		"1.24.1000.0": "2026-11-01T00:00:00Z",
		"1.24.7.0":    "2026-12-01T00:00:00Z",
		"1.24.007.0":  "2026-12-10T00:00:00Z",
	})
	ctx := logr.NewContext(context.Background(), logr.Discard())

	tag, err := registry.client().GetArchSpecificDigest(ctx, "test/repo", `^1\.\d+\.\d+\.\d+$`, "amd64", false, "")
	if err != nil {
		t.Fatalf("GetArchSpecificDigest() error = %v", err)
	}
	if tag.Name != "1.24.1000.0" {
		t.Fatalf("selected tag = %q, want %q", tag.Name, "1.24.1000.0")
	}
	for _, fetched := range registry.fetchedTags() {
		if fetched == "1.24.7.0" || fetched == "1.24.007.0" {
			t.Fatalf("fetched older tied tag %q below the selected version", fetched)
		}
	}
}
