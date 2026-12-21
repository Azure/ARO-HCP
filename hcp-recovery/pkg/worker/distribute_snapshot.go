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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	clientexec "k8s.io/client-go/util/exec"
	"k8s.io/klog/v2"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

type DistributeSnapshot struct {
	Executor        PodExecutor
	Client          kubernetes.Interface
	Namespace       string
	Container       string
	CanonicalPod    string
	CanonicalMember string
	HolderPods      []string
	SnapshotPath    string
	StagingPath     string
}

func (o *DistributeSnapshot) execute(ctx context.Context, pod string, command []string, stdin io.Reader, stdout io.Writer) error {
	return o.Executor.Execute(ctx, o.Namespace, pod, o.Container, command, stdin, stdout)
}

// checksum hashes the file inside the holder rather than streaming it back here. The
// snapshot is hundreds of megabytes and every call site below would otherwise pull the
// whole thing through the API server; hashing in place keeps the only full-file transfers
// the ones that actually move data.
func (o *DistributeSnapshot) checksum(ctx context.Context, pod, path string) (string, error) {
	var output strings.Builder
	if err := o.execute(ctx, pod, []string{"sha256sum", "--", path}, nil, &output); err != nil {
		return "", err
	}
	return parseSHA256Sum(output.String(), path)
}

// parseSHA256Sum reads `sha256sum`'s "<digest> <mode><path>" line. The digest is the only
// thing keeping a mismatched snapshot from making three members restore into separate
// clusters, so anything that is not exactly one well-formed line for the requested path
// is an error rather than a best-effort parse.
func parseSHA256Sum(output, path string) (string, error) {
	line := strings.TrimSpace(output)
	if line == "" {
		return "", fmt.Errorf("sha256sum of %s produced no output", path)
	}
	if strings.ContainsAny(line, "\n\r") {
		return "", fmt.Errorf("sha256sum of %s produced more than one line: %q", path, line)
	}
	digest, rest, found := strings.Cut(line, " ")
	if !found {
		return "", fmt.Errorf("sha256sum of %s produced no path: %q", path, line)
	}
	if len(digest) != hex.EncodedLen(sha256.Size) {
		return "", fmt.Errorf("sha256sum of %s produced a %d-character digest: %q", path, len(digest), digest)
	}
	// hex.DecodeString accepts upper case, which would never equal the lower-case digests
	// the staging copy and the comparisons below produce.
	if _, err := hex.DecodeString(digest); err != nil || digest != strings.ToLower(digest) {
		return "", fmt.Errorf("sha256sum of %s produced a malformed digest: %q", path, digest)
	}
	// GNU sha256sum separates the digest from the path with two spaces in text mode and a
	// space plus '*' in binary mode.
	if reported := strings.TrimPrefix(strings.TrimSpace(rest), "*"); reported != path {
		return "", fmt.Errorf("sha256sum reported %q, not the requested %q", reported, path)
	}
	return digest, nil
}

// errSnapshotUnreadable marks a holder whose snapshot is absent or unreadable. That is a
// definitive answer rather than a transport failure, so it stops the retry loop and means
// "this volume needs a copy".
var errSnapshotUnreadable = errors.New("holder has no readable snapshot")

