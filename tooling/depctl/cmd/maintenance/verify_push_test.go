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
	"time"

	gh "github.com/google/go-github/v69/github"

	githublib "github.com/Azure/ARO-HCP/tooling/github"
)

func TestVerifyPushedHead(t *testing.T) {
	const pushed = "1111111111111111111111111111111111111111"
	const stale = "2222222222222222222222222222222222222222"

	tests := []struct {
		name      string
		heads     []string
		wantErr   error
		wantReads int
		wantDelay []time.Duration
	}{
		{name: "immediate visibility", heads: []string{pushed}, wantReads: 1},
		{name: "lagging read catches up", heads: []string{stale, pushed}, wantReads: 2, wantDelay: []time.Duration{5 * time.Second}},
		{name: "persistently different head", heads: []string{stale, stale, stale}, wantErr: githublib.ErrConflict, wantReads: verifyPushReadAttempts, wantDelay: []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}},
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
			var reads int
			var delays []time.Duration
			wait := func(_ context.Context, delay time.Duration) error {
				reads++
				delays = append(delays, delay)
				return nil
			}
			err = verifyPushedHeadWait(context.Background(), client, 9, pushed, wait)
			if test.wantErr == nil {
				if err != nil {
					t.Fatalf("verifyPushedHeadWait: unexpected error %v", err)
				}
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("verifyPushedHeadWait: want %v, got %v", test.wantErr, err)
			}
			if reads != test.wantReads-1 {
				t.Errorf("waits: want %d, got %d", test.wantReads-1, reads)
			}
			if len(delays) != len(test.wantDelay) {
				t.Fatalf("delay count: want %v, got %v", test.wantDelay, delays)
			}
			for i := range test.wantDelay {
				if delays[i] != test.wantDelay[i] {
					t.Errorf("delay %d: want %v, got %v", i, test.wantDelay[i], delays[i])
				}
			}
		})
	}
}
