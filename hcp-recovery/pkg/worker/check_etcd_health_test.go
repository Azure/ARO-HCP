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
	"reflect"
	"strings"
	"testing"
)

func healthFixture(t *testing.T) (CheckEtcdHealth, map[string]string) {
	t.Helper()
	endpoints := []string{"https://etcd-0:2379", "https://etcd-1:2379", "https://etcd-2:2379"}
	responses := map[string]string{}
	var members, statuses, health []string
	for index, endpoint := range endpoints {
		memberID := uint64(9007199254740992) + uint64(index)
		members = append(members, fmt.Sprintf(`{"ID":%d,"name":"etcd-%d","peerURLs":["https://peer"],"clientURLs":[%q]}`, memberID, index, endpoint))
		statuses = append(statuses, fmt.Sprintf(`{"Endpoint":%q,"Status":{"header":{"cluster_id":18446744073709551614,"member_id":%d,"revision":1000004242,"raft_term":7},"leader":9007199254740992}}`, endpoint, memberID))
		health = append(health, fmt.Sprintf(`{"endpoint":%q,"health":true}`, endpoint))
	}
	responses["member list"] = `{"members":[` + strings.Join(members, ",") + `]}`
	responses["endpoint status"] = `[` + strings.Join(statuses, ",") + `]`
	responses["endpoint health"] = `[` + strings.Join(health, ",") + `]`
	options := CheckEtcdHealth{
		Namespace: "control-plane", Pod: "etcd-0", Container: "etcd",
		Endpoints: endpoints, ExpectedMembers: 3, MinRevision: 1000000000,
		CACert: "/tls/ca.crt", Cert: "/tls/client.crt", Key: "/tls/client.key",
	}
	options.Executor = fakeExecutor(func(_ context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout io.Writer) error {
		if namespace != options.Namespace || pod != options.Pod || container != options.Container || stdin != nil {
			t.Errorf("unexpected exec target: %s/%s/%s", namespace, pod, container)
		}
		expected := []string{"etcdctl", "--cacert=/tls/ca.crt", "--cert=/tls/client.crt", "--key=/tls/client.key",
			"--endpoints=" + strings.Join(endpoints, ",")}
		if !reflect.DeepEqual(command[:5], expected) || !reflect.DeepEqual(command[len(command)-2:], []string{"-w", "json"}) {
			t.Errorf("unexpected etcdctl arguments: %v", command)
		}
		_, err := io.WriteString(stdout, responses[strings.Join(command[5:7], " ")])
		return err
	})
	return options, responses
}

