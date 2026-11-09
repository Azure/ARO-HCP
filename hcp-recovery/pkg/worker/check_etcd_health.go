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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	clientexec "k8s.io/client-go/util/exec"
)

type EtcdHealthResult struct {
	ClusterID uint64   `json:"clusterID"`
	RaftTerm  uint64   `json:"raftTerm"`
	Revision  int64    `json:"revision"`
	Members   []string `json:"members"`
}

func (r EtcdHealthResult) Summary() string {
	return fmt.Sprintf("members: %s; cluster: id=%d raftTerm=%d revision=%d; all %d endpoints healthy",
		strings.Join(r.Members, ", "), r.ClusterID, r.RaftTerm, r.Revision, len(r.Members))
}

type CheckEtcdHealth struct {
	Executor        PodExecutor
	Namespace       string
	Pod             string
	Container       string
	Endpoints       []string
	ExpectedMembers int
	CACert          string
	Cert            string
	Key             string
	MinRevision     int64
}

func (o *CheckEtcdHealth) Run(ctx context.Context) (EtcdHealthResult, error) {
	var result EtcdHealthResult
	err := retry(ctx, retryInterval, "wait for one healthy etcd cluster", func(ctx context.Context) error {
		var err error
		result, err = o.checkOnce(ctx)
		return err
	})
	return result, err
}

// errReportDecoded means etcdctl returned a valid JSON report but exited non-zero.
// The health check inspects the report to identify the failing endpoint. If the
// report passes validation, the exit error still fails the check.
var errReportDecoded = errors.New("etcdctl exited non-zero after printing its report")

func (o *CheckEtcdHealth) etcdctl(ctx context.Context, result any, command ...string) error {
	arguments := []string{"etcdctl", "--cacert=" + o.CACert, "--cert=" + o.Cert, "--key=" + o.Key,
		"--endpoints=" + strings.Join(o.Endpoints, ",")}
	arguments = append(arguments, command...)
	arguments = append(arguments, "-w", "json")
	var output strings.Builder
	executionError := o.Executor.Execute(ctx, o.Namespace, o.Pod, o.Container, arguments, nil, &output)
	if executionError != nil {
		// A non-zero exit still leaves a report worth reading; anything else is a
		// transport failure whose output, if any, cannot be trusted to be etcdctl's.
		var exitError clientexec.ExitError
		if !errors.As(executionError, &exitError) {
			return executionError
		}
	}
	if err := json.Unmarshal([]byte(output.String()), result); err != nil {
		if executionError != nil {
			return executionError
		}
		return fmt.Errorf("decode etcdctl %s: %w", strings.Join(command, " "), err)
	}
	if executionError != nil {
		return fmt.Errorf("%w: %w", errReportDecoded, executionError)
	}
	return nil
}

