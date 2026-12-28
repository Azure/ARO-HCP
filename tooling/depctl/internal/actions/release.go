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

package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/semver"
)

var releaseSHAVersion = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// Selects the highest eligible official tag newer than the oldest pin. The
// newest tag still needs valid publication evidence before we can fall back.
func eligibleRelease(ctx context.Context, read ReadFunc, family string, tags map[string]string, current, latest string, now time.Time, days uint32) (string, time.Time, error) {
	var eligibleAt time.Time
	selection := repository.ReleaseSelection{Current: current, Now: now, Days: days}
	for page := 1; page <= 100; page++ {
		endpoint := fmt.Sprintf("repos/%s/releases?per_page=100&page=%d", family, page)
		raw, err := read(ctx, endpoint, false, false)
		if err != nil {
			return "", eligibleAt, fmt.Errorf("read release publication for %s at %s: %w", family, latest, err)
		}
		value, err := policy.DecodeEvidence(raw)
		if err != nil {
			return "", eligibleAt, fmt.Errorf("decode release publication for %s at %s: %w", family, latest, err)
		}
		releases, ok := value.([]any)
		if !ok || len(releases) > 100 {
			return "", eligibleAt, policy.RejectEvidence("missing or malformed official repository releases")
		}
		for _, entry := range releases {
			release, err := policy.EvidenceObject(entry)
			if err != nil {
				return "", eligibleAt, fmt.Errorf("read release entry for %s at %s: %w", family, latest, err)
			}
			tag, _ := release["tag_name"].(string)
			if tags[tag] == "" || !isStableTag(tag) {
				continue
			}
			date, _ := release["published_at"].(string)
			published, err := time.Parse(time.RFC3339Nano, date)
			if release["draft"] != false || release["prerelease"] != false || err != nil || published.IsZero() {
				if tag == latest {
					return "", eligibleAt, policy.RejectEvidence("no usable stable publication timestamp for " + tag)
				}
				continue
			}
			selection.Consider(tag, published)
			if tag == latest {
				eligibleAt = repository.EligibleAt(published, days)
				if selection.Target == latest {
					return latest, eligibleAt, nil
				}
			}
		}
		if len(releases) < 100 {
			if eligibleAt.IsZero() {
				return "", eligibleAt, policy.RejectEvidence("no published upstream release for " + latest)
			}
			if selection.Target == "" {
				return current, selection.Next, nil
			}
			return selection.Target, eligibleAt, nil
		}
	}
	return "", eligibleAt, policy.RejectEvidence("official release search exceeds 100 pages")
}

// VerifyOfficialRelease proves an exact commit using official repository tags,
// whose commit SHAs are peeled for both lightweight and annotated tags.
func VerifyOfficialRelease(ctx context.Context, read ReadFunc, repository, version, expectedSHA string) error {
	endpoint := "repos/" + repository + "/tags?per_page=100&page="
	if read == nil || !releaseEndpoint.MatchString(endpoint+"1") || version == "" || strings.ContainsAny(version, " \t\r\n\x00") || !shaPattern.MatchString(expectedSHA) {
		return policy.RejectEvidence("invalid official release identity")
	}
	shaVersion := releaseSHAVersion.MatchString(version)
	if shaVersion && version != expectedSHA {
		return policy.RejectEvidence("raw release commit does not match intended pin")
	}
	seen := map[string]bool{}
	for page := 1; page <= 100; page++ {
		value, err := readTagPage(ctx, read, endpoint+strconv.Itoa(page), false, false)
		if err != nil {
			return fmt.Errorf("reading official tags for %s page %d: %w", repository, page, err)
		}
		tags, ok := value.([]any)
		if !ok || len(tags) > 100 {
			return policy.RejectEvidence("missing or malformed official repository tags")
		}
		matched := false
		for _, raw := range tags {
			tag, err := policy.EvidenceObject(raw)
			if err != nil {
				return err
			}
			name, nameOK := tag["name"].(string)
			commit, commitOK := tag["commit"].(map[string]any)
			sha, shaOK := commit["sha"].(string)
			if !nameOK || name == "" || strings.ContainsAny(name, " \t\r\n\x00") || !commitOK || !shaOK || !shaPattern.MatchString(sha) || seen[name] {
				return policy.RejectEvidence("malformed or duplicate official repository tag")
			}
			seen[name] = true
			if !shaVersion && name == version && sha != expectedSHA {
				return policy.RejectEvidence("official release tag does not match intended pin")
			}
			matched = matched || (!shaVersion && name == version) || (shaVersion && sha == expectedSHA)
		}
		if matched {
			return nil
		}
		if len(tags) < 100 {
			return policy.RejectEvidence("official repository tags do not prove intended release")
		}
	}
	return policy.RejectEvidence("official release tag search exceeds 100 pages")
}

var releaseEndpoint = regexp.MustCompile(`^repos/[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*/tags\?per_page=100&page=([1-9]|[1-9][0-9]|100)$`)
var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ReadFunc reads repository evidence using the supplied read-only API path.
type ReadFunc = func(context.Context, string, bool, bool) (json.RawMessage, error)

// Restricts callbacks to bounded official repository tag-list GETs.
func readTagPage(ctx context.Context, read ReadFunc, endpoint string, pages, ci bool) (any, error) {
	if read == nil || pages || ci || !releaseEndpoint.MatchString(endpoint) {
		return nil, policy.RejectEvidence("unsupported official release GET")
	}
	raw, err := read(ctx, endpoint, false, false)
	if err != nil {
		return nil, err
	}
	return policy.DecodeEvidence(raw)
}

// IsReleaseTagsEndpoint reports whether the path is a bounded repository tag-list request.
func IsReleaseTagsEndpoint(endpoint string) bool { return releaseEndpoint.MatchString(endpoint) }

// NewerRelease reports whether live is a stable official release strictly newer
// than target, both named by commit SHA. A different major line proves nothing,
// because a backport published for an older major can carry a fix the newer line
// lacks. An unknown commit proves nothing either.
func NewerRelease(ctx context.Context, read ReadFunc, family, live, target string) (bool, error) {
	if read == nil || !shaPattern.MatchString(live) || !shaPattern.MatchString(target) {
		return false, nil
	}
	tags, err := actionTags(ctx, read, family)
	if err != nil {
		return false, err
	}
	liveTag, err := actionTagForSHA(tags, live)
	if err != nil {
		return false, nil
	}
	targetTag, err := actionTagForSHA(tags, target)
	if err != nil {
		return false, nil
	}
	if releaseMajor(liveTag) != releaseMajor(targetTag) {
		return false, nil
	}
	order, err := semver.CompareStrings(targetTag, liveTag)
	if err != nil {
		return false, nil
	}
	return order < 0, nil
}

// releaseMajor returns the numeric major component of a release version.
func releaseMajor(version string) string {
	trimmed := strings.TrimPrefix(version, "v")
	major, _, _ := strings.Cut(trimmed, ".")
	return major
}
