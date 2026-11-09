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

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	hcprecoveryv1alpha1 "github.com/Azure/ARO-HCP/hcp-recovery/pkg/apis/hcprecovery/v1alpha1"
)

func testKubeconfig(t *testing.T) string {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"test": {Server: "http://127.0.0.1:1"}},
		Contexts:       map[string]*clientcmdapi.Context{"test": {Cluster: "test"}},
		CurrentContext: "test",
	}, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkerOptionsBindValidateComplete(t *testing.T) {
	kubeconfig := testKubeconfig(t)
	common := []string{"--namespace=control-plane", "--container=target", "--kubeconfig=" + kubeconfig,
		"--deadline=42s", "--result-path=/work/result.json"}
	t.Run("distribution", func(t *testing.T) {
		options := DefaultDistributeSnapshotOptions()
		command := &cobra.Command{}
		options.BindFlags(command)
		arguments := append(append([]string{}, common...), "--canonical-pod=holder-0", "--canonical-member=etcd-0",
			"--holder-pods=holder-0,holder-1,holder-2", "--snapshot-path=/var/lib/backup.db", "--staging-path=/work/snapshot.db")
		if err := command.Flags().Parse(arguments); err != nil {
			t.Fatal(err)
		}
		validated, err := options.Validate()
		if err != nil {
			t.Fatal(err)
		}
		completed, err := validated.Complete()
		if err != nil {
			t.Fatal(err)
		}
		if completed.command.CanonicalPod != "holder-0" || completed.command.CanonicalMember != "etcd-0" ||
			!reflect.DeepEqual(completed.command.HolderPods, []string{"holder-0", "holder-1", "holder-2"}) ||
			completed.command.SnapshotPath != "/var/lib/backup.db" || completed.command.StagingPath != "/work/snapshot.db" ||
			completed.command.Namespace != "control-plane" || completed.command.Container != "target" ||
			completed.command.Executor == nil || completed.command.Client == nil ||
			completed.deadline != 42*time.Second || completed.resultPath != "/work/result.json" {
			t.Fatalf("bound distribution options were not completed: %+v", completed)
		}
	})
	t.Run("health", func(t *testing.T) {
		options := DefaultCheckEtcdHealthOptions()
		command := &cobra.Command{}
		options.BindFlags(command)
		arguments := append(append([]string{}, common...), "--pod=etcd-0", "--expected-members=3",
			"--endpoints=https://etcd-0:2379,https://etcd-1:2379,https://etcd-2:2379",
			"--cacert=/tls/ca.crt", "--cert=/tls/client.crt", "--key=/tls/client.key", "--min-revision=1000000000")
		if err := command.Flags().Parse(arguments); err != nil {
			t.Fatal(err)
		}
		validated, err := options.Validate()
		if err != nil {
			t.Fatal(err)
		}
		completed, err := validated.Complete()
		if err != nil {
			t.Fatal(err)
		}
		if completed.command.Pod != "etcd-0" || completed.command.ExpectedMembers != 3 ||
			!reflect.DeepEqual(completed.command.Endpoints, []string{"https://etcd-0:2379", "https://etcd-1:2379", "https://etcd-2:2379"}) ||
			completed.command.MinRevision != 1000000000 || completed.command.CACert != "/tls/ca.crt" ||
			completed.command.Cert != "/tls/client.crt" || completed.command.Key != "/tls/client.key" ||
			completed.command.Namespace != "control-plane" || completed.command.Container != "target" ||
			completed.command.Executor == nil || completed.deadline != 42*time.Second || completed.resultPath != "/work/result.json" {
			t.Fatalf("bound health options were not completed: %+v", completed)
		}
	})
}

