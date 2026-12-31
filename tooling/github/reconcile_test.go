// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	gh "github.com/google/go-github/v69/github"
)

// TestApplyReconcileAction covers the update-branch REST call and the Prow
// comment posting for retest and close.
func TestApplyReconcileAction(t *testing.T) {
	tests := []struct {
		name     string
		action   string
		evidence string
		wantBody string
		wantErr  string
	}{
		{name: "update-branch", action: "update-branch"},
		{name: "retest posts command", action: "retest", evidence: "flaky test", wantBody: "/retest-required"},
		{name: "close posts command", action: "close", evidence: "superseded", wantBody: "/close"},
		{name: "retest requires evidence", action: "retest", wantErr: "requires an evidence body"},
		{name: "unknown action", action: "bogus", wantErr: "unknown reconcile action"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := testWriterClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPut && r.URL.Path == "/repos/owner/repo/pulls/7/update-branch":
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), "expected_head_sha") {
						t.Errorf("update-branch body lacks expected_head_sha: %s", body)
					}
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{}`))
				case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/repo/issues/7/comments":
					var comment gh.IssueComment
					if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
						t.Error(err)
					}
					if test.wantBody != "" && !strings.Contains(comment.GetBody(), test.wantBody) {
						t.Errorf("comment %q lacks %q", comment.GetBody(), test.wantBody)
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":1}`))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			err := client.ApplyReconcileAction(context.Background(), 7, testHead, test.action, test.evidence)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error %v does not contain %q", err, test.wantErr)
			}
		})
	}
}
