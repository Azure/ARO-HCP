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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientexec "k8s.io/client-go/util/exec"
)

func TestPodExecutorStreamsAndPreservesExitStatus(t *testing.T) {
	for _, test := range []struct {
		name   string
		failed bool
	}{
		{name: "success"},
		{name: "failure after stdout", failed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			payload := []byte{0, '\n', 0xff, '\r', 0x80}
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodGet || request.URL.Path != "/api/v1/namespaces/control-plane/pods/holder-0/exec" ||
					request.URL.Query().Get("container") != "holder" || request.URL.Query().Get("tty") == "true" ||
					!reflect.DeepEqual(request.URL.Query()["command"], []string{"cat"}) {
					t.Errorf("unexpected exec request: %s %s", request.Method, request.URL)
				}
				upgrader := websocket.Upgrader{Subprotocols: []string{remotecommand.StreamProtocolV5Name}}
				connection, err := upgrader.Upgrade(response, request, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() {
					if err := connection.Close(); err != nil {
						t.Error(err)
					}
				}()
				if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Error(err)
					return
				}
				var input bytes.Buffer
				for {
					messageType, data, err := connection.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					if messageType != websocket.BinaryMessage || len(data) == 0 {
						t.Errorf("unexpected stdin frame: %d %v", messageType, data)
						return
					}
					if data[0] == remotecommand.StreamClose {
						break
					}
					if data[0] != remotecommand.StreamStdIn {
						t.Errorf("unexpected stdin stream ID: %d", data[0])
						return
					}
					input.Write(data[1:])
				}
				if !bytes.Equal(input.Bytes(), payload) {
					t.Errorf("stdin was not binary-clean: %v", input.Bytes())
				}
				if err := connection.WriteMessage(websocket.BinaryMessage, append([]byte{remotecommand.StreamStdOut}, payload...)); err != nil {
					t.Error(err)
				}
				status := metav1.Status{Status: metav1.StatusSuccess}
				if test.failed {
					if err := connection.WriteMessage(websocket.BinaryMessage, append([]byte{remotecommand.StreamStdErr}, []byte("disk full")...)); err != nil {
						t.Error(err)
					}
					status.Status = metav1.StatusFailure
					status.Reason = remotecommand.NonZeroExitCodeReason
					status.Details = &metav1.StatusDetails{Causes: []metav1.StatusCause{{
						Type: remotecommand.ExitCodeCauseType, Message: "23",
					}}}
				}
				data, err := json.Marshal(status)
				if err != nil {
					t.Error(err)
					return
				}
				if err := connection.WriteMessage(websocket.BinaryMessage, append([]byte{remotecommand.StreamErr}, data...)); err != nil {
					t.Error(err)
				}
				if err := connection.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL}
			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			executor := NewPodExecutor(config, client.CoreV1().RESTClient())
			var output bytes.Buffer
			err = executor.Execute(ctx, "control-plane", "holder-0", "holder",
				[]string{"cat"}, bytes.NewReader(payload), &output)
			if test.failed {
				var execError *ExecError
				var exitError clientexec.ExitError
				if !errors.As(err, &execError) || execError.Stderr != "disk full" ||
					!errors.As(err, &exitError) || exitError.ExitStatus() != 23 {
					t.Fatalf("lost remote stderr or typed exit status: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(output.Bytes(), payload) {
				t.Fatalf("stdout was not binary-clean: %v", output.Bytes())
			}
		})
	}
}

func TestPodExecutorRequestsStdoutOnlyWhenItIsRead(t *testing.T) {
	for _, wantStdout := range []bool{false, true} {
		t.Run(fmt.Sprintf("stdout=%t", wantStdout), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var mutex sync.Mutex
			var requested []string
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				mutex.Lock()
				requested = append(requested, request.URL.Query().Get("stdout"))
				mutex.Unlock()
				http.Error(response, "no streaming here", http.StatusBadRequest)
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL}
			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			var stdout io.Writer
			if wantStdout {
				stdout = &output
			}
			// The handshake is refused, so Execute fails; only the query matters here.
			_ = NewPodExecutor(config, client.CoreV1().RESTClient()).
				Execute(ctx, "control-plane", "holder-0", "holder", []string{"tee", "--", "/snapshot.copy"}, nil, stdout)
			mutex.Lock()
			defer mutex.Unlock()
			if len(requested) == 0 {
				t.Fatal("no exec request reached the server")
			}
			// PodExecOptions.Stdout is omitempty and, unlike PodAttachOptions.Stdout, the
			// API server does not default it to true, so an absent parameter is the wire
			// form of "do not stream stdout".
			want := ""
			if wantStdout {
				want = "true"
			}
			// Both the WebSocket and the SPDY attempt must agree on what they ask for.
			for _, got := range requested {
				if got != want {
					t.Fatalf("stdout query parameter was %q, want %q", got, want)
				}
			}
		})
	}
}

