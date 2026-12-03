// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package toolchain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/testkit"
	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

func TestReadPublicationPlanRequiresFreshBuilder(t *testing.T) {
	now := time.Now().UTC()
	for _, tt := range []struct {
		name    string
		builder *BuilderEvidence
		wantErr bool
	}{
		{"ready", &BuilderEvidence{Version: "go1.26.11", BuildID: "123", FinishedAt: now.Add(-time.Hour)}, false},
		{"missing", nil, true},
		{"invalid build", &BuilderEvidence{Version: "go1.26.11", BuildID: "../123", FinishedAt: now.Add(-time.Hour)}, true},
		{"invalid version", &BuilderEvidence{Version: "unknown", BuildID: "123", FinishedAt: now.Add(-time.Hour)}, true},
		{"old compiler", &BuilderEvidence{Version: "go1.26.10", BuildID: "123", FinishedAt: now.Add(-time.Hour)}, true},
		{"stale evidence", &BuilderEvidence{Version: "go1.26.11", BuildID: "123", FinishedAt: now.Add(-2 * builderMaxAge)}, true},
		{"future evidence", &BuilderEvidence{Version: "go1.26.11", BuildID: "123", FinishedAt: now.Add(time.Hour)}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plan.json")
			data, err := json.Marshal(Plan{Schema: 1, Status: "ready", Repo: Repository, BaseSHA: strings.Repeat("a", 40), Target: "1.26.11", Builder: tt.builder})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = ReadPublicationPlan(path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadPublicationPlan error = %v, want error %t", err, tt.wantErr)
			}
		})
	}
}

func TestPublicationRejectsSupersededGoPatch(t *testing.T) {
	for _, tt := range []struct {
		name, workspace string
		blocked         bool
		invalid         bool
	}{
		{name: "unrelated main updates", workspace: "go 1.26.0\n\nuse ./tooling/depctl\n"},
		{name: "target compiler present but Go directive still needs bump", workspace: "go 1.26.0\n\ntoolchain go1.26.11\n"},
		{name: "patch already merged", workspace: "go 1.26.11\n", blocked: true},
		{name: "higher patch merged", workspace: "go 1.26.12\n", blocked: true},
		{name: "new Go release line", workspace: "go 1.27\n", blocked: true},
		{name: "newer explicit toolchain", workspace: "go 1.26.0\n\ntoolchain go1.26.12\n", blocked: true},
		{name: "missing compiler evidence", workspace: "use ./tooling/depctl\n", invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPublicationTarget(tt.workspace, "1.26.11")
			if (err != nil) != (tt.blocked || tt.invalid) || errors.Is(err, ErrBlocked) != tt.blocked {
				t.Fatalf("publication version check = %v, want blocked=%t invalid=%t", err, tt.blocked, tt.invalid)
			}
		})
	}
}

func TestPublishPushedCandidateRecoversFromCreateFailure(t *testing.T) {
	for _, test := range []struct{ name, pulls string }{
		{"retry can recreate orphaned ref", `[]`},
		{"do not remove a ref associated with a PR", `[{"number":123,"state":"closed"}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			fixture, err := testkit.CreateFixture(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			remote, err := fixture.AddBareRemote(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, err := repository.Open(fixture.Dir)
			if err != nil {
				t.Fatal(err)
			}
			request := githublib.PublicationRequest{HeadRepository: Repository, HeadRef: "automated-go-toolchain-candidate", ExpectedHead: fixture.BaseSHA}
			ref := "refs/heads/" + request.HeadRef
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/Azure/ARO-HCP/pulls" || r.URL.Query().Get("state") != "all" || r.URL.Query().Get("head") != "Azure:"+request.HeadRef {
					http.Error(w, "unexpected PR inventory query", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintln(w, test.pulls)
			}))
			defer server.Close()
			api := gh.NewClient(server.Client())
			api.BaseURL, err = url.Parse(server.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			remoteHead := func() ([]byte, error) {
				return exec.CommandContext(ctx, "git", "--git-dir", remote, "show-ref", "--hash", "--verify", ref).Output()
			}
			createErr := errors.New("draft create failed")
			_, err = publishPushedCandidate(ctx, repo, remote, api, func(context.Context, githublib.PublicationRequest) (githublib.Receipt, error) {
				if out, err := remoteHead(); err != nil || strings.TrimSpace(string(out)) != fixture.BaseSHA {
					t.Fatalf("branch missing at publication: %q, %v", out, err)
				}
				return githublib.Receipt{}, createErr
			}, request)
			if err != createErr {
				t.Fatalf("publish error = %v, want original create error", err)
			}
			out, err := remoteHead()
			if test.pulls != `[]` {
				if err != nil || strings.TrimSpace(string(out)) != fixture.BaseSHA {
					t.Fatalf("PR branch was not preserved: %q, %v", out, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("orphaned branch still exists at %s", out)
			}
			receipt, err := publishPushedCandidate(ctx, repo, remote, api, func(context.Context, githublib.PublicationRequest) (githublib.Receipt, error) {
				return githublib.Receipt{Number: 123}, nil
			}, request)
			if err != nil || receipt.Number != 123 {
				t.Fatalf("retry receipt = %+v, %v", receipt, err)
			}
		})
	}
}
