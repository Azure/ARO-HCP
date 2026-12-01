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

package settings

import (
	"math"
	"path/filepath"
	"testing"
)

func TestRegionShortSourceResolve(t *testing.T) {
	tests := []struct {
		name    string
		source  *RegionShortSource
		env     map[string]string
		want    string
		wantErr bool
	}{
		{
			name:   "missing source resolves to nothing",
			source: nil,
			want:   "",
		},
		{
			name:   "keeps the first bytes of the variable",
			source: &RegionShortSource{Variable: "USER", Length: 4},
			env:    map[string]string{"USER": "hlipsig1"},
			want:   "hlip",
		},
		{
			name:   "prepends the literal prefix",
			source: &RegionShortSource{Variable: "USER", Prefix: "p", Length: 4},
			env:    map[string]string{"USER": "hlipsig1"},
			want:   "phlip",
		},
		{
			name:   "keeps the last bytes with a negative offset",
			source: &RegionShortSource{Variable: "BUILD_ID", Prefix: "j", Offset: -7},
			env:    map[string]string{"BUILD_ID": "1759431234567890"},
			want:   "j4567890",
		},
		{
			name:   "offset without length keeps the remainder",
			source: &RegionShortSource{Variable: "VAR", Offset: 3},
			env:    map[string]string{"VAR": "abcdefgh"},
			want:   "defgh",
		},
		{
			name:   "length past the end truncates",
			source: &RegionShortSource{Variable: "VAR", Offset: 3, Length: 100},
			env:    map[string]string{"VAR": "abcde"},
			want:   "de",
		},
		{
			name:   "oversized length with an offset takes the remainder",
			source: &RegionShortSource{Variable: "VAR", Offset: 2, Length: math.MaxInt},
			env:    map[string]string{"VAR": "abcde"},
			want:   "cde",
		},
		{
			name:   "offset past the end resolves to nothing",
			source: &RegionShortSource{Variable: "VAR", Offset: 100, Length: 4},
			env:    map[string]string{"VAR": "short"},
			want:   "",
		},
		{
			name:   "prefix survives an offset past the end",
			source: &RegionShortSource{Variable: "VAR", Prefix: "j", Offset: 100},
			env:    map[string]string{"VAR": "short"},
			want:   "j",
		},
		{
			name:   "prefix survives a negative offset past the start",
			source: &RegionShortSource{Variable: "VAR", Prefix: "j", Offset: -100},
			env:    map[string]string{"VAR": "abc"},
			want:   "j",
		},
		{
			name:   "prefix survives an unset variable",
			source: &RegionShortSource{Variable: "UNSET_VAR", Prefix: "j", Offset: -7},
			want:   "j",
		},
		{
			name:   "literal prefix only",
			source: &RegionShortSource{Prefix: "j"},
			want:   "j",
		},
		{
			name:    "negative length is rejected",
			source:  &RegionShortSource{Variable: "VAR", Length: -1},
			wantErr: true,
		},
		{
			name:    "empty source is rejected",
			source:  &RegionShortSource{},
			wantErr: true,
		},
		{
			name:    "slice without a variable is rejected",
			source:  &RegionShortSource{Offset: 2},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			got, err := tt.source.Resolve()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Resolve() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("Resolve() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLoadRepositorySettings(t *testing.T) {
	t.Setenv("USER", "hlipsig1")
	t.Setenv("BUILD_ID", "1759431234567890")

	loaded, err := Load(filepath.Join("..", "..", "settings.yaml"))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	tests := []struct {
		environment  string
		wantSuffix   string
		wantOverride string
	}{
		{environment: "pers", wantSuffix: "hlip"},
		{environment: "perf", wantSuffix: "phlip"},
		{environment: "ci00", wantOverride: "j4567890"},
		{environment: "ci01", wantOverride: "j4567890"},
		{environment: "ci02", wantOverride: "j4567890"},
		{environment: "dev"},
	}

	for _, tt := range tests {
		t.Run(tt.environment, func(t *testing.T) {
			got, err := loaded.Resolve("dev", tt.environment)
			if err != nil {
				t.Fatalf("Resolve() error = %v", err)
			}
			if got.RegionShortSuffix != tt.wantSuffix {
				t.Errorf("RegionShortSuffix = %q, want %q", got.RegionShortSuffix, tt.wantSuffix)
			}
			if got.RegionShortOverride != tt.wantOverride {
				t.Errorf("RegionShortOverride = %q, want %q", got.RegionShortOverride, tt.wantOverride)
			}
		})
	}
}
