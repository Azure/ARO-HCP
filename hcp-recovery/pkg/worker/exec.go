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
	"errors"
	"fmt"
	"io"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"
)

type PodExecutor interface {
	Execute(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error
}

type podExecutor struct {
	config *rest.Config
	client rest.Interface
}

func NewPodExecutor(config *rest.Config, client rest.Interface) PodExecutor {
	return &podExecutor{config: config, client: client}
}

type ExecError struct {
	Pod     string
	Command []string
	Stderr  string
	Err     error
}

func (e *ExecError) Error() string {
	return fmt.Sprintf("exec %q in %s: %v: %s", e.Command, e.Pod, e.Err, e.Stderr)
}

func (e *ExecError) Unwrap() error { return e.Err }

func (e *podExecutor) Execute(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
	// A command that writes to stdout must be given a stdout stream, even one that only
	// discards: with no stream requested the container runtime leaves the stdout FIFO
	// undrained and the command blocks once its buffer fills. Callers that pass a nil
	// stdout are therefore promising their command is silent. Passing io.Discard is not
	// free either — everything the command prints crosses the API server to be thrown
	// away — so the snapshot push pays that deliberately; see DistributeSnapshot.push.
	url := e.client.Post().Namespace(namespace).Resource("pods").Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   command,
			Stdin:     stdin != nil,
			Stdout:    stdout != nil,
			Stderr:    true,
		}, scheme.ParameterCodec).URL()
	executor, err := newFallbackExecutor(e.config, url)
	if err != nil {
		return &ExecError{Pod: namespace + "/" + pod, Command: command, Err: err}
	}
	var stderr synchronizedBuffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: stdin, Stdout: stdout, Stderr: &stderr,
	}); err != nil {
		return &ExecError{Pod: namespace + "/" + pod, Command: command, Stderr: strings.TrimSpace(stderr.String()), Err: errors.Join(err, ctx.Err())}
	}
	return nil
}

// newFallbackExecutor mirrors what `kubectl exec` builds: WebSockets first, falling back
// to SPDY when the server or something in front of it will not negotiate
// v5.channel.k8s.io. Without the fallback every exec would fail on such a cluster, the
// worker would retry to its deadline, and the controller would mark the recovery
// permanently failed. The fallback only triggers on an upgrade failure, before any stream
// exists, so a stdin file is never partially consumed by the first attempt.
//
// Both verbs this needs are already granted in deploy/templates/worker-rbac.yaml:
// WebSockets issue a GET and SPDY a POST, which RBAC checks as `get` and `create` on
// pods/exec. Keep them in step.
func newFallbackExecutor(config *rest.Config, url *neturl.URL) (remotecommand.Executor, error) {
	websocketExecutor, err := remotecommand.NewWebSocketExecutor(config, "GET", url.String())
	if err != nil {
		return nil, err
	}
	spdyExecutor, err := remotecommand.NewSPDYExecutor(config, "POST", url)
	if err != nil {
		return nil, err
	}
	return remotecommand.NewFallbackExecutor(websocketExecutor, spdyExecutor, func(err error) bool {
		// The websocket round tripper reports upgrade failures with streaming's
		// UpgradeFailureError, not the identically shaped copy in apimachinery.
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
}

// Cancellation can return before client-go's stream-copy goroutines finish.
type synchronizedBuffer struct {
	mutex    sync.Mutex
	contents strings.Builder
}

func (b *synchronizedBuffer) Write(data []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.contents.Write(data)
}

func (b *synchronizedBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.contents.String()
}

const retryInterval = 10 * time.Second

// terminalError marks a failure that retrying cannot fix, so retry gives up immediately
// rather than spending the worker's whole deadline on a verdict that will not change.
type terminalError struct{ cause error }

func (e terminalError) Error() string { return e.cause.Error() }

func (e terminalError) Unwrap() error { return e.cause }

func retry(ctx context.Context, interval time.Duration, operation string, action func(context.Context) error) error {
	var lastError error
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		lastError = action(ctx)
		if lastError != nil {
			var terminal terminalError
			if errors.As(lastError, &terminal) {
				return false, lastError
			}
			klog.FromContext(ctx).Error(lastError, "Recovery worker operation failed; retrying", "operation", operation)
		}
		return lastError == nil, nil
	})
	if err != nil {
		if errors.Is(err, lastError) {
			// The poll stopped because the action gave a terminal verdict; joining the
			// two would report the same error twice.
			return fmt.Errorf("%s: %w", operation, lastError)
		}
		return fmt.Errorf("%s: %w", operation, errors.Join(err, lastError))
	}
	return nil
}
