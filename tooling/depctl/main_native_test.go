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

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("DEPCTL_NATIVE_CLI_TEST_PROCESS") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func nativeCLIWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func nativeCLIGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}
func nativeCLIProcess(t *testing.T, args []string) ([]byte, []byte, error) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, args...)
	command.Env = append(os.Environ(), "DEPCTL_NATIVE_CLI_TEST_PROCESS=1")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// TestGoUpdateCLI rejects stale or malformed inputs and distinguishes no work from a failed lookup.
func TestGoUpdateCLI(t *testing.T) {
	root := t.TempDir()
	scratch := t.TempDir()
	nativeCLIGit(t, root, "init", "-b", "main")
	nativeCLIGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-m", "base")
	base := nativeCLIGit(t, root, "rev-parse", "HEAD")
	input := filepath.Join(scratch, "record.json")
	apply := []string{"apply", "update", "--repo", root, "--work-dir", scratch, "--plan", input}
	publish := []string{"proposal", "publish-update", "--repo", root, "--repository", "owner/repo", "--request", input}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("CI_TOKEN", "")
	for _, tc := range []struct {
		name, record, reason string
		args                 []string
	}{
		{name: "current", args: apply, record: `{"schemaVersion":"depctl/v1","kind":"UpdatePlan","ecosystem":"go","baseSHA":"` + base + `","updates":[]}`},
		{name: "failed lookup", args: apply, record: `{"schemaVersion":"depctl/v1","kind":"UpdatePlan","ecosystem":"go","baseSHA":"` + base + `","updates":[{"package":"example.com/lib","status":"error","reason":"proxy unavailable"}]}`, reason: "proxy unavailable"},
		{name: "stale plan", args: apply, record: `{"schemaVersion":"depctl/v1","kind":"UpdatePlan","ecosystem":"go","baseSHA":"` + strings.Repeat("a", 40) + `"}`, reason: "checkout revision"},
		{name: "invalid publication before authentication", args: publish, record: `{"schemaVersion":"depctl/v1","kind":"UpdateRequest","ecosystem":"go"}`, reason: "invalid Git object ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nativeCLIWrite(t, input, tc.record, 0600)
			out, stderr, err := nativeCLIProcess(t, tc.args)
			if tc.reason == "" {
				if err != nil || strings.TrimSpace(string(out)) != "null" {
					t.Fatalf("no-op: %v stdout=%s stderr=%s", err, out, stderr)
				}
				return
			}
			if err == nil || len(out) != 0 || !strings.Contains(string(stderr), tc.reason) {
				t.Fatalf("wanted %s: %v stdout=%s stderr=%s", tc.reason, err, out, stderr)
			}
		})
	}
}
