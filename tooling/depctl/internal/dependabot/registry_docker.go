// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/discovery"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// PlanDocker checks digest pins against their explicit image tags at base.
func PlanDocker(ctx context.Context, repo *repository.Repo, base string, now time.Time, days uint32) ([]discovery.Update, error) {
	listing, err := repo.NativeGit(ctx, nil, "", "ls-tree", "-r", "--name-only", "-z", base)
	if err != nil {
		return nil, fmt.Errorf("list Dockerfiles at %s: %w", base, err)
	}
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var rows []discovery.Update
	for name := range strings.SplitSeq(string(listing), "\x00") {
		if nativeEcosystem(name) != "docker" || strings.Contains("/"+name, "/vendor/") {
			continue
		}
		data, err := repo.NativeGit(ctx, nil, "", "show", base+":"+name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		pins, err := nativeDockerVersions(name, string(data))
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		for _, key := range slices.Sorted(maps.Keys(pins)) {
			pin := pins[key]
			row := discovery.Update{Package: pin.Package, Consumers: []discovery.Consumer{{Manifest: name, Current: "sha256:" + pin.Version}}}
			if err := resolveDockerPin(ctx, client, &row, now, days); err != nil {
				row.Status, row.Reason = "error", err.Error()
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// ResolveDockerPin trusts only registry metadata for the requested tag, never the image build time.
func resolveDockerPin(ctx context.Context, client *http.Client, row *discovery.Update, now time.Time, days uint32) error {
	row.Status = "blocked"
	_, tag, tagged := strings.Cut(path.Base(row.Package), ":")
	if !tagged || tag == "" {
		row.Reason = "digest pin has no declared tag"
		return nil
	}
	image, supported := strings.CutPrefix(strings.TrimSuffix(row.Package, ":"+tag), "mcr.microsoft.com/")
	if !supported || path.Clean(image) != image || strings.HasPrefix(image, "/") || strings.HasPrefix(image, ".") || strings.HasPrefix(tag, ".") {
		row.Reason = "unsupported registry or image reference"
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://mcr.microsoft.com/v2/"+image+"/manifests/"+tag, nil)
	if err != nil {
		return fmt.Errorf("prepare MCR lookup: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("look up MCR manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("read MCR manifest: %s", resp.Status)
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	if !nativeDockerRef.MatchString(row.Package + "@" + digest) {
		return fmt.Errorf("invalid MCR manifest digest for %s", row.Package)
	}
	if digest == row.Consumers[0].Current {
		row.Status = "current"
		return nil
	}
	if days > 0 {
		published, err := http.ParseTime(resp.Header.Get("Last-Modified"))
		if err != nil {
			published, err = catalogTagTime(ctx, client, image, tag, digest)
			if err != nil {
				return fmt.Errorf("read MCR tag time: %w", err)
			}
			if published.IsZero() {
				row.Reason = "MCR catalog has no timestamp for the current tag digest"
				return nil
			}
		}
		if eligible := repository.EligibleAt(published, days); now.Before(eligible) {
			row.Reason = "cooldown until " + eligible.Format(time.RFC3339)
			return nil
		}
	}
	row.Status, row.Target = "outdated", digest
	return nil
}

// Match the tag and digest because the public catalog can lag the registry.
func catalogTagTime(ctx context.Context, client *http.Client, image, tag, digest string) (time.Time, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://mcr.microsoft.com/api/v1/catalog/"+image+"/tags?reg=mar", nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("prepare catalog request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return time.Time{}, fmt.Errorf("fetch catalog: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("fetch catalog: %s", response.Status)
	}
	var tags []struct {
		Name, Digest     string
		LastModifiedDate time.Time
	}
	if err := json.NewDecoder(response.Body).Decode(&tags); err != nil {
		return time.Time{}, fmt.Errorf("decode catalog tags: %w", err)
	}
	for _, entry := range tags {
		if entry.Name == tag && entry.Digest == digest {
			return entry.LastModifiedDate, nil
		}
	}
	return time.Time{}, nil
}
