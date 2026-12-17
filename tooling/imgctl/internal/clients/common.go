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
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// FilterTagsByPattern filters tags by a regex pattern
func FilterTagsByPattern(tags []Tag, tagPattern string) ([]Tag, error) {
	if tagPattern == "" {
		return tags, nil
	}

	regex, err := regexp.Compile(tagPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid tag pattern %s: %w", tagPattern, err)
	}

	var matchingTags []Tag
	for _, tag := range tags {
		if regex.MatchString(tag.Name) {
			matchingTags = append(matchingTags, tag)
		}
	}

	return matchingTags, nil
}

// ParseTimestamp attempts to parse a timestamp string using the Quay.io format
func ParseTimestamp(timestampStr string) (time.Time, error) {
	if t, err := time.Parse(time.RFC1123Z, timestampStr); err == nil {
		return t, nil
	}

	return time.Time{}, fmt.Errorf("unable to parse timestamp: %s", timestampStr)
}

// NormalizeArchitecture converts x86_64 to amd64 for consistent comparison
func NormalizeArchitecture(arch string) string {
	if arch == "x86_64" {
		return "amd64"
	}
	return arch
}

// ParseDateFromTag attempts to extract a date from tag names with embedded YYMMDD format
// Example: master.251204.1 -> 2025-12-04
func ParseDateFromTag(tagName string) (time.Time, bool) {
	datePattern := regexp.MustCompile(`^[^.]+\.(\d{6})\.`)
	if matches := datePattern.FindStringSubmatch(tagName); len(matches) > 1 {
		if t, err := time.Parse("060102", matches[1]); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// canonicalizeVersion ensures tag has 'v' prefix for semver library
func canonicalizeVersion(tag string) string {
	if !strings.HasPrefix(tag, "v") {
		return "v" + tag
	}
	return tag
}

func usesSemanticVersionOrdering(tags []Tag, tagPattern string) bool {
	if tagPattern == "" || !strings.Contains(tagPattern, `\d+\.\d+\.\d+`) {
		return false
	}
	for _, tag := range tags {
		if !semver.IsValid(canonicalizeVersion(tag.Name)) {
			return false
		}
	}
	return true
}

// usesNumericVersionOrdering reports whether every tag is a four-part dotted
// numeric version, which semver cannot parse and which must be compared
// component by component instead of by image creation time.
func usesNumericVersionOrdering(tags []Tag) bool {
	for _, tag := range tags {
		fields := strings.Split(tag.Name, ".")
		if len(fields) != 4 {
			return false
		}
		for _, field := range fields {
			if field == "" || strings.TrimLeft(field, "0123456789") != "" {
				return false
			}
		}
	}
	return true
}

// compareNumericTagNames compares two dotted numeric tag names component by
// component, so 1.24.10.0 sorts above 1.24.9.0.
func compareNumericTagNames(left, right string) int {
	leftParts := strings.Split(left, ".")
	rightParts := strings.Split(right, ".")
	for index := 0; index < len(leftParts) && index < len(rightParts); index++ {
		if order := compareNumericComponent(leftParts[index], rightParts[index]); order != 0 {
			return order
		}
	}
	return cmp.Compare(len(leftParts), len(rightParts))
}

// normalizeNumericTag renders a dot-delimited numeric tag with leading zeros
// removed, so tags that differ only in padding produce the same key.
func normalizeNumericTag(name string) string {
	parts := strings.Split(name, ".")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		digits := strings.TrimLeft(part, "0")
		if digits == "" {
			digits = "0"
		}
		normalized = append(normalized, digits)
	}
	return strings.Join(normalized, ".")
}

// compareNumericComponent compares one dot-delimited component by its numeric
// value without converting it to a fixed-width integer, so components larger
// than any Go integer still order correctly.
func compareNumericComponent(left, right string) int {
	leftDigits := strings.TrimLeft(left, "0")
	rightDigits := strings.TrimLeft(right, "0")
	if len(leftDigits) != len(rightDigits) {
		if len(leftDigits) < len(rightDigits) {
			return -1
		}
		return 1
	}
	return cmp.Compare(leftDigits, rightDigits)
}

func hasEquivalentSemanticVersions(tags []Tag) bool {
	versions := make([]string, len(tags))
	for i, tag := range tags {
		versions[i] = canonicalizeVersion(tag.Name)
	}
	slices.SortFunc(versions, semver.Compare)
	for i := 1; i < len(versions); i++ {
		if semver.Compare(versions[i-1], versions[i]) == 0 {
			return true
		}
	}
	return false
}

// PrepareTagsForArchValidation filters and sorts tags for architecture validation
func PrepareTagsForArchValidation(tags []Tag, repository string, tagPattern string) ([]Tag, error) {
	if len(tags) == 0 {
		return nil, fmt.Errorf("no tags found for repository %s", repository)
	}

	originalTagCount := len(tags)
	var sampleOriginalTags []string
	maxSamples := 5
	for i := 0; i < min(maxSamples, originalTagCount); i++ {
		sampleOriginalTags = append(sampleOriginalTags, tags[i].Name)
	}

	if tagPattern != "" {
		filteredTags, err := FilterTagsByPattern(tags, tagPattern)
		if err != nil {
			return nil, err
		}
		tags = filteredTags
	}

	if len(tags) == 0 {
		if tagPattern != "" {
			// Provide more context about what tags were available
			if len(sampleOriginalTags) > 0 {
				return nil, fmt.Errorf("no tags matching pattern %s found for repository %s (sample tags from %d total: %v)", tagPattern, repository, originalTagCount, sampleOriginalTags)
			}
			return nil, fmt.Errorf("no tags matching pattern %s found for repository %s", tagPattern, repository)
		}
		return nil, fmt.Errorf("no valid tags found for repository %s", repository)
	}

	useSemverSort := usesSemanticVersionOrdering(tags, tagPattern)
	useNumericSort := !useSemverSort && usesNumericVersionOrdering(tags)

	// Sort tags based on the tag pattern and type
	slices.SortFunc(tags, func(left, right Tag) int {
		if useSemverSort {
			// For semver tags, sort by version (descending)
			if order := semver.Compare(canonicalizeVersion(left.Name), canonicalizeVersion(right.Name)); order != 0 {
				return -order
			}
		}
		if useNumericSort {
			// For four-part numeric tags, sort by version (descending)
			if order := compareNumericTagNames(left.Name, right.Name); order != 0 {
				return -order
			}
		}
		// Default: sort by date (newest first), fallback to tag name
		if !left.LastModified.Equal(right.LastModified) {
			if left.LastModified.After(right.LastModified) {
				return -1
			}
			return 1
		}
		return cmp.Compare(right.Name, left.Name)
	})

	return tags, nil
}

// NewRegistryClient creates a new registry client based on the registry URL
func NewRegistryClient(registryURL string, useAuth bool) (RegistryClient, error) {
	switch {
	case strings.Contains(registryURL, "quay.io"):
		// Quay has a proprietary API with better tag discovery
		return NewQuayClient(useAuth), nil
	case strings.Contains(registryURL, "azurecr.io"):
		return NewACRClient(registryURL, useAuth)
	default:
		// Use generic client for other Docker Registry v2 compatible registries (mcr.microsoft.com, etc.)
		return NewGenericRegistryClient(registryURL, useAuth), nil
	}
}
