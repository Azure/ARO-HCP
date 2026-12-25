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

//go:build linux

package netwatch

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

func TestLogTo(t *testing.T) {
	var logs bytes.Buffer
	logger := logr.FromSlogHandler(slog.NewJSONHandler(&logs, nil))

	emit := LogTo(logger)
	emit(Record{
		Reason: ReasonPeriodic, SessionID: "s1", Sequence: 4,
		ObservedAt: time.Unix(0, 0).UTC(), EmittedAt: time.Unix(1, 0).UTC(),
		Status: SectionStatus{Available: true},
	})

	var line struct {
		Msg    string          `json:"msg"`
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("expected one JSON log entry: %v: %s", err, logs.Bytes())
	}
	if line.Msg != "SWIFT node netlink record" {
		t.Fatalf("got message %q", line.Msg)
	}
	// Raw key names, not just a round-trip through the same Go struct: a
	// wrong or reverted json tag would still round-trip correctly through
	// Record but would silently change what actually appears in the log.
	var raw map[string]any
	if err := json.Unmarshal(line.Record, &raw); err != nil {
		t.Fatalf("record field is not valid JSON: %v", err)
	}
	for key, want := range map[string]any{
		"reason": "periodic", "session_id": "s1", "sequence": float64(4),
		"observed_at": "1970-01-01T00:00:00Z", "emitted_at": "1970-01-01T00:00:01Z",
	} {
		if raw[key] != want {
			t.Errorf("%s = %v, want %v", key, raw[key], want)
		}
	}
	status, ok := raw["status"].(map[string]any)
	if !ok || status["available"] != true {
		t.Fatalf("nested status missing or wrong: %v", raw["status"])
	}
}
