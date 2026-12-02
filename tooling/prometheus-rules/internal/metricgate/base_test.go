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

package metricgate

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeResolver knows a fixed set of revisions.
type fakeResolver struct {
	commits map[string]string
	// mergeBases maps an upstream branch to its merge base with HEAD.
	mergeBases map[string]string
	// ancestors holds {a, b} pairs where a is an ancestor of b.
	ancestors map[[2]string]bool
}

func (f fakeResolver) ResolveCommit(ref string) (string, error) {
	if sha, ok := f.commits[ref]; ok {
		return sha, nil
	}
	return "", errors.New("unknown revision")
}

func (f fakeResolver) MergeBase(a, b string) (string, error) {
	if mergeBase, ok := f.mergeBases[b]; ok {
		return mergeBase, nil
	}
	return "", fmt.Errorf("fatal: Not a valid object name %s", b)
}

func (f fakeResolver) IsAncestor(a, b string) bool {
	return f.ancestors[[2]string{a, b}]
}

func TestResolveBase(t *testing.T) {
	const (
		baseSHA      = "1111111111111111111111111111111111111111"
		explicitSHA  = "2222222222222222222222222222222222222222"
		mergeBaseSHA = "3333333333333333333333333333333333333333"
	)
	const olderSHA = "6666666666666666666666666666666666666666"
	git := fakeResolver{
		commits:    map[string]string{baseSHA: baseSHA, "origin/release": explicitSHA},
		mergeBases: map[string]string{"origin/main": mergeBaseSHA},
	}

	for _, tc := range []struct {
		name     string
		explicit string
		env      map[string]string
		git      commitResolver
		want     Base
		wantErr  string
	}{
		{
			name:     "explicit reference",
			explicit: "origin/release",
			env:      map[string]string{"JOB_NAME": "rehearse-1-pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE": "presubmit"},
			want:     Base{Commit: explicitSHA, Source: "--base-ref origin/release"},
		},
		{
			name:     "explicit reference that does not resolve",
			explicit: "no-such-ref",
			wantErr:  `base reference "no-such-ref"`,
		},
		{
			name: "presubmit with PULL_BASE_SHA present",
			env:  map[string]string{"JOB_TYPE": "presubmit", "JOB_NAME": "pull-ci-Azure-ARO-HCP-main-observability-prometheus", "PULL_BASE_SHA": baseSHA},
			want: Base{Commit: baseSHA, Source: "PULL_BASE_SHA"},
		},
		{
			name: "batch with PULL_BASE_SHA present",
			env:  map[string]string{"JOB_TYPE": "batch", "PULL_BASE_SHA": baseSHA},
			want: Base{Commit: baseSHA, Source: "PULL_BASE_SHA"},
		},
		{
			name:    "presubmit with PULL_BASE_SHA missing from the clone",
			env:     map[string]string{"JOB_TYPE": "presubmit", "PULL_BASE_SHA": "4444444444444444444444444444444444444444"},
			wantErr: "PULL_BASE_SHA=4444444444444444444444444444444444444444 is not present in the local clone",
		},
		{
			name:    "presubmit without PULL_BASE_SHA",
			env:     map[string]string{"JOB_TYPE": "presubmit"},
			wantErr: "JOB_TYPE=presubmit but PULL_BASE_SHA is not set",
		},
		{
			name: "rehearsal",
			env:  map[string]string{"JOB_NAME": "rehearse-12345-pull-ci-Azure-ARO-HCP-main-observability-prometheus", "JOB_TYPE": "presubmit", "PULL_BASE_SHA": "5555555555555555555555555555555555555555"},
			want: Base{Skip: true, Reason: "rehearsal run, no ARO-HCP base SHA"},
		},
		{
			name: "periodic",
			env:  map[string]string{"JOB_TYPE": "periodic", "JOB_NAME": "periodic-ci-Azure-ARO-HCP-main-observability"},
			want: Base{Skip: true, Reason: "JOB_TYPE=periodic does not test a pull request"},
		},
		{
			name: "postsubmit",
			env:  map[string]string{"JOB_TYPE": "postsubmit", "PULL_BASE_SHA": baseSHA},
			want: Base{Skip: true, Reason: "JOB_TYPE=postsubmit does not test a pull request"},
		},
		{
			name: "local run",
			want: Base{Commit: mergeBaseSHA, Source: "git merge-base HEAD origin/main"},
		},
		{
			name: "local run with a fork as origin and a newer upstream",
			git: fakeResolver{
				mergeBases: map[string]string{"upstream/main": mergeBaseSHA, "origin/main": olderSHA},
				ancestors:  map[[2]string]bool{{olderSHA, mergeBaseSHA}: true},
			},
			want: Base{Commit: mergeBaseSHA, Source: "git merge-base HEAD upstream/main"},
		},
		{
			name: "local run with a stale upstream remote",
			git: fakeResolver{
				mergeBases: map[string]string{"upstream/main": olderSHA, "origin/main": mergeBaseSHA},
				ancestors:  map[[2]string]bool{{olderSHA, mergeBaseSHA}: true},
			},
			want: Base{Commit: mergeBaseSHA, Source: "git merge-base HEAD origin/main"},
		},
		{
			name: "local run without upstream branches",
			git:  fakeResolver{},
			want: Base{Skip: true, Warn: true, Reason: "cannot determine the base commit (git merge-base HEAD upstream/main: fatal: Not a valid object name upstream/main; git merge-base HEAD origin/main: fatal: Not a valid object name origin/main); set BASE_REF to the commit to compare against"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := tc.git
			if resolver == nil {
				resolver = git
			}
			got, err := ResolveBase(tc.explicit, func(key string) string { return tc.env[key] }, resolver)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