func TestCheckEtcdHealth(t *testing.T) {
	command, _ := healthFixture(t)
	result, err := command.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.ClusterID != uint64(18446744073709551614) || result.RaftTerm != 7 || result.Revision != 1000004242 ||
		!reflect.DeepEqual(result.Members, []string{"etcd-0", "etcd-1", "etcd-2"}) {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestCheckEtcdHealthRejectsIncompleteRecovery(t *testing.T) {
	for _, test := range []struct {
		name        string
		response    string
		old         string
		replacement string
		all         bool
	}{
		{name: "phantom member", response: "member list", old: `"name":"etcd-1"`, replacement: `"name":""`},
		{name: "no client URL", response: "member list", old: `"clientURLs":["https://etcd-1:2379"]`, replacement: `"clientURLs":[]`},
		{name: "learner", response: "member list", old: `"name":"etcd-1"`, replacement: `"name":"etcd-1","isLearner":true`},
		{name: "duplicate member", response: "member list", old: `"ID":9007199254740993`, replacement: `"ID":9007199254740992`},
		{name: "no members", response: "member list", old: "", replacement: `{"members":[]}`, all: true},
		{name: "split brain differing only below float precision", response: "endpoint status", old: `"cluster_id":18446744073709551614`, replacement: `"cluster_id":18446744073709551615`},
		{name: "different raft terms", response: "endpoint status", old: `"raft_term":7`, replacement: `"raft_term":8`},
		{name: "different leaders", response: "endpoint status", old: `"leader":9007199254740992`, replacement: `"leader":9007199254740993`},
		{name: "no leader", response: "endpoint status", old: `"leader":9007199254740992`, replacement: `"leader":0`, all: true},
		{name: "nonfirst endpoint below restore floor", response: "endpoint status", old: `"member_id":9007199254740993,"revision":1000004242`, replacement: `"member_id":9007199254740993,"revision":4242`},
		{name: "missing endpoint revision", response: "endpoint status", old: `"revision":1000004242,`, replacement: ""},
		{name: "duplicate endpoint", response: "endpoint status", old: `"Endpoint":"https://etcd-1:2379"`, replacement: `"Endpoint":"https://etcd-0:2379"`},
		{name: "endpoint errors", response: "endpoint status", old: `"leader":9007199254740992`, replacement: `"leader":9007199254740992,"errors":["alarm"]`},
		{name: "unhealthy endpoint", response: "endpoint health", old: `"health":true`, replacement: `"health":false`},
		{name: "duplicate health endpoint", response: "endpoint health", old: `"endpoint":"https://etcd-1:2379"`, replacement: `"endpoint":"https://etcd-0:2379"`},
		{name: "no health results", response: "endpoint health", old: "", replacement: `[]`, all: true},
		{name: "malformed JSON", response: "endpoint status", old: "", replacement: `not JSON`, all: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, responses := healthFixture(t)
			if test.old == "" {
				responses[test.response] = test.replacement
			} else if test.all {
				responses[test.response] = strings.ReplaceAll(responses[test.response], test.old, test.replacement)
			} else {
				original := responses[test.response]
				responses[test.response] = strings.Replace(original, test.old, test.replacement, 1)
				if original == responses[test.response] {
					t.Fatal("test did not change its fixture")
				}
			}
			if _, err := command.checkOnce(t.Context()); err == nil {
				t.Fatal("incomplete or inconsistent recovery must not pass the health gate")
			}
		})
	}
}

// etcdctl prints its report and *then* exits 1 when an endpoint is unhealthy or
// unreachable, so refusing to decode the report of a non-zero exit would throw away the
// only output that names the offending endpoint — on the gate that decides whether the
// HostedCluster is unpaused.
func TestCheckEtcdHealthNonZeroExit(t *testing.T) {
	for _, test := range []struct {
		name              string
		subcommand        string
		unhealthyEndpoint string
	}{
		{name: "names the unhealthy endpoint", subcommand: "endpoint health", unhealthyEndpoint: "https://etcd-2:2379"},
		{name: "preserves exit failure despite a clean report", subcommand: "endpoint status"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, responses := healthFixture(t)
			if test.unhealthyEndpoint != "" {
				entry := fmt.Sprintf(`"endpoint":%q,"health":`, test.unhealthyEndpoint)
				responses[test.subcommand] = strings.Replace(responses[test.subcommand], entry+"true", entry+"false", 1)
			}
			exitError := execFailure("etcd-0", append([]string{"etcdctl"}, strings.Fields(test.subcommand)...), 1)
			executor := command.Executor
			command.Executor = fakeExecutor(func(ctx context.Context, namespace, pod, container string, args []string, stdin io.Reader, stdout io.Writer) error {
				if err := executor.Execute(ctx, namespace, pod, container, args, stdin, stdout); err != nil {
					return err
				}
				if strings.Join(args[5:7], " ") == test.subcommand {
					return exitError
				}
				return nil
			})
			_, err := command.checkOnce(t.Context())
			if test.unhealthyEndpoint != "" {
				if err == nil || !strings.Contains(err.Error(), "unhealthy, unexpected or duplicate endpoint: "+test.unhealthyEndpoint) {
					t.Fatalf("expected the report to identify the unhealthy endpoint, got %v", err)
				}
			} else if !errors.Is(err, exitError) || !errors.Is(err, errReportDecoded) {
				t.Fatalf("a decodable report must not turn a non-zero exit into a pass: %v", err)
			}
		})
	}
}

func TestCheckEtcdHealthPropagatesExecFailureDespiteValidJSON(t *testing.T) {
	command, responses := healthFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	execError := &ExecError{Pod: "control-plane/etcd-0", Err: errors.New("etcdctl exited 1")}
	command.Executor = fakeExecutor(func(_ context.Context, _, _, _ string, arguments []string, _ io.Reader, stdout io.Writer) error {
		_, err := io.WriteString(stdout, responses[strings.Join(arguments[5:7], " ")])
		cancel()
		return errors.Join(execError, err)
	})
	if _, err := command.Run(ctx); !errors.Is(err, execError) || !errors.Is(err, context.Canceled) {
		t.Fatalf("valid stdout must not hide an exec failure: %v", err)
	}
}
