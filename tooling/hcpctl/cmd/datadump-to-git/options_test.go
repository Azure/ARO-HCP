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

package datadumptogit

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type archiveEntry struct {
	name     string
	typeflag byte
	linkname string
	body     string
}

// writeTarGz builds a tar.gz archive holding the given entries.
func writeTarGz(t *testing.T, path string, entries []archiveEntry) {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("creating archive: %v", err)
	}

	gzWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzWriter)

	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}

		header := &tar.Header{
			Name:     entry.name,
			Mode:     0o644,
			Typeflag: typeflag,
			Linkname: entry.linkname,
			Size:     int64(len(entry.body)),
		}
		if typeflag != tar.TypeReg {
			header.Size = 0
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("writing header for %s: %v", entry.name, err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tarWriter.Write([]byte(entry.body)); err != nil {
				t.Fatalf("writing body for %s: %v", entry.name, err)
			}
		}
	}

	if err := tarWriter.Close(); err != nil {
		t.Fatalf("closing tar writer: %v", err)
	}
	if err := gzWriter.Close(); err != nil {
		t.Fatalf("closing gzip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("closing archive: %v", err)
	}
}

func TestExtractTarGz(t *testing.T) {
	tests := []struct {
		name string
		// entries are written to the archive in order.
		entries []archiveEntry
		// wantErr reports whether extraction must fail.
		wantErr bool
		// wantFiles holds the path relative to the destination and its content.
		wantFiles map[string]string
		// wantAbsent holds paths relative to the extraction root that must not exist.
		wantAbsent []string
		// wantRegularFile is a path relative to the destination that must not be a symlink.
		wantRegularFile string
	}{
		{
			name:      "backend log below the service directory",
			entries:   []archiveEntry{{name: "service/backend.log", body: "backend log"}},
			wantFiles: map[string]string{"service/backend.log": "backend log"},
		},
		{
			name:      "backend jsonl at the archive root",
			entries:   []archiveEntry{{name: "backend.jsonl", body: "line"}},
			wantFiles: map[string]string{"backend.jsonl": "line"},
		},
		{
			name:      "absolute entry name stays below the destination",
			entries:   []archiveEntry{{name: "/var/log/service/backend.jsonl", body: "line"}},
			wantFiles: map[string]string{"var/log/service/backend.jsonl": "line"},
		},
		{
			name: "entries that are not backend logs are skipped",
			entries: []archiveEntry{
				{name: "service/frontend.log", body: "frontend"},
				{name: "service/backend.txt", body: "text"},
			},
		},
		{
			name:       "entry escaping the destination is rejected",
			entries:    []archiveEntry{{name: "../../escape/service/backend.log", body: "escape"}},
			wantErr:    true,
			wantAbsent: []string{"escape"},
		},
		{
			name:       "entry escaping through a nested prefix is rejected",
			entries:    []archiveEntry{{name: "service/../../escape/backend.log", body: "escape"}},
			wantErr:    true,
			wantAbsent: []string{"a/escape"},
		},
		{
			name:            "symlink entry becomes a regular file",
			entries:         []archiveEntry{{name: "service/backend.log", typeflag: tar.TypeSymlink, linkname: "../../escape"}},
			wantFiles:       map[string]string{"service/backend.log": ""},
			wantAbsent:      []string{"escape"},
			wantRegularFile: "service/backend.log",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			destDir := filepath.Join(root, "a", "b")
			if err := os.MkdirAll(destDir, 0o755); err != nil {
				t.Fatalf("creating destination: %v", err)
			}

			archivePath := filepath.Join(t.TempDir(), "datadump.tar.gz")
			writeTarGz(t, archivePath, test.entries)

			err := extractTarGz(archivePath, destDir)
			if (err != nil) != test.wantErr {
				t.Fatalf("extractTarGz error = %v, want error %t", err, test.wantErr)
			}

			for name, body := range test.wantFiles {
				extracted, readErr := os.ReadFile(filepath.Join(destDir, name))
				if readErr != nil {
					t.Fatalf("reading extracted %s: %v", name, readErr)
				}
				if string(extracted) != body {
					t.Errorf("content of %s = %q, want %q", name, extracted, body)
				}
			}

			for _, path := range test.wantAbsent {
				if _, statErr := os.Stat(filepath.Join(root, path)); statErr == nil {
					t.Errorf("%s was written outside the destination", path)
				}
			}

			if test.wantRegularFile != "" {
				info, statErr := os.Lstat(filepath.Join(destDir, test.wantRegularFile))
				if statErr != nil {
					t.Fatalf("stating extracted %s: %v", test.wantRegularFile, statErr)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					t.Errorf("%s is a symlink, want a regular file", test.wantRegularFile)
				}
			}
		})
	}
}