func TestWorkerOptionsRejectInvalidInputs(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*RawDistributeSnapshotOptions)
	}{
		{"namespace", func(o *RawDistributeSnapshotOptions) { o.Namespace = "" }},
		{"container", func(o *RawDistributeSnapshotOptions) { o.Container = "" }},
		{"deadline", func(o *RawDistributeSnapshotOptions) { o.Deadline = 0 }},
		{"result path", func(o *RawDistributeSnapshotOptions) { o.ResultPath = "relative" }},
		{"source member", func(o *RawDistributeSnapshotOptions) { o.CanonicalMember = "" }},
		{"missing canonical holder", func(o *RawDistributeSnapshotOptions) { o.HolderPods = []string{"holder-1"} }},
		{"duplicate holders", func(o *RawDistributeSnapshotOptions) { o.HolderPods = []string{"holder-0", "holder-0"} }},
		{"empty holder", func(o *RawDistributeSnapshotOptions) { o.HolderPods = []string{"holder-0", ""} }},
		{"snapshot path", func(o *RawDistributeSnapshotOptions) { o.SnapshotPath = "" }},
		{"staging path", func(o *RawDistributeSnapshotOptions) { o.StagingPath = "" }},
		{"staging overwrites result", func(o *RawDistributeSnapshotOptions) { o.StagingPath = o.ResultPath }},
	} {
		t.Run("distribution/"+test.name, func(t *testing.T) {
			options := DefaultDistributeSnapshotOptions()
			options.Namespace, options.Container = "control-plane", "holder"
			options.CanonicalPod, options.CanonicalMember = "holder-0", "etcd-0"
			options.HolderPods = []string{"holder-0", "holder-1"}
			options.SnapshotPath, options.StagingPath = "/var/lib/backup.db", "/work/staged.db"
			test.mutate(options)
			if _, err := options.Validate(); err == nil {
				t.Fatal("invalid distribution options must fail validation before creating clients")
			}
		})
	}
	for _, test := range []struct {
		name   string
		mutate func(*RawCheckEtcdHealthOptions)
	}{
		{"pod", func(o *RawCheckEtcdHealthOptions) { o.Pod = "" }},
		{"member count", func(o *RawCheckEtcdHealthOptions) { o.ExpectedMembers = 0 }},
		{"endpoint count", func(o *RawCheckEtcdHealthOptions) { o.ExpectedMembers = 2 }},
		{"duplicate endpoints", func(o *RawCheckEtcdHealthOptions) {
			o.ExpectedMembers, o.Endpoints = 2, []string{"https://etcd-0:2379", "https://etcd-0:2379"}
		}},
		{"invalid endpoint", func(o *RawCheckEtcdHealthOptions) { o.Endpoints = []string{"://invalid"} }},
		{"insecure endpoint", func(o *RawCheckEtcdHealthOptions) { o.Endpoints = []string{"http://etcd-0:2379"} }},
		{"CA path", func(o *RawCheckEtcdHealthOptions) { o.CACert = "" }},
		{"certificate path", func(o *RawCheckEtcdHealthOptions) { o.Cert = "" }},
		{"key path", func(o *RawCheckEtcdHealthOptions) { o.Key = "" }},
		{"revision floor", func(o *RawCheckEtcdHealthOptions) { o.MinRevision = 0 }},
	} {
		t.Run("health/"+test.name, func(t *testing.T) {
			options := DefaultCheckEtcdHealthOptions()
			options.Namespace, options.Container, options.Pod = "control-plane", "etcd", "etcd-0"
			options.ExpectedMembers, options.Endpoints = 1, []string{"https://etcd-0:2379"}
			options.CACert, options.Cert, options.Key = "/tls/ca.crt", "/tls/client.crt", "/tls/client.key"
			options.MinRevision = 1000000000
			test.mutate(options)
			if _, err := options.Validate(); err == nil {
				t.Fatal("invalid health options must fail validation before creating clients")
			}
		})
	}
}

func TestRunWorkerReportsOnlySuccessfulTypedResults(t *testing.T) {
	expected := hcprecoveryv1alpha1.EtcdSnapshotDetails{SourceMember: "etcd-0", SHA256: "checksum", Revision: 4242}
	cause := errors.New("copy failed")
	for _, test := range []struct {
		name             string
		action           func(context.Context, context.CancelFunc) error
		missingDirectory bool
		deadline         time.Duration
		wantError        error
	}{
		{name: "success"},
		{name: "action fails", action: func(context.Context, context.CancelFunc) error { return cause }, wantError: cause},
		{name: "cancelled action returns success", action: func(_ context.Context, cancel context.CancelFunc) error { cancel(); return nil }, wantError: context.Canceled},
		{name: "deadline expires", deadline: time.Millisecond, action: func(ctx context.Context, _ context.CancelFunc) error { <-ctx.Done(); return ctx.Err() }, wantError: context.DeadlineExceeded},
		{name: "cannot write result", missingDirectory: true, wantError: os.ErrNotExist},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			if test.missingDirectory {
				directory = filepath.Join(directory, "missing")
			}
			options := &completedWorkerOptions{deadline: time.Second, resultPath: filepath.Join(directory, "result.json")}
			if test.deadline != 0 {
				options.deadline = test.deadline
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := runWorker(ctx, options, func(ctx context.Context) (hcprecoveryv1alpha1.EtcdSnapshotDetails, error) {
				if test.action != nil {
					return expected, test.action(ctx, cancel)
				}
				return expected, nil
			})
			if !errors.Is(err, test.wantError) {
				t.Fatalf("runWorker returned %v, want %v", err, test.wantError)
			}
			data, err := os.ReadFile(options.resultPath)
			if test.wantError != nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected no result file, got %q, err=%v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var actual hcprecoveryv1alpha1.EtcdSnapshotDetails
			if err := json.Unmarshal(data, &actual); err != nil || actual != expected {
				t.Fatalf("unexpected termination result %q: %v", data, err)
			}
		})
	}
}
