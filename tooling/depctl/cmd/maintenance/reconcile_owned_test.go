// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package maintenance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestValidateReconcileItems covers the item contract: PR number, head SHA,
// action allowlist, and the evidence body rules for retest and close.
func TestValidateReconcileItems(t *testing.T) {
	tests := []struct {
		name    string
		item    ReconcileItem
		wantErr string
	}{
		{name: "update-branch accepted without evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "update-branch"}},
		{name: "retest accepted with evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "retest",
			Body: "CI failed transiently; retrying."}},
		{name: "bad number", item: ReconcileItem{
			PullRequestNumber: "0x2f", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close",
			Body: "covered"}, wantErr: "invalid pull_request_number"},
		{name: "short sha", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: "abc", Action: "close",
			Body: "covered"}, wantErr: "invalid expected_head_sha"},
		{name: "unknown action", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "merge",
			Body: "covered"}, wantErr: "invalid action"},
		{name: "empty evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close"}, wantErr: "evidence body is empty"},
		{name: "oversized evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close",
			Body: strings.Repeat("x", 4097)}, wantErr: "exceeds 4096"},
		{name: "carriage return evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close",
			Body: "line\rline"}, wantErr: "forbidden characters"},
		{name: "slash command evidence", item: ReconcileItem{
			PullRequestNumber: "42", ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close",
			Body: "all good\n/lgtm"}, wantErr: "slash commands"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateReconcileItems([]ReconcileItem{test.item})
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

// TestReadReconcileItems covers envelope parsing, deduplication by PR number,
// and the repair-conflict rule.
func TestReadReconcileItems(t *testing.T) {
	valid := ReconcileItem{Type: "reconcile_owned_pr", PullRequestNumber: "42",
		ExpectedHeadSHA: strings.Repeat("a", 40), Action: "close", Body: "superseded"}
	tests := []struct {
		name    string
		items   string
		want    int
		wantErr string
	}{
		{name: "empty items", items: `{"items":[]}`},
		{name: "one valid item", items: `{"items":[` + jsonItem(t, valid) + `]}`, want: 1},
		{name: "non-reconcile items ignored", items: `{"items":[{"type":"noop"}]}`},
		{name: "duplicate pr deduplicated", items: `{"items":[` + jsonItem(t, valid) + "," +
			jsonItem(t, valid) + `]}`, want: 1},
		{name: "repair conflict rejected", items: `{"items":[` + jsonItem(t, valid) + `,` +
			`{"type":"repair_owned_pr","pull_request_number":"42"}]}`, wantErr: "both reconcile and repair"},
		{name: "malformed envelope", items: `{`, wantErr: "not a valid agent output envelope"},
		{name: "missing items array rejected", items: `{}`, wantErr: "requires an items array"},
		{name: "null items rejected", items: `{"items":null}`, wantErr: "requires an items array"},
		{name: "invalid action continues the batch", items: `{"items":[` + jsonItem(t, valid) + `,` +
			`{"type":"reconcile_owned_pr","pull_request_number":"43","expected_head_sha":"` + strings.Repeat("a", 40) + `","action":"merge","body":"x"}]}`, want: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent-output.json")
			if err := os.WriteFile(path, []byte(test.items), 0600); err != nil {
				t.Fatal(err)
			}
			items, err := readReconcileItems(path)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error %v does not contain %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(items) != test.want {
				t.Fatalf("got %d items, want %d", len(items), test.want)
			}
		})
	}
}

// jsonItem encodes an item for an envelope literal.
func jsonItem(t *testing.T, item ReconcileItem) string {
	t.Helper()
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
