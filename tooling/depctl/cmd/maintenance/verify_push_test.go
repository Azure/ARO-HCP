// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

func TestVerifyPushedHead(t *testing.T) {
	const pushed = "1111111111111111111111111111111111111111"
	const stale = "2222222222222222222222222222222222222222"

	tests := []struct {
		name    string
		heads   []string
		wantErr error
	}{
		{name: "immediate visibility", heads: []string{pushed}},
		{name: "lagging read catches up", heads: []string{stale, pushed}},
		{name: "persistently different head", heads: []string{stale, stale, stale}, wantErr: githublib.ErrConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			index := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				current := test.heads[index]
				if index < len(test.heads)-1 {
					index++
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				record := `{"number":9,"state":"open","draft":false,"title":"t","body":"b","merged":false,"labels":[],"user":{"login":"aro-hcp-robot[bot]"},"head":{"sha":"` + current + `","ref":"b","repo":{"full_name":"owner/repo"}},"base":{"ref":"main","repo":{"full_name":"owner/repo"}}}`
				if _, err := w.Write([]byte(record)); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			t.Cleanup(server.Close)
			api := gh.NewClient(nil).WithAuthToken("token")
			api.BaseURL, _ = url.Parse(server.URL + "/")
			client, err := githublib.NewClient("owner/repo", api)
			if err != nil {
				t.Fatalf("build client: %v", err)
			}
			err = verifyPushedHead(context.Background(), client, 9, pushed)
			if test.wantErr == nil {
				if err != nil {
					t.Fatalf("verifyPushedHead: unexpected error %v", err)
				}
				return
			}
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("verifyPushedHead: want %v, got %v", test.wantErr, err)
			}
		})
	}
}