// kubectl exec negotiates WebSockets first and falls back to SPDY, and so must this: an
// API server or intermediary that will not speak v5.channel.k8s.io would otherwise fail
// every exec, the worker would retry to its deadline, and the controller would mark the
// recovery permanently failed.
func TestPodExecutorFallsBackToSPDY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var mutex sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		methods = append(methods, request.Method)
		mutex.Unlock()
		if request.URL.Path != "/api/v1/namespaces/control-plane/pods/holder-0/exec" {
			t.Errorf("unexpected exec path: %s", request.URL.Path)
		}
		// Refuse both upgrades; the point is that the second one is attempted at all.
		http.Error(response, "upgrade not supported", http.StatusBadRequest)
	}))
	defer server.Close()
	config := &rest.Config{Host: server.URL}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewPodExecutor(config, client.CoreV1().RESTClient()).
		Execute(ctx, "control-plane", "holder-0", "holder", []string{"test", "-f", "/snapshot"}, nil, nil); err == nil {
		t.Fatal("a refused upgrade must not look like success")
	}
	mutex.Lock()
	defer mutex.Unlock()
	// GET is the WebSocket attempt, POST the SPDY one.
	if !reflect.DeepEqual(methods, []string{http.MethodGet, http.MethodPost}) {
		t.Fatalf("expected a WebSocket GET followed by a SPDY POST, got %v", methods)
	}
}

func TestPodExecutorHonorsHandshakeDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	defer server.Close()
	config := &rest.Config{Host: server.URL}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	executor := NewPodExecutor(config, client.CoreV1().RESTClient())
	started := time.Now()
	err = executor.Execute(ctx, "control-plane", "etcd-0", "etcd", []string{"etcdctl"}, nil, nil)
	var execError *ExecError
	var networkError net.Error
	timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout())
	if !errors.As(err, &execError) || !timedOut {
		t.Fatalf("a blocked upgrade must return a typed timeout: %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("a blocked upgrade exceeded the worker deadline")
	}
}

func TestRetry(t *testing.T) {
	transient := &ExecError{Pod: "holder-0", Err: errors.New("connection failed")}
	missing := errors.New("the file is not there")
	for _, test := range []struct {
		name            string
		cancelBeforeRun bool
		results         []error
		wantErrors      []error
	}{
		{name: "retries transient errors", results: []error{transient, transient, nil}},
		{name: "retains last error at deadline", results: []error{transient, transient, transient}, wantErrors: []error{context.DeadlineExceeded, transient}},
		{name: "does no work after cancellation", cancelBeforeRun: true, wantErrors: []error{context.Canceled}},
		{name: "gives up immediately on a terminal error", results: []error{terminalError{cause: missing}}, wantErrors: []error{missing}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
				defer cancel()
				if test.cancelBeforeRun {
					cancel()
				}
				attempts := 0
				err := retry(ctx, time.Second, "probe", func(context.Context) error {
					if attempts >= len(test.results) {
						t.Fatalf("unexpected attempt %d", attempts+1)
					}
					attempts++
					return test.results[attempts-1]
				})
				if attempts != len(test.results) || (err == nil) != (len(test.wantErrors) == 0) {
					t.Fatalf("got attempts=%d err=%v, want %d attempts and causes %v", attempts, err, len(test.results), test.wantErrors)
				}
				for _, cause := range test.wantErrors {
					if !errors.Is(err, cause) || strings.Count(err.Error(), cause.Error()) != 1 {
						t.Errorf("expected exactly one wrapped %q in %v", cause, err)
					}
				}
				if err != nil && !strings.HasPrefix(err.Error(), "probe: ") {
					t.Errorf("the operation name was lost: %v", err)
				}
			})
		})
	}
}