func (o *CheckEtcdHealth) checkOnce(ctx context.Context) (EtcdHealthResult, error) {
	var result EtcdHealthResult
	var reportedExits []error
	run := func(report any, command ...string) error {
		err := o.etcdctl(ctx, report, command...)
		if errors.Is(err, errReportDecoded) {
			reportedExits = append(reportedExits, err)
			return nil
		}
		return err
	}
	var membership struct {
		Members []struct {
			ID         uint64   `json:"ID"`
			Name       string   `json:"name"`
			PeerURLs   []string `json:"peerURLs"`
			ClientURLs []string `json:"clientURLs"`
			IsLearner  bool     `json:"isLearner"`
		} `json:"members"`
	}
	if err := run(&membership, "member", "list"); err != nil {
		return result, err
	}
	if len(membership.Members) != o.ExpectedMembers {
		return result, fmt.Errorf("expected %d members, found %d", o.ExpectedMembers, len(membership.Members))
	}
	memberIDs := make(map[uint64]bool, o.ExpectedMembers)
	for _, member := range membership.Members {
		if member.ID == 0 || memberIDs[member.ID] || slices.Contains(result.Members, member.Name) {
			return result, fmt.Errorf("duplicate or missing member identity: %s (%d)", member.Name, member.ID)
		}
		if member.Name == "" || len(member.PeerURLs) == 0 || len(member.ClientURLs) == 0 || member.IsLearner {
			return result, fmt.Errorf("member %s is not fully started and voting", member.Name)
		}
		memberIDs[member.ID] = true
		result.Members = append(result.Members, member.Name)
	}
	var statuses []struct {
		Endpoint string `json:"Endpoint"`
		Status   struct {
			Header struct {
				ClusterID uint64 `json:"cluster_id"`
				MemberID  uint64 `json:"member_id"`
				Revision  int64  `json:"revision"`
				RaftTerm  uint64 `json:"raft_term"`
			} `json:"header"`
			Leader uint64   `json:"leader"`
			Errors []string `json:"errors"`
		} `json:"Status"`
	}
	if err := run(&statuses, "endpoint", "status"); err != nil {
		return result, err
	}
	if len(statuses) != o.ExpectedMembers {
		return result, fmt.Errorf("expected %d endpoint statuses, found %d", o.ExpectedMembers, len(statuses))
	}
	seenEndpoints := make(map[string]bool, o.ExpectedMembers)
	seenMembers := make(map[uint64]bool, o.ExpectedMembers)
	leaders := 0
	var leaderID uint64
	for index, endpoint := range statuses {
		header := endpoint.Status.Header
		if !slices.Contains(o.Endpoints, endpoint.Endpoint) || seenEndpoints[endpoint.Endpoint] ||
			!memberIDs[header.MemberID] || seenMembers[header.MemberID] {
			return result, fmt.Errorf("unexpected or duplicate endpoint/member: %s (%d)", endpoint.Endpoint, header.MemberID)
		}
		seenEndpoints[endpoint.Endpoint] = true
		seenMembers[header.MemberID] = true
		if header.ClusterID == 0 || header.RaftTerm == 0 || !memberIDs[endpoint.Status.Leader] || len(endpoint.Status.Errors) > 0 {
			return result, fmt.Errorf("endpoint %s reports invalid cluster status: %+v", endpoint.Endpoint, endpoint.Status)
		}
		if index == 0 {
			result.ClusterID, result.RaftTerm, result.Revision = header.ClusterID, header.RaftTerm, header.Revision
			leaderID = endpoint.Status.Leader
		}
		if header.ClusterID != result.ClusterID || header.RaftTerm != result.RaftTerm || endpoint.Status.Leader != leaderID {
			return result, fmt.Errorf("endpoint %s reports a different cluster ID, raft term, or leader", endpoint.Endpoint)
		}
		if header.MemberID == endpoint.Status.Leader {
			leaders++
		}
		if header.Revision < o.MinRevision {
			return result, fmt.Errorf("endpoint %s revision %d is below the post-restore floor %d", endpoint.Endpoint, header.Revision, o.MinRevision)
		}
		result.Revision = min(result.Revision, header.Revision)
	}
	if leaders != 1 {
		return result, fmt.Errorf("expected exactly one leader, found %d", leaders)
	}
	var health []struct {
		Endpoint string `json:"endpoint"`
		Health   bool   `json:"health"`
	}
	if err := run(&health, "endpoint", "health"); err != nil {
		return result, err
	}
	if len(health) != o.ExpectedMembers {
		return result, fmt.Errorf("expected %d endpoint health results, found %d", o.ExpectedMembers, len(health))
	}
	clear(seenEndpoints)
	for _, endpoint := range health {
		if !endpoint.Health || !slices.Contains(o.Endpoints, endpoint.Endpoint) || seenEndpoints[endpoint.Endpoint] {
			return result, fmt.Errorf("unhealthy, unexpected or duplicate endpoint: %s", endpoint.Endpoint)
		}
		seenEndpoints[endpoint.Endpoint] = true
	}
	return result, errors.Join(reportedExits...)
}