// holdsCanonicalSnapshot reports whether pod already holds the canonical snapshot. A
// non-zero exit means sha256sum ran and the file is absent or unreadable, which no amount
// of retrying will change; anything else is a transport failure that says nothing about
// the snapshot and must not be mistaken for a volume that needs recopying.
func (o *DistributeSnapshot) holdsCanonicalSnapshot(ctx context.Context, pod, expected string) (bool, error) {
	var checksum string
	err := retry(ctx, retryInterval, "check snapshot on "+pod, func(ctx context.Context) error {
		var err error
		checksum, err = o.checksum(ctx, pod, o.SnapshotPath)
		var exitError clientexec.ExitError
		if errors.As(err, &exitError) {
			return terminalError{cause: errSnapshotUnreadable}
		}
		return err
	})
	if errors.Is(err, errSnapshotUnreadable) {
		klog.FromContext(ctx).Info("Cannot read target snapshot; copying canonical snapshot", "pod", pod)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return checksum == expected, nil
}

func (o *DistributeSnapshot) revision(ctx context.Context, pod string) (int64, error) {
	var output strings.Builder
	if err := o.execute(ctx, pod, []string{"etcdutl", "snapshot", "status", o.SnapshotPath, "-w", "json"}, nil, &output); err != nil {
		return 0, err
	}
	var status struct {
		Revision *int64 `json:"revision"`
	}
	if err := json.Unmarshal([]byte(output.String()), &status); err != nil {
		return 0, fmt.Errorf("decode snapshot status from %s: %w", pod, err)
	}
	if status.Revision == nil || *status.Revision < 0 {
		return 0, fmt.Errorf("%s snapshot reports a missing or negative revision", pod)
	}
	return *status.Revision, nil
}

func (o *DistributeSnapshot) Run(ctx context.Context) (result hcprecoveryv1alpha1.EtcdSnapshotDetails, _ error) {
	if err := retry(ctx, retryInterval, "wait for holder pods", func(ctx context.Context) error {
		for _, name := range o.HolderPods {
			pod, err := o.Client.CoreV1().Pods(o.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			ready := false
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					ready = true
				}
			}
			if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || !ready {
				return fmt.Errorf("holder pod %s is not ready", name)
			}
		}
		return nil
	}); err != nil {
		return result, err
	}
	result.SourceMember = o.CanonicalMember
	if err := retry(ctx, retryInterval, "read canonical snapshot", func(ctx context.Context) error {
		var err error
		result.SHA256, err = o.checksum(ctx, o.CanonicalPod, o.SnapshotPath)
		if err != nil {
			return err
		}
		result.Revision, err = o.revision(ctx, o.CanonicalPod)
		return err
	}); err != nil {
		return result, err
	}

	staged := false
	// The staging emptyDir dies with the pod. A cleanup error must not fail a
	// successful distribution and cause the controller to mark recovery failed.
	defer func() {
		if err := os.Remove(o.StagingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.FromContext(ctx).Error(err, "Failed to remove the staged snapshot", "path", o.StagingPath)
		}
	}()
	for _, pod := range o.HolderPods {
		if pod == o.CanonicalPod {
			continue
		}
		matches, err := o.holdsCanonicalSnapshot(ctx, pod, result.SHA256)
		if err != nil {
			return result, err
		}
		if matches {
			continue
		}
		if !staged {
			if err := retry(ctx, retryInterval, "stage canonical snapshot", func(ctx context.Context) error {
				file, err := os.OpenFile(o.StagingPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				digest := sha256.New()
				streamError := o.execute(ctx, o.CanonicalPod, []string{"cat", "--", o.SnapshotPath}, nil, io.MultiWriter(file, digest))
				if err := errors.Join(streamError, file.Close()); err != nil {
					return err
				}
				if actual := hex.EncodeToString(digest.Sum(nil)); actual != result.SHA256 {
					return fmt.Errorf("staged snapshot checksum %s does not match canonical %s", actual, result.SHA256)
				}
				return nil
			}); err != nil {
				return result, err
			}
			staged = true
		}
		if err := retry(ctx, retryInterval, "copy snapshot to "+pod, func(ctx context.Context) error {
			return o.push(ctx, pod, result.SHA256)
		}); err != nil {
			return result, err
		}
	}

	for _, pod := range o.HolderPods {
		if err := retry(ctx, retryInterval, "verify snapshot on "+pod, func(ctx context.Context) error {
			checksum, err := o.checksum(ctx, pod, o.SnapshotPath)
			if err != nil {
				return err
			}
			revision, err := o.revision(ctx, pod)
			if err != nil {
				return err
			}
			if checksum != result.SHA256 || revision != result.Revision {
				return fmt.Errorf("%s: revision=%d sha256=%s does not match canonical revision=%d sha256=%s",
					pod, revision, checksum, result.Revision, result.SHA256)
			}
			return nil
		}); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (o *DistributeSnapshot) push(ctx context.Context, pod, expectedChecksum string) error {
	file, err := os.Open(o.StagingPath)
	if err != nil {
		return err
	}
	scratchPath := o.SnapshotPath + ".copy"
	streamError := o.execute(ctx, pod, []string{"tee", "--", scratchPath}, file, io.Discard)
	if err := errors.Join(streamError, file.Close()); err != nil {
		return err
	}
	checksum, err := o.checksum(ctx, pod, scratchPath)
	if err != nil {
		return err
	}
	if checksum != expectedChecksum {
		return fmt.Errorf("%s copied snapshot checksum %s does not match canonical %s", pod, checksum, expectedChecksum)
	}
	return o.execute(ctx, pod, []string{"mv", "--", scratchPath, o.SnapshotPath}, nil, nil)
}
