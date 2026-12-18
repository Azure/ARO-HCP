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

package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	clientexec "k8s.io/client-go/util/exec"
)

// execFailure is what the real executor returns when the remote command ran and exited
// non-zero: an ExecError wrapping a typed exit status. The distinction between this and a
// bare transport error is what tells a missing file apart from an exec that never landed.
func execFailure(pod string, command []string, code int) error {
	return &ExecError{
		Pod:     "control-plane/" + pod,
		Command: command,
		Err:     clientexec.CodeExitError{Err: fmt.Errorf("command terminated with exit code %d", code), Code: code},
	}
}

func teeTarget(command []string) (string, error) {
	for _, argument := range command[1:] {
		if argument == "--" {
			continue
		}
		return argument, nil
	}
	return "", fmt.Errorf("tee was invoked without a target: %v", command)
}

type fakeExecutor func(context.Context, string, string, string, []string, io.Reader, io.Writer) error

func (f fakeExecutor) Execute(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	return f(ctx, namespace, pod, container, command, stdin, stdout)
}

type snapshotFixture struct {
	command   DistributeSnapshot
	files     map[string]map[string][]byte
	canonical []byte
	copies    []string
	promoted  []string
	revision  string
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	t.Helper()
	fixture := &snapshotFixture{
		canonical: []byte{0, 0xff, '\n', 1, '\r', 0x80},
		files:     make(map[string]map[string][]byte),
		revision:  `{"revision":4242}`,
	}
	client := fake.NewClientset()
	fixture.command = DistributeSnapshot{
		Client: client, Namespace: "control-plane", Container: "holder",
		CanonicalPod: "holder-0", CanonicalMember: "etcd-0",
		HolderPods:   []string{"holder-0", "holder-1", "holder-2"},
		SnapshotPath: "/var/lib/backup.db", StagingPath: filepath.Join(t.TempDir(), "staged.db"),
	}
	for _, name := range fixture.command.HolderPods {
		fixture.files[name] = map[string][]byte{fixture.command.SnapshotPath: []byte("different snapshot " + name)}
		if _, err := client.CoreV1().Pods("control-plane").Create(t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.PodStatus{Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	fixture.files["holder-0"][fixture.command.SnapshotPath] = fixture.canonical
	fixture.command.Executor = fakeExecutor(fixture.execute)
	return fixture
}

func (f *snapshotFixture) execute(_ context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
	if namespace != f.command.Namespace || container != f.command.Container {
		return fmt.Errorf("unexpected exec target %s/%s/%s", namespace, pod, container)
	}
	switch command[0] {
	case "cat":
		data, ok := f.files[pod][command[2]]
		if !ok {
			return execFailure(pod, command, 1)
		}
		_, err := stdout.Write(data)
		return err
	case "sha256sum":
		data, ok := f.files[pod][command[2]]
		if !ok {
			return execFailure(pod, command, 1)
		}
		_, err := fmt.Fprintf(stdout, "%x  %s\n", sha256.Sum256(data), command[2])
		return err
	case "etcdutl":
		_, err := io.WriteString(stdout, f.revision)
		return err
	case "tee":
		target, err := teeTarget(command)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		// The real tee echoes everything it writes; the push must be draining that.
		if _, err := stdout.Write(data); err != nil {
			return err
		}
		f.files[pod][target] = data
		f.copies = append(f.copies, pod)
	case "mv":
		f.files[pod][command[3]] = f.files[pod][command[2]]
		delete(f.files[pod], command[2])
		f.promoted = append(f.promoted, pod)
	default:
		return fmt.Errorf("unexpected command: %v", command)
	}
	return nil
}

func TestDistributeSnapshot(t *testing.T) {
	for _, alreadyMatching := range [][]string{nil, {"holder-1"}, {"holder-1", "holder-2"}} {
		t.Run(fmt.Sprint(alreadyMatching), func(t *testing.T) {
			fixture := newSnapshotFixture(t)
			for _, name := range alreadyMatching {
				fixture.files[name][fixture.command.SnapshotPath] = fixture.canonical
			}
			result, err := fixture.command.Run(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if result.SourceMember != "etcd-0" || result.Revision != 4242 ||
				result.SHA256 != fmt.Sprintf("%x", sha256.Sum256(fixture.canonical)) {
				t.Fatalf("unexpected result: %+v", result)
			}
			for _, name := range fixture.command.HolderPods {
				if !bytes.Equal(fixture.files[name][fixture.command.SnapshotPath], fixture.canonical) {
					t.Errorf("%s does not hold the canonical binary snapshot", name)
				}
				if slices.Contains(fixture.copies, name) == (name == "holder-0" || slices.Contains(alreadyMatching, name)) {
					t.Errorf("unexpected copy targets: %v", fixture.copies)
				}
			}
			if _, err := os.Stat(fixture.command.StagingPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staging file must be cleaned up: %v", err)
			}
		})
	}
}

// Checksum verification must not transfer the snapshot through the API server.
// Count cat and tee invocations, not bytes: tee also echoes the uploaded data.
func TestDistributeSnapshotStreamsTheSnapshotOnlyToMoveIt(t *testing.T) {
	fixture := newSnapshotFixture(t)
	var reads, writes []string
	inner := fixture.command.Executor
	fixture.command.Executor = fakeExecutor(func(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
		switch command[0] {
		case "cat":
			reads = append(reads, pod+":"+command[2])
		case "tee":
			target, err := teeTarget(command)
			if err != nil {
				return err
			}
			writes = append(writes, pod+":"+target)
		}
		return inner.Execute(ctx, namespace, pod, container, command, stdin, stdout)
	})
	if _, err := fixture.command.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// One download to stage the canonical snapshot, one upload per other holder.
	if want := []string{"holder-0:" + fixture.command.SnapshotPath}; !slices.Equal(reads, want) {
		t.Errorf("the snapshot must be downloaded once, to stage it:\n got: %v\nwant: %v", reads, want)
	}
	if want := []string{
		"holder-1:" + fixture.command.SnapshotPath + ".copy",
		"holder-2:" + fixture.command.SnapshotPath + ".copy",
	}; !slices.Equal(writes, want) {
		t.Errorf("the snapshot must be uploaded once per target:\n got: %v\nwant: %v", writes, want)
	}
}

func TestParseSHA256Sum(t *testing.T) {
	const path = "/var/lib/backup.db"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("snapshot")))
	for _, test := range []struct {
		name   string
		output string
		want   string
	}{
		{name: "text mode", output: digest + "  " + path + "\n", want: digest},
		{name: "binary mode", output: digest + " *" + path + "\n", want: digest},
		{name: "no trailing newline", output: digest + "  " + path, want: digest},
		{name: "empty"},
		{name: "whitespace only", output: "   \n"},
		{name: "digest only", output: digest + "\n"},
		{name: "short digest", output: digest[:63] + "  " + path},
		{name: "long digest", output: digest + "ab  " + path},
		{name: "non-hex digest", output: strings.Repeat("z", 64) + "  " + path},
		{name: "upper case digest", output: strings.ToUpper(digest) + "  " + path},
		{name: "different path", output: digest + "  /var/lib/other.db"},
		{name: "multiple lines", output: digest + "  " + path + "\n" + digest + "  /var/lib/other.db\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseSHA256Sum(test.output, path)
			if test.want == "" {
				if err == nil {
					t.Fatalf("malformed sha256sum output must be rejected, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

// A holder whose snapshot cannot be read needs a copy, but a holder the worker merely
// could not reach says nothing about its snapshot and must not be treated the same way.
func TestHoldsCanonicalSnapshot(t *testing.T) {
	const pod = "holder-1"
	canonical := strings.Repeat("a", 64)
	transportError := &ExecError{Pod: pod, Err: errors.New("connection reset by peer")}
	for _, test := range []struct {
		name         string
		digest       string
		execError    error
		wantMatch    bool
		wantError    error
		wantAttempts int
	}{
		{name: "matching", digest: canonical, wantMatch: true, wantAttempts: 1},
		{name: "different snapshot", digest: strings.Repeat("b", 64), wantAttempts: 1},
		{name: "absent snapshot is terminal", execError: execFailure(pod, []string{"sha256sum"}, 1), wantAttempts: 1},
		{name: "transport failure retries then fails", execError: transportError, wantError: transportError, wantAttempts: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), retryInterval+retryInterval/2)
				defer cancel()
				attempts := 0
				command := DistributeSnapshot{SnapshotPath: "/snapshot"}
				command.Executor = fakeExecutor(func(_ context.Context, _, _, _ string, _ []string, _ io.Reader, stdout io.Writer) error {
					attempts++
					if test.execError != nil {
						return test.execError
					}
					_, err := fmt.Fprintf(stdout, "%s  %s\n", test.digest, command.SnapshotPath)
					return err
				})
				got, err := command.holdsCanonicalSnapshot(ctx, pod, canonical)
				if got != test.wantMatch || !errors.Is(err, test.wantError) || attempts != test.wantAttempts {
					t.Fatalf("got (match=%t, err=%v, attempts=%d), want (%t, %v, %d)", got, err, attempts, test.wantMatch, test.wantError, test.wantAttempts)
				}
			})
		})
	}
}

func TestDistributeSnapshotRejectsFailedOrCorruptStreams(t *testing.T) {
	streamError := &ExecError{Pod: "control-plane/holder-0", Err: errors.New("remote cat failed")}
	for _, test := range []struct {
		name        string
		stageError  bool
		corruptPush bool
	}{
		{name: "remote failure after writing stdout", stageError: true},
		{name: "truncated staged snapshot"},
		{name: "corrupt target scratch file", corruptPush: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSnapshotFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fixture.command.Executor = fakeExecutor(func(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
				if command[0] == "cat" && pod == "holder-0" && !test.corruptPush {
					if _, err := stdout.Write(fixture.canonical[:2]); err != nil {
						return err
					}
					cancel()
					if test.stageError {
						return streamError
					}
					return nil
				}
				// The pushed scratch file is verified by hashing it in the holder, so a
				// corrupt copy shows up as a digest that is not the canonical one.
				if command[0] == "sha256sum" && strings.HasSuffix(command[2], ".copy") && test.corruptPush {
					cancel()
					_, err := fmt.Fprintf(stdout, "%x  %s\n", sha256.Sum256([]byte("corrupt")), command[2])
					return err
				}
				return fixture.execute(ctx, namespace, pod, container, command, stdin, stdout)
			})
			if _, err := fixture.command.Run(ctx); err == nil {
				t.Fatal("a failed or corrupt transfer must not succeed")
			} else if test.stageError && !errors.Is(err, streamError) {
				t.Fatalf("remote stream error was lost: %v", err)
			}
			if len(fixture.promoted) != 0 {
				t.Fatalf("a partial or corrupt snapshot must not be promoted: %v", fixture.promoted)
			}
			if _, err := os.Stat(fixture.command.StagingPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("partial staging file must be removed after failure: %v", err)
			}
		})
	}
}

func TestSnapshotRevisionRejectsInvalidOutput(t *testing.T) {
	for _, revision := range []string{`{"revision":null}`, `{"revision":-1}`, `{"revision":1.5}`, `{}`, `not JSON`} {
		t.Run(revision, func(t *testing.T) {
			fixture := newSnapshotFixture(t)
			fixture.revision = revision
			if _, err := fixture.command.revision(t.Context(), "holder-0"); err == nil {
				t.Fatal("invalid snapshot revision must be rejected")
			}
		})
	}
}

func TestDistributeSnapshotVerificationGates(t *testing.T) {
	transportError := errors.New("connection reset by peer")
	for _, test := range []struct {
		name        string
		pod         string
		command     string
		output      string
		execError   error
		wantMessage string
		wantCopies  []string
	}{
		{name: "unreachable canonical holder", pod: "holder-0", command: "sha256sum", execError: transportError, wantMessage: transportError.Error()},
		{name: "final revision mismatch", pod: "holder-2", command: "etcdutl", output: `{"revision":4243}`, wantMessage: "does not match canonical", wantCopies: []string{"holder-1", "holder-2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSnapshotFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fixture.command.Executor = fakeExecutor(func(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
				if pod == test.pod && command[0] == test.command {
					cancel()
					if test.execError != nil {
						return &ExecError{Pod: "control-plane/" + pod, Command: command, Err: test.execError}
					}
					_, err := io.WriteString(stdout, test.output)
					return err
				}
				return fixture.execute(ctx, namespace, pod, container, command, stdin, stdout)
			})
			_, err := fixture.command.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), test.wantMessage) || (test.execError != nil && !errors.Is(err, test.execError)) {
				t.Fatalf("expected verification failure %q, got %v", test.wantMessage, err)
			}
			if !slices.Equal(fixture.copies, test.wantCopies) || !slices.Equal(fixture.promoted, test.wantCopies) {
				t.Fatalf("copies=%v promoted=%v, want %v", fixture.copies, fixture.promoted, test.wantCopies)
			}
		})
	}
}

func TestDistributeSnapshotIgnoresStagingCleanupFailure(t *testing.T) {
	fixture := newSnapshotFixture(t)
	// Remove can unlink an empty directory, but not one with a child.
	if err := os.MkdirAll(filepath.Join(fixture.command.StagingPath, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Every holder already matches, so nothing is staged and the deferred Remove is
	// the only thing that touches the path.
	for _, name := range fixture.command.HolderPods {
		fixture.files[name][fixture.command.SnapshotPath] = fixture.canonical
	}
	if _, err := fixture.command.Run(t.Context()); err != nil {
		t.Fatalf("a cleanup failure must not fail a completed distribution: %v", err)
	}
}
