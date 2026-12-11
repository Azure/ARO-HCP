// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package controllerconfig

import (
	"sync/atomic"
	"time"
)

// LeaderStart records when this backend replica most recently acquired the
// leader lease. Controllers are instantiated before the election and started
// in OnStartedLeading, so the value is set before any controller syncs.
// Controllers that emit counters use it to skip work completed under a
// previous leader, which an informer relist would otherwise replay.
//
// The comparison mixes clocks from different pods (this replica's lease time,
// the frontend's StartTime, and the writer's LastTransitionTime), so it
// assumes they are kept in sync by NTP. An operation that starts or finishes
// within the clock skew of a leader handoff can be skipped or counted by both
// leaders.
type LeaderStart struct {
	at atomic.Pointer[time.Time]
}

func NewLeaderStart() *LeaderStart {
	return &LeaderStart{}
}

func (l *LeaderStart) Set(t time.Time) {
	l.at.Store(&t)
}

// Get returns the zero time when the leader lease has not been acquired.
func (l *LeaderStart) Get() time.Time {
	if l == nil {
		return time.Time{}
	}
	t := l.at.Load()
	if t == nil {
		return time.Time{}
	}
	return *t
}
