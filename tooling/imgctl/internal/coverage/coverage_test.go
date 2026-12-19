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

package coverage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/ARO-HCP/tooling/imgctl/internal/config"
)

// writeTestFile writes content below dir and returns the file name.
func writeTestFile(t *testing.T, dir, name, content string) {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("failed to create directory for %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("failed to write %s: %v", name, err)
	}
}

// TestCheck covers image coverage, target resolution and the unmanaged
// allowlist.
func TestCheck(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		values      string
		base        string
		wantLoadErr string
		wantErr     string
		wantReport  Report
	}{
		{
			name: "targeted digest is covered",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "empty digest is ignored",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: ""
`,
			wantReport: Report{Files: 1},
		},
		{
			name: "sha target is covered",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.sha
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  sha: abc123
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "sha writer does not cover a populated digest",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.sha
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
  sha: ""
`,
			wantErr: "image image has digest sha256:abc but no component targets it",
		},
		{
			name: "both populated fields are counted",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
    - jsonPath: image.sha
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
  sha: abc123
`,
			wantReport: Report{Files: 1, Digests: 2, Managed: 2},
		},
		{
			name: "nested cloud path is covered",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: clouds.dev.defaults.opstool.prometheus.prometheusOperator.image.sha
      filePath: values.yaml
`,
			values: `clouds:
  dev:
    defaults:
      opstool:
        prometheus:
          prometheusOperator:
            image:
              registry: quay.io
              repository: test/app
              sha: abc123
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "untargeted digest fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
extra:
  registry: quay.io
  repository: test/extra
  digest: sha256:def
`,
			wantErr: "image extra has digest sha256:def but no component targets it",
		},
		{
			name: "unmanaged digest is allowed",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: extra
  reason: "owned by the release flow"
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
extra:
  registry: quay.io
  repository: test/extra
  digest: sha256:def
`,
			wantReport: Report{Files: 1, Digests: 2, Managed: 1, Unmanaged: 1},
		},
		{
			name: "unmanaged entry for empty digest and sha fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: toolbox
  reason: "owned by the release flow"
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
toolbox:
  registry: quay.io
  repository: test/toolbox
  digest: ""
  sha: ""
`,
			wantErr: "unmanaged entry values.yaml:toolbox has no populated digest or sha",
		},
		{
			name: "unmanaged entry for a targeted image fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: image
  reason: "owned by the release flow"
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "unmanaged entry values.yaml:image is also targeted by a component",
		},
		{
			name: "unmanaged entry for a missing image fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: missing
  reason: "owned by the release flow"
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "unmanaged entry values.yaml:missing does not point at an image object",
		},
		{
			name: "duplicate unmanaged entry fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: extra
  reason: "owned by the release flow"
- file: values.yaml
  path: extra
  reason: "owned by another flow"
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
extra:
  registry: quay.io
  repository: test/extra
  digest: sha256:def
`,
			wantErr: "unmanaged entry values.yaml:extra is listed more than once",
		},
		{
			name: "unmanaged entry without reason fails to load",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: extra
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantLoadErr: "unmanaged entry 0: reason is required",
		},
		{
			name: "target path must end with digest or sha",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: `target "image" must end with .digest or .sha`,
		},
		{
			name: "target path must exist",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: absent.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "target values.yaml:absent does not point at an image object",
		},
		{
			name: "target field must exist",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.sha
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "target image.sha must be a scalar sha field",
		},
		{
			name: "target file must exist",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: missing.yaml
`,
			wantErr: "target file missing.yaml",
		},
		{
			name: "sequence backed target is rejected",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: images[0].digest
      filePath: values.yaml
`,
			values: `images:
- registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "uses a sequence path",
		},
		{
			name: "non scalar digest is rejected",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest:
  - sha256:abc
`,
			wantErr: "target image.digest must be a scalar digest field",
		},
		{
			name: "digest only override without a target fails",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
clouds:
  dev:
    defaults:
      app:
        image:
          digest: sha256:def
`,
			wantErr: "image clouds.dev.defaults.app.image has digest sha256:def",
		},
		{
			name: "registry less sha image is covered",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: override.sha
      filePath: values.yaml
`,
			values: `override:
  repository: test/app
  sha: abc123
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "mapping with image like keys is not an image",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
billing:
  rg: placeholder
  repository: billing
  digest: placeholder
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "billing override inherits non-image properties",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: clouds.dev.defaults.mise.imageV2.digest
      filePath: values.yaml
`,
			values: `defaults:
  global:
    billing:
      rg: billing-rg
      repository: billing
      digest: placeholder
  mise:
    imageV2:
      registry: quay.io
      repository: test/mise
      digest: ""
clouds:
  dev:
    defaults:
      global:
        billing:
          digest: billing-data
      mise:
        imageV2:
          digest: sha256:abc
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "literal YAML key cannot satisfy a nested target",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: app.blue.digest
      filePath: values.yaml
`,
			values: `app.blue:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "target values.yaml:app.blue does not point at an image object",
		},
		{
			name: "nested target does not cover a literal dotted key",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: app.blue.digest
      filePath: values.yaml
`,
			values: `app:
  blue:
    registry: quay.io
    repository: test/app
    digest: sha256:abc
app.blue:
  registry: quay.io
  repository: test/extra
  digest: sha256:def
`,
			wantErr: `image ["app.blue"] has digest sha256:def but no component targets it`,
		},
		{
			name: "null reset of an ancestor exposes an unmanaged image",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: defaults.app.digest
      filePath: values.yaml
`,
			values: `defaults:
  app:
    repository: test/app
    digest: sha256:abc
  service:
    artifact:
      owner: billing
      digest: metadata
clouds:
  dev:
    defaults:
      service: null
    environments:
      ci:
        defaults:
          service:
            artifact:
              registry: quay.io
              repository: test/new
              digest: sha256:def
`,
			wantErr: "image clouds.dev.environments.ci.defaults.service.artifact has digest sha256:def",
		},
		{
			name: "allowlist distinguishes indices literal keys and nested keys",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: operator.blue.digest
      filePath: values.yaml
unmanaged:
- file: values.yaml
  path: images[0]
  reason: selected by release
- file: values.yaml
  path: '["operator.blue"]'
  reason: selected by release
- file: values.yaml
  path: '["images[0]"]'
  reason: selected by release
`,
			values: `operator:
  blue:
    repository: test/nested
    digest: sha256:abc
operator.blue:
  repository: test/literal
  digest: sha256:def
images:
- repository: test/sequence
  digest: sha256:123
images[0]:
  repository: test/literal-index
  digest: sha256:456
`,
			wantReport: Report{Files: 1, Digests: 4, Managed: 1, Unmanaged: 3},
		},
		{
			name: "billing override inherits its shape from the base file",
			config: `overlayBases:
  values.yaml: base.yaml
images:
  hypershift:
    group: apps
    source:
      image: quay.io/test/hypershift
    targets:
    - jsonPath: clouds.public.environments.stage.defaults.hypershift.image.digest
      filePath: values.yaml
`,
			base: `defaults:
  global:
    billing:
      rg: billing-rg
      repository: billing
      digest: placeholder
  hypershift:
    image:
      registry: quay.io
      repository: test/hypershift
      digest: sha256:base
`,
			values: `clouds:
  public:
    environments:
      stage:
        defaults:
          global:
            billing:
              digest: billing-data
          hypershift:
            image:
              digest: sha256:stage
`,
			wantReport: Report{Files: 1, Digests: 1, Managed: 1},
		},
		{
			name: "an overlay null resets inherited metadata before the environment image",
			config: `overlayBases:
  values.yaml: base.yaml
images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: clouds.dev.environments.ci.defaults.app.digest
      filePath: values.yaml
`,
			base: `clouds:
  dev:
    defaults:
      artifact:
        owner: billing
        digest: metadata
`,
			values: `clouds:
  dev:
    defaults:
      artifact: null
    environments:
      ci:
        defaults:
          app:
            repository: test/app
            digest: sha256:abc
          artifact:
            registry: quay.io
            repository: test/new
            digest: sha256:def
`,
			wantErr: "image clouds.dev.environments.ci.defaults.artifact has digest sha256:def",
		},
		{
			name: "every field target of the same image is validated",
			config: `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.sha
      filePath: values.yaml
    - jsonPath: image.digest
      filePath: values.yaml
`,
			values: `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`,
			wantErr: "target image.sha must be a scalar sha field",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			writeTestFile(t, dir, "imgctl.yaml", test.config)
			if test.values != "" {
				writeTestFile(t, dir, "values.yaml", test.values)
			}
			if test.base != "" {
				writeTestFile(t, dir, "base.yaml", test.base)
			}

			cfg, err := config.LoadStrict(filepath.Join(dir, "imgctl.yaml"))
			if test.wantLoadErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantLoadErr) {
					t.Fatalf("LoadStrict error = %v, want %q", err, test.wantLoadErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadStrict returned an error: %v", err)
			}

			report, err := Check(cfg)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Check error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check returned an error: %v", err)
			}
			if report != test.wantReport {
				t.Fatalf("Check report = %+v, want %+v", report, test.wantReport)
			}
		})
	}
}

// TestCheckAbsoluteTargetPath covers absolute target paths, which the updater
// resolves without the configuration directory.
func TestCheckAbsoluteTargetPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	values := filepath.Join(dir, "values.yaml")
	configPath := filepath.Join(dir, "imgctl.yaml")

	writeTestFile(t, dir, "values.yaml", `image:
  registry: quay.io
  repository: test/app
  digest: sha256:abc
`)
	writeTestFile(t, dir, "imgctl.yaml", `images:
  app:
    group: apps
    source:
      image: quay.io/test/app
    targets:
    - jsonPath: image.digest
      filePath: `+values+`
`)

	cfg, err := config.LoadStrict(configPath)
	if err != nil {
		t.Fatalf("LoadStrict returned an error: %v", err)
	}

	report, err := Check(cfg)
	if err != nil {
		t.Fatalf("Check returned an error: %v", err)
	}
	if report.Managed != 1 {
		t.Fatalf("Check report = %+v, want one managed digest", report)
	}
}
